package errorevidence

// Explicit application failures keep public summaries separate from diagnostics.

import (
	"errors"

	"goa.design/goa-ai/runtime/agent/run"
)

// RunFailure copies an explicit failure value, or returns nil when absent.
func RunFailure(err error) *run.Failure {
	var carrier interface{ RunFailure() *run.Failure }
	if !errors.As(err, &carrier) {
		return nil
	}
	failure := carrier.RunFailure()
	if failure == nil {
		return nil
	}
	clone := *failure
	return &clone
}
