// Package runtime uses the existing history policy after a context-limit stop before the workflow
// invokes the planner again. It retains original evidence and refuses another
// inference when summarization cannot shorten the destination request.
package runtime

import (
	"context"
	"errors"
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"goa.design/goa-ai/runtime/agent/internal/outputcontract"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/transcript"
)

type (
	requiredHistoryCompactionKey struct{}

	requiredHistoryCompaction struct {
		priorNewestTurnBytes *int
	}
)

const contextWindowStopReason = "model_context_window_exceeded"

// requireHistoryCompaction marks only this recovery request for the existing
// policy and verifies that it replaced older evidence with a summary or
// compacted newest-turn tool results strictly below the previous failed attempt.
func requireHistoryCompaction(policy HistoryPolicy, priorNewestTurnBytes *int) HistoryPolicy {
	var ceiling *int
	if priorNewestTurnBytes != nil {
		copied := *priorNewestTurnBytes
		ceiling = &copied
	}
	return func(ctx context.Context, request *model.Request, counter model.TokenCounter, prior *HistorySummary) (HistoryResult, error) {
		ctx = context.WithValue(ctx, requiredHistoryCompactionKey{}, requiredHistoryCompaction{
			priorNewestTurnBytes: ceiling,
		})
		result, err := policy(ctx, request, counter, prior)
		if err != nil {
			return HistoryResult{}, err
		}
		previous := *request
		if prior != nil {
			previous.Messages, err = historySummaryMessages(request.Messages, prior)
			if err != nil {
				return HistoryResult{}, err
			}
		}
		summarizedAdditional := result.Summary != nil && (prior == nil || result.Summary.ReplacedMessages > prior.ReplacedMessages)
		if !summarizedAdditional {
			matched, newestCompacted, matchErr := summaryMessagesMatchOrCompactedNewest(
				request.Messages, previous.Messages, result.Messages,
			)
			if matchErr != nil {
				return HistoryResult{}, matchErr
			}
			if !matched || !newestCompacted {
				if result.Summary == nil {
					return HistoryResult{}, errors.New("context-window recovery history policy requires a summary")
				}
				return HistoryResult{}, errors.New("context-window recovery requires a summary replacing additional older messages")
			}
		}
		baseline := previous
		if ceiling != nil {
			baselineMsgs, baselineErr := clampNewestTurnToCeiling(
				request.Messages, previous.Messages, result.Messages, *ceiling, !summarizedAdditional,
			)
			if baselineErr != nil {
				return HistoryResult{}, baselineErr
			}
			baseline.Messages = baselineMsgs
		}
		if err := verifyHistoryCompaction(ctx, counter, &baseline, result.Messages); err != nil {
			return HistoryResult{}, err
		}
		return result, nil
	}
}

// verifyHistoryCompaction counts the shortened destination request and records
// progress. Estimates remain estimates; a second context stop still consumes
// the workflow's existing recovery budget rather than implying a guaranteed fit.
func verifyHistoryCompaction(ctx context.Context, counter model.TokenCounter, before *model.Request, messages []*model.Message) error {
	previous, prevErr := counter.CountTokens(ctx, before)
	if prevErr != nil && !errors.Is(prevErr, model.ErrRequestByteCapacity) && !errors.Is(prevErr, model.ErrImageSourceCapacity) {
		return prevErr
	}
	after := *before
	after.Messages = messages
	current, err := counter.CountTokens(ctx, &after)
	if err != nil {
		return err
	}
	if prevErr == nil && current.InputTokens >= previous.InputTokens {
		return errors.New("context-window recovery summary did not reduce the destination input token count")
	}
	beforeTokens := previous.InputTokens
	trace.SpanFromContext(ctx).AddEvent("history.context_window_recovery", trace.WithAttributes(
		attribute.Int("history.input_tokens.before", beforeTokens),
		attribute.Int("history.input_tokens.after", current.InputTokens),
		attribute.Bool("history.token_count.exact", current.Exact),
	))
	return nil
}

// clampNewestTurnToCeiling enforces strict progress relative to priorCeiling
// when newest-turn compaction is the recovery mechanism and reconstructs the
// previous failed attempt's compacted baseline messages for token comparison.
func clampNewestTurnToCeiling(
	requestMessages []*model.Message,
	previousMessages []*model.Message,
	afterMessages []*model.Message,
	priorCeiling int,
	requireStrictlySmaller bool,
) ([]*model.Message, error) {
	reqTurns := parseTurns(requestMessages[systemPrefixEnd(requestMessages):])
	if len(reqTurns) == 0 {
		return previousMessages, nil
	}
	newestLen := len(reqTurns[len(reqTurns)-1].messages)
	if newestLen <= 0 || newestLen > len(previousMessages) || newestLen > len(afterMessages) {
		return previousMessages, nil
	}
	if requireStrictlySmaller {
		if priorCeiling <= 0 {
			return nil, errors.New("context-window recovery cannot compact history further while preserving the newest complete turn")
		}
		afterCeiling, ok := effectiveNewestTurnToolResultBytes(afterMessages[len(afterMessages)-newestLen:])
		if !ok || afterCeiling >= priorCeiling {
			return nil, errors.New("context-window recovery did not reduce newest-turn tool result bytes")
		}
	}
	prevPrefixLen := len(previousMessages) - newestLen
	prevNewest := previousMessages[prevPrefixLen:]
	if priorCeiling >= 0 && priorCeiling < transcript.CompactableToolResultBytes(prevNewest) {
		compactedPrev, compactedIDs, err := transcript.CompactToolResultsToContentBudget(prevNewest, priorCeiling)
		if err != nil {
			return nil, err
		}
		if len(compactedIDs) > 0 {
			return slices.Concat(previousMessages[:prevPrefixLen], compactedPrev), nil
		}
	}
	return previousMessages, nil
}

// contextWindowFailure checks the designated completed invocation before its
// result reaches planner code. Its response and usage stay in the journal;
// only the workflow decides whether another request may run.
func (j *modelInvocationJournal) contextWindowFailure() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	candidate := j.invocations[j.designated]
	if candidate == nil || candidate.response == nil || candidate.response.StopReason != contextWindowStopReason {
		return nil
	}
	return j.rejectContextWindowResponse(j.designated)
}

// rejectContextWindowResponse selects the exact completed response that needs
// compaction, preserving its evidence and error for the workflow. The caller
// holds the journal lock.
func (j *modelInvocationJournal) rejectContextWindowResponse(id modelInvocationID) error {
	candidate := j.invocations[id]
	err := outputcontract.NewWithOrigin(errors.New("selected model response reached its context window limit"), planner.OutputContractOriginModel)
	candidate.rejectedOutputErr = err
	evidence := candidate.responseEvidence
	candidate.rejectedResponseEvidence = &evidence
	j.selected = id
	j.recovery = id
	j.outputErr = err
	return err
}
