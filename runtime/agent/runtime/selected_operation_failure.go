// Package runtime returns a selected operation error only after the service
// workflow's selected tool fails. Completion transport carries the message and
// restores the unchanged diagnostic before writing the terminal event. A
// selected failure whose effect may have occurred instead carries its complete
// caller-facing failure, which storage keeps as transported.
package runtime

import (
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/toolerrors"
	"goa.design/goa-ai/runtime/toolregistry"
)

type (
	selectedOperationError struct {
		cause *toolerrors.ToolError
		// outcomeUnknown records the executor's exact evidence that the
		// selected call's effect may or may not have occurred.
		outcomeUnknown bool
	}
)

// outcomeUnknownDebugMessage points operators to the complete diagnostic,
// which is the failure message of the operation result saved with the run.
const outcomeUnknownDebugMessage = "registered tool outcome is unknown; see the operation result's failure message"

// Error preserves the service workflow's existing diagnostic text.
func (e *selectedOperationError) Error() string {
	return "registered tool failed: " + e.cause.Error()
}

// Unwrap preserves the tool error and its existing cause chain for callers.
func (e *selectedOperationError) Unwrap() error {
	return e.cause
}

// RunFailure returns the caller-facing failure for a selected call whose effect
// may or may not have occurred: retrying could repeat the effect, so it is not
// retryable. It returns nil for every other selected failure, which keeps the
// shared classification.
func (e *selectedOperationError) RunFailure() *run.Failure {
	if !e.outcomeUnknown {
		return nil
	}
	return &run.Failure{
		Message:      hooks.PublicErrorOutcomeUnknown,
		DebugMessage: outcomeUnknownDebugMessage,
		Kind:         hooks.ErrorKindInternal,
		Code:         toolregistry.ToolErrorCodeOutcomeUnknown,
		Retryable:    false,
	}
}
