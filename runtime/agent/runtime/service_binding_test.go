// Service format tests compare validation, submission and completion repair.
package runtime

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/engine"
	engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
)

func TestLegacyServiceBindingMatchesPublishedStart(t *testing.T) {
	resolved, invocation := textOnlyOperationFixture(false)
	invocation.Arguments = []byte(" { \"query\": \"active\" } ")
	rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
	target := engine.WorkerDeploymentVersion{DeploymentName: "execution", BuildID: "build-a"}
	request, err := rt.prepareRegisteredRootRequest("fixture-session", "registry", resolved, invocation, nil,
		map[string]any{"owner": "original"}, WithTextOnly(true), WithRootExecutionTarget(target))
	require.NoError(t, err)
	saved, err := startrecipe.SnapshotRequest(request)
	require.NoError(t, err)
	// The published legacy reader produced these bytes and launch digest.
	assert.Len(t, saved.Request.Input.ToolRegistry.Resolution, 5946)
	assert.Equal(t, "1ccc1b570575d419b437b3e25ad23790f5802595dee2be7f1af0a65a916e7331",
		fmt.Sprintf("%x", sha256.Sum256(saved.Request.Input.ToolRegistry.Resolution)))
	assert.Equal(t, "4b3f6d0ea3d335c8f6477d6112f440b794c5e42d8bf5993ba8f9a1676e20ed0d",
		fmt.Sprintf("%x", sha256.Sum256(saved.InputPayload.Data)))
	assert.Equal(t, "8027a99ce47066cc1bcd27aea1502d5598644d02a6747b5ed223714416c20bf9",
		fmt.Sprintf("%x", saved.Digest))
}

func TestServiceBindingKeepsExactValidationStartAndRepairRequest(t *testing.T) {
	for _, format := range []string{"", ServiceBindingCompactV1} {
		for _, sessionID := range []string{"", "session"} {
			for _, textOnly := range []bool{false, true} {
				t.Run(fmt.Sprintf("format=%s/session=%s/text-only=%t", format, sessionID, textOnly), func(t *testing.T) {
					resolved, invocation := textOnlyOperationFixture(false)
					invocation.Arguments = []byte(" { \"query\": \"active\" } ")
					backend := &operationRequestEngine{Engine: engineinmem.New()}
					rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
					memo := map[string]any{"owner": "original"}
					opts := []RunOption{WithTextOnly(textOnly), WithServiceBinding(format), WithRootExecutionTarget(engine.WorkerDeploymentVersion{DeploymentName: "execution", BuildID: "build-a"})}
					expected, err := rt.prepareRegisteredRootRequest(sessionID, "registry", resolved, invocation, nil, memo, opts...)
					require.NoError(t, err)
					snapshot, err := startrecipe.SnapshotRequest(expected)
					require.NoError(t, err)
					assert.Equal(t, invocation.Arguments, snapshot.Request.Input.RegisteredInvocation.Arguments)
					saved, err := genregistry.DecodeRegistrySelection(snapshot.Request.Input.ToolRegistry.Resolution)
					require.NoError(t, err)
					encoded, err := genregistry.EncodeRegistrySelection(saved)
					require.NoError(t, err)
					assert.Equal(t, []byte(snapshot.Request.Input.ToolRegistry.Resolution), encoded)
					if sessionID == "" {
						err = rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, memo, opts...)
					} else {
						err = rt.ValidateToolOperation(sessionID, "registry", resolved, invocation, nil, memo, opts...)
					}
					require.NoError(t, err)
					assert.Zero(t, backend.starts)
					assert.Zero(t, backend.queries)
					if sessionID == "" {
						_, err = rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, memo, opts...)
					} else {
						_, err = rt.StartToolOperation(t.Context(), sessionID, "registry", resolved, invocation, nil, memo, opts...)
					}
					require.NoError(t, err)
					actual, err := startrecipe.SnapshotRequest(backend.request)
					require.NoError(t, err)
					assert.Equal(t, snapshot.Digest, actual.Digest)
					assert.Equal(t, snapshot.InputPayload, actual.InputPayload)
					if sessionID == "" {
						err = rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, memo, opts...)
					} else {
						err = rt.EnsureToolOperationCompletion(t.Context(), sessionID, "registry", resolved, invocation, nil, memo, opts...)
					}
					require.ErrorIs(t, err, ErrRunCompletionNotReady)
					assert.Equal(t, 1, backend.starts)
				})
			}
		}
	}
}

func TestServiceBindingAdmissionUsesExactStartLimit(t *testing.T) {
	resolved, invocation := textOnlyOperationFixture(false)
	const registry = "registry"
	const memoKey = "description"
	for _, format := range []string{"", ServiceBindingCompactV1} {
		t.Run("format="+format, func(t *testing.T) {
			backend := &operationRequestEngine{Engine: engineinmem.New()}
			rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
			options := []RunOption{WithTextOnly(true), WithServiceBinding(format)}
			request, err := rt.prepareRegisteredRootRequest("", registry, resolved, invocation, nil, map[string]any{memoKey: ""}, options...)
			require.NoError(t, err)
			base, err := startrecipe.SnapshotRequest(request)
			require.NoError(t, err)
			digestMemo, err := workflowcodec.NewDataConverter().ToPayload(base.Digest[:])
			require.NoError(t, err)
			baseBytes := len(request.ID) + len(request.Workflow) + len(request.TaskQueue) +
				len(startrecipe.MemoKey) + len(memoKey)
			for _, payload := range []engine.EncodedValue{
				{Data: base.InputPayload.Data, Metadata: base.InputPayload.Metadata},
				{Data: digestMemo.Data, Metadata: digestMemo.Metadata},
				request.Memo[memoKey],
			} {
				baseBytes += len(payload.Data)
				for key, value := range payload.Metadata {
					baseBytes += len(key) + len(value)
				}
			}
			padding := engine.MaxPayloadBytes - baseBytes
			require.Positive(t, padding)
			for _, offset := range []int{-1, 0, 1} {
				memo := map[string]any{memoKey: strings.Repeat("a", padding+offset)}
				err := rt.ValidateOneShotToolOperation(registry, resolved, invocation, nil, memo, options...)
				if offset == 1 {
					var size *engine.PayloadSizeError
					require.ErrorAs(t, err, &size)
					assert.Equal(t, engine.MaxPayloadBytes, size.Limit)
					continue
				}
				require.NoError(t, err)
				_, err = rt.StartOneShotToolOperation(t.Context(), registry, resolved, invocation, nil, memo, options...)
				require.NoError(t, err)
				_, err = startrecipe.SnapshotRequest(backend.request)
				require.NoError(t, err)
				assert.Len(t, backend.request.Memo[memoKey].Data, len(request.Memo[memoKey].Data)+padding+offset)
			}
			assert.Equal(t, 2, backend.starts)
		})
	}
}

func TestServiceBindingValidationRejectsOversizeBeforeSubmission(t *testing.T) {
	resolved, invocation := textOnlyOperationFixture(false)
	resolved.Toolset.Tools[0].Description = new(strings.Repeat("x", engine.MaxPayloadBytes))
	backend := &operationRequestEngine{Engine: engineinmem.New()}
	rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
	err := rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil, WithTextOnly(true))
	var size *engine.PayloadSizeError
	require.ErrorAs(t, err, &size)
	assert.Equal(t, engine.MaxPayloadBytes, size.Limit)
	require.NoError(t, rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil, WithTextOnly(true), WithServiceBinding(ServiceBindingCompactV1)))
	assert.Zero(t, backend.starts)
	assert.Zero(t, backend.queries)
}

func TestServiceBindingRejectsAgentAndPolicyMismatch(t *testing.T) {
	resolved, invocation := textOnlyOperationFixture(true)
	rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
	err := rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil, WithServiceBinding(ServiceBindingCompactV1))
	require.ErrorContains(t, err, "Agent operation cannot select")
	resolved, invocation = textOnlyOperationFixture(false)
	request, err := rt.prepareRegisteredRootRequest("", "registry", resolved, invocation, nil, nil, WithTextOnly(true), WithServiceBinding(ServiceBindingCompactV1))
	require.NoError(t, err)
	request.Input.Policy = nil
	_, err = validateRegisteredRootInput(request.Input)
	require.ErrorContains(t, err, "tool or policy")
	resolved.Toolset.Tools[0].ConsumerContract.RequiredLabels = []string{"site"}
	_, err = rt.prepareRegisteredRootRequest("", "registry", resolved, invocation, nil, nil, WithServiceBinding(ServiceBindingCompactV1))
	assert.ErrorContains(t, err, `requires label "site"`)
}
