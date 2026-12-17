// Package registrycall validates generated registry admissions before the
// executor opens a result stream. Deadlines come from the registry response;
// malformed identities or timestamps leave the provider outcome unknown.
package registrycall

import (
	"fmt"
	"time"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/toolregistry"
)

// decodeAdmission checks the registry's two independent timestamps and call
// identity. Only a valid response supplies the executor's waiting deadlines.
func decodeAdmission(result *genregistry.CallToolResult) (toolregistry.ToolCallRef, error) {
	deadline, err := time.Parse(time.RFC3339Nano, result.ExecutionDeadline)
	if err != nil {
		return toolregistry.ToolCallRef{}, fmt.Errorf("registry execution deadline: %w", err)
	}
	expiration, err := time.Parse(time.RFC3339Nano, result.ResultStreamExpiresAt)
	if err != nil {
		return toolregistry.ToolCallRef{}, fmt.Errorf("registry result expiration: %w", err)
	}
	ref := toolregistry.ToolCallRef{
		ToolUseID:             result.ToolUseID,
		RegistrationToken:     result.RegistrationToken,
		ExecutionDeadline:     deadline,
		ResultStreamExpiresAt: expiration,
	}
	if err := toolregistry.ValidateToolCallRef(ref); err != nil {
		return toolregistry.ToolCallRef{}, err
	}
	return ref, nil
}

// resultReadDeadline bounds one read of an admitted call's result stream. The
// registry settles a claimed call when its execution deadline expires and
// retains the terminal until the stream expires, so a read gets one transport
// budget past the later of its start and the execution deadline, and never
// reads past retention. Local time sets this bound, like the executor's
// admission timeout and the end of its retries and deltas; registry time owns
// execution and settlement.
func resultReadDeadline(start time.Time, ref toolregistry.ToolCallRef) time.Time {
	from := ref.ExecutionDeadline
	if start.After(from) {
		from = start
	}
	deadline := from.Add(toolregistry.ResultStreamTransportBudget)
	if deadline.After(ref.ResultStreamExpiresAt) {
		return ref.ResultStreamExpiresAt
	}
	return deadline
}
