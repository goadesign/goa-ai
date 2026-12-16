// These tests check that a declaration rejected by the portable compiler
// cannot start an independent service workflow.
package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	toolcontract "goa.design/goa-ai/runtime/toolregistry/contract"
)

func TestRegisteredServiceRejectsDeclaredConfirmationWithoutResult(t *testing.T) {
	resolved, invocation := registeredRootFixture()
	declaration := resolved.Toolset.Tools[0]
	declaration.ConsumerContract.Result = nil
	declaration.ConsumerContract.Confirmation = &genregistry.ToolConfirmation{
		PromptTemplate:       "Approve the operation?",
		DeniedResultTemplate: `{"value":0}`,
	}
	const want = "confirmation requires a result schema"
	_, err := toolcontract.Compile(declaration)
	require.ErrorContains(t, err, want)

	backend := &operationRequestEngine{}
	runtime := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
	require.ErrorContains(t, runtime.ValidateToolOperation("session", "registry", resolved, invocation, nil, nil), want)
	require.ErrorContains(t, runtime.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil), want)

	_, sessionErr := runtime.StartToolOperation(t.Context(), "session", "registry", resolved, invocation, nil, nil)
	_, oneShotErr := runtime.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
	require.ErrorContains(t, sessionErr, want)
	require.ErrorContains(t, oneShotErr, want)
	assert.Zero(t, backend.starts)
}
