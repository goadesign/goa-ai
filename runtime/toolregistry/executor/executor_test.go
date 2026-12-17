package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"goa.design/goa-ai/features/stream/pulse/clients/pulse"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	agentsruntime "goa.design/goa-ai/runtime/agent/runtime"
	aistream "goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/toolregistry"
	"goa.design/goa-ai/runtime/toolserverdata"
	goa "goa.design/goa/v3/pkg"
	"goa.design/pulse/streaming"
	streamopts "goa.design/pulse/streaming/options"
)

type correctableServiceError struct {
	error
	issues []*tools.FieldIssue
}

const (
	testRegistrationTokenA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testRegistrationTokenB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func (e *correctableServiceError) ToolFailure(tools.Ident) *planner.ToolFailure {
	return &planner.ToolFailure{
		Kind:  planner.FailureDomainRejection,
		Error: planner.ToolErrorFromError(e.error),
		Recovery: planner.RecoveryDirective{
			Action: planner.RecoveryCorrectCall,
		},
	}
}

func (e *correctableServiceError) Issues() []*tools.FieldIssue {
	return e.issues
}

func TestNewRequiresToolsetRoute(t *testing.T) {
	t.Parallel()

	_, err := New(fakeRegistryClient{}, fakePulseClient{}, "", fakeSpecs{})
	require.ErrorContains(t, err, "registry toolset name is required")
}

func TestWithStreamSinkRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		sink    aistream.Sink
		profile aistream.StreamProfile
		message string
	}{
		{
			name:    "missing sink",
			profile: aistream.RuntimeHostProfile(),
			message: "tool registry executor: stream sink is required",
		},
		{
			name:    "empty profile",
			sink:    &captureSink{},
			message: "tool registry executor: stream profile must enable at least one event",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.PanicsWithValue(t, test.message, func() {
				WithStreamSink(test.sink, test.profile)
			})
		})
	}
}

// newExecutor builds a valid executor so each behavior test can focus on the
// call it exercises.
func newExecutor(
	t testing.TB,
	client Client,
	pulseClient pulse.Client,
	toolset string,
	specs SpecLookup,
	opts ...Option,
) *Executor {
	t.Helper()

	exec, err := New(client, pulseClient, toolset, specs, opts...)
	require.NoError(t, err)
	return exec
}

func TestExecutorUsesOldestStartForResultStreamReader(t *testing.T) {
	t.Parallel()

	const (
		toolUseID       = "tooluse-123"
		resultStreamID  = "result:" + toolUseID
		resultEventName = toolregistry.ResultEventKey
	)

	specs := fakeSpecs{
		spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		},
	}

	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: resultEventName,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenA,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
				}),
			},
		},
	}
	pc := fakePulseClient{
		streamID: resultStreamID,
		stream:   stream,
	}

	var dispatchedMeta genregistry.ToolCallMeta
	var dispatchedToolset string
	exec := newExecutor(t, fakeRegistryClient{
		toolUseID: toolUseID,
		meta:      &dispatchedMeta,
		toolset:   &dispatchedToolset,
	}, pc, "todos.todos", specs)

	res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		TextOnly:  true,
		RunID:     "run",
		SessionID: "sess",
		Labels:    map[string]string{"scope": "detached"},
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})

	require.NoError(t, err)
	assert.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	assert.Equal(t, tools.Ident("queue.update_items"), res.ToolResult.Name)
	assert.Equal(t, "todos.todos", dispatchedToolset)
	assert.Equal(t, map[string]string{"scope": "detached"}, dispatchedMeta.Labels)
	assert.True(t, dispatchedMeta.TextOnly)
	assert.Zero(t, dispatchedMeta.ExecutionSequence)
	assert.False(t, stream.destroyed)
}

func TestExecutorSequentialAndConcurrentWaitersReplayTerminalHistory(t *testing.T) {
	t.Parallel()

	const toolUseID = "replay-tool-use-id"
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{{
			ID:        "1-0",
			EventName: toolregistry.ResultEventKey,
			Payload: mustJSON(t, toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Result:            json.RawMessage(`{}`),
			}),
		}},
	}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)
	execute := func() (*agentsruntime.ToolExecutionResult, error) {
		return exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
			RunID:      "run",
			SessionID:  "session",
			ToolCallID: "call-1",
		}, &agentsruntime.ToolCall{
			Name:    "queue.update_items",
			Payload: []byte(`{}`),
		})
	}

	first, err := execute()
	require.NoError(t, err)
	require.NotNil(t, first)
	results := make(chan *agentsruntime.ToolExecutionResult, 2)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			result, executeErr := execute()
			results <- result
			errs <- executeErr
		}()
	}
	for range 2 {
		require.NoError(t, <-errs)
		require.NotNil(t, <-results)
	}
	assert.Empty(t, stream.acked)
}

func TestExecutorRejectsMalformedTerminalHistoryImmediately(t *testing.T) {
	t.Parallel()

	const toolUseID = "malformed-tool-use-id"
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{{
			ID:        "1-0",
			EventName: toolregistry.ResultEventKey,
			Payload:   []byte(`{"registration_token":`),
		}},
	}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	_, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "session",
		ToolCallID: "call-1",
	}, &agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)})
	require.ErrorContains(t, err, "decode terminal tool result event 1-0")
}

func TestExecutorAsksRegistryToRetryTransientProviderOverload(t *testing.T) {
	t.Parallel()

	const toolUseID = "overload-tool-use-id"
	overloaded := toolregistry.NewToolResultRetryMessage(
		testRegistrationTokenA,
		toolUseID,
		toolregistry.ToolRetryReasonProviderOverloaded,
		toolregistry.ProviderOverloadRetryAfter,
	)
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: toolregistry.ResultEventKey,
				Payload:   mustJSON(t, overloaded),
			},
			{
				ID:        "2-0",
				EventName: toolregistry.ResultEventKey,
				Payload: mustJSON(t, toolregistry.NewToolResultMessage(
					testRegistrationTokenA,
					toolUseID,
					json.RawMessage(`{}`),
				)),
			},
		},
	}
	var calls atomic.Int64
	var retryToken string
	exec := newExecutor(t,
		fakeRegistryClient{
			toolUseID:          toolUseID,
			calls:              &calls,
			retryExpectedToken: &retryToken,
		},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "session",
		ToolCallID: "call-1",
	}, &agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, int64(2), calls.Load())
	assert.Equal(t, testRegistrationTokenA, retryToken)
}

func TestExecutorRejectsMalformedRetryControl(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "malformed-retry-tool-use-id"
		toolCallID = "malformed-retry-tool-call-id"
	)
	validRetry := &toolregistry.ToolRetry{
		Reason:           toolregistry.ToolRetryReasonProviderOverloaded,
		RetryAfterMillis: toolregistry.ProviderOverloadRetryAfter.Milliseconds(),
	}
	terminalError := toolregistry.NewToolResultErrorMessage(
		testRegistrationTokenA,
		toolUseID,
		"execution_failed",
		"failed",
	).Error
	tests := []struct {
		name string
		msg  toolregistry.ToolResultMessage
		want string
	}{
		{
			name: "retry and result",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Result:            json.RawMessage(`{"ok":true}`),
				Retry:             validRetry,
			},
			want: "retry and result are both set",
		},
		{
			name: "retry and error",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error:             terminalError,
				Retry:             validRetry,
			},
			want: "retry and error are both set",
		},
		{
			name: "retry and bounds",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Bounds:            &agent.Bounds{},
				Retry:             validRetry,
			},
			want: "retry and bounds are both set",
		},
		{
			name: "retry and server data",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				ServerData: []*toolregistry.ServerDataItem{{
					Kind: "test",
					Data: json.RawMessage(`{}`),
				}},
				Retry: validRetry,
			},
			want: "retry and server data are both set",
		},
		{
			name: "unknown reason",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Retry: &toolregistry.ToolRetry{
					Reason:           "try_again",
					RetryAfterMillis: toolregistry.ProviderOverloadRetryAfter.Milliseconds(),
				},
			},
			want: "unsupported tool retry reason",
		},
		{
			name: "missing delay",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Retry: &toolregistry.ToolRetry{
					Reason: toolregistry.ToolRetryReasonProviderOverloaded,
				},
			},
			want: "tool retry delay 0ms is outside",
		},
		{
			name: "excessive delay",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Retry: &toolregistry.ToolRetry{
					Reason: toolregistry.ToolRetryReasonProviderOverloaded,
					RetryAfterMillis: toolregistry.MaxProviderOverloadRetryAfter.Milliseconds() +
						1,
				},
			},
			want: "tool retry delay",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := executeRegistryResultMessage(
				t,
				toolUseID,
				toolCallID,
				test.msg,
				&tools.ToolSpec{
					Name:    "queue.update_items",
					Result:  tools.TypeSpec{},
					Payload: tools.TypeSpec{},
				},
			)
			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), test.want)
			assert.Contains(t, err.Error(), "tool_call_id="+toolCallID)
			assert.Contains(t, err.Error(), "tool_use_id="+toolUseID)
		})
	}
}

func TestExecutorIgnoresLateResultFromReusedToolUseID(t *testing.T) {
	t.Parallel()

	const toolUseID = "reused-tool-use-id"
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: toolregistry.ResultEventKey,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenB,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
				}),
			},
			{
				ID:        "2-0",
				EventName: toolregistry.ResultEventKey,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenA,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
				}),
			},
		},
	}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:     "run",
		SessionID: "session",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, stream.acked)
}

func TestExecutorRegistryErrorsCarryCanonicalRecovery(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-example"
		toolCallID = "toolcall-example"
	)
	example := tools.RawJSON(`{"query":"latency"}`)

	cases := []struct {
		name       string
		code       string
		wantKind   planner.FailureKind
		wantAction planner.RecoveryAction
	}{
		{"timeout finishes", "timeout", planner.FailureTimeout, planner.RecoveryFinish},
		{"domain rejection replans", "invalid_input", planner.FailureDomainRejection, planner.RecoveryReplan},
		{"invalid call defers correction evidence", "invalid_arguments", planner.FailureInvalidCall, planner.RecoveryCorrectCall},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := &tools.ToolSpec{
				Name:    "catalog.lookup.find_records",
				Result:  tools.TypeSpec{},
				Payload: tools.TypeSpec{ExampleJSON: example},
			}
			message := toolregistry.NewToolResultErrorMessage(
				testRegistrationTokenA,
				toolUseID,
				tc.code,
				"boom",
			)
			res, err := executeRegistryResultMessage(t, toolUseID, toolCallID, message, spec)
			require.NoError(t, err)
			require.NotNil(t, res)
			require.NotNil(t, res.ToolResult)
			require.NotNil(t, res.ToolResult.Failure)
			assert.Equal(t, tc.wantKind, res.ToolResult.Failure.Kind)
			assert.Equal(t, tc.wantAction, res.ToolResult.Failure.Recovery.Action)
			assert.Empty(t, res.ToolResult.Failure.Recovery.PriorInput)
			assert.Empty(t, res.ToolResult.Failure.Recovery.ExampleJSON)
		})
	}
}

func TestExecutorPreservesProviderOwnedRecovery(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-provider-recovery"
		toolCallID = "toolcall-provider-recovery"
	)
	message := toolregistry.NewToolResultErrorMessage(
		testRegistrationTokenA,
		toolUseID,
		"invalid_input",
		"requested history is unavailable",
	)
	message.Error.Failure.Recovery.Action = planner.RecoveryFinish

	result, err := executeRegistryResultMessage(t, toolUseID, toolCallID, message, &tools.ToolSpec{
		Name:    "catalog.lookup.find_records",
		Result:  tools.TypeSpec{},
		Payload: tools.TypeSpec{},
	})

	require.NoError(t, err)
	require.NotNil(t, result.ToolResult)
	require.NotNil(t, result.ToolResult.Failure)
	assert.Equal(t, planner.FailureDomainRejection, result.ToolResult.Failure.Kind)
	assert.Equal(t, planner.RecoveryFinish, result.ToolResult.Failure.Recovery.Action)
}

func TestExecutorPreservesServiceFailureWithoutOwningCorrectionEvidence(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-correctable-service-failure"
		toolCallID = "toolcall-correctable-service-failure"
	)
	issue := &tools.FieldIssue{
		Field:      "query",
		Constraint: "invalid_length",
	}
	message := toolregistry.NewToolResultServiceErrorMessage(
		testRegistrationTokenA,
		toolUseID,
		"catalog.lookup.find_records",
		"invalid_input",
		&correctableServiceError{
			error:  errors.New("query must identify a source"),
			issues: []*tools.FieldIssue{issue},
		},
	)
	spec := &tools.ToolSpec{
		Name:   "catalog.lookup.find_records",
		Result: tools.TypeSpec{},
		Payload: tools.TypeSpec{
			ExampleJSON: tools.RawJSON(`{"query":"recent orders"}`),
		},
	}
	result, err := executeRegistryResultMessage(t, toolUseID, toolCallID, message, spec)

	require.NoError(t, err)
	require.NotNil(t, result.ToolResult)
	failure := result.ToolResult.Failure
	require.NotNil(t, failure)
	assert.Equal(t, planner.FailureDomainRejection, failure.Kind)
	assert.Equal(t, planner.RecoveryCorrectCall, failure.Recovery.Action)
	assert.Equal(t, []*tools.FieldIssue{issue}, failure.Recovery.Issues)
	assert.Empty(t, failure.Recovery.PriorInput)
	assert.Empty(t, failure.Recovery.ExampleJSON)
}

func TestExecutorTransportFailureClassifiesToolUnavailable(t *testing.T) {
	t.Parallel()

	spec := &tools.ToolSpec{
		Name:    "catalog.lookup.find_records",
		Result:  tools.TypeSpec{},
		Payload: tools.TypeSpec{ExampleJSON: tools.RawJSON(`{"query":"latency"}`)},
	}
	exec := newExecutor(t,
		fakeRegistryClient{err: errors.New("dial registry gateway: connection refused")},
		fakePulseClient{},
		"atlas.read",
		fakeSpecs{spec: spec},
	)

	res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "sess",
		ToolCallID: "toolcall-transport",
	}, &agentsruntime.ToolCall{
		Name:    "catalog.lookup.find_records",
		Payload: []byte(`{}`),
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	require.NotNil(t, res.ToolResult.Failure)
	assert.Equal(t, planner.FailureInternal, res.ToolResult.Failure.Kind)
	assert.Equal(t, planner.RecoveryFinish, res.ToolResult.Failure.Recovery.Action)
	assert.Contains(t, res.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
	assert.Empty(t, res.ToolResult.Failure.Recovery.ExampleJSON)
	assert.Equal(t, "toolcall-transport", res.ToolResult.ToolCallID)
}

func TestExecutorAllowsRegistryAdmissionDecisionToReachCaller(t *testing.T) {
	t.Parallel()

	var callDeadline time.Time
	before := time.Now()
	exec := newExecutor(t,
		fakeRegistryClient{
			err:          errors.New("registry unavailable"),
			callDeadline: &callDeadline,
		},
		fakePulseClient{},
		"atlas.read",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "catalog.lookup.find_records",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	_, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "session",
		ToolCallID: "call",
	}, &agentsruntime.ToolCall{
		Name:    "catalog.lookup.find_records",
		Payload: []byte(`{}`),
	})
	after := time.Now()

	require.NoError(t, err)
	wait := toolregistry.MaxToolCallWait + toolregistry.ResultStreamTransportBudget
	assert.False(t, callDeadline.Before(before.Add(wait)))
	assert.False(t, callDeadline.After(after.Add(wait)))
}

func TestExecutorClassifiesTypedPreAdmissionFailures(t *testing.T) {
	t.Parallel()

	type classificationTest struct {
		name       string
		registry   string
		wantKind   planner.FailureKind
		wantAction planner.RecoveryAction
	}
	transportValidationNames := []string{
		goa.InvalidFieldType,
		goa.MissingField,
		goa.InvalidEnumValue,
		goa.InvalidFormat,
		goa.InvalidPattern,
		goa.InvalidRange,
		goa.InvalidLength,
		goa.UnsupportedMediaType,
		goa.DecodePayload,
		goa.MissingPayload,
	}
	tests := make([]classificationTest, 0, 3+len(transportValidationNames))
	tests = append(tests,
		classificationTest{
			name:       "not admitted replans",
			registry:   "call_not_admitted",
			wantKind:   planner.FailureUnavailable,
			wantAction: planner.RecoveryReplan,
		},
		classificationTest{
			name:       "missing toolset replans",
			registry:   "not_found",
			wantKind:   planner.FailureUnavailable,
			wantAction: planner.RecoveryReplan,
		},
		classificationTest{
			name:       "registry validation is internal",
			registry:   "validation_error",
			wantKind:   planner.FailureInternal,
			wantAction: planner.RecoveryFinish,
		},
	)
	for _, name := range transportValidationNames {
		tests = append(tests, classificationTest{
			name:       name + " is internal",
			registry:   name,
			wantKind:   planner.FailureInternal,
			wantAction: planner.RecoveryFinish,
		})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			spec := &tools.ToolSpec{
				Name:    "catalog.lookup.find_records",
				Result:  tools.TypeSpec{},
				Payload: tools.TypeSpec{},
			}
			exec := newExecutor(t,
				fakeRegistryClient{err: goa.NewServiceError(
					errors.New("registry rejected call"),
					test.registry,
					false,
					false,
					false,
				)},
				fakePulseClient{},
				"atlas.read",
				fakeSpecs{spec: spec},
			)

			result, err := exec.Execute(
				context.Background(),
				&agentsruntime.ToolCallMeta{ToolCallID: "call-1"},
				&agentsruntime.ToolCall{Name: spec.Name, Payload: []byte(`{}`)},
			)

			require.NoError(t, err)
			require.NotNil(t, result.ToolResult.Failure)
			assert.Equal(t, test.wantKind, result.ToolResult.Failure.Kind)
			assert.Equal(t, test.wantAction, result.ToolResult.Failure.Recovery.Action)
			assert.NotContains(t, result.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
		})
	}
}

func TestExecutorRejectsNoncanonicalRegistrationToken(t *testing.T) {
	t.Parallel()

	exec := newExecutor(t,
		fakeRegistryClient{
			toolUseID:         "tooluse-invalid-token",
			registrationToken: "ABC123",
		},
		fakePulseClient{},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:     "run",
		SessionID: "session",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.ToolResult.Failure)
	assert.Equal(t, planner.RecoveryFinish, result.ToolResult.Failure.Recovery.Action)
	assert.Contains(t, result.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
}

func TestExecutorDerivesResultStreamIDFromToolUseID(t *testing.T) {
	t.Parallel()

	const (
		toolUseID       = "tooluse-derive-123"
		resultEventName = toolregistry.ResultEventKey
	)
	expectedResultStreamID := toolregistry.ResultStreamID(toolUseID)

	specs := fakeSpecs{
		spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		},
	}

	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: resultEventName,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenA,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
				}),
			},
		},
	}
	pc := fakePulseClient{
		streamID: expectedResultStreamID,
		stream:   stream,
	}

	exec := newExecutor(t, fakeRegistryClient{
		toolUseID: toolUseID,
	}, pc, "todos.todos", specs)

	res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:     "run",
		SessionID: "sess",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})

	require.NoError(t, err)
	assert.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	assert.Equal(t, tools.Ident("queue.update_items"), res.ToolResult.Name)
}

// readBoundCase runs one admitted call against a stream that stays open, with
// the given execution deadline, retention and retained events.
func readBoundCase(
	t *testing.T,
	toolUseID string,
	deadline, retention time.Time,
	events []*streaming.Event,
) (*agentsruntime.ToolExecutionResult, *fakeStream, time.Duration) {
	t.Helper()

	stream := &fakeStream{t: t, requiredStart: "0", keepOpen: true, events: events}
	exec := newExecutor(t,
		fakeRegistryClient{
			toolUseID:             toolUseID,
			executionDeadline:     deadline,
			resultStreamExpiresAt: retention,
		},
		fakePulseClient{
			streamID:  toolregistry.ResultStreamID(toolUseID),
			stream:    stream,
			expiresAt: retention,
		},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)
	started := time.Now()
	result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "session",
		ToolCallID: "call",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	return result, stream, time.Since(started)
}

// TestExecutorReadsStoredTerminalLongAfterExecutionDeadline replays an exact
// call well beyond its deadline plus one transport budget. The read starts a
// fresh budget from now and returns the terminal still inside retention.
func TestExecutorReadsStoredTerminalLongAfterExecutionDeadline(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-long-after-deadline"
	now := time.Now().UTC()
	deadline := now.Add(-3 * toolregistry.ResultStreamTransportBudget).Truncate(time.Millisecond)
	retention := now.Add(10 * time.Minute).Truncate(time.Millisecond)
	result, stream, _ := readBoundCase(t, toolUseID, deadline, retention, []*streaming.Event{{
		ID:        "1-0",
		EventName: toolregistry.ResultEventKey,
		Payload: mustJSON(t, toolregistry.ToolResultMessage{
			RegistrationToken: testRegistrationTokenA,
			ToolUseID:         toolUseID,
			Result:            json.RawMessage(`{}`),
		}),
	}})

	assert.Nil(t, result.ToolResult.Failure)
	assert.WithinDuration(t, now.Add(toolregistry.ResultStreamTransportBudget), stream.lastReadDeadline(), 5*time.Second)
}

// TestExecutorStopsAtRetentionWithoutStoredTerminal waits for a terminal only
// until the result stream expires, then reports the outcome as unknown.
func TestExecutorStopsAtRetentionWithoutStoredTerminal(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-near-retention"
	now := time.Now().UTC()
	deadline := now.Add(20 * time.Millisecond).Truncate(time.Millisecond)
	retention := now.Add(150 * time.Millisecond).Truncate(time.Millisecond)
	result, stream, elapsed := readBoundCase(t, toolUseID, deadline, retention, nil)

	require.NotNil(t, result.ToolResult.Failure)
	assert.Equal(t, planner.RecoveryFinish, result.ToolResult.Failure.Recovery.Action)
	assert.Contains(t, result.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
	assert.Equal(t, retention, stream.lastReadDeadline())
	assert.Less(t, elapsed, 5*time.Second, "a missing terminal must end at retention, not after a full transport budget")
}

// TestExecutorReportsUnknownOutcomeAfterRetention admits a call whose result
// retention has already passed by local time: the read ends at once and the
// outcome is unknown.
func TestExecutorReportsUnknownOutcomeAfterRetention(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-after-retention"
	now := time.Now().UTC()
	deadline := now.Add(-20 * time.Minute).Truncate(time.Millisecond)
	retention := now.Add(-time.Minute).Truncate(time.Millisecond)
	result, stream, elapsed := readBoundCase(t, toolUseID, deadline, retention, nil)

	require.NotNil(t, result.ToolResult.Failure)
	assert.Equal(t, planner.RecoveryFinish, result.ToolResult.Failure.Recovery.Action)
	assert.Contains(t, result.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
	assert.Equal(t, retention, stream.lastReadDeadline())
	assert.Less(t, elapsed, 5*time.Second)
}

// executeUpdateItems runs the fixed test call through exec.
func executeUpdateItems(t *testing.T, exec *Executor) *agentsruntime.ToolExecutionResult {
	t.Helper()

	result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "session",
		ToolCallID: "call",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

// deadlineRetryClient holds a retry until its context ends, as a registry
// retry RPC that runs into the execution deadline does.
type deadlineRetryClient struct {
	fakeRegistryClient
	retries *atomic.Int64
}

func (c deadlineRetryClient) RetryTool(ctx context.Context, _ *genregistry.RetryToolPayload) (*genregistry.CallToolResult, error) {
	c.retries.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestExecutorReadsTerminalPastStaleOverloadNotice reads the same exact call
// whose retained history holds an overload notice before its terminal. Once
// execution has ended the notice is stale: the executor does not retry or give
// up, and returns the stored terminal.
func TestExecutorReadsTerminalPastStaleOverloadNotice(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-overload-then-terminal"
	specs := fakeSpecs{spec: &tools.ToolSpec{
		Name:    "queue.update_items",
		Result:  tools.TypeSpec{},
		Payload: tools.TypeSpec{},
	}}
	history := func(t *testing.T) *fakeStream {
		return &fakeStream{
			t:             t,
			requiredStart: "0",
			events: []*streaming.Event{
				{
					ID:        "1-0",
					EventName: toolregistry.ResultEventKey,
					Payload: mustJSON(t, toolregistry.NewToolResultRetryMessage(
						testRegistrationTokenA,
						toolUseID,
						toolregistry.ToolRetryReasonProviderOverloaded,
						toolregistry.ProviderOverloadRetryAfter,
					)),
				},
				{
					ID:        "2-0",
					EventName: toolregistry.ResultEventKey,
					Payload: mustJSON(t, toolregistry.NewToolResultMessage(
						testRegistrationTokenA,
						toolUseID,
						json.RawMessage(`{}`),
					)),
				},
			},
		}
	}

	t.Run("replay after the execution deadline", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int64
		exec := newExecutor(t,
			fakeRegistryClient{
				toolUseID:         toolUseID,
				executionDeadline: time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond),
				calls:             &calls,
			},
			fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: history(t)},
			"todos.todos",
			specs,
		)

		result := executeUpdateItems(t, exec)
		assert.Nil(t, result.ToolResult.Failure)
		assert.Equal(t, int64(1), calls.Load(), "an ended execution must not be retried")
	})

	t.Run("retry reaching the execution deadline", func(t *testing.T) {
		t.Parallel()

		var retries atomic.Int64
		exec := newExecutor(t,
			deadlineRetryClient{
				fakeRegistryClient: fakeRegistryClient{
					toolUseID:         toolUseID,
					executionDeadline: time.Now().Add(300 * time.Millisecond).UTC().Truncate(time.Millisecond),
				},
				retries: &retries,
			},
			fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: history(t)},
			"todos.todos",
			specs,
		)

		result := executeUpdateItems(t, exec)
		assert.Nil(t, result.ToolResult.Failure)
		assert.Equal(t, int64(1), retries.Load())
	})
}

// failingRetryClient rejects every retry immediately.
type failingRetryClient struct {
	fakeRegistryClient
	err error
}

func (c failingRetryClient) RetryTool(context.Context, *genregistry.RetryToolPayload) (*genregistry.CallToolResult, error) {
	return nil, c.err
}

// TestExecutorRetryErrorBeforeDeadlineReportsUnknownOutcome keeps a retry that
// fails for any reason other than the execution deadline terminal: while
// execution is still live, the executor reports an unknown outcome at once
// instead of reading on until the read deadline.
func TestExecutorRetryErrorBeforeDeadlineReportsUnknownOutcome(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-retry-rejected"
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		keepOpen:      true,
		events: []*streaming.Event{{
			ID:        "1-0",
			EventName: toolregistry.ResultEventKey,
			Payload: mustJSON(t, toolregistry.NewToolResultRetryMessage(
				testRegistrationTokenA,
				toolUseID,
				toolregistry.ToolRetryReasonProviderOverloaded,
				toolregistry.ProviderOverloadRetryAfter,
			)),
		}},
	}
	exec := newExecutor(t,
		failingRetryClient{
			fakeRegistryClient: fakeRegistryClient{toolUseID: toolUseID},
			err:                goa.NewServiceError(errors.New("retry rejected"), "service_unavailable", false, false, true),
		},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
	)

	// The caller's deadline only bounds a regression: the rejected retry must
	// end the wait long before it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := exec.Execute(ctx, &agentsruntime.ToolCallMeta{RunID: "run", SessionID: "session", ToolCallID: "call"},
		&agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)})
	require.NoError(t, err, "a rejected live retry must not wait for the read deadline")
	require.NotNil(t, result.ToolResult.Failure)
	assert.Contains(t, result.ToolResult.Failure.Error.Error(), toolregistry.ToolErrorCodeOutcomeUnknown)
}

// TestExecutorDoesNotDeliverOutputDeltasAfterExecution replays a call after its
// execution deadline: retained output deltas are history, so the stream sink
// receives none, while the stored terminal is still returned.
func TestExecutorDoesNotDeliverOutputDeltasAfterExecution(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-late-deltas"
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: toolregistry.OutputDeltaEventKey,
				Payload: mustJSON(t, toolregistry.NewToolOutputDeltaMessage(
					testRegistrationTokenA,
					toolUseID,
					"stdout",
					"partial\n",
				)),
			},
			{
				ID:        "2-0",
				EventName: toolregistry.ResultEventKey,
				Payload: mustJSON(t, toolregistry.NewToolResultMessage(
					testRegistrationTokenA,
					toolUseID,
					json.RawMessage(`{}`),
				)),
			},
		},
	}
	sink := &captureSink{}
	exec := newExecutor(t,
		fakeRegistryClient{
			toolUseID:         toolUseID,
			executionDeadline: time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond),
		},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		}},
		WithStreamSink(sink, aistream.RuntimeHostProfile()),
	)

	result := executeUpdateItems(t, exec)
	assert.Nil(t, result.ToolResult.Failure)
	assert.Empty(t, sink.events)
}

// TestExecutorReplayAfterExecutionDeadlineReturnsStoredTerminal shows that an
// exact replay admitted after its execution deadline returns the call's stored
// terminal from the result stream, without another admission or retry.
func TestExecutorReplayAfterExecutionDeadlineReturnsStoredTerminal(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-late-replay"
	cases := []struct {
		name     string
		terminal toolregistry.ToolResultMessage
		check    func(*testing.T, *agentsruntime.ToolExecutionResult)
	}{
		{
			name: "provider result",
			terminal: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Result:            json.RawMessage(`{}`),
			},
			check: func(t *testing.T, result *agentsruntime.ToolExecutionResult) {
				assert.Nil(t, result.ToolResult.Failure)
			},
		},
		{
			name: "registry outcome unknown",
			terminal: toolregistry.NewToolResultErrorMessage(
				testRegistrationTokenA,
				toolUseID,
				toolregistry.ToolErrorCodeOutcomeUnknown,
				"settled by the registry at the execution deadline",
			),
			check: func(t *testing.T, result *agentsruntime.ToolExecutionResult) {
				require.NotNil(t, result.ToolResult.Failure)
				message := result.ToolResult.Failure.Error.Error()
				assert.Equal(t, planner.RecoveryFinish, result.ToolResult.Failure.Recovery.Action)
				assert.Contains(t, message, "settled by the registry at the execution deadline")
				assert.NotContains(t, message, "load current generation")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int64
			stream := &fakeStream{
				t:             t,
				requiredStart: "0",
				events: []*streaming.Event{{
					ID:        "1-0",
					EventName: toolregistry.ResultEventKey,
					Payload:   mustJSON(t, tc.terminal),
				}},
			}
			exec := newExecutor(t,
				fakeRegistryClient{
					toolUseID:         toolUseID,
					executionDeadline: time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond),
					calls:             &calls,
				},
				fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
				"todos.todos",
				fakeSpecs{spec: &tools.ToolSpec{
					Name:    "queue.update_items",
					Result:  tools.TypeSpec{},
					Payload: tools.TypeSpec{},
				}},
			)

			result, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
				RunID:      "run",
				SessionID:  "session",
				ToolCallID: "call",
			}, &agentsruntime.ToolCall{
				Name:    "queue.update_items",
				Payload: []byte(`{}`),
			})
			require.NoError(t, err)
			require.NotNil(t, result)
			tc.check(t, result)
			assert.Equal(t, int64(1), calls.Load(), "a late replay must not admit or retry another call")
		})
	}
}

// cancelAfterAdmissionClient cancels the caller's context once the registry
// has admitted the call, before the executor opens the result stream.
type cancelAfterAdmissionClient struct {
	fakeRegistryClient
	cancel context.CancelFunc
}

func (c cancelAfterAdmissionClient) CallTool(ctx context.Context, payload *genregistry.CallToolPayload) (*genregistry.CallToolResult, error) {
	result, err := c.fakeRegistryClient.CallTool(ctx, payload)
	c.cancel()
	return result, err
}

// TestExecutorCallerCancellationReturnsContextError keeps cancellation with
// the caller: once its context is canceled, the executor returns that context
// error and never reports a tool outcome of its own.
func TestExecutorCallerCancellationReturnsContextError(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-canceled"
	spec := fakeSpecs{spec: &tools.ToolSpec{
		Name:    "queue.update_items",
		Result:  tools.TypeSpec{},
		Payload: tools.TypeSpec{},
	}}
	call := &agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)}
	meta := &agentsruntime.ToolCallMeta{RunID: "run", SessionID: "session", ToolCallID: "call"}

	t.Run("after admission", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := &fakeStream{t: t, requiredStart: "0", keepOpen: true}
		exec := newExecutor(t,
			cancelAfterAdmissionClient{fakeRegistryClient: fakeRegistryClient{toolUseID: toolUseID}, cancel: cancel},
			fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
			"todos.todos",
			spec,
		)

		result, err := exec.Execute(ctx, meta, call)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, result)
	})

	t.Run("while waiting", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := &fakeStream{t: t, requiredStart: "0", keepOpen: true}
		exec := newExecutor(t,
			fakeRegistryClient{toolUseID: toolUseID},
			fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
			"todos.todos",
			spec,
		)
		time.AfterFunc(20*time.Millisecond, cancel)

		result, err := exec.Execute(ctx, meta, call)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, result)
	})
}

// TestExecutorKeepsReaderErrorWithCallerCancellation keeps both facts when the
// result reader fails for its own reason while the caller cancels: the caller
// gets its context error, and the span keeps the reader's error as evidence.
func TestExecutorKeepsReaderErrorWithCallerCancellation(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-reader-failed"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readerErr := errors.New("pulse stream: connection refused")
	tracer := &recordingTracer{}
	stream := &fakeStream{t: t, requiredStart: "0", onNewReader: func() error {
		cancel()
		return readerErr
	}}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		fakeSpecs{spec: &tools.ToolSpec{Name: "queue.update_items", Result: tools.TypeSpec{}, Payload: tools.TypeSpec{}}},
		WithTracer(tracer),
	)

	result, err := exec.Execute(ctx, &agentsruntime.ToolCallMeta{RunID: "run", SessionID: "session", ToolCallID: "call"},
		&agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)})
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
	require.Len(t, tracer.spans, 1)
	assert.Contains(t, tracer.spans[0].errs, readerErr, "the reader's own error stays on the span")
	assert.Contains(t, tracer.spans[0].errs, context.Canceled)
}

// TestExecutorCancellationWinsOverClosedSubscription cancels the caller as the
// result subscription ends. Both are ready to the wait loop at once, so the
// test repeats the call to cover either order: the caller always gets its
// context error, never a tool outcome.
func TestExecutorCancellationWinsOverClosedSubscription(t *testing.T) {
	t.Parallel()

	const toolUseID = "tooluse-closed-canceled"
	for range 50 {
		ctx, cancel := context.WithCancel(context.Background())
		stream := &fakeStream{t: t, requiredStart: "0", onNewReader: func() error {
			cancel()
			return nil
		}}
		exec := newExecutor(t,
			fakeRegistryClient{toolUseID: toolUseID},
			fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
			"todos.todos",
			fakeSpecs{spec: &tools.ToolSpec{Name: "queue.update_items", Result: tools.TypeSpec{}, Payload: tools.TypeSpec{}}},
		)
		result, err := exec.Execute(ctx, &agentsruntime.ToolCallMeta{RunID: "run", SessionID: "session", ToolCallID: "call"},
			&agentsruntime.ToolCall{Name: "queue.update_items", Payload: []byte(`{}`)})
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, result)
	}
}

func TestExecutorEmitsRegistrySpan(t *testing.T) {
	tracer := &recordingTracer{}
	const (
		toolUseID       = "tooluse-genai-123"
		resultEventName = toolregistry.ResultEventKey
	)
	specs := fakeSpecs{
		spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		},
	}
	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: resultEventName,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenA,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
				}),
			},
		},
	}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"todos.todos",
		specs,
		WithTracer(tracer),
	)

	res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "sess",
		TurnID:     "turn",
		ToolCallID: "toolcall-1",
	}, &agentsruntime.ToolCall{
		Name:    "queue.update_items",
		Payload: []byte(`{}`),
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	require.Len(t, tracer.spans, 1)
	assert.Equal(t, "toolregistry.execute", tracer.spans[0].name)
	attrs := attrsByKey(tracer.spans[0].attrs)
	assert.Equal(t, "queue.update_items", attrs[attribute.Key("toolregistry.tool")].AsString())
	assert.Equal(t, "todos.todos", attrs[attribute.Key("toolregistry.toolset")].AsString())
	assert.Equal(t, "toolcall-1", attrs[attribute.Key("toolregistry.tool_call_id")].AsString())
	_, hasConsumerGroup := attrs[attribute.Key("toolregistry.sink")]
	assert.False(t, hasConsumerGroup)
}

type captureSink struct {
	events []aistream.Event
}

type recordingTracer struct {
	spans []*recordingSpan
}

type recordingSpan struct {
	name  string
	attrs []attribute.KeyValue
	errs  []error
}

func (s *captureSink) Send(ctx context.Context, event aistream.Event) error {
	s.events = append(s.events, event)
	return nil
}

func (s *captureSink) Close(ctx context.Context) error {
	return nil
}

func TestExecutorAppliesStreamProfileToExactAdmissionOutputDelta(t *testing.T) {
	t.Parallel()

	const (
		toolUseID       = "tooluse-123"
		resultStreamID  = "result:" + toolUseID
		resultEventName = toolregistry.ResultEventKey
	)

	specs := fakeSpecs{
		spec: &tools.ToolSpec{
			Name:    "queue.update_items",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
		},
	}

	malformedDelta := toolregistry.NewToolOutputDeltaMessage(
		"ABC123",
		toolUseID,
		"stdout",
		"malformed\n",
	)
	staleDelta := toolregistry.NewToolOutputDeltaMessage(
		testRegistrationTokenB,
		toolUseID,
		"stdout",
		"stale\n",
	)
	delta := toolregistry.NewToolOutputDeltaMessage(
		testRegistrationTokenA,
		toolUseID,
		"stdout",
		"hi\n",
	)
	tests := []struct {
		name       string
		profile    aistream.StreamProfile
		wantDeltas int
	}{
		{
			name:       "enabled",
			profile:    aistream.RuntimeHostProfile(),
			wantDeltas: 1,
		},
		{
			name:    "disabled",
			profile: aistream.MetricsProfile(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			resultStream := &fakeStream{
				t:             t,
				requiredStart: "0",
				events: []*streaming.Event{
					{
						ID:        "1-0",
						EventName: toolregistry.OutputDeltaEventKey,
						Payload:   mustJSON(t, malformedDelta),
					},
					{
						ID:        "2-0",
						EventName: toolregistry.OutputDeltaEventKey,
						Payload:   mustJSON(t, staleDelta),
					},
					{
						ID:        "3-0",
						EventName: toolregistry.OutputDeltaEventKey,
						Payload:   mustJSON(t, delta),
					},
					{
						ID:        "4-0",
						EventName: resultEventName,
						Payload: mustJSON(t, toolregistry.ToolResultMessage{
							RegistrationToken: testRegistrationTokenA,
							ToolUseID:         toolUseID,
							Result:            json.RawMessage(`{}`),
						}),
					},
				},
			}
			sink := &captureSink{}
			exec := newExecutor(t,
				fakeRegistryClient{toolUseID: toolUseID},
				fakePulseClient{streamID: resultStreamID, stream: resultStream},
				"todos.todos",
				specs,
				WithStreamSink(sink, test.profile),
			)

			res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
				RunID:      "run",
				SessionID:  "sess",
				ToolCallID: "toolcall-1",
			}, &agentsruntime.ToolCall{
				Name:    "queue.update_items",
				Payload: []byte(`{}`),
			})
			require.NoError(t, err)
			require.NotNil(t, res)
			assert.Empty(t, resultStream.acked)
			require.Len(t, sink.events, test.wantDeltas)
			if test.wantDeltas == 0 {
				return
			}
			ev, ok := sink.events[0].(aistream.ToolOutputDelta)
			require.True(t, ok)
			assert.Equal(t, aistream.EventToolOutputDelta, ev.Type())
			assert.Equal(t, "run", ev.RunID())
			assert.Equal(t, "sess", ev.SessionID())
			assert.Equal(t, "toolcall-1", ev.Data.ToolCallID)
			assert.Equal(t, "stdout", ev.Data.Stream)
			assert.Equal(t, "hi\n", ev.Data.Delta)
		})
	}
}

func TestExecutorRestoresBoundsFromRegistryMessage(t *testing.T) {
	t.Parallel()

	const (
		toolUseID       = "tooluse-123"
		resultStreamID  = "result:" + toolUseID
		resultEventName = toolregistry.ResultEventKey
	)
	nextCursor := "cursor-2"

	specs := fakeSpecs{
		spec: &tools.ToolSpec{
			Name:    "catalog.lookup.list_records",
			Result:  tools.TypeSpec{},
			Payload: tools.TypeSpec{},
			Bounds: &tools.BoundsSpec{
				Paging: &tools.PagingSpec{
					CursorField:     "cursor",
					NextCursorField: "next_cursor",
				},
			},
		},
	}

	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: resultEventName,
				Payload: mustJSON(t, toolregistry.ToolResultMessage{
					RegistrationToken: testRegistrationTokenA,
					ToolUseID:         toolUseID,
					Result:            json.RawMessage(`{}`),
					Bounds: &agent.Bounds{
						Returned:       1,
						Truncated:      true,
						NextCursor:     &nextCursor,
						RefinementHint: "narrow by record category",
					},
				}),
			},
		},
	}
	pc := fakePulseClient{
		streamID: resultStreamID,
		stream:   stream,
	}

	exec := newExecutor(t,
		fakeRegistryClient{
			toolUseID: toolUseID,
		},
		pc,
		"atlas.read",
		specs,
	)

	res, err := exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:     "run",
		SessionID: "sess",
	}, &agentsruntime.ToolCall{
		Name:    "catalog.lookup.list_records",
		Payload: []byte(`{}`),
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	require.NotNil(t, res.ToolResult.Bounds)
	assert.Equal(t, 1, res.ToolResult.Bounds.Returned)
	assert.True(t, res.ToolResult.Bounds.Truncated)
	require.NotNil(t, res.ToolResult.Bounds.NextCursor)
	assert.Equal(t, nextCursor, *res.ToolResult.Bounds.NextCursor)
	assert.Equal(t, "narrow by record category", res.ToolResult.Bounds.RefinementHint)
}

func TestExecutorRejectsInvalidRegistryErrorResults(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-invalid"
		toolCallID = "toolcall-invalid"
	)
	cases := []struct {
		name string
		msg  toolregistry.ToolResultMessage
		want string
	}{
		{
			name: "error and bounds",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: toolregistry.NewToolResultErrorMessage(
					testRegistrationTokenA,
					toolUseID,
					"execution_failed",
					"failed",
				).Error,
				Bounds: &agent.Bounds{Returned: 1},
			},
			want: "error and bounds are both set",
		},
		{
			name: "error and result",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: toolregistry.NewToolResultErrorMessage(
					testRegistrationTokenA,
					toolUseID,
					"execution_failed",
					"failed",
				).Error,
				Result: json.RawMessage(`{"ok":true}`),
			},
			want: "error and result are both set",
		},
		{
			name: "error missing failure",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error:             &toolregistry.ToolError{},
			},
			want: "error is missing failure contract",
		},
		{
			name: "failure missing error chain",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: &toolregistry.ToolError{
					Code: "execution_failed",
					Failure: &planner.ToolFailure{
						Kind:     planner.FailureInternal,
						Recovery: planner.RecoveryDirective{Action: planner.RecoveryFinish},
					},
				},
			},
			want: "failure error is invalid",
		},
		{
			name: "failure unknown kind",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: &toolregistry.ToolError{
					Code: "execution_failed",
					Failure: &planner.ToolFailure{
						Kind:  "unknown",
						Error: planner.NewToolError("failed"),
						Recovery: planner.RecoveryDirective{
							Action: planner.RecoveryFinish,
						},
					},
				},
			},
			want: `unknown failure kind "unknown"`,
		},
		{
			name: "failure issues on replan",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: &toolregistry.ToolError{
					Code: "execution_failed",
					Failure: &planner.ToolFailure{
						Kind:  planner.FailureUnavailable,
						Error: planner.NewToolError("failed"),
						Recovery: planner.RecoveryDirective{
							Action: planner.RecoveryReplan,
							Issues: []*tools.FieldIssue{{
								Field:      "query",
								Constraint: "missing_field",
							}},
						},
					},
				},
			},
			want: `recovery "replan" cannot carry correction data`,
		},
		{
			name: "error and server data",
			msg: toolregistry.ToolResultMessage{
				RegistrationToken: testRegistrationTokenA,
				ToolUseID:         toolUseID,
				Error: toolregistry.NewToolResultErrorMessage(
					testRegistrationTokenA,
					toolUseID,
					"execution_failed",
					"failed",
				).Error,
				ServerData: []*toolregistry.ServerDataItem{{
					Kind: "test",
					Data: json.RawMessage(`{}`),
				}},
			},
			want: "error and server data are both set",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := executeRegistryResultMessage(t, toolUseID, toolCallID, tc.msg, &tools.ToolSpec{
				Name:    "catalog.lookup.list_records",
				Result:  tools.TypeSpec{},
				Payload: tools.TypeSpec{},
			})

			require.Error(t, err)
			assert.Nil(t, res)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "tool_call_id="+toolCallID)
			assert.Contains(t, err.Error(), "tool_use_id="+toolUseID)
		})
	}
}

func TestExecutorResultDecodeFailureReturnsModelVisibleErrorWithoutBounds(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-decode"
		toolCallID = "toolcall-decode"
	)
	nextCursor := "cursor-2"
	spec := &tools.ToolSpec{
		Name: "catalog.lookup.list_records",
		Result: tools.TypeSpec{
			Codec: tools.JSONCodec[any]{
				FromJSON: func(data []byte) (any, error) {
					return nil, errors.New("invalid enum value \"retired\"")
				},
			},
		},
		Payload: tools.TypeSpec{},
		Bounds: &tools.BoundsSpec{
			Paging: &tools.PagingSpec{
				CursorField:     "cursor",
				NextCursorField: "next_cursor",
			},
		},
	}

	res, err := executeRegistryResultMessage(t, toolUseID, toolCallID, toolregistry.ToolResultMessage{
		RegistrationToken: testRegistrationTokenA,
		ToolUseID:         toolUseID,
		Result:            json.RawMessage(`{"status":"retired"}`),
		Bounds: &agent.Bounds{
			Returned:   1,
			Truncated:  true,
			NextCursor: &nextCursor,
		},
		ServerData: []*toolregistry.ServerDataItem{{
			Kind:     "catalog.records",
			Audience: "internal",
			Data:     json.RawMessage(`{"count":1}`),
		}},
	}, spec)

	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	assert.Nil(t, res.ToolResult.Bounds)
	assert.Nil(t, res.ToolResult.ServerData)
	require.NotNil(t, res.ToolResult.Failure)
	assert.Contains(t, res.ToolResult.Failure.Error.Error(), "invalid enum value \"retired\"")
	assert.Equal(t, planner.FailureMalformedResult, res.ToolResult.Failure.Kind)
	assert.Equal(t, planner.RecoveryFinish, res.ToolResult.Failure.Recovery.Action)
}

func TestExecutorInvalidServerDataFailsWholeResult(t *testing.T) {
	t.Parallel()

	const (
		toolUseID  = "tooluse-invalid-server-data"
		toolCallID = "toolcall-invalid-server-data"
	)
	spec := &tools.ToolSpec{
		Name: "catalog.lookup.get_chart",
		Result: tools.TypeSpec{
			Codec: tools.JSONCodec[any]{
				FromJSON: func(data []byte) (any, error) {
					var result map[string]any
					err := json.Unmarshal(data, &result)
					return result, err
				},
			},
		},
		CanonicalizeServerData: func(rawjson.Message) (rawjson.Message, error) {
			return nil, errors.New("diagram server data is invalid")
		},
	}

	res, err := executeRegistryResultMessage(t, toolUseID, toolCallID, toolregistry.ToolResultMessage{
		RegistrationToken: testRegistrationTokenA,
		ToolUseID:         toolUseID,
		Result:            json.RawMessage(`{"status":"ready"}`),
		Bounds: &agent.Bounds{
			Returned: 1,
		},
		ServerData: []*toolregistry.ServerDataItem{{
			Kind:     "catalog.chart",
			Audience: "timeline",
			Data:     json.RawMessage(`{"legacy":true}`),
		}},
	}, spec)

	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.ToolResult)
	assert.Nil(t, res.ToolResult.Result)
	assert.Nil(t, res.ToolResult.Bounds)
	assert.Nil(t, res.ToolResult.ServerData)
	require.NotNil(t, res.ToolResult.Failure)
	assert.Equal(t, planner.FailureMalformedResult, res.ToolResult.Failure.Kind)
	assert.Equal(t, planner.RecoveryFinish, res.ToolResult.Failure.Recovery.Action)
	assert.ErrorContains(t, res.ToolResult.Failure.Error, "diagram server data is invalid")
}

func TestValidateServerDataEnforcesGeneratedContract(t *testing.T) {
	t.Parallel()

	type sidecar struct {
		Value string `json:"value"`
	}
	codec := tools.JSONCodec[any]{
		FromJSON: func(data []byte) (any, error) {
			var result sidecar
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&result); err != nil {
				return nil, err
			}
			if result.Value == "" {
				return nil, errors.New("value is required")
			}
			return result, nil
		},
		ToJSON: json.Marshal,
	}
	canonicalize := func(data rawjson.Message) (rawjson.Message, error) {
		return toolserverdata.Canonicalize(
			data,
			func(kind, audience string, data rawjson.Message) (string, rawjson.Message, error) {
				if kind != "catalog.chart" {
					return "", nil, fmt.Errorf("server data kind %q is not declared by tool", kind)
				}
				if audience != string(tools.AudienceTimeline) {
					return "", nil, fmt.Errorf(
						"server data kind %q has audience %q, expected %q",
						kind,
						audience,
						tools.AudienceTimeline,
					)
				}
				value, err := codec.FromJSON(data)
				if err != nil {
					return "", nil, err
				}
				canonical, err := codec.ToJSON(value)
				if err != nil {
					return "", nil, err
				}
				return string(tools.AudienceTimeline), rawjson.Message(canonical), nil
			},
		)
	}
	apply := func(items []*toolregistry.ServerDataItem) (rawjson.Message, error) {
		data, err := toolregistry.EncodeServerData(items)
		if err != nil {
			return nil, err
		}
		return toolserverdata.Apply(canonicalize, rawjson.Message(data))
	}

	raw, err := apply([]*toolregistry.ServerDataItem{{
		Kind:     "catalog.chart",
		Audience: string(tools.AudienceTimeline),
		Data:     json.RawMessage(`{ "value": "ready" }`),
	}})
	require.NoError(t, err)
	assert.JSONEq(t, `[{"kind":"catalog.chart","audience":"timeline","data":{"value":"ready"}}]`, string(raw))

	tests := []struct {
		name  string
		items []*toolregistry.ServerDataItem
		want  string
	}{
		{
			name: "unknown kind",
			items: []*toolregistry.ServerDataItem{{
				Kind:     "catalog.unknown",
				Audience: "timeline",
				Data:     json.RawMessage(`{"value":"ready"}`),
			}},
			want: "is not declared",
		},
		{
			name: "wrong audience",
			items: []*toolregistry.ServerDataItem{{
				Kind:     "catalog.chart",
				Audience: "internal",
				Data:     json.RawMessage(`{"value":"ready"}`),
			}},
			want: `audience "internal", expected "timeline"`,
		},
		{
			name: "unknown field",
			items: []*toolregistry.ServerDataItem{{
				Kind:     "catalog.chart",
				Audience: "timeline",
				Data:     json.RawMessage(`{"value":"ready","legacy":true}`),
			}},
			want: `unknown field "legacy"`,
		},
		{
			name: "duplicate kind",
			items: []*toolregistry.ServerDataItem{
				{
					Kind:     "catalog.chart",
					Audience: "timeline",
					Data:     json.RawMessage(`{"value":"ready"}`),
				},
				{
					Kind:     "catalog.chart",
					Audience: "timeline",
					Data:     json.RawMessage(`{"value":"ready"}`),
				},
			},
			want: "appears more than once",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := apply(test.items)
			require.Error(t, err)
			assert.ErrorContains(t, err, test.want)
		})
	}
}

type fakeRegistryClient struct {
	toolUseID         string
	registrationToken string
	executionDeadline time.Time
	resultStreamTTL   time.Duration
	// resultStreamExpiresAt, when set, replaces the TTL-derived expiration.
	resultStreamExpiresAt time.Time
	err                   error
	callDeadline          *time.Time
	calls                 *atomic.Int64
	retryExpectedToken    *string
	meta                  *genregistry.ToolCallMeta
	toolset               *string
}

func (c fakeRegistryClient) CallTool(ctx context.Context, payload *genregistry.CallToolPayload) (*genregistry.CallToolResult, error) {
	if c.callDeadline != nil {
		*c.callDeadline, _ = ctx.Deadline()
	}
	if c.calls != nil {
		c.calls.Add(1)
	}
	if c.meta != nil {
		*c.meta = *payload.Meta
	}
	if c.toolset != nil {
		*c.toolset = payload.Toolset
	}
	if c.err != nil {
		return nil, c.err
	}
	registrationToken := c.registrationToken
	if registrationToken == "" {
		registrationToken = testRegistrationTokenA
	}
	executionDeadline := c.executionDeadline
	if executionDeadline.IsZero() {
		executionDeadline = testResultStreamExpiration(toolregistry.MaxToolCallWait)
	}
	resultStreamTTL := c.resultStreamTTL
	if resultStreamTTL == 0 {
		resultStreamTTL = toolregistry.DefaultResultStreamTTL
	}
	expiresAt := c.resultStreamExpiresAt
	if expiresAt.IsZero() {
		expiresAt = testResultStreamExpiration(resultStreamTTL)
	}
	return &genregistry.CallToolResult{
		ToolUseID:             c.toolUseID,
		RegistrationToken:     registrationToken,
		ExecutionDeadline:     executionDeadline.Format(time.RFC3339Nano),
		ResultStreamExpiresAt: expiresAt.Format(time.RFC3339Nano),
	}, nil
}

func (c fakeRegistryClient) RetryTool(_ context.Context, payload *genregistry.RetryToolPayload) (*genregistry.CallToolResult, error) {
	if c.calls != nil {
		c.calls.Add(1)
	}
	if c.retryExpectedToken != nil {
		*c.retryExpectedToken = payload.ExpectedRegistrationToken
	}
	if c.meta != nil {
		*c.meta = *payload.Meta
	}
	if c.err != nil {
		return nil, c.err
	}
	resultStreamTTL := c.resultStreamTTL
	if resultStreamTTL == 0 {
		resultStreamTTL = toolregistry.DefaultResultStreamTTL
	}
	executionDeadline := c.executionDeadline
	if executionDeadline.IsZero() {
		executionDeadline = testResultStreamExpiration(toolregistry.MaxToolCallWait)
	}
	return &genregistry.CallToolResult{
		ToolUseID:             c.toolUseID,
		RegistrationToken:     payload.ExpectedRegistrationToken,
		ExecutionDeadline:     executionDeadline.Format(time.RFC3339Nano),
		ResultStreamExpiresAt: testResultStreamExpiration(resultStreamTTL).Format(time.RFC3339Nano),
	}, nil
}

func testResultStreamExpiration(retention time.Duration) time.Time {
	return time.Now().UTC().Truncate(time.Minute).Add(retention)
}

type fakeSpecs struct {
	spec *tools.ToolSpec
}

func (s fakeSpecs) Spec(name tools.Ident) (*tools.ToolSpec, bool) {
	if s.spec == nil {
		return nil, false
	}
	if s.spec.Name != name {
		return nil, false
	}
	return s.spec, true
}

type fakePulseClient struct {
	streamID string
	stream   pulse.Stream
	// expiresAt, when set, is the stream deadline the executor must request.
	expiresAt time.Time
}

func (c fakePulseClient) Stream(name string, opts ...streamopts.Stream) (pulse.Stream, error) {
	if name != c.streamID {
		return nil, assert.AnError
	}
	parsed := streamopts.ParseStreamOptions(opts...)
	assert.True(c.stream.(*fakeStream).t, parsed.DeadlineSet)
	assert.True(c.stream.(*fakeStream).t, parsed.MaxLenSet)
	assert.Equal(c.stream.(*fakeStream).t, toolregistry.ResultStreamMaxLen, parsed.MaxLen)
	assert.False(c.stream.(*fakeStream).t, parsed.Unbounded)
	expected := c.expiresAt
	if expected.IsZero() {
		expected = testResultStreamExpiration(toolregistry.DefaultResultStreamTTL)
	}
	assert.WithinDuration(c.stream.(*fakeStream).t, expected, parsed.Deadline, time.Second)
	return c.stream, nil
}

func (c fakePulseClient) Close(ctx context.Context) error {
	return nil
}

type fakeStream struct {
	t             *testing.T
	requiredStart string
	events        []*streaming.Event
	acked         []*streaming.Event
	destroyed     bool
	keepOpen      bool
	// readDeadline records the context deadline of the last reader; mu guards it
	// because concurrent waiters open readers in parallel.
	mu           sync.Mutex
	readDeadline time.Time
	// onNewReader, when set, runs once the reader context is checked; a
	// non-nil error fails reader creation for the reader's own reason.
	onNewReader func() error
}

func (s *fakeStream) Add(ctx context.Context, event string, payload []byte) (string, error) {
	return "", assert.AnError
}

func (s *fakeStream) AddOnce(
	ctx context.Context,
	idempotencyKey, event string,
	payload []byte,
) (string, error) {
	return "", assert.AnError
}

func (s *fakeStream) Snapshot(context.Context) ([]pulse.SnapshotEvent, error) {
	return nil, nil
}

func (s *fakeStream) Open(context.Context) error {
	s.t.Helper()
	s.t.Error("executor must not establish registry-owned result streams")
	return assert.AnError
}

func (s *fakeStream) NewSink(ctx context.Context, name string, opts ...streamopts.Sink) (pulse.Sink, error) {
	o := streamopts.ParseSinkOptions(opts...)
	assert.Equal(s.t, s.requiredStart, o.LastEventID)
	return &fakeSink{events: s.events, acked: &s.acked}, nil
}

// NewReader fails on a done context, as a Pulse reader does when it loads the
// stream's current generation.
func (s *fakeStream) NewReader(ctx context.Context, opts ...streamopts.Reader) (pulse.Reader, error) {
	o := streamopts.ParseReaderOptions(opts...)
	assert.Equal(s.t, s.requiredStart, o.LastEventID)
	s.mu.Lock()
	s.readDeadline, _ = ctx.Deadline()
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("pulse stream: load current generation: %w", err)
	}
	if s.onNewReader != nil {
		if err := s.onNewReader(); err != nil {
			return nil, err
		}
	}
	return &fakeReader{events: s.events, keepOpen: s.keepOpen}, nil
}

// lastReadDeadline returns the context deadline of the last reader.
func (s *fakeStream) lastReadDeadline() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readDeadline
}

func (s *fakeStream) EnsureGroup(context.Context, string) error { return nil }

func (s *fakeStream) Destroy(ctx context.Context) error {
	s.destroyed = true
	return nil
}

type fakeSink struct {
	events []*streaming.Event
	acked  *[]*streaming.Event
}

type fakeReader struct {
	events   []*streaming.Event
	keepOpen bool
}

func (r *fakeReader) Subscribe() <-chan *streaming.Event {
	ch := make(chan *streaming.Event, len(r.events))
	for _, event := range r.events {
		ch <- event
	}
	if !r.keepOpen {
		close(ch)
	}
	return ch
}

func (r *fakeReader) Close() {}

func (s *fakeSink) Subscribe() <-chan *streaming.Event {
	ch := make(chan *streaming.Event, len(s.events))
	for _, ev := range s.events {
		ch <- ev
	}
	close(ch)
	return ch
}

func (s *fakeSink) Ack(ctx context.Context, ev *streaming.Event) error {
	*s.acked = append(*s.acked, ev)
	return nil
}

func (s *fakeSink) Close(ctx context.Context) error { return nil }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func executeRegistryResultMessage(
	t *testing.T,
	toolUseID string,
	toolCallID string,
	msg toolregistry.ToolResultMessage,
	spec *tools.ToolSpec,
) (*agentsruntime.ToolExecutionResult, error) {
	t.Helper()

	stream := &fakeStream{
		t:             t,
		requiredStart: "0",
		events: []*streaming.Event{
			{
				ID:        "1-0",
				EventName: toolregistry.ResultEventKey,
				Payload:   mustJSON(t, msg),
			},
		},
	}
	exec := newExecutor(t,
		fakeRegistryClient{toolUseID: toolUseID},
		fakePulseClient{streamID: toolregistry.ResultStreamID(toolUseID), stream: stream},
		"atlas.read",
		fakeSpecs{spec: spec},
	)
	return exec.Execute(context.Background(), &agentsruntime.ToolCallMeta{
		RunID:      "run",
		SessionID:  "sess",
		ToolCallID: toolCallID,
	}, &agentsruntime.ToolCall{
		Name:    spec.Name,
		Payload: []byte(`{}`),
	})
}

func (t *recordingTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, telemetry.Span) {
	cfg := trace.NewSpanStartConfig(opts...)
	span := &recordingSpan{
		name:  name,
		attrs: cfg.Attributes(),
	}
	t.spans = append(t.spans, span)
	return ctx, span
}

func (t *recordingTracer) Span(context.Context) telemetry.Span {
	if len(t.spans) == 0 {
		return &recordingSpan{}
	}
	return t.spans[len(t.spans)-1]
}

func (s *recordingSpan) End(...trace.SpanEndOption) {}

func (s *recordingSpan) AddEvent(string, ...any) {}

func (s *recordingSpan) SetAttributes(attrs ...attribute.KeyValue) {
	s.attrs = append(s.attrs, attrs...)
}

func (s *recordingSpan) SetStatus(codes.Code, string) {}

func (s *recordingSpan) RecordError(err error, _ ...trace.EventOption) {
	s.errs = append(s.errs, err)
}

func attrsByKey(attrs []attribute.KeyValue) map[attribute.Key]attribute.Value {
	out := make(map[attribute.Key]attribute.Value, len(attrs))
	for _, attr := range attrs {
		out[attr.Key] = attr.Value
	}
	return out
}
