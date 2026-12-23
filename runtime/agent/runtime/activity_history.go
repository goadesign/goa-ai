package runtime

// Activities load the exact saved transcript named by their input. Complete
// messages stay within the activity and never return to its command payload.

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"

	"goa.design/goa-ai/internal/modelmetadata"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/transcript"
)

type resolvedPlanActivityInput struct {
	*PlanActivityInput
	Messages []*model.Message
}

// resolvePlanActivityInput checks the run identity and loads its frozen history.
// Finalization adds its existing instruction only to this invocation's messages.
// The instruction carries modelmetadata.RecoveryResume because the history can
// end on text that a rejected response already published. Provider adapters use
// the marker to avoid sending that text as the last message.
func (r *Runtime) resolvePlanActivityInput(ctx context.Context, input *PlanActivityInput) (_ *resolvedPlanActivityInput, err error) {
	ctx, span := r.tracer.Start(ctx, "planner.resolve_activity_input")
	defer func() { finishPlannerActivitySpan(ctx, span, nil, err) }()
	if input.RunID != input.RunContext.RunID {
		return nil, engine.MarkActivityErrorNonRetryable(errors.New("planner run id does not match run context"))
	}
	messages, err := r.loadActivityHistory(ctx, input.AgentID, input.RunID, input.RunContext.SessionID, input.HistoryEndID)
	if err != nil {
		return nil, err
	}
	if err := transcript.ValidatePlannerTranscript(messages); err != nil {
		return nil, engine.MarkActivityErrorNonRetryable(fmt.Errorf("invalid stored planner transcript: %w", err))
	}
	if input.Finalize != nil && input.Finalize.Message != "" {
		instruction := newTextAgentMessage(model.ConversationRoleSystem, input.Finalize.Message)
		instruction.Meta = map[string]any{modelmetadata.RecoveryResume: true}
		messages = append(messages, instruction)
	}
	span.SetAttributes(attribute.Int("message.count", len(messages)))
	return &resolvedPlanActivityInput{PlanActivityInput: input, Messages: messages}, nil
}

// loadActivityHistory rejects a foreign run before reading its transcript.
// Missing owners and invalid positions cannot become valid by retrying.
func (r *Runtime) loadActivityHistory(ctx context.Context, agentID agent.Ident, runID, sessionID, endID string) ([]*model.Message, error) {
	if err := r.verifyActivityHistoryOwner(ctx, agentID, runID, sessionID, endID); err != nil {
		return nil, err
	}
	messages, err := transcript.BuildMessagesFromRunLogPrefix(ctx, r.Store, runID, endID)
	if err != nil {
		return nil, activityHistoryError(err)
	}
	return messages, nil
}

// verifyActivityHistoryOwner checks that the parent run exists and belongs to
// the declared agent and session before child preparation or transcript reads.
func (r *Runtime) verifyActivityHistoryOwner(ctx context.Context, agentID agent.Ident, runID, sessionID, endID string) error {
	if agentID == "" || runID == "" || endID == "" {
		return engine.MarkActivityErrorNonRetryable(errors.New("history requires agent, run and end record identifiers"))
	}
	meta, err := r.Store.LoadRun(ctx, runID)
	executor, isAgent := meta.Subject.Executor.AsAgent()
	if err == nil && (meta.RunID != runID || !isAgent || string(executor) != string(agentID) || meta.SessionID != sessionID) {
		err = storage.NewContractError(storage.ErrRunRecordOwnerMismatch)
	}
	if err != nil {
		return activityHistoryError(err)
	}
	return nil
}

// activityHistoryError retains temporary store errors while rejecting requests
// whose immutable owner or position is invalid.
func activityHistoryError(err error) error {
	var contractErr *storage.ContractError
	if errors.As(err, &contractErr) || errors.Is(err, session.ErrRunNotFound) ||
		errors.Is(err, session.ErrSessionNotFound) || errors.Is(err, session.ErrSessionPurged) {
		return engine.MarkActivityErrorNonRetryable(err)
	}
	return err
}
