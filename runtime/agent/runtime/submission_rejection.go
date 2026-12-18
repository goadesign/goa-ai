// Package runtime settles a durably accepted registered root whose exact
// request can never be submitted because its retained contract requires a label
// the caller does not supply. The runtime stores that refusal as the
// execution's pre-start failure only when the engine holds no execution for the
// Run ID; the store accepts it only before any execution claimed the
// destination. No engine request, provider call or label is added.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	genrunterminal "goa.design/goa-ai/registry/gen/runterminal"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
)

type (
	// submissionRejection retains the exact registered root request that
	// preparation refused for a missing required label. It unwraps to the
	// ErrMissingLabels cause, so start and validation callers keep that error.
	submissionRejection struct {
		request engine.WorkflowStartRequest
		err     error
	}
)

// Error returns the missing-label cause.
func (e *submissionRejection) Error() string {
	return e.err.Error()
}

// Unwrap exposes the ErrMissingLabels cause to errors.Is.
func (e *submissionRejection) Unwrap() error {
	return e.err
}

// settleSubmissionRejection stores the refused request's failure when the
// engine reports no execution for its Run ID. An execution the engine already
// accepted keeps its own outcome: its exact compact or legacy digest must match
// before the existing completion path changes storage.
func (r *Runtime) settleSubmissionRejection(ctx context.Context, rejected *submissionRejection, legacy func() (engine.WorkflowStartRequest, error)) error {
	expected, err := startrecipe.SnapshotRequest(rejected.request)
	if err != nil {
		return err
	}
	completion, err := r.Engine.QueryRunCompletion(ctx, rejected.request.ID)
	if err == nil {
		return r.completeQueriedOperation(ctx, expected, completion, legacy)
	}
	if !errors.Is(err, engine.ErrWorkflowNotFound) {
		return fmt.Errorf("query operation completion: %w", err)
	}
	// The same request fails the same check on every retry, so the stored
	// failure is final even though the cause is classified as internal.
	failure := hooks.RunFailureFromError(rejected.err)
	failure.Retryable = false
	outcome := &genrunterminal.ExecutionFailure{}
	outcome.CreateFromFailure(failure)
	input := expected.Request.Input
	command := &api.UnstartedTerminalCommand{
		RunID:         input.RunID,
		Subject:       input.Subject,
		SessionID:     input.SessionID,
		RequestDigest: expected.Digest[:],
		Root:          &struct{}{},
		Time:          genrunterminal.NewExecutionTerminalTimeSubmissionRejection(genrunterminal.ExecutionTerminalTimeBranchSubmissionRejection(time.Now().UTC().Format(time.RFC3339Nano))),
		Outcome:       genrunterminal.NewUnstartedExecutionOutcomeFailed(outcome),
	}
	_, err = r.executeStorageCommand(ctx, &api.StorageActivityCommand{UnstartedTerminal: command})
	return err
}
