package runtime

// These tests follow local model-request rejections through real tool and
// planner activities. A rejected request must end work rather than become a
// tool failure that asks the planner for another answer.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/temporalerrors"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
)

type requestMessageError struct {
	cause   error
	failure *run.Failure
}

func TestRequestValidationToolFailureStopsWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inline bool
		cause  error
	}{
		{"queued validation", false, model.NewRequestValidationError(errors.New("lookup model request rejected locally"))},
		{"inline validation", true, model.NewRequestValidationError(errors.New("lookup model request rejected locally"))},
		{"queued byte capacity", false, model.ErrRequestByteCapacity},
		{"inline byte capacity", true, fmt.Errorf("lookup request: %w", model.ErrRequestByteCapacity)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := New(newTestStore(), WithLogger(telemetry.NoopLogger{}))
			spec := newAnyJSONSpec("catalog.lookup")
			var starts, resumes, executions int
			cause := tc.cause
			require.NoError(t, rt.RegisterToolset(ToolsetRegistration{
				Name: "catalog", Inline: tc.inline, Specs: []tools.ToolSpec{spec},
				Execute: func(context.Context, *ToolCall) (*ToolExecutionResult, error) {
					executions++
					return nil, cause
				},
			}))
			require.NoError(t, rt.RegisterAgent(t.Context(), AgentRegistration{
				Definition: NewAgentDefinition(
					AgentRoute{ID: "service.agent", WorkflowName: "service.workflow", DefaultTaskQueue: "queue"},
					[]tools.ToolSpec{spec}, nil, nil, []tools.Ident{spec.Name}, nil,
					nil),
				WorkflowHandler: func(wfCtx engine.WorkflowContext, input *RunInput) (*RunOutput, error) {
					return rt.ExecuteWorkflow(wfCtx, input)
				},
				Planner: &stubPlanner{
					start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
						starts++
						return &planner.PlanResult{ToolCalls: []planner.ToolRequest{{Name: spec.Name, Payload: rawjson.Message(`{}`)}}}, nil
					},
					resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
						resumes++
						return finalPlannerResult("unexpected answer"), nil
					},
				},
				PlanActivityName: "plan", ResumeActivityName: "resume", ExecuteToolActivity: "execute",
				Policy: RunPolicy{MaxToolCalls: 2, MaxRecoveryTurns: 2},
			}))
			_, err := createSessionForTest(t.Context(), rt.Store, "session-1")
			require.NoError(t, err)
			wfCtx := &routeWorkflowContext{
				ctx: t.Context(), runID: "run-1", hookRuntime: rt,
				plannerRoutes: map[string]func(context.Context, *PlanActivityInput) (*PlanActivityOutput, error){
					"plan": rt.PlanStartActivity, "resume": rt.PlanResumeActivity,
				},
				toolRoutes: map[string]func(context.Context, *ToolInput) (*ToolOutput, error){
					"execute": func(ctx context.Context, input *ToolInput) (*ToolOutput, error) {
						out, err := rt.ExecuteToolActivity(ctx, input)
						return out, temporalerrors.Wrap(err)
					},
				},
			}
			input := &RunInput{
				Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))}, RunID: "run-1", SessionID: "session-1", TurnID: "turn-1",
			}
			publishTestRunInput(t, rt, input, nil)
			out, err := rt.ExecuteWorkflow(wfCtx, input)
			require.Error(t, err)
			assert.Nil(t, out)
			assert.True(t, temporalerrors.IsRequestValidation(err), "%v", err)
			assert.Equal(t, 1, starts)
			assert.Equal(t, 1, executions)
			assert.Zero(t, resumes)
			failure := hooks.RunFailureFromError(err)
			assert.Equal(t, hooks.ErrorKindModelRequest, failure.Kind)
			assert.False(t, failure.Retryable)
			assert.Contains(t, failure.DebugMessage, cause.Error())
		})
	}
}

func TestValidateRequestPlanningFailure(t *testing.T) {
	valid := run.Failure{
		Message: hooks.PublicErrorModelRequest, DebugMessage: "original diagnostic", Kind: hooks.ErrorKindModelRequest,
	}
	require.NoError(t, validatePlanningFailure(&valid))
	for _, test := range []struct {
		name   string
		mutate func(*run.Failure)
	}{
		{"retryable", func(f *run.Failure) { f.Retryable = true }},
		{"provider", func(f *run.Failure) { f.Provider = "provider" }},
		{"operation", func(f *run.Failure) { f.Operation = "complete" }},
		{"code", func(f *run.Failure) { f.Code = "bad_request" }},
		{"HTTP status", func(f *run.Failure) { f.HTTPStatus = 400 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := valid
			test.mutate(&failure)
			require.EqualError(t, validatePlanningFailure(&failure), "model request failure must be nonretryable without provider facts")
		})
	}
}

func TestRequestValidationExplicitFailureActivityPath(t *testing.T) {
	failure := &run.Failure{
		Message: "The query option is invalid.", DebugMessage: "private validation sentinel",
		Kind: hooks.ErrorKindModelRequest,
	}
	explicit := &requestMessageError{cause: errors.New("private validation sentinel"), failure: failure}
	rejected := fmt.Errorf("prepare query: %w", model.NewRequestValidationError(explicit))
	for _, tc := range []struct {
		name      string
		cause     error
		canceled  bool
		wantValue bool
	}{
		{name: "explicit validation", cause: rejected, wantValue: true},
		{name: "default validation", cause: model.NewRequestValidationError(errors.New("private validation sentinel"))},
		{name: "nil explicit failure", cause: model.NewRequestValidationError(&requestMessageError{cause: errors.New("private validation sentinel")})},
		{name: "ordinary explicit failure", cause: explicit},
		{name: "ordinary error", cause: errors.New("private validation sentinel")},
		{name: "provider owns failure", cause: model.NewProviderError("synthetic", "complete", 400,
			model.ProviderErrorKindInvalidRequest, "invalid_request", "private provider sentinel", "", false, rejected)},
		{name: "canceled context", cause: rejected, canceled: true},
		{name: "cancellation", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rt := newTestRuntimeWithPlanner("service.agent", &stubPlanner{
				start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
					if tc.canceled {
						cancel()
					}
					return nil, tc.cause
				},
			})
			input := seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID: "service.agent", RunID: "validation-run",
				RunContext: run.Context{RunID: "validation-run"},
			}, nil)
			out, err := rt.PlanStartActivity(ctx, input)
			if !tc.wantValue {
				require.Equal(t, tc.cause, err)
				assert.Nil(t, out)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, failure, out.PlanningFailure)
			assert.NotSame(t, failure, out.PlanningFailure)
			assert.Empty(t, out.PublishedAssistantText)
			assert.Nil(t, out.Result)
			require.NoError(t, validatePlanningFailure(out.PlanningFailure))
		})
	}
}

func TestRequestValidationRetainsInvalidExplicitFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure run.Failure
	}{
		{name: "wrong kind", failure: run.Failure{Message: "safe", DebugMessage: "private", Kind: "internal"}},
		{name: "retryable", failure: run.Failure{Message: "safe", DebugMessage: "private", Kind: hooks.ErrorKindModelRequest, Retryable: true}},
		{name: "provider facts", failure: run.Failure{Message: "safe", DebugMessage: "private", Kind: hooks.ErrorKindModelRequest, Provider: "synthetic"}},
		{name: "missing message", failure: run.Failure{DebugMessage: "private", Kind: hooks.ErrorKindModelRequest}},
		{name: "missing diagnostic", failure: run.Failure{Message: "safe", Kind: hooks.ErrorKindModelRequest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejected := model.NewRequestValidationError(&requestMessageError{
				cause: errors.New("private"), failure: &tc.failure,
			})
			rt := newTestRuntimeWithPlanner("service.agent", &stubPlanner{
				start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
					return nil, rejected
				},
			})
			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent"}, nil))
			require.Same(t, rejected, err)
			assert.Nil(t, out)
			assert.True(t, temporalerrors.IsRequestValidation(err))
			saved := temporalerrors.Wrap(err)
			assert.True(t, temporalerrors.IsRequestValidation(saved))
			assert.False(t, hooks.RunFailureFromError(saved).Retryable)
			assert.Contains(t, saved.Error(), "private")
		})
	}
}

func TestRequestValidationPreservesPublishedExplicitFailure(t *testing.T) {
	failure := &run.Failure{Message: "safe", DebugMessage: "private", Kind: "internal", Retryable: true}
	rejected := model.NewRequestValidationError(&requestMessageError{cause: errors.New("private"), failure: failure})
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		_, err := client.Stream(ctx, &model.Request{Model: "synthetic"})
		require.NoError(t, err)
		return nil, rejected
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	sink := &recordingStreamSink{}
	rt.streamSubscriber = runtimeWithModelOutputSink(t, sink).streamSubscriber
	_, sessionErr := createSessionForTest(t.Context(), rt.Store, "session-1")
	require.NoError(t, sessionErr)
	message := model.Message{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.TextPart{Text: "Visible text."}}}
	rt.models["test"] = mustTestModelClient(stubModelClient{stream: func(context.Context, *model.Request) (model.Streamer, error) {
		return &chunkStreamer{
			chunks:   []model.Chunk{model.TextChunk{Message: message}, model.StopChunk{Reason: "stop"}},
			response: &model.Response{Content: []model.Message{message}, StopReason: "stop"},
		}, nil
	}})
	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID: "service.agent", RunID: "run-1",
		RunContext: run.Context{RunID: "run-1", SessionID: "session-1", TurnID: "turn-1"},
	}, nil))
	var published string
	for _, event := range sink.snapshot() {
		if reply, ok := event.(stream.AssistantReply); ok {
			published += reply.Data.Text
		}
	}
	require.Equal(t, "Visible text.", published)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "Visible text.", out.PublishedAssistantText)
	assert.Equal(t, failure, out.PlanningFailure)
}

func (e *requestMessageError) Error() string {
	return e.cause.Error()
}

func (e *requestMessageError) RunFailure() *run.Failure {
	return e.failure
}
