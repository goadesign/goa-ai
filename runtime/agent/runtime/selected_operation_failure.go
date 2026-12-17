// Package runtime returns a selected operation error only after the service
// workflow's selected tool fails. Completion transport carries the message and
// restores the unchanged diagnostic before writing the terminal event. A
// selected failure whose effect may have occurred instead carries the complete
// outcome-unknown failure, which storage keeps as transported.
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

// outcomeUnknownRunFailure is the stored failure of a run whose selected call
// may or may not have taken effect: retrying could repeat the effect, so it is
// not retryable. Only the workflow's own terminal command stores it, because
// only that command holds the exact selected error and its saved result.
func outcomeUnknownRunFailure() *run.Failure {
	return &run.Failure{
		Message:      hooks.PublicErrorOutcomeUnknown,
		DebugMessage: outcomeUnknownDebugMessage,
		Kind:         hooks.ErrorKindInternal,
		Code:         toolregistry.ToolErrorCodeOutcomeUnknown,
		Retryable:    false,
	}
}
