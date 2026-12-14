// Package runtime bounds oversized newest-turn and summary-quoted
// ToolResultPart.Content payloads during history compression and forced
// context-window recovery without mutating saved conversation history.
package runtime

import (
	"context"
	"errors"
	"math"
	"slices"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/transcript"
)

const minForcedNewestTurnContentBudget = 256

// effectiveNewestTurnToolResultBytes returns the remaining compactable byte
// ceiling of newestMsgs: 0 when successful ToolResultPart payloads are present
// but already at minimal compaction stubs, or CompactableToolResultBytes when
// further compaction is possible. The boolean reports whether newestMsgs
// contains any successful non-nil ToolResultPart payloads.
func effectiveNewestTurnToolResultBytes(newestMsgs []*model.Message) (int, bool) {
	total := transcript.CompactableToolResultBytes(newestMsgs)
	if total == 0 {
		return 0, false
	}
	if !transcript.CanCompactToolResults(newestMsgs) {
		return 0, true
	}
	return total, true
}

// completeHistorySummaryWithCompaction invokes summaryClient.Complete on the
// quoted historical source, stepping down quoted ToolResultPart.Content bytes
// locally if the summary request hits model.ErrRequestByteCapacity or reaches
// the summary model's context window limit.
func completeHistorySummaryWithCompaction(
	ctx context.Context,
	summaryClient model.Client,
	source []*model.Message,
	runtimeCfg *compressConfig,
) (*model.Response, string, error) {
	req, documentSources, err := historySummaryRequest(source, runtimeCfg)
	if err != nil {
		return nil, "", err
	}
	if emitStatus, ok := ctx.Value(historyStatusEmitterKey{}).(historyStatusEmitter); ok {
		if err := emitStatus(ctx, stream.StatusPayload{
			Code:    stream.StatusCodeContextCompaction,
			Message: defaultCompactionStatusMessage,
		}); err != nil {
			return nil, "", err
		}
	}
	canCompact := transcript.CanCompactToolResults(source)
	resp, err := summaryClient.Complete(ctx, req)
	if !canCompact || !summaryNeedsCompactionStepDown(resp, err) {
		return resp, documentSources, err
	}

	probeCountBeforeComplete := errors.Is(err, model.ErrRequestByteCapacity)
	effectiveBytes := min(transcript.CompactableToolResultBytes(source), maxSummaryQuotedToolResultBytes)
	for _, divisor := range []int{4, 16, 64, 0} {
		budget := 0
		if divisor > 0 {
			budget = effectiveBytes / divisor
		}
		compactedSource, compactedIDs, compactErr := transcript.CompactToolResultsToContentBudget(source, budget)
		if compactErr != nil {
			return nil, "", compactErr
		}
		if len(compactedIDs) == 0 && budget > 0 {
			continue
		}
		req, documentSources, err = historySummaryRequest(compactedSource, runtimeCfg)
		if err != nil {
			return nil, "", err
		}
		if probeCountBeforeComplete && budget > 0 {
			if _, countErr := summaryClient.CountTokens(ctx, req); countErr != nil && errors.Is(countErr, model.ErrRequestByteCapacity) {
				continue
			}
		}
		resp, err = summaryClient.Complete(ctx, req)
		if budget == 0 || !summaryNeedsCompactionStepDown(resp, err) {
			return resp, documentSources, err
		}
	}
	return resp, documentSources, err
}

func summaryNeedsCompactionStepDown(resp *model.Response, err error) bool {
	return errors.Is(err, model.ErrRequestByteCapacity) ||
		(err == nil && resp != nil && resp.StopReason == contextWindowStopReason)
}

// compactForcedNewestTurn compacts ToolResultPart.Content in the newest turn
// during forced context-window recovery when no additional older turns can be
// summarized, stepping strictly below priorNewestTurnBytes on each recovery
// attempt down to minimal compaction stubs.
func compactForcedNewestTurn(
	ctx context.Context,
	cfg HistoryCompressionConfig,
	counter model.TokenCounter,
	request *model.Request,
	leadingSystem []*model.Message,
	turns []turn,
	prior *HistorySummary,
	priorNewestTurnBytes *int,
) (HistoryResult, bool, error) {
	newest := turns[len(turns)-1]
	baselineNewest := newest
	startCeiling := transcript.CompactableToolResultBytes(newest.messages)
	if startCeiling <= 0 {
		return HistoryResult{}, false, nil
	}
	if priorNewestTurnBytes != nil {
		if *priorNewestTurnBytes <= 0 {
			return HistoryResult{}, false, nil
		}
		if *priorNewestTurnBytes < startCeiling {
			compactedBase, _, err := transcript.CompactToolResultsToContentBudget(newest.messages, *priorNewestTurnBytes)
			if err != nil {
				return HistoryResult{}, false, err
			}
			if !transcript.CanCompactToolResults(compactedBase) {
				return HistoryResult{}, false, nil
			}
			baselineNewest = turn{messages: compactedBase}
			startCeiling = transcript.CompactableToolResultBytes(compactedBase)
		}
	}
	build := func(cand turn) []*model.Message {
		updated := slices.Clone(turns)
		updated[len(updated)-1] = cand
		if prior != nil {
			return assembleHistorySummaryMessages(leadingSystem, updated, len(updated)-1, prior)
		}
		return requestShape(leadingSystem, updated, 0)
	}
	baseCount, baseErr := countMessages(ctx, cfg, counter, request, build(baselineNewest))
	if baseErr != nil && !errors.Is(baseErr, model.ErrRequestByteCapacity) {
		return HistoryResult{}, false, baseErr
	}

	testedZero := false
	for _, divisor := range []int{4, 16, 64, 0} {
		budget := 0
		if divisor > 0 {
			budget = startCeiling / divisor
			if budget < minForcedNewestTurnContentBudget {
				budget = 0
			}
		}
		if budget == 0 && testedZero {
			break
		}
		compactedMsgs, compactedIDs, err := transcript.CompactToolResultsToContentBudget(newest.messages, budget)
		if err != nil {
			return HistoryResult{}, false, err
		}
		if budget == 0 {
			testedZero = true
		}
		if len(compactedIDs) == 0 {
			continue
		}
		afterCeiling, ok := effectiveNewestTurnToolResultBytes(compactedMsgs)
		if !ok || afterCeiling >= startCeiling {
			continue
		}
		candMsgs := build(turn{messages: compactedMsgs})
		count, countErr := countMessages(ctx, cfg, counter, request, candMsgs)
		if countErr != nil {
			if !errors.Is(countErr, model.ErrRequestByteCapacity) {
				return HistoryResult{}, false, countErr
			}
			if testedZero {
				return HistoryResult{}, false, countErr
			}
			continue
		}
		fitsCeiling := cfg.CompressAtMaxInputTokens == 0 || count.InputTokens <= cfg.CompressAtMaxInputTokens
		fitsProgress := baseErr != nil || count.InputTokens < baseCount.InputTokens
		if fitsCeiling && fitsProgress {
			return HistoryResult{Messages: candMsgs, Summary: prior}, true, nil
		}
	}
	return HistoryResult{}, false, nil
}

// compactNewestTurnToFit searches up to 5 deterministic compaction budgets on
// newest's ToolResultPart.Content values until buildCandidate(compacted) counts
// within cfg.CompressAtMaxInputTokens without model.ErrRequestByteCapacity.
func compactNewestTurnToFit(
	ctx context.Context,
	cfg HistoryCompressionConfig,
	counter model.TokenCounter,
	request *model.Request,
	newest turn,
	initialCount model.TokenCount,
	initialErr error,
	buildCandidate func(turn) []*model.Message,
) (turn, model.TokenCount, bool, error) {
	if !transcript.CanCompactToolResults(newest.messages) {
		return newest, initialCount, false, initialErr
	}
	initialBytes := transcript.CompactableToolResultBytes(newest.messages)
	if initialBytes <= 0 {
		return newest, initialCount, false, initialErr
	}
	targetTokens := cfg.CompressAtMaxInputTokens

	curBytes := initialBytes
	curCount := initialCount
	curErr := initialErr
	prevBytes, prevTokens := 0, 0
	hasPrev := false
	testedZero := false

	const maxProbes = 5
	for probe := range maxProbes {
		var nextBudget int
		switch {
		case probe == maxProbes-1:
			nextBudget = 0
		case curErr == nil && targetTokens > 0 && curCount.InputTokens > targetTokens:
			if hasPrev && prevBytes > curBytes && prevTokens > curCount.InputTokens {
				excessTokens := curCount.InputTokens - targetTokens
				bytesPerToken := float64(prevBytes-curBytes) / float64(prevTokens-curCount.InputTokens)
				cutBytes := int(math.Ceil(float64(excessTokens) * bytesPerToken * 1.15))
				nextBudget = min(curBytes*3/4, max(0, curBytes-cutBytes))
			} else {
				ratio := (float64(targetTokens) / float64(curCount.InputTokens)) * 0.80
				nextBudget = min(curBytes*3/4, max(0, int(float64(curBytes)*ratio)))
			}
		case probe == 0:
			nextBudget = curBytes / 2
		default:
			nextBudget = curBytes / 4
		}
		if nextBudget < 64 {
			nextBudget = 0
		}
		if nextBudget == 0 && testedZero {
			break
		}

		compactedMsgs, compactedIDs, err := transcript.CompactToolResultsToContentBudget(newest.messages, nextBudget)
		if err != nil {
			return newest, curCount, false, err
		}
		if len(compactedIDs) == 0 {
			if nextBudget == 0 {
				break
			}
			nextBudget = 0
			if testedZero {
				break
			}
			compactedMsgs, compactedIDs, err = transcript.CompactToolResultsToContentBudget(newest.messages, 0)
			if err != nil || len(compactedIDs) == 0 {
				return newest, curCount, false, err
			}
		}
		if nextBudget == 0 {
			testedZero = true
		}

		measuredBytes := transcript.CompactableToolResultBytes(compactedMsgs)
		if measuredBytes >= curBytes && nextBudget > 0 {
			if testedZero {
				break
			}
			nextBudget = 0
			testedZero = true
			compactedMsgs, compactedIDs, err = transcript.CompactToolResultsToContentBudget(newest.messages, 0)
			if err != nil || len(compactedIDs) == 0 {
				return newest, curCount, false, err
			}
			measuredBytes = transcript.CompactableToolResultBytes(compactedMsgs)
		}

		candTurn := turn{messages: compactedMsgs}
		count, countErr := countMessages(ctx, cfg, counter, request, buildCandidate(candTurn))
		if countErr != nil {
			if !errors.Is(countErr, model.ErrRequestByteCapacity) {
				return newest, model.TokenCount{}, false, countErr
			}
			curErr = countErr
			curBytes = measuredBytes
			if testedZero {
				return newest, model.TokenCount{}, false, countErr
			}
			continue
		}

		if cfg.CompressAtMaxInputTokens == 0 || count.InputTokens <= cfg.CompressAtMaxInputTokens {
			return candTurn, count, true, nil
		}

		if curErr == nil {
			prevBytes = curBytes
			prevTokens = curCount.InputTokens
			hasPrev = true
		}
		curBytes = measuredBytes
		curCount = count
		curErr = nil
		if testedZero {
			break
		}
	}
	return newest, curCount, false, curErr
}
