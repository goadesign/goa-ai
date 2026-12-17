// Selected-operation failures retain the former stored event and engine error.
// Only their exact producer may omit duplicate diagnostic text during transport.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/proto"

	pulsec "goa.design/goa-ai/features/stream/pulse/clients/pulse"
	mockpulse "goa.design/goa-ai/features/stream/pulse/clients/pulse/mocks"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/api"
	engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/temporalerrors"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/toolerrors"
	"goa.design/goa-ai/runtime/toolregistry"
	"goa.design/pulse/streaming"
	streamopts "goa.design/pulse/streaming/options"
)

func TestSelectedOperationFailurePreservesOriginalEventAndEngineError(t *testing.T) {
	cause := toolerrors.NewWithCause("selected failure: é\n\"quoted\"", toolerrors.New("inner cause"))
	selected := &selectedOperationError{cause: cause}
	// unknown carries outcome evidence. Only the direct terminal command may act
	// on it, so wrapped and joined copies keep the shared classification.
	unknown := &selectedOperationError{cause: cause, outcomeUnknown: true}
	previous := fmt.Errorf("registered tool failed: %w", cause)
	// sibling is an independent failure carrier the shared lookup must reach.
	sibling := terminalFailure{failure: &run.Failure{Message: "Sibling failure.", Kind: "sibling", Code: "sibling_code"}}
	assert.Equal(t, previous.Error(), selected.Error())
	assert.Same(t, cause, errors.Unwrap(selected))
	assert.ErrorIs(t, selected, cause.Cause) //nolint:testifylint // Failure conversion compares constructed errors independently of this cause-chain assertion.
	failureCodec := temporal.GetDefaultFailureConverter()
	assert.True(t, proto.Equal(failureCodec.ErrorToFailure(temporalerrors.Wrap(previous)), failureCodec.ErrorToFailure(temporalerrors.Wrap(selected))))
	for _, test := range []struct {
		name     string
		actual   error
		previous error
		derived  bool
	}{
		{"direct", selected, previous, true},
		{"wrapped", fmt.Errorf("outer context: %w", selected), fmt.Errorf("outer context: %w", previous), false},
		{"joined", errors.Join(selected, errors.New("cleanup failed")), errors.Join(previous, errors.New("cleanup failed")), false},
		{"independent", errors.New("independent failure"), errors.New("independent failure"), false},
		{"wrapped unknown outcome", fmt.Errorf("outer context: %w", unknown), fmt.Errorf("outer context: %w", previous), false},
		{"joined unknown outcome", errors.Join(unknown, errors.New("cleanup failed")), errors.Join(previous, errors.New("cleanup failed")), false},
		{"joined with a sibling failure", errors.Join(selected, sibling), errors.Join(previous, sibling), false},
		{"joined unknown outcome with a sibling failure", errors.Join(unknown, sibling), errors.Join(previous, sibling), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorServiceTool(&genrunidentity.ServiceToolSubject{Registry: "registry", Tool: "records.read"})}
			input := &RunInput{RunID: "selected-run", Subject: subject, SessionID: "session"}
			output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureUnavailable, Error: cause, Recovery: planner.RecoveryDirective{Action: planner.RecoveryReplan}}}}
			metadata := recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000}
			selectedResult, resultErr := operationResultFromRunOutput(output)
			require.NoError(t, resultErr)
			command, err := buildRunTerminalCommand(input, "turn", runStatusFailed, test.actual, selectedResult, metadata)
			require.NoError(t, err)
			assert.Equal(t, test.derived, command.FailureFromOperation)
			labels := map[string]string{"caller": "saved-owner"}
			stored, event, err := runTerminalStorageCommand(command, session.RunMeta{Labels: labels})
			require.NoError(t, err)
			expected := hooks.NewRunCompletedEvent(input.RunID, subject, input.SessionID, runStatusFailed, run.PhaseFailed, labels, test.previous, nil)
			record, err := prepareHookRecordInputWithMetadata(expected, "turn", metadata)
			require.NoError(t, err)
			assert.Equal(t, []byte(record.Payload), []byte(stored.Record.Payload))
			assert.Equal(t, hooks.RunFailureFromError(test.previous), event.Failure)
			assert.Equal(t, labels, event.Labels)
			value, ok := stored.OperationResult.Outcome.AsFailure()
			require.True(t, ok)
			assert.Equal(t, cause.Message, value.Message)
		})
	}
}

func TestSelectedOperationFailureRejectsContradictoryCommandBeforeWrite(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*api.RunTerminalCommand)
	}{
		{"missing result", func(c *api.RunTerminalCommand) { c.OperationResult = nil }},
		{"malformed result", func(c *api.RunTerminalCommand) { c.OperationResult = []byte(`{}`) }},
		{"independent diagnostic", func(c *api.RunTerminalCommand) {
			c.Record.Payload = []byte(`{"status":"failed","phase":"failed","failure":{"message":"Something went wrong.","debug_message":"independent failure","kind":"internal","retryable":true}}`)
		}},
		{"successful lifecycle", func(c *api.RunTerminalCommand) { c.Record.Payload = []byte(`{"status":"success","phase":"completed"}`) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := newTestStore()
			subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("test.agent")}
			admitRunForTest(t, base, session.RunMeta{Subject: subject, RunID: "terminal-run", Status: session.RunStatusRunning})
			store := &terminalActivityFaultStore{Store: base}
			runtime := New(store)
			cause := toolerrors.New("selected failure")
			output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureUnavailable, Error: cause, Recovery: planner.RecoveryDirective{Action: planner.RecoveryReplan}}}}
			selectedResult, resultErr := operationResultFromRunOutput(output)
			require.NoError(t, resultErr)
			command, err := buildRunTerminalCommand(&RunInput{RunID: "terminal-run", Subject: subject}, "", runStatusFailed, &selectedOperationError{cause: cause}, selectedResult, recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000})
			require.NoError(t, err)
			test.change(command)
			_, err = runtime.completeRun(t.Context(), command)
			require.Error(t, err)
			assert.Empty(t, store.terminalRecords)
		})
	}
}

func TestSelectedOperationFailureRejectsAnotherSelectedMessage(t *testing.T) {
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("test.agent")}
	output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureUnavailable, Error: toolerrors.New("another message"), Recovery: planner.RecoveryDirective{Action: planner.RecoveryReplan}}}}
	selectedResult, resultErr := operationResultFromRunOutput(output)
	require.NoError(t, resultErr)
	_, err := buildRunTerminalCommand(&RunInput{RunID: "terminal-run", Subject: subject}, "", runStatusFailed, &selectedOperationError{cause: toolerrors.New("original message")}, selectedResult, recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000})
	require.ErrorContains(t, err, "does not match its frozen result")
}

func TestIndependentTerminalFailureRetainsExistingMessageLimits(t *testing.T) {
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("test.agent")}
	input := &RunInput{RunID: "terminal-run", Subject: subject}
	metadata := recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000}
	_, err := buildRunTerminalCommand(input, "", runStatusFailed, errors.New(strings.Repeat("x", workflowcodec.MaxRecordPayloadBytes)), nil, metadata)
	require.Error(t, err)
	cause := toolerrors.New(strings.Repeat("x", 600_000))
	output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureUnavailable, Error: cause, Recovery: planner.RecoveryDirective{Action: planner.RecoveryReplan}}}}
	for _, independent := range []error{
		errors.New(strings.Repeat("y", 600_000)),
		fmt.Errorf("independent context: %w", &selectedOperationError{cause: cause}),
		errors.Join(&selectedOperationError{cause: cause}, errors.New("cleanup failed")),
	} {
		selectedResult, resultErr := operationResultFromRunOutput(output)
		require.NoError(t, resultErr)
		command, err := buildRunTerminalCommand(input, "", runStatusFailed, independent, selectedResult, metadata)
		require.NoError(t, err)
		assert.False(t, command.FailureFromOperation)
		_, err = workflowcodec.NewDataConverter().ToPayload(&api.StorageActivityCommand{Terminal: command})
		require.ErrorContains(t, err, "maximum aggregate size")
	}
}

// TestSelectedOutcomeUnknownKeepsCompleteNonRetryableFailure sends a selected
// failure whose effect may have occurred through the existing complete-record
// path: storage keeps the workflow's non-retryable failure as transported, and
// the full cause stays retrievable from the operation result saved with it.
func TestSelectedOutcomeUnknownKeepsCompleteNonRetryableFailure(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause *toolerrors.ToolError
	}{
		{"ordinary cause", toolerrors.New("outcome_unknown: tool execution outcome is unknown; the effect may have occurred")},
		{"cause at the message limit", toolerrors.New(strings.Repeat("x", 600_000))},
	} {
		t.Run(test.name, func(t *testing.T) {
			subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorServiceTool(&genrunidentity.ServiceToolSubject{Registry: "registry", Tool: "records.write"})}
			input := &RunInput{RunID: "unknown-run", Subject: subject, SessionID: "session"}
			output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureInternal, Error: test.cause, Recovery: planner.RecoveryDirective{Action: planner.RecoveryFinish}}}}
			metadata := recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000}
			selectedResult, err := operationResultFromRunOutput(output)
			require.NoError(t, err)

			command, err := buildRunTerminalCommand(input, "turn", runStatusFailed, &selectedOperationError{cause: test.cause, outcomeUnknown: true}, selectedResult, metadata)
			require.NoError(t, err)
			assert.False(t, command.FailureFromOperation)
			_, err = workflowcodec.NewDataConverter().ToPayload(&api.StorageActivityCommand{Terminal: command})
			require.NoError(t, err, "the full cause travels once, in the operation result")

			stored, event, err := runTerminalStorageCommand(command, session.RunMeta{})
			require.NoError(t, err)
			want := &run.Failure{
				Message:      hooks.PublicErrorOutcomeUnknown,
				DebugMessage: outcomeUnknownDebugMessage,
				Kind:         hooks.ErrorKindInternal,
				Code:         toolregistry.ToolErrorCodeOutcomeUnknown,
				Retryable:    false,
			}
			assert.Equal(t, want, event.Failure)
			var record struct {
				Failure *run.Failure `json:"failure"`
			}
			require.NoError(t, json.Unmarshal(stored.Record.Payload, &record))
			assert.Equal(t, want, record.Failure, "the saved record carries the same existing failure fields")
			saved, ok := stored.OperationResult.Outcome.AsFailure()
			require.True(t, ok)
			assert.Equal(t, test.cause.Message, saved.Message, "the complete diagnostic stays retrievable")
		})
	}
}

// TestSelectedOutcomeUnknownStillMatchesItsFrozenResult keeps the exact-match
// check before transport for the outcome-unknown path.
func TestSelectedOutcomeUnknownStillMatchesItsFrozenResult(t *testing.T) {
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("test.agent")}
	output := &api.RunOutput{FinalToolResult: &api.ToolEvent{Failure: &planner.ToolFailure{Kind: planner.FailureInternal, Error: toolerrors.New("another message"), Recovery: planner.RecoveryDirective{Action: planner.RecoveryFinish}}}}
	selectedResult, err := operationResultFromRunOutput(output)
	require.NoError(t, err)
	_, err = buildRunTerminalCommand(&RunInput{RunID: "terminal-run", Subject: subject}, "", runStatusFailed, &selectedOperationError{cause: toolerrors.New("original message"), outcomeUnknown: true}, selectedResult, recordDispatchMetadata{EventKey: "terminal-event", TimestampMS: 1_700_000_000_000})
	require.ErrorContains(t, err, "does not match its frozen result")
}

// TestToolOutputOutcomeEvidenceDecodesStrictly proves the activity result stays
// readable: a result without the flag decodes as before, an unset flag is not
// encoded, and a set flag round-trips.
func TestToolOutputOutcomeEvidenceDecodesStrictly(t *testing.T) {
	codec := workflowcodec.NewDataConverter()
	failure := &planner.ToolFailure{Kind: planner.FailureInternal, Error: toolerrors.New("failed"), Recovery: planner.RecoveryDirective{Action: planner.RecoveryFinish}}

	unset, err := codec.ToPayload(&api.ToolOutput{Failure: failure})
	require.NoError(t, err)
	assert.NotContains(t, string(unset.GetData()), "OutcomeUnknown", "an unset flag must not reach older decoders")
	var older api.ToolOutput
	require.NoError(t, codec.FromPayload(unset, &older))
	assert.False(t, older.OutcomeUnknown)

	set, err := codec.ToPayload(&api.ToolOutput{Failure: failure, OutcomeUnknown: true})
	require.NoError(t, err)
	var decoded api.ToolOutput
	require.NoError(t, codec.FromPayload(set, &decoded))
	assert.True(t, decoded.OutcomeUnknown)
}

// TestSelectedOutcomeUnknownTravelsFromRegistryToStoredRun runs one registered
// operation through the real registry transport, activity, workflow and
// storage. Both producers of an exact unknown outcome, the registry's
// settlement and the executor's own conservative result, reach the stored run
// as a non-retryable failure; other registry codes keep the shared
// classification.
func TestSelectedOutcomeUnknownTravelsFromRegistryToStoredRun(t *testing.T) {
	for _, test := range []struct {
		name      string
		admission error
		terminal  *toolregistry.ToolResultMessage
		unknown   bool
		// diagnostic is the cause the saved operation result keeps.
		diagnostic string
	}{
		{name: "registry settlement", terminal: new(toolregistry.NewToolResultErrorMessage("", "result-use", toolregistry.ToolErrorCodeOutcomeUnknown, "tool execution outcome is unknown")), unknown: true, diagnostic: "tool execution outcome is unknown"},
		{name: "executor result", admission: errors.New("connection reset by peer"), unknown: true, diagnostic: "connection reset by peer"},
		{name: "known timeout", terminal: new(toolregistry.NewToolResultErrorMessage("", "result-use", "timeout", "tool execution timed out"))},
		{name: "stale registration", terminal: new(toolregistry.NewToolResultErrorMessage("", "result-use", toolregistry.ToolErrorCodeStaleRegistration, "registration changed"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolved, invocation := textOnlyOperationFixture(false)
			store := &terminalActivityFaultStore{Store: newTestStore()}
			rt := New(store, WithEngine(engineinmem.New()), WithToolWorkflowQueue("worker"))
			client := &genregistry.Client{CallResolvedToolEndpoint: func(context.Context, any) (any, error) {
				if test.admission != nil {
					return nil, test.admission
				}
				now := time.Now().Truncate(time.Millisecond)
				return &genregistry.CallToolResult{ToolUseID: "result-use", RegistrationToken: resolved.RegistrationToken, ExecutionDeadline: now.Add(toolregistry.MaxToolCallWait).Format(time.RFC3339Nano), ResultStreamExpiresAt: now.Add(toolregistry.DefaultResultStreamTTL).Format(time.RFC3339Nano)}, nil
			}}
			pulse := mockpulse.NewClient(t)
			if test.terminal != nil {
				test.terminal.RegistrationToken = resolved.RegistrationToken
				payload, err := json.Marshal(test.terminal)
				require.NoError(t, err)
				pulse.SetStream(func(string, ...streamopts.Stream) (pulsec.Stream, error) {
					stream := mockpulse.NewStream(t)
					stream.SetNewReader(func(context.Context, ...streamopts.Reader) (pulsec.Reader, error) {
						reader := mockpulse.NewReader(t)
						events := make(chan *streaming.Event, 1)
						events <- &streaming.Event{ID: "1-0", EventName: toolregistry.ResultEventKey, Payload: payload}
						reader.SetSubscribe(func() <-chan *streaming.Event { return events })
						reader.SetClose(func() {})
						return reader, nil
					})
					return stream, nil
				})
			}
			require.NoError(t, rt.RegisterRegistry("registry", client, pulse))
			require.NoError(t, rt.RegisterToolWorkflow(t.Context()))
			handle, err := rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
			require.NoError(t, err)
			_, err = handle.Wait(t.Context())
			require.Error(t, err)

			page, err := store.ListRunRecords(t.Context(), "service-root", "", 100)
			require.NoError(t, err)
			var completed *hooks.RunCompletedEvent
			for _, record := range page.Events {
				event, err := hooks.DecodeRunlogEvent(record)
				require.NoError(t, err)
				if event, ok := event.(*hooks.RunCompletedEvent); ok {
					completed = event
				}
			}
			require.NotNil(t, completed)
			require.NotNil(t, completed.Failure)
			require.Len(t, store.terminalResults, 1)
			saved, ok := store.terminalResults[0].Outcome.AsFailure()
			require.True(t, ok)
			if !test.unknown {
				assert.Empty(t, completed.Failure.Code)
				assert.Equal(t, hooks.RunFailureFromError(fmt.Errorf("registered tool failed: %w", toolerrors.New(saved.Message))), completed.Failure)
				return
			}
			assert.Equal(t, &run.Failure{
				Message:      hooks.PublicErrorOutcomeUnknown,
				DebugMessage: outcomeUnknownDebugMessage,
				Kind:         hooks.ErrorKindInternal,
				Code:         toolregistry.ToolErrorCodeOutcomeUnknown,
			}, completed.Failure)
			assert.Contains(t, saved.Message, test.diagnostic, "the full diagnostic stays in the saved operation result")
		})
	}
}
