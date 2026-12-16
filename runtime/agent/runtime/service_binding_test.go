// Service start record tests cover the execution contract saved with a new
// service start, the byte limits a host checks before saving a request, and
// recovery of requests and checkpoints written by earlier versions.
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pulsec "goa.design/goa-ai/features/stream/pulse/clients/pulse"
	mockpulse "goa.design/goa-ai/features/stream/pulse/clients/pulse/mocks"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/mcp"
	"goa.design/goa-ai/runtime/toolregistry"
	"goa.design/pulse/streaming"
	streamopts "goa.design/pulse/streaming/options"
)

type (
	// serviceProviderFixture answers registered service calls through the real
	// Registry client and result stream. Workflows call it from other goroutines.
	serviceProviderFixture struct {
		mu       sync.Mutex
		result   string
		requests []*genregistry.CallResolvedToolPayload
		streams  map[string][]byte
	}

	// toolStartRecorder keeps the ToolStart events that workflows stream.
	toolStartRecorder struct {
		mu     sync.Mutex
		events []stream.ToolStart
	}

	// startCountingEngine counts engine submissions without changing them, so a
	// test can prove that recovery made no second write. It stands for a custom
	// engine that cannot attach to an accepted workflow.
	startCountingEngine struct {
		registeredRootTestEngine
		starts atomic.Int32
	}

	// attachingEngine adds the bundled engines' read-only attachment. A test
	// sets err to make attachment fail for a reason other than a digest
	// mismatch.
	attachingEngine struct {
		engine.Engine
		attacher workflowAttacher
		err      error
	}

	// changedCompletionEngine is an engine without attachment whose completion
	// query result the test replaces.
	changedCompletionEngine struct {
		engine.Engine
		change func(engine.RunCompletion) (engine.RunCompletion, error)
	}
)

// Pinned values that origin/main (2b11d3e1) produced for the same fixtures.
// Earlier workers and engines hold these exact bytes.
const (
	publishedLegacyResolutionSHA = "1ccc1b570575d419b437b3e25ad23790f5802595dee2be7f1af0a65a916e7331"
	publishedLegacyInputSHA      = "4b3f6d0ea3d335c8f6477d6112f440b794c5e42d8bf5993ba8f9a1676e20ed0d"
	publishedLegacyStartDigest   = "8027a99ce47066cc1bcd27aea1502d5598644d02a6747b5ed223714416c20bf9"
	publishedConfirmationID      = "aa1b8d8ac7ee6a5074ed116e44058a1fea3ebffc40a9a8fbb205bc2a3efed7ed"
	publishedTaskInputID         = "2311b3c1aba1d9f8b01dcd26e91bf7fa3152ec64f1648f1607ee37e073d37381"
)

func TestServiceStartSavesContractForValidationStartAndRepair(t *testing.T) {
	for _, sessionID := range []string{"", "session"} {
		for _, textOnly := range []bool{false, true} {
			t.Run(fmt.Sprintf("session=%s/text-only=%t", sessionID, textOnly), func(t *testing.T) {
				resolved, invocation := textOnlyOperationFixture(false)
				invocation.Arguments = []byte(" { \"query\": \"active\" } ")
				backend := &operationRequestEngine{Engine: engineinmem.New()}
				rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
				memo := map[string]any{"owner": "original"}
				opts := []RunOption{WithTextOnly(textOnly), WithRootExecutionTarget(engine.WorkerDeploymentVersion{DeploymentName: "execution", BuildID: "build-a"})}
				expected, err := rt.prepareRegisteredRootRequest(sessionID, "registry", resolved, invocation, nil, memo, opts...)
				require.NoError(t, err)
				snapshot, err := startrecipe.SnapshotRequest(expected)
				require.NoError(t, err)
				assert.Equal(t, invocation.Arguments, snapshot.Request.Input.RegisteredInvocation.Arguments)
				assert.Nil(t, snapshot.Request.Input.ToolRegistry)
				var saved struct {
					Title       string `json:"title"`
					Description string `json:"description"`
				}
				require.NoError(t, json.Unmarshal(snapshot.Request.Input.ServiceContract, &saved))
				assert.Equal(t, resolved.Toolset.Tools[0].ConsumerContract.Title, saved.Title)
				assert.Empty(t, saved.Description)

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

func TestServiceStartLimitIsInclusive(t *testing.T) {
	resolved, invocation := textOnlyOperationFixture(false)
	const registry = "registry"
	const memoKey = "description"
	backend := &operationRequestEngine{Engine: engineinmem.New()}
	rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
	empty, err := rt.prepareRegisteredRootRequest("", registry, resolved, invocation, nil, map[string]any{memoKey: ""}, WithTextOnly(true))
	require.NoError(t, err)
	emptySnapshot, err := startrecipe.SnapshotRequest(empty)
	require.NoError(t, err)
	// Each memo character adds one byte, so the remaining allowance is the
	// largest valid memo.
	limit := engine.MaxPayloadBytes - startRequestBytes(t, empty, emptySnapshot)
	validate := func(size int) error {
		return rt.ValidateOneShotToolOperation(registry, resolved, invocation, nil, map[string]any{memoKey: strings.Repeat("a", size)}, WithTextOnly(true))
	}
	require.NoError(t, validate(limit))
	var rejected *engine.PayloadSizeError
	require.ErrorAs(t, validate(limit+1), &rejected)
	for _, size := range []int{limit, limit + 1} {
		memo := map[string]any{memoKey: strings.Repeat("a", size)}
		_, err := rt.StartOneShotToolOperation(t.Context(), registry, resolved, invocation, nil, memo, WithTextOnly(true))
		require.NoError(t, err)
		accepted, err := startrecipe.SnapshotRequest(backend.request)
		if size == limit {
			require.NoError(t, err)
			// The largest valid start uses exactly the inclusive engine allowance.
			assert.Equal(t, engine.MaxPayloadBytes, startRequestBytes(t, backend.request, accepted))
			continue
		}
		var tooLarge *engine.PayloadSizeError
		require.ErrorAs(t, err, &tooLarge)
		assert.Equal(t, engine.MaxPayloadBytes, tooLarge.Limit)
	}
}

// A start carries the arguments once, so arguments far above half the engine
// allowance reach the provider unchanged.
func TestServiceStartRunsLargeArguments(t *testing.T) {
	resolved, invocation := noteServiceFixture(600_000)
	store := newTestStore()
	rt := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
	provider := &serviceProviderFixture{result: `{"value":2}`}
	provider.register(t, rt, resolved.RegistrationToken)
	require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
	require.NoError(t, rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil))
	handle, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
	require.NoError(t, err)
	output, err := handle.Wait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, output.FinalToolResult)
	assert.JSONEq(t, `{"value":2}`, string(output.FinalToolResult.Result))
	requests := provider.calls()
	require.Len(t, requests, 1)
	assert.Equal(t, invocation.Arguments, requests[0].PayloadJSON)
}

// A start omits catalog descriptions, so a description larger than a run-log
// record cannot block the operation, and the saved title names the call.
func TestServiceStartOmitsCatalogDescription(t *testing.T) {
	resolved, invocation := registeredRootFixture()
	declaration := resolved.Toolset.Tools[0]
	declaration.Description = new(strings.Repeat("d", 1_005_000))
	store := newTestStore()
	_, err := store.CreateSession(t.Context(), "service-session", time.Now().UTC())
	require.NoError(t, err)
	starts := &toolStartRecorder{}
	rt := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"), WithStream(starts, stream.AgentDebugProfile()))
	provider := &serviceProviderFixture{result: `{"value":2}`}
	provider.register(t, rt, resolved.RegistrationToken)
	require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
	require.NoError(t, rt.ValidateToolOperation("service-session", "registry", resolved, invocation, nil, nil))
	handle, err := rt.StartToolOperation(t.Context(), "service-session", "registry", resolved, invocation, nil, nil)
	require.NoError(t, err)
	output, err := handle.Wait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, output.FinalToolResult)
	assert.Len(t, provider.calls(), 1)

	scheduled := savedToolSchedules(t, store, "service-root")
	require.Len(t, scheduled, 1)
	assert.Equal(t, declaration.ConsumerContract.Title, scheduled[0].DisplayHint)
	assert.Nil(t, scheduled[0].Registry)
	assert.Equal(t, invocation.Arguments, []byte(scheduled[0].Payload))
	streamed := starts.all()
	require.Len(t, streamed, 1)
	assert.Equal(t, declaration.ConsumerContract.Title, streamed[0].Data.DisplayHint)
}

// A confirmation journey saves the arguments once in its checkpoint and once in
// the public question. Caller formatting survives into the provider request.
func TestServiceConfirmationSuspendsAndResumesLargeSpacedArguments(t *testing.T) {
	resolved, invocation := noteServiceFixture(350_000)
	withDeclaredConfirmation(resolved)
	store := newTestStore()
	rt := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
	provider := &serviceProviderFixture{result: `{"value":2}`}
	provider.register(t, rt, resolved.RegistrationToken)
	require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
	require.NoError(t, rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil))
	handle, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
	require.NoError(t, err)
	output, err := handle.Wait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, output.Suspension)
	confirmation := output.Suspension.Pending[0].Confirmation
	require.NotNil(t, confirmation)
	assert.JSONEq(t, string(invocation.Arguments), string(confirmation.Payload))
	assert.Empty(t, provider.calls())

	response := &api.PendingInputResponse{Confirmation: &api.ConfirmationDecision{ID: confirmation.ID, Approved: true}}
	handle, err = rt.StartToolContinuation(t.Context(), "service-root", "successor", response, nil)
	require.NoError(t, err)
	output, err = handle.Wait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, output.FinalToolResult)
	requests := provider.calls()
	require.Len(t, requests, 1)
	assert.Equal(t, invocation.Arguments, requests[0].PayloadJSON)
}

// Validation accepts exactly the starts whose first records and confirmation
// suspension the workflow can save, and reports every other size as a payload
// size error before the host saves the request.
func TestServiceValidationMatchesWorkflowRecordLimits(t *testing.T) {
	// The storage key of the run-started record repeats the run ID URL-escaped,
	// so a long run ID of path separators makes the start command, rather than
	// the record, the limit that a label reaches first.
	escapedRunID := "service-root" + strings.Repeat("/", 20_000)
	labels := func(runID string) func(int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation, map[string]string) {
		return func(size int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation, map[string]string) {
			resolved, invocation := registeredRootFixture()
			invocation.Invocation = &genregistry.ExecutionInvocation{Invocation: genregistry.NewExecutionInvocationKindRoot(&genregistry.RootInvocation{RunID: runID})}
			return resolved, invocation, map[string]string{"site": strings.Repeat("s", size)}
		}
	}
	// runStarted checks the run-started record and its start command.
	runStarted := func(input *api.RunInput, digest [32]byte, size int) error {
		input.Labels = map[string]string{"site": strings.Repeat("s", size)}
		return validateRunStartRecordBounds(input, digest)
	}
	finished := func(t *testing.T, output *api.RunOutput) { require.NotNil(t, output.FinalToolResult) }
	for _, test := range []struct {
		name     string
		sessions []string
		build    func(size int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation, map[string]string)
		// check repeats the one validation step that this growing value reaches
		// first, on a request prepared once, so the search stays cheap.
		check func(input *api.RunInput, digest [32]byte, size int) error
		ended func(t *testing.T, output *api.RunOutput)
	}{
		{
			name:     "confirmation arguments",
			sessions: []string{""},
			build: func(size int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation, map[string]string) {
				resolved, invocation := noteServiceFixture(size)
				withDeclaredConfirmation(resolved)
				return resolved, invocation, nil
			},
			check: func(input *api.RunInput, _ [32]byte, size int) error {
				execution, err := validateRegisteredRootInput(input)
				if err != nil {
					return err
				}
				changed := *input.RegisteredInvocation
				changed.Arguments = noteArguments(size)
				input.RegisteredInvocation = &changed
				return validateServiceConfirmationBounds(input, execution, "service-worker")
			},
			ended: func(t *testing.T, output *api.RunOutput) { require.NotNil(t, output.Suspension) },
		},
		{name: "labels", sessions: []string{""}, build: labels("service-root"), check: runStarted, ended: finished},
		{name: "labels with escaped run ID", sessions: []string{"", "service-session"}, build: labels(escapedRunID), check: runStarted, ended: finished},
		{
			name:     "title",
			sessions: []string{""},
			build: func(size int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation, map[string]string) {
				resolved, invocation := registeredRootFixture()
				resolved.Toolset.Tools[0].ConsumerContract.Title = strings.Repeat("t", size)
				return resolved, invocation, nil
			},
			check: func(input *api.RunInput, _ [32]byte, size int) error {
				return validateServiceScheduledRecordBounds(input, strings.Repeat("t", size), "service-worker")
			},
			ended: finished,
		},
	} {
		for _, sessionID := range test.sessions {
			t.Run(fmt.Sprintf("%s/session=%s", test.name, sessionID), func(t *testing.T) {
				rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
				resolved, invocation, labels := test.build(1)
				request, err := rt.prepareRegisteredRootRequest(sessionID, "registry", resolved, invocation, labels, nil)
				require.NoError(t, err)
				prepared, err := startrecipe.SnapshotRequest(request)
				require.NoError(t, err)
				limit := largestAccepted(t, 1, engine.MaxPayloadBytes, func(size int) error {
					input := *prepared.Request.Input
					return test.check(&input, prepared.Digest, size)
				})

				// The public methods accept exactly the sizes that step accepts.
				validate := func(size int) error {
					resolved, invocation, labels := test.build(size)
					if sessionID == "" {
						return rt.ValidateOneShotToolOperation("registry", resolved, invocation, labels, nil)
					}
					return rt.ValidateToolOperation(sessionID, "registry", resolved, invocation, labels, nil)
				}
				require.NoError(t, validate(limit))
				var rejected *engine.PayloadSizeError
				require.ErrorAs(t, validate(limit+1), &rejected)

				// The workflow saves the largest accepted start and fails on the next size.
				for _, size := range []int{limit, limit + 1} {
					resolved, invocation, labels := test.build(size)
					worker, provider := limitWorker(t, resolved, sessionID)
					var handle engine.WorkflowHandle
					if sessionID == "" {
						handle, err = worker.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, labels, nil)
					} else {
						handle, err = worker.StartToolOperation(t.Context(), sessionID, "registry", resolved, invocation, labels, nil)
					}
					require.NoError(t, err, "the engine accepts the start in both cases")
					output, err := handle.Wait(t.Context())
					if size == limit {
						require.NoError(t, err, "validation accepted a start the workflow cannot save")
						test.ended(t, output)
						continue
					}
					require.Error(t, err, "validation rejected a start the workflow could save")
					assert.Empty(t, provider.calls())
				}
			})
		}
	}
}

// A service start accepted by an earlier version keeps its complete binding.
// Retries and completion repair recognize it instead of reporting a conflict,
// without a second engine write. Bundled engines attach to an open run; an
// engine without attachment recovers only a finished run.
func TestServicePreUpgradeStartRecovers(t *testing.T) {
	for _, attach := range []bool{true, false} {
		wrap := func(backend *startCountingEngine) engine.Engine {
			if attach {
				return attachingEngine{Engine: backend, attacher: backend.Engine.(workflowAttacher)}
			}
			return backend
		}
		for _, sessionID := range []string{"", "service-session"} {
			t.Run(fmt.Sprintf("attach=%t/closed/session=%s", attach, sessionID), func(t *testing.T) {
				resolved, invocation := registeredRootFixture()
				calls := atomic.Int32{}
				backend := &startCountingEngine{registeredRootTestEngine: registeredRootTestEngine{Engine: engineinmem.New(), execute: func(context.Context, *api.ToolInput) (*api.ToolOutput, error) {
					calls.Add(1)
					return &api.ToolOutput{Payload: []byte(`{"value":2}`)}, nil
				}}}
				rt, start, ensure := serviceOperationMethods(t, wrap(backend), sessionID)
				handle, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, sessionID, resolved, invocation))
				require.NoError(t, err)
				original, err := handle.Wait(t.Context())
				require.NoError(t, err)

				handle, err = start(resolved, invocation)
				require.NoError(t, err)
				observed, err := handle.Wait(t.Context())
				require.NoError(t, err)
				assert.Equal(t, original.FinalToolResult, observed.FinalToolResult)
				require.NoError(t, ensure(resolved, invocation))
				assert.Equal(t, int32(1), calls.Load())
				assert.Equal(t, int32(2), backend.starts.Load(), "one original start and one rejected compact start")

				_, changed := registeredRootFixture()
				changed.Arguments = []byte(`{"value":7}`)
				_, err = start(resolved, changed)
				require.ErrorIs(t, err, engine.ErrWorkflowStartConflict)
				require.ErrorIs(t, ensure(resolved, changed), engine.ErrWorkflowStartConflict)
				assert.Equal(t, int32(1), calls.Load())
				assert.Equal(t, int32(3), backend.starts.Load())
			})
		}
		t.Run(fmt.Sprintf("attach=%t/open", attach), func(t *testing.T) {
			resolved, invocation := registeredRootFixture()
			entered, release := make(chan struct{}), make(chan struct{})
			calls := atomic.Int32{}
			backend := &startCountingEngine{registeredRootTestEngine: registeredRootTestEngine{Engine: engineinmem.New(), execute: func(ctx context.Context, _ *api.ToolInput) (*api.ToolOutput, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &api.ToolOutput{Payload: []byte(`{"value":2}`)}, nil
			}}}
			rt, start, ensure := serviceOperationMethods(t, wrap(backend), "")
			original, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, "", resolved, invocation))
			require.NoError(t, err)
			<-entered
			handle, err := start(resolved, invocation)
			if attach {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, engine.ErrWorkflowStartConflict)
				handle = original
			}
			require.ErrorIs(t, ensure(resolved, invocation), ErrRunCompletionNotReady)
			close(release)
			output, err := handle.Wait(t.Context())
			require.NoError(t, err)
			require.NotNil(t, output.FinalToolResult)
			require.NoError(t, ensure(resolved, invocation))
			assert.Equal(t, int32(1), calls.Load())
			assert.Equal(t, int32(2), backend.starts.Load(), "recovery made no second start")
		})
	}
}

// When start recovery cannot read the accepted workflow, the start reports that
// failure instead of a conflict, so a host retries rather than treating the
// operation as a different request.
func TestServicePreUpgradeStartReportsRecoveryFailures(t *testing.T) {
	queryFailed := errors.New("query unavailable")
	for _, test := range []struct {
		name string
		wrap func(engine.Engine) engine.Engine
		want error
	}{
		{
			name: "attach",
			wrap: func(backend engine.Engine) engine.Engine {
				return attachingEngine{Engine: backend, err: context.DeadlineExceeded}
			},
			want: context.DeadlineExceeded,
		},
		{
			name: "query",
			wrap: func(backend engine.Engine) engine.Engine {
				return changedCompletionEngine{Engine: backend, change: func(engine.RunCompletion) (engine.RunCompletion, error) {
					return engine.RunCompletion{}, queryFailed
				}}
			},
			want: queryFailed,
		},
		{
			name: "corrupt completion",
			wrap: func(backend engine.Engine) engine.Engine {
				return changedCompletionEngine{Engine: backend, change: func(completion engine.RunCompletion) (engine.RunCompletion, error) {
					completion.CompletedAt = time.Time{}
					return completion, nil
				}}
			},
			want: ErrRunCompletionCorrupt,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolved, invocation := registeredRootFixture()
			calls := atomic.Int32{}
			backend := registeredRootTestEngine{Engine: engineinmem.New(), execute: func(context.Context, *api.ToolInput) (*api.ToolOutput, error) {
				calls.Add(1)
				return &api.ToolOutput{Payload: []byte(`{"value":2}`)}, nil
			}}
			rt, start, _ := serviceOperationMethods(t, test.wrap(backend), "")
			handle, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, "", resolved, invocation))
			require.NoError(t, err)
			_, err = handle.Wait(t.Context())
			require.NoError(t, err)

			_, err = start(resolved, invocation)
			require.ErrorIs(t, err, test.want)
			require.ErrorIs(t, err, ErrWorkflowStartFailed)
			require.NotErrorIs(t, err, engine.ErrWorkflowStartConflict)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

// The legacy request builder reproduces the bytes an earlier submitter sent,
// and a run started that way keeps the activity, event, and checkpoint shapes
// earlier workers read.
func TestLegacyServiceStartKeepsPublishedShapes(t *testing.T) {
	t.Run("start request", func(t *testing.T) {
		resolved, invocation := textOnlyOperationFixture(false)
		invocation.Arguments = []byte(" { \"query\": \"active\" } ")
		rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
		target := engine.WorkerDeploymentVersion{DeploymentName: "execution", BuildID: "build-a"}
		request, err := rt.prepareLegacyRegisteredServiceRequest("fixture-session", "registry", resolved, invocation, nil,
			map[string]any{"owner": "original"}, WithTextOnly(true), WithRootExecutionTarget(target))
		require.NoError(t, err)
		saved, err := startrecipe.SnapshotRequest(request)
		require.NoError(t, err)
		assert.Equal(t, publishedLegacyResolutionSHA, fmt.Sprintf("%x", sha256.Sum256(saved.Request.Input.ToolRegistry.Resolution)))
		assert.Equal(t, publishedLegacyInputSHA, fmt.Sprintf("%x", sha256.Sum256(saved.InputPayload.Data)))
		assert.Equal(t, publishedLegacyStartDigest, fmt.Sprintf("%x", saved.Digest))
	})
	t.Run("confirmation", func(t *testing.T) {
		resolved, invocation := registeredRootFixture()
		withDeclaredConfirmation(resolved)
		store := newTestStore()
		rt := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
		provider := &serviceProviderFixture{result: `{"value":2}`}
		provider.register(t, rt, resolved.RegistrationToken)
		require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
		handle, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, "", resolved, invocation, map[string]string{"site": "one"}))
		require.NoError(t, err)
		output, err := handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.Suspension)
		assert.Equal(t, publishedConfirmationID, output.Suspension.ID)
		scheduled := savedToolSchedules(t, store, "service-root")
		require.Len(t, scheduled, 1)
		assert.NotNil(t, scheduled[0].Registry)
		assert.Equal(t, resolved.Toolset.Tools[0].ConsumerContract.Title, scheduled[0].DisplayHint)

		response := &api.PendingInputResponse{Confirmation: &api.ConfirmationDecision{ID: output.Suspension.Pending[0].Confirmation.ID, Approved: true}}
		handle, err = rt.StartToolContinuation(t.Context(), "service-root", "successor", response, nil)
		require.NoError(t, err)
		output, err = handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.FinalToolResult)
		requests := provider.calls()
		require.Len(t, requests, 1)
		assert.Equal(t, invocation.Arguments, requests[0].PayloadJSON)
	})
	t.Run("confirmation with rewritten arguments", func(t *testing.T) {
		// Saving the call compacts the spaces and escapes <, >, and & in these
		// arguments; the approved call still reaches the provider unchanged.
		resolved, invocation := noteServiceFixture(0)
		invocation.Arguments = []byte(`{ "value": 1, "note": "a < b & c > d" }`)
		withDeclaredConfirmation(resolved)
		rt := New(newTestStore(), WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
		provider := &serviceProviderFixture{result: `{"value":2}`}
		provider.register(t, rt, resolved.RegistrationToken)
		require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
		handle, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, "", resolved, invocation))
		require.NoError(t, err)
		output, err := handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.Suspension)

		response := &api.PendingInputResponse{Confirmation: &api.ConfirmationDecision{ID: output.Suspension.Pending[0].Confirmation.ID, Approved: true}}
		handle, err = rt.StartToolContinuation(t.Context(), "service-root", "successor", response, nil)
		require.NoError(t, err)
		output, err = handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.FinalToolResult)
		requests := provider.calls()
		require.Len(t, requests, 1)
		assert.Equal(t, invocation.Arguments, requests[0].PayloadJSON)
	})
	t.Run("provider input", func(t *testing.T) {
		resolved, invocation := registeredRootFixture()
		var inputs []*api.ToolInput
		backend := registeredRootTestEngine{Engine: engineinmem.New(), execute: providerInputThenResult(t, &inputs)}
		rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
		require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
		handle, err := rt.startWorkflow(t.Context(), legacyServiceRequest(t, rt, "", resolved, invocation))
		require.NoError(t, err)
		output, err := handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.Suspension)
		assert.Equal(t, publishedTaskInputID, output.Suspension.ID)
		resumeProviderInput(t, rt, output)
		require.Len(t, inputs, 2)
		for _, input := range inputs {
			assert.Equal(t, invocation.Arguments, []byte(input.OriginalArguments))
			assert.Equal(t, invocation.Arguments, []byte(input.Payload))
			assert.NotNil(t, input.Registry)
		}
	})
}

// New starts keep the arguments only in the accepted request: the activity input
// and the private checkpoint omit their copies and the Registry binding.
func TestServiceContractStartUsesCompactShapes(t *testing.T) {
	t.Run("confirmation", func(t *testing.T) {
		resolved, invocation := registeredRootFixture()
		withDeclaredConfirmation(resolved)
		rt := New(newTestStore(), WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
		require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
		handle, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
		require.NoError(t, err)
		output, err := handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.Suspension)
		saved := savedCheckpoint(t, output.Suspension)
		assert.Empty(t, saved.Call.OriginalArguments)
		assert.Empty(t, saved.Call.Payload)
		assert.Nil(t, saved.Call.Registry)
		require.NotNil(t, saved.Confirmation)
		assert.Empty(t, saved.Confirmation.Payload)
		assert.NotEmpty(t, saved.Input.ServiceContract)
		assert.JSONEq(t, string(invocation.Arguments), string(output.Suspension.Pending[0].Confirmation.Payload))
	})
	t.Run("provider input", func(t *testing.T) {
		resolved, invocation := registeredRootFixture()
		var inputs []*api.ToolInput
		backend := registeredRootTestEngine{Engine: engineinmem.New(), execute: providerInputThenResult(t, &inputs)}
		rt := New(newTestStore(), WithEngine(backend), WithToolWorkflowQueue("service-worker"))
		require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
		handle, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
		require.NoError(t, err)
		output, err := handle.Wait(t.Context())
		require.NoError(t, err)
		require.NotNil(t, output.Suspension)
		saved := savedCheckpoint(t, output.Suspension)
		assert.Empty(t, saved.Call.OriginalArguments)
		assert.Empty(t, saved.Call.Payload)
		assert.Nil(t, saved.Call.Registry)
		resumeProviderInput(t, rt, output)
		require.Len(t, inputs, 2)
		for _, input := range inputs {
			assert.Empty(t, input.OriginalArguments)
			assert.Empty(t, input.Payload)
			assert.Nil(t, input.Registry)
		}
	})
}

func TestServiceStartRejectsPolicyBindingAndLabelMismatch(t *testing.T) {
	resolved, invocation := registeredRootFixture()
	withDeclaredConfirmation(resolved)
	rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
	request, err := rt.prepareRegisteredRootRequest("", "registry", resolved, invocation, nil, nil)
	require.NoError(t, err)
	request.Input.Policy = &PolicyOverrides{TextOnly: true}
	_, err = validateRegisteredRootInput(request.Input)
	require.ErrorContains(t, err, "text-only service execution cannot require confirmation")
	request.Input.Policy = nil
	request.Input.ToolRegistry, err = legacyBinding(rt, resolved, invocation)
	require.NoError(t, err)
	_, err = validateRegisteredRootInput(request.Input)
	require.ErrorContains(t, err, "both service contract and registry binding")
	resolved.Toolset.Tools[0].ConsumerContract.RequiredLabels = []string{"site"}
	err = rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil)
	assert.ErrorContains(t, err, `requires label "site"`)
}

// The engine keeps the start recipe under a reserved memo key and rejects a
// start whose memo uses it, so validation rejects that memo first.
func TestServiceValidationRejectsReservedMemoKey(t *testing.T) {
	resolved, invocation := registeredRootFixture()
	memo := map[string]any{startrecipe.MemoKey: "caller"}
	rt := New(newTestStore(), WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"))
	require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
	reserved := fmt.Sprintf("%q is reserved", startrecipe.MemoKey)
	require.ErrorContains(t, rt.ValidateToolOperation("session", "registry", resolved, invocation, nil, memo), reserved)
	require.ErrorContains(t, rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, memo), reserved)
	_, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, memo)
	require.ErrorContains(t, err, reserved, "the engine applies the same rule")
}

// register serves the provider's result for every call of the selected tool.
func (p *serviceProviderFixture) register(t *testing.T, rt *Runtime, token string) {
	t.Helper()
	p.streams = make(map[string][]byte)
	pulse := mockpulse.NewClient(t)
	client := &genregistry.Client{CallResolvedToolEndpoint: func(_ context.Context, value any) (any, error) {
		request := value.(*genregistry.CallResolvedToolPayload)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.requests = append(p.requests, request)
		useID := fmt.Sprintf("service-use-%d", len(p.requests))
		data, err := json.Marshal(toolregistry.NewToolResultMessage(token, useID, json.RawMessage(p.result)))
		if err != nil {
			return nil, err
		}
		p.streams[toolregistry.ResultStreamID(useID)] = data
		now := time.Now().Truncate(time.Millisecond)
		return &genregistry.CallToolResult{
			ToolUseID: useID, RegistrationToken: token,
			ExecutionDeadline:     now.Add(toolregistry.MaxToolCallWait).Format(time.RFC3339Nano),
			ResultStreamExpiresAt: now.Add(toolregistry.DefaultResultStreamTTL).Format(time.RFC3339Nano),
		}, nil
	}}
	pulse.SetStream(func(name string, _ ...streamopts.Stream) (pulsec.Stream, error) {
		p.mu.Lock()
		data, ok := p.streams[name]
		p.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("unexpected result stream %q", name)
		}
		resultStream := mockpulse.NewStream(t)
		resultStream.SetNewReader(func(context.Context, ...streamopts.Reader) (pulsec.Reader, error) {
			reader := mockpulse.NewReader(t)
			events := make(chan *streaming.Event, 1)
			events <- &streaming.Event{ID: "1-0", EventName: toolregistry.ResultEventKey, Payload: data}
			reader.SetSubscribe(func() <-chan *streaming.Event { return events })
			reader.SetClose(func() {})
			return reader, nil
		})
		return resultStream, nil
	})
	require.NoError(t, rt.RegisterRegistry("registry", client, pulse))
}

// calls returns the provider requests received so far.
func (p *serviceProviderFixture) calls() []*genregistry.CallResolvedToolPayload {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*genregistry.CallResolvedToolPayload(nil), p.requests...)
}

// Send keeps ToolStart events and ignores the rest of the stream.
func (r *toolStartRecorder) Send(_ context.Context, event stream.Event) error {
	if started, ok := event.(stream.ToolStart); ok {
		r.mu.Lock()
		r.events = append(r.events, started)
		r.mu.Unlock()
	}
	return nil
}

// Close implements the stream sink.
func (r *toolStartRecorder) Close(context.Context) error {
	return nil
}

// all returns the ToolStart events streamed so far.
func (r *toolStartRecorder) all() []stream.ToolStart {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stream.ToolStart(nil), r.events...)
}

// StartWorkflow counts the submission and forwards it unchanged.
func (e *startCountingEngine) StartWorkflow(ctx context.Context, request engine.WorkflowStartRequest) (engine.WorkflowHandle, error) {
	e.starts.Add(1)
	return e.registeredRootTestEngine.StartWorkflow(ctx, request)
}

// AttachWorkflow attaches through the in-memory engine or reports the
// configured failure.
func (e attachingEngine) AttachWorkflow(ctx context.Context, workflowID string, expectedDigest [32]byte) (engine.WorkflowHandle, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.attacher.AttachWorkflow(ctx, workflowID, expectedDigest)
}

// QueryRunCompletion returns the replaced completion of the accepted workflow.
func (e changedCompletionEngine) QueryRunCompletion(ctx context.Context, workflowID string) (engine.RunCompletion, error) {
	completion, err := e.Engine.QueryRunCompletion(ctx, workflowID)
	if err != nil {
		return engine.RunCompletion{}, err
	}
	return e.change(completion)
}

// noteServiceFixture returns a service tool whose arguments carry a note of the
// given size, formatted with spaces the way a caller may send them.
func noteServiceFixture(noteBytes int) (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation) {
	resolved, invocation := registeredRootFixture()
	schema := []byte(`{"type":"object","properties":{"value":{"type":"integer"},"note":{"type":"string"}},"required":["value"],"additionalProperties":false}`)
	declaration := resolved.Toolset.Tools[0]
	declaration.PayloadSchema, declaration.ExecutionPayloadSchema = schema, schema
	declaration.ConsumerContract.Payload = &genregistry.ToolTypeMetadata{SchemaWithoutRootExample: schema}
	invocation.Arguments = noteArguments(noteBytes)
	return resolved, invocation
}

// noteArguments returns spaced arguments whose note has the given size.
func noteArguments(noteBytes int) []byte {
	return []byte(`{ "value": 1, "note": "` + strings.Repeat("n", noteBytes) + `" }`)
}

// withDeclaredConfirmation adds the fixture's design-time confirmation.
func withDeclaredConfirmation(resolved *genregistry.ResolvedToolset) {
	declared := testRuntimeRegistryResolution("records.find", strings.Repeat("a", 64)).Toolset.Tools[0].ConsumerContract.Confirmation
	resolved.Toolset.Tools[0].ConsumerContract.Confirmation = declared
}

// limitWorker returns a service worker with a provider and, for a Session
// start, the active Session.
func limitWorker(t *testing.T, resolved *genregistry.ResolvedToolset, sessionID string) (*Runtime, *serviceProviderFixture) {
	t.Helper()
	store := newTestStore()
	if sessionID != "" {
		_, err := store.CreateSession(t.Context(), sessionID, time.Now().UTC())
		require.NoError(t, err)
	}
	worker := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("service-worker"), WithStream(&toolStartRecorder{}, stream.AgentDebugProfile()))
	provider := &serviceProviderFixture{result: `{"value":2}`}
	provider.register(t, worker, resolved.RegistrationToken)
	require.NoError(t, worker.RegisterToolWorkflow(t.Context()))
	return worker, provider
}

// largestAccepted finds the largest size that check accepts. check must accept
// low, reject high with a payload size error, and change only once in between.
func largestAccepted(t *testing.T, low, high int, check func(int) error) int {
	t.Helper()
	require.NoError(t, check(low))
	var size *engine.PayloadSizeError
	require.ErrorAs(t, check(high), &size)
	for high-low > 1 {
		middle := low + (high-low)/2
		err := check(middle)
		if err == nil {
			low = middle
			continue
		}
		require.ErrorAs(t, err, &size)
		high = middle
	}
	return low
}

// startRequestBytes counts the engine's start allowance the same way as the
// engine: identity, route, memo names and values, input, and its digest memo.
func startRequestBytes(t *testing.T, request engine.WorkflowStartRequest, snapshot startrecipe.RequestSnapshot) int {
	t.Helper()
	total := len(request.ID) + len(request.Workflow) + len(request.TaskQueue) + len(startrecipe.MemoKey)
	values := make([]engine.EncodedValue, 0, len(request.Memo)+2)
	values = append(values, engine.EncodedValue{Data: snapshot.InputPayload.Data, Metadata: snapshot.InputPayload.Metadata})
	for key, value := range request.Memo {
		total += len(key)
		values = append(values, value)
	}
	digest, err := workflowcodec.NewDataConverter().ToPayload(snapshot.Digest[:])
	require.NoError(t, err)
	values = append(values, engine.EncodedValue{Data: digest.Data, Metadata: digest.Metadata})
	for _, value := range values {
		total += len(value.Data)
		for key, metadata := range value.Metadata {
			total += len(key) + len(metadata)
		}
	}
	return total
}

// serviceOperationMethods registers the service worker and returns the public
// start and completion methods for a Session or one-shot operation.
func serviceOperationMethods(t *testing.T, backend engine.Engine, sessionID string) (
	*Runtime,
	func(*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation) (engine.WorkflowHandle, error),
	func(*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation) error,
) {
	t.Helper()
	store := newTestStore()
	if sessionID != "" {
		_, err := store.CreateSession(t.Context(), sessionID, time.Now().UTC())
		require.NoError(t, err)
	}
	rt := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker"), WithStream(&toolStartRecorder{}, stream.AgentDebugProfile()))
	require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
	start := func(resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation) (engine.WorkflowHandle, error) {
		if sessionID == "" {
			return rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
		}
		return rt.StartToolOperation(t.Context(), sessionID, "registry", resolved, invocation, nil, nil)
	}
	ensure := func(resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation) error {
		if sessionID == "" {
			return rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
		}
		return rt.EnsureToolOperationCompletion(t.Context(), sessionID, "registry", resolved, invocation, nil, nil)
	}
	return rt, start, ensure
}

// legacyServiceRequest builds the request an earlier submitter sent for the
// same operation: the complete Registry binding instead of a service contract.
func legacyServiceRequest(t *testing.T, rt *Runtime, sessionID string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels ...map[string]string) engine.WorkflowStartRequest {
	t.Helper()
	var selected map[string]string
	if len(labels) > 0 {
		selected = labels[0]
	}
	request, err := rt.prepareLegacyRegisteredServiceRequest(sessionID, "registry", resolved, invocation, selected, nil)
	require.NoError(t, err)
	require.NotNil(t, request.Input.ToolRegistry)
	require.Empty(t, request.Input.ServiceContract)
	return request
}

// legacyBinding returns the complete Registry binding of the selected tool.
func legacyBinding(rt *Runtime, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation) (*tools.RegistryBinding, error) {
	request, err := rt.prepareLegacyRegisteredServiceRequest("", "registry", resolved, invocation, nil, nil)
	if err != nil {
		return nil, err
	}
	return request.Input.ToolRegistry, nil
}

// savedToolSchedules decodes the tool-call scheduled records of one run.
func savedToolSchedules(t *testing.T, store *testStore, runID string) []*hooks.ToolCallScheduledEvent {
	t.Helper()
	page, err := store.ListRunRecords(t.Context(), runID, "", 100)
	require.NoError(t, err)
	var scheduled []*hooks.ToolCallScheduledEvent
	for _, record := range page.Events {
		if record.Type != hooks.ToolCallScheduled {
			continue
		}
		event, err := hooks.DecodeRunlogEvent(record)
		require.NoError(t, err)
		scheduled = append(scheduled, event.(*hooks.ToolCallScheduledEvent))
	}
	return scheduled
}

// savedCheckpoint decodes the private checkpoint bytes as saved, without the
// reader's reconstruction of omitted fields.
func savedCheckpoint(t *testing.T, suspension *api.RunSuspension) registeredRootCheckpoint {
	t.Helper()
	_, err := decodeRegisteredRootCheckpoint(suspension)
	require.NoError(t, err)
	var saved registeredRootCheckpoint
	require.NoError(t, json.Unmarshal(suspension.Checkpoint, &saved))
	return saved
}

// providerInputThenResult asks the host one question, then returns a result
// once the answer arrives. It records each activity input it receives.
func providerInputThenResult(t *testing.T, inputs *[]*api.ToolInput) func(context.Context, *api.ToolInput) (*api.ToolOutput, error) {
	questions := &mcp.InputRequired{Requests: map[string]mcp.InputRequest{"choice": {Method: "elicitation/create", Params: json.RawMessage(`{"message":"Choose","requestedSchema":{"type":"object","properties":{}}}`)}}}
	zero := int64(0)
	var mu sync.Mutex
	return func(_ context.Context, input *api.ToolInput) (*api.ToolOutput, error) {
		mu.Lock()
		*inputs = append(*inputs, input)
		mu.Unlock()
		if input.ExecutionSequence == 0 {
			pending, err := api.NewPendingTaskInput("provider-task", &zero, questions)
			require.NoError(t, err)
			return &api.ToolOutput{PendingExecution: pending}, nil
		}
		return &api.ToolOutput{Payload: []byte(`{"value":3}`)}, nil
	}
}

// resumeProviderInput answers the provider's question and waits for the result.
func resumeProviderInput(t *testing.T, rt *Runtime, suspended *api.RunOutput) {
	t.Helper()
	mcpInput := suspended.Suspension.Pending[0].MCP
	require.NotNil(t, mcpInput)
	response := &api.PendingInputResponse{MCP: &api.MCPInputResponse{ToolCallID: mcpInput.ToolCallID, Responses: map[string]json.RawMessage{"choice": json.RawMessage(`{"action":"accept","content":{}}`)}}}
	handle, err := rt.StartToolContinuation(t.Context(), "service-root", "successor", response, nil)
	require.NoError(t, err)
	output, err := handle.Wait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, output.FinalToolResult)
}
