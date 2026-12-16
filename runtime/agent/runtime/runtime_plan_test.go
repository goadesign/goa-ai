//nolint:lll // allow long lines in test literals for readability
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/completion"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/outputcontract"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
)

type cancellationObservingStreamer struct {
	ctx    context.Context
	closed chan struct{}
}

func (s *cancellationObservingStreamer) Recv() (model.Chunk, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *cancellationObservingStreamer) Response() *model.Response {
	return nil
}

func (s *cancellationObservingStreamer) Close() error {
	if s.ctx.Err() == nil {
		return errors.New("stream closed before provider context cancellation")
	}
	close(s.closed)
	return nil
}

func TestRunPlanActivityUsesOptions(t *testing.T) {
	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
		Bus:     noopHooks{},
	}
	wf := &testWorkflowContext{
		ctx:           context.Background(),
		hasPlanResult: true,
		planResult: &PlanResult{
			FinalResponse: &planner.FinalResponse{
				Message: &model.Message{Role: "assistant", Parts: []model.Part{model.TextPart{Text: "ok"}}},
			},
		},
	}

	opts := engine.ActivityOptions{
		Queue:                  "custom_queue",
		ScheduleToStartTimeout: 10 * time.Second,
		ScheduleToCloseTimeout: 45 * time.Second,
		StartToCloseTimeout:    30 * time.Second,
		RetryPolicy:            engine.RetryPolicy{MaxAttempts: 3, InitialInterval: time.Second, BackoffCoefficient: 2},
	}
	_, err := rt.runPlanActivity(wf, "calc.agent.plan", opts, PlanActivityInput{}, &workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{})
	require.NoError(t, err)
	require.Equal(t, opts.Queue, wf.lastPlannerCall.Options.Queue)
	require.Equal(t, opts.ScheduleToStartTimeout, wf.lastPlannerCall.Options.ScheduleToStartTimeout)
	require.Equal(t, opts.ScheduleToCloseTimeout, wf.lastPlannerCall.Options.ScheduleToCloseTimeout)
	require.Equal(t, opts.StartToCloseTimeout, wf.lastPlannerCall.Options.StartToCloseTimeout)
	require.Equal(t, opts.RetryPolicy, wf.lastPlannerCall.Options.RetryPolicy)
}

func TestRunPlanActivityBoundsTotalLifetimeToRemainingDeadline(t *testing.T) {
	retry := engine.RetryPolicy{
		MaxAttempts:        3,
		InitialInterval:    time.Second,
		BackoffCoefficient: 2,
	}
	tests := []struct {
		name string
		opts engine.ActivityOptions
		want time.Duration
	}{
		{
			name: "preserves queue and attempt timeouts",
			opts: engine.ActivityOptions{
				ScheduleToStartTimeout: 5 * time.Second,
				ScheduleToCloseTimeout: 5 * time.Second,
				StartToCloseTimeout:    5 * time.Second,
				RetryPolicy:            retry,
			},
			want: 10 * time.Second,
		},
		{
			name: "replaces longer configured total timeout",
			opts: engine.ActivityOptions{
				ScheduleToStartTimeout: 30 * time.Second,
				ScheduleToCloseTimeout: 30 * time.Second,
				StartToCloseTimeout:    30 * time.Second,
				RetryPolicy:            retry,
			},
			want: 10 * time.Second,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := &Runtime{
				logger:  telemetry.NoopLogger{},
				metrics: telemetry.NoopMetrics{},
				tracer:  telemetry.NoopTracer{},
				Bus:     noopHooks{},
			}
			wf := &testWorkflowContext{
				ctx:           context.Background(),
				hasPlanResult: true,
				planResult: &PlanResult{
					FinalResponse: &planner.FinalResponse{
						Message: &model.Message{
							Role:  model.ConversationRoleAssistant,
							Parts: []model.Part{model.TextPart{Text: "ok"}},
						},
					},
				},
			}

			_, err := rt.runPlanActivity(
				wf,
				"calc.agent.plan",
				test.opts,
				PlanActivityInput{},
				&workflowConversation{finalization: &workflowFinalizationState{}}, wf.Now().Add(10*time.Second),
			)

			require.NoError(t, err)
			require.Equal(t, test.opts.ScheduleToStartTimeout, wf.lastPlannerCall.Options.ScheduleToStartTimeout)
			require.Equal(t, test.want, wf.lastPlannerCall.Options.ScheduleToCloseTimeout)
			require.Equal(t, test.opts.StartToCloseTimeout, wf.lastPlannerCall.Options.StartToCloseTimeout)
			require.Equal(t, retry, wf.lastPlannerCall.Options.RetryPolicy)
		})
	}
}

func TestRunPlanActivityRejectsExpiredDeadline(t *testing.T) {
	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
		Bus:     noopHooks{},
	}
	wf := &testWorkflowContext{
		ctx: context.Background(),
	}

	_, err := rt.runPlanActivity(wf, "calc.agent.plan", engine.ActivityOptions{}, PlanActivityInput{}, &workflowConversation{finalization: &workflowFinalizationState{}}, time.Unix(-1, 0))

	require.ErrorIs(t, err, engine.ErrPlannerActivityDeadlineExceeded)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, wf.lastPlannerCall.Name)
}

func TestRunPlanActivityAcceptsTerminalFinalToolResult(t *testing.T) {
	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
		Bus:     noopHooks{},
	}
	seedTestToolSpecs(rt, newAnyJSONSpec("svc.tools.do"))
	wf := &testWorkflowContext{
		ctx:           context.Background(),
		hasPlanResult: true,
		planResult: &PlanResult{
			FinalToolResult: &planner.FinalToolResult{
				Result: rawjson.Message([]byte(`{"status":"ok"}`)),
			},
		},
	}

	out, err := rt.runPlanActivity(wf, "calc.agent.plan", engine.ActivityOptions{}, PlanActivityInput{
		RunContext: run.Context{Tool: "svc.tools.do"},
	}, &workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{})
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Result)
	require.NotNil(t, out.Result.FinalToolResult)
	require.JSONEq(t, `{"status":"ok"}`, string(out.Result.FinalToolResult.Result))
}

func TestRunPlanActivityRejectsNilPlanResultWithoutCriticalPrefix(t *testing.T) {
	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
		Bus:     noopHooks{},
	}
	wf := &testWorkflowContext{
		ctx: context.Background(),
	}

	_, err := rt.runPlanActivity(wf, "calc.agent.plan", engine.ActivityOptions{}, PlanActivityInput{}, &workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nil PlanResult")
	require.NotContains(t, err.Error(), "CRITICAL:")
}

func TestPlanStartActivityInvokesPlanner(t *testing.T) {
	called := false
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		called = true
		require.NotNil(t, input)
		require.Equal(t, run.Context{RunID: "run-123"}, input.RunContext)
		messages := input.Messages
		require.Len(t, messages, 1)
		require.Equal(t, "hello", messages[0].Text())
		require.NotNil(t, input.Agent)
		return &planner.PlanResult{FinalResponse: &planner.FinalResponse{Message: &model.Message{Role: "assistant", Parts: []model.Part{model.TextPart{Text: "ok"}}}}}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	input := *seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-123", RunContext: run.Context{RunID: "run-123"}}, []*model.Message{{Role: "user", Parts: []model.Part{model.TextPart{Text: "hello"}}}})
	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	require.NoError(t, err)
	require.True(t, called)
	require.NotNil(t, out.Result.FinalResponse)
}

func TestPlanStartActivityCannotHideMalformedModelOutput(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		rawResponse, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, rawResponse)
		require.ErrorIs(t, err, outputErr)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return nil, nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityPreservesValidationOverProviderCloseFailure(t *testing.T) {
	tests := []struct {
		name       string
		plannerErr func(error) error
	}{
		{name: "planner returns close error", plannerErr: func(err error) error { return err }},
		{name: "planner ignores close error", plannerErr: func(error) error { return nil }},
		{name: "planner replaces close error", plannerErr: func(error) error {
			return errors.New("planner replaced stream error")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			closeErr := errors.New("provider close failed")
			pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.ModelClient("test")
				require.True(t, ok)
				stream, err := client.Stream(ctx, &model.Request{Model: "test"})
				require.NoError(t, err)
				_, err = planner.ConsumeStream(ctx, stream)
				require.NotErrorIs(t, err, closeErr)
				require.ErrorContains(t, outputContractCause(t, err), "invalid canonical response")
				return nil, test.plannerErr(err)
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			rt.models["test"] = mustTestModelClient(stubModelClient{
				stream: func(context.Context, *model.Request) (model.Streamer, error) {
					return &chunkStreamer{
						chunks: []model.Chunk{model.StopChunk{Reason: "end_turn"}},
						response: &model.Response{
							Content: []model.Message{{
								Role:  model.ConversationRoleAssistant,
								Parts: []model.Part{nil},
							}},
							StopReason: "end_turn",
						},
						closeErr: closeErr,
					}, nil
				},
			})

			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "run-123",
				RunContext: run.Context{RunID: "run-123"},
			}, nil))

			requirePlannerOutputContractFailure(t, out, err)
			require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
		})
	}
}

func TestPlanStartActivityKeepsLaterStreamObserverFailureAsActivityError(t *testing.T) {
	observerErr := errors.New("later observer failed")
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		stream, err = stream.Observe(&rejectValidationObserver{err: observerErr})
		require.NoError(t, err)
		_, err = planner.ConsumeStream(ctx, stream)
		require.ErrorIs(t, err, observerErr)
		var validationErr *model.OutputValidationError
		require.ErrorAs(t, err, &validationErr)
		response, retryErr := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.ErrorAs(t, retryErr, &validationErr)
		return nil, err
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{model.StopChunk{Reason: "end_turn"}},
				response: &model.Response{
					Content: []model.Message{{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{nil},
					}},
					StopReason: "end_turn",
					Usage:      model.TokenUsage{TotalTokens: 7},
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.Nil(t, out)
	require.ErrorIs(t, err, observerErr)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityKeepsEarlierStreamObserverFailureAsActivityError(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "ordinary observer error", err: errors.New("earlier observer failed")},
		{name: "observer EOF", err: io.EOF},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			providerCalls := 0
			pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.ModelClient("test")
				require.True(t, ok)
				stream, err := client.Stream(ctx, &model.Request{Model: "test"})
				require.NoError(t, err)
				_, consumeErr := planner.ConsumeStream(ctx, stream)
				require.ErrorIs(t, consumeErr, test.err)
				return finalPlannerResult("planner ignored stream error"), nil
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			base := mustTestModelClient(stubModelClient{
				stream: func(context.Context, *model.Request) (model.Streamer, error) {
					providerCalls++
					return &chunkStreamer{
						chunks: []model.Chunk{model.StopChunk{Reason: "end_turn"}},
						response: &model.Response{
							Content: []model.Message{{
								Role:  model.ConversationRoleAssistant,
								Parts: []model.Part{nil},
							}},
							StopReason: "end_turn",
							Usage:      model.TokenUsage{TotalTokens: 7},
						},
					}, nil
				},
			})
			observed, err := model.WrapClient(base, func(provider model.Provider) model.Provider {
				return &injectedCallObserverProvider{
					Provider: provider,
					observer: &rejectValidationObserver{err: test.err},
				}
			})
			require.NoError(t, err)
			rt.models["test"] = observed

			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "run-123",
				RunContext: run.Context{RunID: "run-123"},
			}, nil))

			require.Nil(t, out)
			require.ErrorIs(t, err, test.err)
			var validationErr *model.OutputValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, 1, providerCalls)
		})
	}
}

func TestPlanStartActivityKeepsCloseObserverFailureInEveryOrder(t *testing.T) {
	for _, test := range []struct {
		name          string
		beforeRuntime bool
	}{
		{name: "before runtime observer", beforeRuntime: true},
		{name: "after runtime observer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			observerErr := errors.New("close observer failed")
			pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.ModelClient("test")
				require.True(t, ok)
				stream, err := client.Stream(ctx, &model.Request{Model: "test"})
				require.NoError(t, err)
				if !test.beforeRuntime {
					stream, err = stream.Observe(&closeFailureObserver{err: observerErr})
					require.NoError(t, err)
				}
				_, consumeErr := planner.ConsumeStream(ctx, stream)
				require.ErrorIs(t, consumeErr, observerErr)
				return finalPlannerResult("planner ignored close observer"), nil
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			client := mustTestModelClient(stubModelClient{
				stream: func(context.Context, *model.Request) (model.Streamer, error) {
					return &chunkStreamer{
						chunks: []model.Chunk{model.StopChunk{Reason: "end_turn"}},
						response: &model.Response{
							Content: []model.Message{{
								Role:  model.ConversationRoleAssistant,
								Parts: []model.Part{nil},
							}},
							StopReason: "end_turn",
							Usage:      model.TokenUsage{TotalTokens: 7},
						},
					}, nil
				},
			})
			if test.beforeRuntime {
				var err error
				client, err = model.WrapClient(client, func(provider model.Provider) model.Provider {
					return &injectedCallObserverProvider{
						Provider: provider,
						observer: &closeFailureObserver{err: observerErr},
					}
				})
				require.NoError(t, err)
			}
			rt.models["test"] = client

			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "run-123",
				RunContext: run.Context{RunID: "run-123"},
			}, nil))

			require.Nil(t, out)
			require.ErrorIs(t, err, observerErr)
			var validationErr *model.OutputValidationError
			require.ErrorAs(t, err, &validationErr)
		})
	}
}

func TestPlanStartActivityCorrelatesRecoverableModelOutput(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		_, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return nil, planner.NewRecoverableModelAnswerError(
			errors.New("too many references"),
			&planner.FinalResponse{Message: &response.Content[len(response.Content)-1]},
			"Use at most eight references.",
		)
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = newRecoveryTestModel(t)

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.OutputContractFailure)
	require.True(t, out.OutputContractFailure.ModelResponsePresent)
	require.NotEmpty(t, out.OutputContractFailure.ModelResponseSHA256)
	require.Empty(t, out.OutputContractFailure.ModelOutputValidationKind)
	require.Equal(t, "Use at most eight references.", out.OutputContractFailure.ModelOutputRecovery.Correction)
}

func TestPlanStartActivityAcceptsPlannerSelectedOutputLimitedFinalResponse(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		summary, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return &planner.PlanResult{FinalResponse: summary.FinalResponse()}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			message := model.Message{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "partial"}},
			}
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: message},
					model.StopChunk{
						Reason:        "max_tokens",
						OutputLimited: true,
					},
				},
				response: &model.Response{
					Content:       []model.Message{message},
					StopReason:    "max_tokens",
					OutputLimited: true,
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Result)
	require.Nil(t, out.OutputContractFailure)
	require.Equal(t, "partial", out.Result.FinalResponse.Message.Parts[0].(model.TextPart).Text)
}

func TestPlanStartActivityRejectsOutputLimitedToolBatch(t *testing.T) {
	call := model.ToolCall{
		ID:      "call-1",
		Name:    "svc.lookup",
		Payload: rawjson.Message(`{"query":"status"}`),
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		require.Equal(t, []tools.Ident{"svc.lookup"}, toolDefinitionNames(input.Agent.AdvertisedToolDefinitions()))
		request := testModelRequest("svc.lookup")
		request.Model = "test"
		summary, err := client.Stream(ctx, request)
		require.NoError(t, err)
		return &planner.PlanResult{ToolCalls: summary.ToolCalls}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	spec := newAnyJSONSpec("svc.lookup")
	seedTestToolSpecs(rt, spec)
	seedTestToolDefinitions(rt, spec)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{"service.agent": {spec}}
	rt.streamSubscriber = runtimeWithModelOutputSink(t, &recordingStreamSink{}).streamSubscriber
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			message := model.Message{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{
					model.TextPart{Text: "working"},
					model.ToolUsePart{ID: call.ID, Name: string(call.Name), Input: call.Payload},
				},
			}
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: model.Message{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: "working"}},
					}},
					model.ToolCallChunk{ToolCall: call},
					model.StopChunk{Reason: "max_tokens", OutputLimited: true},
				},
				response: &model.Response{
					Content:       []model.Message{message},
					StopReason:    "max_tokens",
					OutputLimited: true,
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123", SessionID: "session-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.Nil(t, out.Result)
	require.Nil(t, out.Transcript)
	require.Equal(t, "working", out.PublishedAssistantText)
	require.NotNil(t, out.OutputContractFailure)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
	require.Nil(t, out.OutputContractFailure.ModelOutputRecovery)
	require.True(t, out.OutputContractFailure.ModelResponsePresent)
	require.NotEmpty(t, out.OutputContractFailure.ModelResponseSHA256)
}

func TestPlanStartActivityKeepsPlannerRejectionOfOutputLimitedFinalResponse(t *testing.T) {
	const correction = "Finish the answer concisely from the evidence already collected."
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		summary, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return nil, planner.NewRecoverableModelAnswerError(
			errors.New("answer stopped before completion"),
			summary.FinalResponse(),
			correction,
		)
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.streamSubscriber = runtimeWithModelOutputSink(t, &recordingStreamSink{}).streamSubscriber
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			message := model.Message{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "partial"}},
			}
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: message},
					model.StopChunk{Reason: "max_tokens", OutputLimited: true},
				},
				response: &model.Response{
					Content:       []model.Message{message},
					StopReason:    "max_tokens",
					OutputLimited: true,
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123", SessionID: "session-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.Nil(t, out.Result)
	require.Equal(t, "partial", out.PublishedAssistantText)
	require.NotNil(t, out.OutputContractFailure)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
	require.Equal(t, correction, out.OutputContractFailure.ModelOutputRecovery.Correction)
	require.True(t, out.OutputContractFailure.ModelResponsePresent)
	require.NotEmpty(t, out.OutputContractFailure.ModelResponseSHA256)
}

func TestPlanStartActivityRejectsAlteredRecoverableModelOutput(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		message := &response.Content[len(response.Content)-1]
		message.Parts[0] = model.TextPart{Text: "altered answer"}
		return nil, planner.NewRecoverableModelAnswerError(
			errors.New("too many references"),
			&planner.FinalResponse{Message: message},
			"Use at most eight references.",
		)
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = newRecoveryTestModel(t)

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.OutputContractFailure)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
	require.Nil(t, out.OutputContractFailure.ModelOutputRecovery)
	require.False(t, out.OutputContractFailure.ModelResponsePresent)
}

func TestPlanStartActivityCorrelatesRecoverableStreamedAnswer(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		summary, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return nil, planner.NewRecoverableModelAnswerError(
			errors.New("too many references"),
			summary.FinalResponse(),
			"Use at most eight references.",
		)
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			message := model.Message{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "answer"}},
			}
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: message},
					model.StopChunk{Reason: "end_turn"},
				},
				response: &model.Response{
					Content:    []model.Message{message},
					StopReason: "end_turn",
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out.OutputContractFailure)
	require.True(t, out.OutputContractFailure.ModelResponsePresent)
	require.Equal(t, "Use at most eight references.", out.OutputContractFailure.ModelOutputRecovery.Correction)
}

func TestPlanStartActivityRejectsRecoverableOutputForForeignResponse(t *testing.T) {
	modelCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		_, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return nil, planner.NewRecoverableModelAnswerError(
			errors.New("too many references"),
			&planner.FinalResponse{Message: &model.Message{}},
			"Use at most eight references.",
		)
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			modelCalls++
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
				}},
				StopReason: "end_turn",
				Usage:      model.TokenUsage{InputTokens: 11, OutputTokens: 5, TotalTokens: 16},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.OutputContractFailure)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
	require.Nil(t, out.OutputContractFailure.ModelOutputRecovery)
	require.False(t, out.OutputContractFailure.ModelResponsePresent)
	require.Equal(t, 11, out.Usage.InputTokens)
	require.Equal(t, 1, modelCalls)
}

func TestValidatePlanResumeRecoveryInput(t *testing.T) {
	termination := &planner.Termination{Reason: planner.TerminationReasonToolFailure}
	for _, test := range []struct {
		name    string
		input   *PlanActivityInput
		wantErr string
	}{
		{name: "ordinary", input: &PlanActivityInput{}},
		{name: "tool recovery", input: &PlanActivityInput{RecoveryToolCallIDs: []string{"call-1"}}},
		{name: "synthesis", input: &PlanActivityInput{SynthesisOnly: true}},
		{
			name:  "finalization with failed tool evidence",
			input: &PlanActivityInput{RecoveryToolCallIDs: []string{"call-1"}, Finalize: termination},
		},
		{
			name: "model output recovery",
			input: &PlanActivityInput{ModelOutputRecovery: &ModelOutputRecovery{
				Kind:       planner.ModelOutputRecoveryAnswer,
				Correction: "Use fewer references.",
			}},
		},
		{
			name: "model invocation recovery",
			input: &PlanActivityInput{
				ModelInvocationRecovery: &ModelInvocationRecovery{NoCallBodyCorrection: "Use a string query."},
			},
		},
		{name: "missing input", wantErr: "input is required"},
		{
			name: "blank model guidance",
			input: &PlanActivityInput{ModelOutputRecovery: &ModelOutputRecovery{
				Kind:       planner.ModelOutputRecoveryAnswer,
				Correction: " ",
			}},
			wantErr: "non-blank guidance",
		},
		{
			name: "oversized model guidance",
			input: &PlanActivityInput{ModelOutputRecovery: &ModelOutputRecovery{
				Kind:       planner.ModelOutputRecoveryAnswer,
				Correction: strings.Repeat("x", outputcontract.MaxCorrectionBytes+1),
			}},
			wantErr: "exceeds workflow boundary limit",
		},
		{
			name: "model recovery with explicit synthesis",
			input: &PlanActivityInput{
				ModelOutputRecovery: &ModelOutputRecovery{
					Kind:       planner.ModelOutputRecoveryAnswer,
					Correction: "Replace the answer.",
				},
				SynthesisOnly: true,
			},
			wantErr: "cannot combine with explicit synthesis-only",
		},
		{
			name: "model recovery with tool recovery",
			input: &PlanActivityInput{
				ModelOutputRecovery: &ModelOutputRecovery{
					Kind:       planner.ModelOutputRecoveryAnswer,
					Correction: "Replace the answer.",
				},
				RecoveryToolCallIDs: []string{"call-1"},
			},
		},
		{
			name: "model output recovery with finalization evidence",
			input: &PlanActivityInput{
				ModelOutputRecovery: &ModelOutputRecovery{
					Kind:       planner.ModelOutputRecoveryAnswer,
					Correction: "Replace the answer.",
				},
				RecoveryToolCallIDs: []string{"call-1"},
				Finalize:            termination,
			},
		},
		{
			name: "model invocation recovery with finalization evidence",
			input: &PlanActivityInput{
				ModelInvocationRecovery: &ModelInvocationRecovery{NoCallBodyCorrection: "Replace the tool call."},
				RecoveryToolCallIDs:     []string{"call-1"},
				Finalize:                termination,
			},
		},
		{
			name: "combined model recovery variants",
			input: &PlanActivityInput{
				ModelOutputRecovery: &ModelOutputRecovery{
					Kind:       planner.ModelOutputRecoveryAnswer,
					Correction: "Replace the answer.",
				},
				ModelInvocationRecovery: &ModelInvocationRecovery{NoCallBodyCorrection: "Replace the tool call."},
			},
			wantErr: "cannot be combined",
		},
		{
			name: "invalid model output recovery kind",
			input: &PlanActivityInput{ModelOutputRecovery: &ModelOutputRecovery{
				Kind:       "invalid",
				Correction: "Replace the answer.",
			}},
			wantErr: "valid recovery kind",
		},
		{
			name: "model invocation recovery with synthesis",
			input: &PlanActivityInput{
				ModelInvocationRecovery: &ModelInvocationRecovery{NoCallBodyCorrection: "Replace the tool call."},
				SynthesisOnly:           true,
			},
			wantErr: "cannot combine with synthesis-only",
		},
		{
			name:    "synthesis with tool recovery",
			input:   &PlanActivityInput{SynthesisOnly: true, RecoveryToolCallIDs: []string{"call-1"}},
			wantErr: "cannot combine with tool recovery",
		},
		{
			name:    "synthesis with finalization",
			input:   &PlanActivityInput{SynthesisOnly: true, Finalize: termination},
			wantErr: "cannot combine with synthesis-only",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validatePlanResumeRecoveryInput(test.input)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestPlanStartActivityRejectsModelToolPayloadBeforeRecovery(t *testing.T) {
	providerCalls := 0
	call := model.ToolCall{
		ID:      "call-1",
		Name:    "service.lookup",
		Payload: rawjson.Message(`{"query":42}`),
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{
			Model: "test",
			Tools: input.Agent.AdvertisedToolDefinitions(),
		})
		require.Nil(t, response)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		_, secondErr := client.Complete(ctx, &model.Request{
			Model: "test",
			Tools: input.Agent.AdvertisedToolDefinitions(),
		})
		require.ErrorIs(t, secondErr, outputErr)
		return &planner.PlanResult{
			ToolCalls: []planner.ToolRequest{{
				Name:            call.Name,
				Payload:         call.Payload,
				ModelToolCallID: call.ID,
			}},
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	spec := newAnyJSONSpec(call.Name)
	spec.Payload.Codec.FromJSON = func(data []byte) (any, error) {
		var payload struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, err
		}
		return payload, nil
	}
	seedTestToolSpecs(rt, spec)
	seedTestToolDefinitions(rt, spec)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
		"service.agent": {spec},
	}
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return testModelResponse(nil, call), nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityRejectsStreamedToolPayloadBeforePlannerExposure(t *testing.T) {
	providerCalls := 0
	call := model.ToolCall{
		ID:      "call-1",
		Name:    "service.lookup",
		Payload: rawjson.Message(`{"query":42}`),
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		request := &model.Request{
			Model: "test",
			Tools: input.Agent.AdvertisedToolDefinitions(),
		}
		stream, err := client.Stream(ctx, request)
		require.NoError(t, err)
		chunk, err := stream.Recv()
		require.Nil(t, chunk)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		require.NoError(t, stream.Close())
		second, secondErr := client.Stream(ctx, request)
		require.Nil(t, second)
		require.ErrorIs(t, secondErr, outputErr)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	spec := newAnyJSONSpec(call.Name)
	spec.Payload.Codec.FromJSON = func(data []byte) (any, error) {
		var payload struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, err
		}
		return payload, nil
	}
	seedTestToolSpecs(rt, spec)
	seedTestToolDefinitions(rt, spec)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
		"service.agent": {spec},
	}
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.ToolCallChunk{ToolCall: call},
					model.StopChunk{Reason: "tool_use"},
				},
				response: testModelResponse(nil, call),
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityCannotHideTypedCompletionFailure(t *testing.T) {
	providerCalls := 0
	spec := completion.Spec[string]{
		Name:   "strict_completion",
		Schema: rawjson.Message(`{"type":"string"}`),
		Codec: tools.JSONCodec[string]{
			ToJSON: func(string) ([]byte, error) {
				return []byte(`"valid"`), nil
			},
			FromJSON: func([]byte) (string, error) {
				return "", errors.New("typed value is invalid")
			},
		},
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := completion.Complete(ctx, client, &model.Request{Model: "test"}, spec)
		require.Nil(t, response)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		rawResponse, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, rawResponse)
		require.ErrorIs(t, err, outputErr)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: `"valid"`}},
				}},
				StopReason: "end_turn",
				Usage: model.TokenUsage{
					InputTokens:  3,
					OutputTokens: 2,
					TotalTokens:  5,
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 5, out.Usage.TotalTokens)
	require.Len(t, out.PlannerEvents, 1)
	require.Len(t, out.OutputContractFailure.ModelResponseSHA256, 64)
	require.Positive(t, out.OutputContractFailure.ModelResponseSize)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityCannotHideConflictingStreamOutput(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		_, err = planner.ConsumeStream(ctx, stream)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		require.ErrorContains(t, outputContractCause(t, err), "streamed text does not match canonical response")
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.ErrorIs(t, err, outputErr)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: model.Message{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: "streamed"}},
					}},
					model.StopChunk{Reason: "end_turn"},
				},
				response: &model.Response{
					Content: []model.Message{{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: "canonical"}},
					}},
					StopReason: "end_turn",
				},
			}, nil
		},
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return testModelResponse([]model.Message{{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "second"}},
			}}), nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivitySelectsIdenticalStreamMessageByOrigin(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		summary, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return &planner.PlanResult{
			FinalResponse: summary.FinalResponse(),
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			message := model.Message{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "same"}},
			}
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: message},
					model.TextChunk{Message: message},
					model.StopChunk{Reason: "end_turn"},
				},
				response: &model.Response{
					Content:    []model.Message{message, message},
					StopReason: "end_turn",
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out.Result)
	require.NotNil(t, out.Result.FinalResponse)
	require.Equal(t, "same", out.Result.FinalResponse.Message.Parts[0].(model.TextPart).Text)
}

func TestPlanStartActivityCannotHideTypedStreamFailure(t *testing.T) {
	providerCalls := 0
	spec := completion.Spec[string]{
		Name:   "strict_completion",
		Schema: rawjson.Message(`{"type":"string"}`),
		Codec: tools.JSONCodec[string]{
			ToJSON: func(string) ([]byte, error) {
				return []byte(`"valid"`), nil
			},
			FromJSON: func([]byte) (string, error) {
				return "", errors.New("typed stream value is invalid")
			},
		},
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := completion.Stream(ctx, client, &model.Request{Model: "test"}, spec)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, stream.Close())
		}()
		_, err = stream.Recv()
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		require.ErrorContains(t, outputContractCause(t, err), "typed stream value is invalid")
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.ErrorIs(t, err, outputErr)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.CompletionChunk{Completion: model.Completion{
						Name:    "strict_completion",
						Payload: []byte(`"invalid"`),
					}},
					model.StopChunk{Reason: "end_turn"},
				},
				response: &model.Response{
					Content: []model.Message{{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: `"invalid"`}},
					}},
					StopReason: "end_turn",
				},
			}, nil
		},
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return testModelResponse([]model.Message{{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "second"}},
			}}), nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityBoundsOversizedUnaryUsageModel(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.ErrorContains(t, outputContractCause(t, err), "token usage model exceeds 512 bytes")
		response, err = client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
				}},
				Usage: model.TokenUsage{
					Model:       strings.Repeat("provider-model", workflowcodec.MaxRecordPayloadBytes),
					TotalTokens: 1,
				},
				StopReason: "end_turn",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(encoded), workflowcodec.MaxRecordPayloadBytes)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityBoundsOversizedStreamUsageModel(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		_, err = planner.ConsumeStream(ctx, stream)
		require.ErrorContains(t, outputContractCause(t, err), "token usage model exceeds 512 bytes")
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.UsageChunk{Usage: model.TokenUsage{
						Model:            strings.Repeat("provider-model", workflowcodec.MaxRecordPayloadBytes),
						InputTokens:      1,
						OutputTokens:     2,
						TotalTokens:      3,
						CacheReadTokens:  4,
						CacheWriteTokens: 5,
					}},
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, model.TokenUsage{
		InputTokens:      1,
		OutputTokens:     2,
		TotalTokens:      1 + 2 + 4 + 5,
		CacheReadTokens:  4,
		CacheWriteTokens: 5,
	}, out.Usage)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(encoded), workflowcodec.MaxRecordPayloadBytes)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityAggregatesUsageAcrossManyRejectedInvocations(t *testing.T) {
	const probeCount = 128
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		for range probeCount {
			response, err := client.Complete(ctx, &model.Request{Model: "test"})
			require.NoError(t, err)
			require.NotNil(t, response)
		}
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			if providerCalls > probeCount {
				return &model.Response{}, nil
			}
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "probe"}},
				}},
				Usage:      model.TokenUsage{TotalTokens: 1},
				StopReason: "end_turn",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, probeCount, out.Usage.TotalTokens)
	require.Len(t, out.PlannerEvents, probeCount)
	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(encoded), workflowcodec.MaxRecordPayloadBytes)
	require.Equal(t, probeCount+1, providerCalls)
}

func TestPlanStartActivityPublishesAttributedUsagePerInvocationOnFailure(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{
			Model:      "small-model",
			ModelClass: model.ModelClassSmall,
		})
		require.NoError(t, err)
		require.NotNil(t, response)
		response, err = client.Complete(ctx, &model.Request{
			Model:      "large-model",
			ModelClass: model.ModelClassDefault,
		})
		require.Nil(t, response)
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			if providerCalls == 1 {
				return &model.Response{
					Content: []model.Message{{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: "probe"}},
					}},
					Usage: model.TokenUsage{
						Model:       "provider-small",
						TotalTokens: 3,
					},
					StopReason: "end_turn",
				}, nil
			}
			return &model.Response{
				Usage: model.TokenUsage{
					Model:       "provider-large",
					TotalTokens: 7,
				},
				StopReason: "end_turn",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-attributed-usage",
		RunContext: run.Context{RunID: "run-attributed-usage"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, 10, out.Usage.TotalTokens)
	require.Len(t, out.PlannerEvents, 2)
	usage := make([]model.TokenUsage, 0, len(out.PlannerEvents))
	for _, record := range out.PlannerEvents {
		require.Equal(t, hooks.Usage, record.Type)
		var event hooks.UsageEvent
		require.NoError(t, json.Unmarshal(record.Payload, &event))
		usage = append(usage, event.TokenUsage)
	}
	require.Equal(t, []model.TokenUsage{
		{
			Model:       "provider-small",
			ModelClass:  model.ModelClassSmall,
			TotalTokens: 3,
		},
		{
			Model:       "provider-large",
			ModelClass:  model.ModelClassDefault,
			TotalTokens: 7,
		},
	}, usage)
	require.Equal(t, 2, providerCalls)
}

func TestPlanStartActivityRejectsUnaryUsageOverflow(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		require.NotNil(t, response)
		response, err = client.Complete(ctx, &model.Request{Model: "test"})
		require.Nil(t, response)
		require.ErrorContains(t, outputContractCause(t, err), "total token usage exceeds the supported integer range")
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			tokens := 1
			if providerCalls == 1 {
				tokens = maxInt
			}
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
				}},
				Usage:      model.TokenUsage{TotalTokens: tokens},
				StopReason: "end_turn",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, maxInt, out.Usage.TotalTokens)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
	require.False(t, out.OutputContractFailure.ModelResponsePresent)
	require.Empty(t, out.OutputContractFailure.ModelResponseSHA256)
	require.Zero(t, out.OutputContractFailure.ModelResponseSize)
	require.Equal(t, 2, providerCalls)
}

func TestPlanStartActivityKeepsStreamUsageOverflowAsActivityError(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		_, err = planner.ConsumeStream(ctx, stream)
		require.ErrorContains(t, outputContractCause(t, err), "total token usage exceeds the supported integer range")
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			providerCalls++
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.UsageChunk{Usage: model.TokenUsage{TotalTokens: maxInt}},
					model.UsageChunk{Usage: model.TokenUsage{TotalTokens: 1}},
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	require.Nil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(t, 1, providerCalls)
}

func TestPlanStartActivityRequiresExactBytesForStreamReconciliation(t *testing.T) {
	spec := completion.Spec[string]{
		Name:   "normalized_completion",
		Schema: rawjson.Message(`{"type":"string"}`),
		Codec: tools.JSONCodec[string]{
			ToJSON: func(string) ([]byte, error) {
				return []byte(`"same value"`), nil
			},
			FromJSON: func([]byte) (string, error) {
				return "same value", nil
			},
		},
	}
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := completion.Stream(ctx, client, &model.Request{Model: "test"}, spec)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, stream.Close())
		}()

		for {
			if _, err = stream.Recv(); err != nil {
				return nil, err
			}
		}
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.CompletionChunk{Completion: model.Completion{
						Name:    "normalized_completion",
						Payload: []byte(`"stream encoding"`),
					}},
					model.StopChunk{Reason: "end_turn"},
				},
				response: &model.Response{
					Content: []model.Message{{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: `"response encoding"`}},
					}},
					StopReason: "end_turn",
				},
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.NotNil(t, out)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
}

func TestValidatePlannerToolCatalogsUsesRequestProvenance(t *testing.T) {
	definitions := []*model.ToolDefinition{{Name: "advertised"}}
	executable := map[tools.Ident]struct{}{"executable": {}}
	tests := []struct {
		name    string
		call    planner.ToolRequest
		wantErr string
	}{
		{
			name: "planner-authored executable tool",
			call: planner.ToolRequest{
				Name: "executable",
			},
		},
		{
			name: "planner-authored advertised-only tool",
			call: planner.ToolRequest{
				Name: "advertised",
			},
			wantErr: `planner called tool "advertised" outside its allowed catalog for this turn`,
		},
		{
			name: "model-derived advertised tool",
			call: planner.ToolRequest{
				Name:            "advertised",
				ModelToolCallID: "provider-call",
			},
		},
		{
			name: "model-derived unadvertised executable tool",
			call: planner.ToolRequest{
				Name:            "executable",
				ModelToolCallID: "provider-call",
			},
			wantErr: `planner called tool "executable" outside the advertised catalog`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validatePlannerToolCatalogs(
				&planner.PlanResult{ToolCalls: []planner.ToolRequest{test.call}},
				definitions,
				executable,
			)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
		})
	}
}

func TestPlanActivityAcceptsPlannerAuthoredDedicatedContinuation(t *testing.T) {
	type executionInput struct {
		Query  string `json:"query"`
		Cursor string `json:"cursor"`
	}
	search, continuation := continuationTestSpecs()
	continuation.Payload.Codec = tools.JSONCodec[any]{
		FromJSON: func(data []byte) (any, error) {
			if err := validateEmptyContinuationPayload(data); err != nil {
				return nil, err
			}
			return struct{}{}, nil
		},
		ToJSON: json.Marshal,
	}
	continuation.ExecutionPayloadCodec = tools.JSONCodec[any]{
		FromJSON: func(data []byte) (any, error) {
			decoder := json.NewDecoder(strings.NewReader(string(data)))
			decoder.DisallowUnknownFields()
			var value executionInput
			if err := decoder.Decode(&value); err != nil {
				return nil, err
			}
			if value.Query == "" || value.Cursor == "" {
				return nil, errors.New("query and cursor are required")
			}
			return value, nil
		},
		ToJSON: json.Marshal,
	}
	continuation.PrepareInput = func(any) (rawjson.Message, error) {
		return nil, errors.New("complete pagination input must not be rebound")
	}
	tests := []struct {
		name      string
		payload   rawjson.Message
		modelID   string
		policy    *PolicyOverrides
		wantError string
	}{
		{
			name:    "retained query and cursor",
			payload: rawjson.Message(`{ "query": "recent records", "cursor": "next" }`),
		},
		{
			name:      "missing query",
			payload:   rawjson.Message(`{"cursor":"next"}`),
			wantError: "query and cursor are required",
		},
		{
			name:      "missing cursor",
			payload:   rawjson.Message(`{"query":"recent records"}`),
			wantError: "query and cursor are required",
		},
		{
			name:      "unexpected execution field",
			payload:   rawjson.Message(`{"query":"recent records","cursor":"next","extra":true}`),
			wantError: `unknown field "extra"`,
		},
		{
			name:      "model cannot supply a canonical cursor",
			payload:   rawjson.Message(`{"query":"recent records","cursor":"next"}`),
			modelID:   "provider-call",
			wantError: "outside the advertised catalog",
		},
		{
			name:      "run policy still excludes pagination",
			payload:   rawjson.Message(`{"query":"recent records","cursor":"next"}`),
			policy:    &PolicyOverrides{RestrictToTool: search.Name},
			wantError: "outside its allowed catalog for this turn",
		},
	}
	for _, resume := range []bool{false, true} {
		phase := "start"
		if resume {
			phase = "resume"
		}
		for _, test := range tests {
			t.Run(phase+"/"+test.name, func(t *testing.T) {
				result := &planner.PlanResult{ToolCalls: []planner.ToolRequest{{
					Name:            continuation.Name,
					Payload:         test.payload,
					ModelToolCallID: test.modelID,
				}}}
				pl := &stubPlanner{
					start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
						return result, nil
					},
					resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
						return result, nil
					},
				}
				rt := newTestRuntimeWithPlanner("service.agent", pl)
				seedTestToolSpecs(rt, search, continuation)
				seedTestToolDefinitions(rt, search, continuation)
				rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
					"service.agent": {search, continuation},
				}
				input := seedTestPlanInput(t, rt, PlanActivityInput{
					AgentID:    "service.agent",
					RunID:      "run-123",
					RunContext: run.Context{RunID: "run-123"},
					Policy:     test.policy,
				}, nil)
				activity := rt.PlanStartActivity
				if resume {
					activity = rt.PlanResumeActivity
				}
				out, err := activity(t.Context(), input)
				require.NoError(t, err)
				if test.wantError != "" {
					require.NotNil(t, out.OutputContractFailure)
					require.Contains(t, out.OutputContractFailure.Reason, test.wantError)
					require.Nil(t, out.Result)
					return
				}
				require.Nil(t, out.OutputContractFailure)
				require.NotNil(t, out.Result)
				require.Len(t, out.Result.ToolCalls, 1)
				call := out.Result.ToolCalls[0]
				require.Equal(t, genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))}, call.Subject)
				_, err = genrunidentity.EncodeRunSubject(&call.Subject)
				require.NoError(t, err)
				require.Equal(t, continuation.Name, call.Name)
				require.Equal(t, test.payload, call.Payload)
				require.Empty(t, call.ModelToolCallID)
				require.Empty(t, call.ModelPayload)
				require.Empty(t, call.ContinuationRootToolCallID)
				require.Empty(t, out.Transcript)
			})
		}
	}
}

func TestGeneratedContinuationRejectsModelCallForDifferentToolBeforeExecution(t *testing.T) {
	rt, search, _ := continuationTestRuntime()
	actions, err := rt.availableContinuationActions("svc.agent", []*planner.ToolOutput{
		sourceContinuationOutput(search.Name, "source-1", `{"query":"alarms"}`, "next"),
	}, false)
	require.NoError(t, err)
	require.Len(t, actions, 1)
	result := &planner.PlanResult{ToolCalls: []planner.ToolRequest{{
		Name:            actions[0].modelName,
		Payload:         rawjson.Message(`{}`),
		ModelToolCallID: "model-call-1",
	}}}
	require.NoError(t, validatePlannerToolCatalogs(
		result,
		[]*model.ToolDefinition{{Name: actions[0].modelName.String()}},
		nil,
	))

	calls, err := rt.compilePlannerToolCalls(result.ToolCalls, actions, map[string]model.ToolCall{
		"model-call-1": {
			ID:      "model-call-1",
			Name:    search.Name,
			Payload: rawjson.Message(`{"query":"alarms"}`),
		},
	})
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.ErrorContains(t, outputContractCause(t, err), "uses the model call for")
	require.Empty(t, calls)
}

func TestPreparePlannerActivityFiltersPlannerExecutableCatalog(t *testing.T) {
	first := newAnyJSONSpec("service.first")
	second := newAnyJSONSpec("service.second")
	saved := newAnyJSONSpec("service.saved")
	tests := []struct {
		name            string
		policy          *PolicyOverrides
		unavailable     []tools.Ident
		advertisedSpecs []tools.ToolSpec
		want            map[tools.Ident]struct{}
	}{
		{
			name:   "run policy",
			policy: &PolicyOverrides{RestrictToTool: first.Name},
			want:   map[tools.Ident]struct{}{first.Name: {}},
		},
		{
			name:        "unavailable tool",
			unavailable: []tools.Ident{second.Name},
			want:        map[tools.Ident]struct{}{first.Name: {}},
		},
		{
			name:            "saved correction catalog",
			advertisedSpecs: []tools.ToolSpec{saved},
			want:            map[tools.Ident]struct{}{saved.Name: {}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := newTestRuntimeWithPlanner("service.agent", &stubPlanner{})
			seedTestToolSpecs(rt, first, second, saved)
			seedTestToolDefinitions(rt, first, second, saved)
			rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
				"service.agent": {first, second},
			}

			act, err := rt.preparePlannerActivity(
				t.Context(),
				testResolvedPlanInput(t, rt, &PlanActivityInput{
					AgentID:    "service.agent",
					RunID:      "run-123",
					RunContext: run.Context{RunID: "run-123"},
					Policy:     test.policy,
				}),
				rt.newRegistryCatalog(AgentDefinition{}),
				nil,
				test.unavailable,
				test.advertisedSpecs,
			)
			require.NoError(t, err)
			require.Equal(t, test.want, act.plannerAuthoredTools)
		})
	}
}

func TestPlanStartActivityDoesNotPublishRejectedModelOutput(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{
			Model: "test",
			Tools: input.Agent.AdvertisedToolDefinitions(),
		})
		require.Nil(t, response)
		var outputErr *planner.OutputContractError
		require.ErrorAs(t, err, &outputErr)
		return nil, err
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			return &model.Response{
				Content: []model.Message{{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{model.ToolUsePart{
						ID:    "call-hidden",
						Name:  "hidden",
						Input: rawjson.Message(`{}`),
					}},
				}},
				StopReason: "tool_use",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
	}, nil))

	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.ModelInvocationRecovery)
	require.Equal(t, "hidden", out.ModelInvocationRecovery.UnadvertisedToolName)
	require.Empty(t, out.ModelInvocationRecovery.NoCallBodyCorrection)
	require.Nil(t, out.OutputContractFailure)
	require.Empty(t, recorder.events)
}

func TestPlanStartActivityReturnsEventsForWorkflowPublication(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.NoError(t, err)
		return &planner.PlanResult{
			FinalResponse: &planner.FinalResponse{Message: &response.Content[0]},
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "accepted"}},
				}},
				StopReason: "end_turn",
				Usage: model.TokenUsage{
					InputTokens:  1,
					OutputTokens: 1,
					TotalTokens:  2,
				},
			}, nil
		},
	})
	input := &PlanActivityInput{
		AgentID: "service.agent",
		RunID:   "run-123",
		RunContext: run.Context{
			RunID:  "run-123",
			TurnID: "turn-1",
		},
	}

	first, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, *(input), nil))
	require.NoError(t, err)
	second, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, *(input), nil))
	require.NoError(t, err)

	require.Equal(t, 2, providerCalls)
	require.Len(t, first.PlannerEvents, 1)
	require.Len(t, second.PlannerEvents, 1)
	require.Empty(t, recorder.events)

	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		workflowID:  "workflow-1",
		hookRuntime: rt,
	}
	batch, err := preparePlannerPublicationBatch(wfCtx, *input, first)
	require.NoError(t, err)
	require.NoError(t, publishPlannerPublicationBatch(wfCtx, batch))
	require.Len(t, recorder.events, 1)
}

func TestRunPlanActivityPublishesUsageAndRejectedResponseBeforeOutputContractFailure(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		_, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			return &model.Response{
				Usage: model.TokenUsage{
					InputTokens:  4,
					OutputTokens: 1,
					TotalTokens:  5,
				},
			}, nil
		},
	})
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}
	input := PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
	}

	out, err := rt.runPlanActivity(wfCtx, "plan", engine.ActivityOptions{}, *seedTestPlanInput(t, rt, input, nil), &workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{})

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
	require.Len(t, recorder.events, 2)
	require.Equal(t, hooks.Usage, recorder.events[0].Type())
	rejected, ok := recorder.events[1].(*hooks.ModelOutputRejectedEvent)
	require.True(t, ok)
	require.Equal(t, out.OutputContractFailure.ReasonSHA256, rejected.ReasonSHA256)
	require.Equal(t, out.OutputContractFailure.ReasonSize, rejected.ReasonSize)
	require.Equal(
		t,
		api.ModelResponseFingerprintVersionV2,
		rejected.ModelResponseFingerprintVersion,
	)
	require.True(t, rejected.ModelResponsePresent)
	require.Len(t, rejected.ModelResponseSHA256, 64)
	require.Positive(t, rejected.ModelResponseSize)
}

func TestRunPlanActivityDoesNotPublishModelRejectionForPlannerFailure(t *testing.T) {
	pl := &stubPlanner{start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
		return &planner.PlanResult{}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}

	out, err := rt.runPlanActivity(
		wfCtx,
		"plan",
		engine.ActivityOptions{},
		*seedTestPlanInput(t, rt, PlanActivityInput{
			AgentID:    "service.agent",
			RunID:      "run-123",
			RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
		}, nil),
		&workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{},
	)

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(
		t,
		planner.OutputContractOriginPlanner,
		out.OutputContractFailure.Origin,
	)
	require.Empty(t, out.OutputContractFailure.ModelResponseFingerprintVersion)
	require.Len(t, recorder.events, 1)
	rejected, ok := recorder.events[0].(*hooks.PlannerOutputRejectedEvent)
	require.True(t, ok)
	require.Equal(t, out.OutputContractFailure.ReasonSHA256, rejected.ReasonSHA256)
	require.Equal(t, out.OutputContractFailure.ReasonSize, rejected.ReasonSize)
}

func TestRunPlanActivityCommitsPublishedTextBeforeReturningPlanningFailure(t *testing.T) {
	batchID := uuid.NewString()
	wfCtx := &testWorkflowContext{
		ctx: context.Background(),
		plannerOutput: &PlanActivityOutput{
			PublicationBatchID:     batchID,
			PublishedAssistantText: "Visible text.",
			PlanningFailure: &run.Failure{
				Message:      "The model provider is temporarily unavailable.",
				DebugMessage: "planning failed (reason_sha256=abc reason_size=3)",
				Provider:     "bedrock",
				Kind:         string(model.ProviderErrorKindUnavailable),
				Retryable:    true,
			},
		},
	}
	rt := &Runtime{}

	out, err := rt.runPlanActivity(
		wfCtx,
		"plan",
		engine.ActivityOptions{},
		PlanActivityInput{
			AgentID:    "service.agent",
			RunID:      "run-123",
			RunContext: run.Context{RunID: "run-123", SessionID: "session-1", TurnID: "turn-1"},
		},
		&workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{},
	)

	require.Same(t, wfCtx.plannerOutput, out)
	require.ErrorContains(t, err, "planning failed")
	failure := hooks.RunFailureFromError(err)
	require.Equal(t, "bedrock", failure.Provider)
	require.Equal(t, string(model.ProviderErrorKindUnavailable), failure.Kind)
	require.True(t, failure.Retryable)
	require.NotNil(t, wfCtx.lastHookCall.Command.Append)
	require.Len(t, wfCtx.lastHookCall.Command.Append.Records, 1)
	record := wfCtx.lastHookCall.Command.Append.Records[0]
	require.Equal(t, batchID, record.EventKey)
	require.Equal(t, batchID, record.ResponseID)
}

func TestRunPlanActivityPublishesEmptyPlannerRejectionReason(t *testing.T) {
	pl := &stubPlanner{start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
		return nil, planner.NewOutputContractError(errors.New(""))
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}

	out, err := rt.runPlanActivity(
		wfCtx,
		"plan",
		engine.ActivityOptions{},
		*seedTestPlanInput(t, rt, PlanActivityInput{
			AgentID:    "service.agent",
			RunID:      "run-123",
			RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
		}, nil),
		&workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{},
	)

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(t, int64(0), out.OutputContractFailure.ReasonSize)
	require.Equal(
		t,
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		out.OutputContractFailure.ReasonSHA256,
	)
	require.Len(t, recorder.events, 1)
	rejected, ok := recorder.events[0].(*hooks.PlannerOutputRejectedEvent)
	require.True(t, ok)
	require.Equal(t, out.OutputContractFailure.ReasonSHA256, rejected.ReasonSHA256)
	require.Equal(t, out.OutputContractFailure.ReasonSize, rejected.ReasonSize)
}

func TestRunPlanActivityPublishesTypedModelRejectionReason(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		request := &model.Request{
			Model: "test",
			StructuredOutput: &model.StructuredOutput{
				Name:   "answer",
				Schema: []byte(`{"type":"object"}`),
			},
		}
		require.NoError(t, model.SetCompletionValidator(
			request,
			func(*model.Response, *model.Completion) error {
				return errors.New("")
			},
		))
		response, err := client.Complete(ctx, request)
		require.Nil(t, response)
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			return testModelResponse([]model.Message{{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{model.TextPart{Text: "{}"}},
			}}), nil
		},
	})
	recorder := &recordingHooks{}
	rt.Bus = recorder
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}

	out, err := rt.runPlanActivity(
		wfCtx,
		"plan",
		engine.ActivityOptions{},
		*seedTestPlanInput(t, rt, PlanActivityInput{
			AgentID:    "service.agent",
			RunID:      "run-123",
			RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
		}, nil),
		&workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{},
	)

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
	require.Zero(t, out.OutputContractFailure.ReasonSize)
	require.Equal(
		t,
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		out.OutputContractFailure.ReasonSHA256,
	)
	require.Len(t, recorder.events, 1)
	rejected, ok := recorder.events[0].(*hooks.ModelOutputRejectedEvent)
	require.True(t, ok)
	require.Equal(t, out.OutputContractFailure.ReasonSHA256, rejected.ReasonSHA256)
	require.Equal(t, out.OutputContractFailure.ReasonSize, rejected.ReasonSize)
}

func TestOutputContractFailureMetadataRetainsFingerprintedValidationCause(t *testing.T) {
	contract, err := model.NewRequestContract(&model.Request{})
	require.NoError(t, err)
	causes := []error{
		errors.New("private validation cause alpha"),
		errors.New("private validation cause beta with more detail"),
	}
	activity := &plannerActivityInvocation{invocations: &modelInvocationJournal{}}
	failures := make([]*OutputContractFailure, 0, len(causes))
	for _, cause := range causes {
		validationErr := contract.RejectProviderOutput(
			model.OutputValidationResponseShape,
			nil,
			cause,
		)
		outputErr := outputcontract.NewWithOrigin(validationErr, outputcontract.OriginModel)

		failure, metadataErr := activity.outputContractFailureMetadata(outputErr)

		require.NoError(t, metadataErr)
		require.EqualError(t, validationErr, "model output does not meet its request contract")
		require.EqualError(t, outputErr, "completed output does not meet its contract")
		require.Equal(t, model.OutputValidationResponseShape, failure.ModelOutputValidationKind)
		require.Equal(t, int64(len(cause.Error())), failure.ReasonSize)
		encoded, marshalErr := json.Marshal(failure)
		require.NoError(t, marshalErr)
		require.Contains(t, string(encoded), cause.Error())
		require.Equal(t, cause.Error(), failure.Reason)
		failures = append(failures, failure)
	}
	require.NotEqual(t, failures[0].ReasonSHA256, failures[1].ReasonSHA256)
	require.NotEqual(t, failures[0].ReasonSize, failures[1].ReasonSize)
}

func TestRunPlanActivityRetriesPublicationBeforeOutputFailure(t *testing.T) {
	providerCalls := 0
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		_, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	store := &replayPublicationStore{
		Store:    newTestStore(),
		failCall: 2,
		stored:   make(map[string]*runlog.Event),
	}
	rt.Store = store
	rt.Bus = noopHooks{}
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			providerCalls++
			return &model.Response{}, nil
		},
	})
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}

	out, err := rt.runPlanActivity(
		wfCtx,
		"plan",
		engine.ActivityOptions{},
		*seedTestPlanInput(t, rt, PlanActivityInput{
			AgentID:    "service.agent",
			RunID:      "run-123",
			RunContext: run.Context{RunID: "run-123", TurnID: "turn-1"},
		}, nil),
		&workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{},
	)

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	require.Equal(t, planner.OutputContractOriginModel, out.OutputContractFailure.Origin)
	require.Equal(t, 1, providerCalls)
	require.Equal(t, 1, store.storedCount())
}

func TestRunPlanActivityBoundsOversizedRejectedResponseFingerprint(t *testing.T) {
	rejectedText := strings.Repeat("x", 2*workflowcodec.MaxRecordPayloadBytes)
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		_, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Error(t, err)
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	recorder := &recordingHooks{}
	rt.Bus = recorder
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			return &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: rejectedText}},
				}},
			}, nil
		},
	})
	wfCtx := &testWorkflowContext{
		ctx:         context.Background(),
		runtime:     rt,
		hookRuntime: rt,
	}
	input := PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-oversized",
		RunContext: run.Context{RunID: "run-oversized", TurnID: "turn-1"},
	}

	out, err := rt.runPlanActivity(wfCtx, "plan", engine.ActivityOptions{}, *seedTestPlanInput(t, rt, input, nil), &workflowConversation{finalization: &workflowFinalizationState{}}, time.Time{})

	require.NotNil(t, out)
	var outputErr *planner.OutputContractError
	require.ErrorAs(t, err, &outputErr)
	encodedOutput, marshalErr := json.Marshal(out)
	require.NoError(t, marshalErr)
	require.Less(t, len(encodedOutput), workflowcodec.MaxRecordPayloadBytes)
	require.Len(t, out.OutputContractFailure.ModelResponseSHA256, 64)
	require.Greater(t, out.OutputContractFailure.ModelResponseSize, int64(workflowcodec.MaxRecordPayloadBytes))
	require.Len(t, recorder.events, 1)
	rejected, ok := recorder.events[0].(*hooks.ModelOutputRejectedEvent)
	require.True(t, ok)
	require.Equal(t, out.OutputContractFailure.ModelResponseSHA256, rejected.ModelResponseSHA256)
	require.Equal(t, out.OutputContractFailure.ModelResponseSize, rejected.ModelResponseSize)
}

func TestPlanStartActivityRejectsOverBudgetRawToolPayloadWithoutFingerprint(t *testing.T) {
	toolCallID := strings.Repeat("provider-controlled-id", workflowcodec.MaxRecordPayloadBytes)
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{Model: "test"})
		require.Error(t, err)
		require.Nil(t, response)
		return &planner.PlanResult{
			FinalResponse: &planner.FinalResponse{
				Message: &model.Message{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "hidden fallback"}},
				},
			},
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			return &model.Response{
				Content: []model.Message{{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{model.ToolUsePart{
						ID:    toolCallID,
						Name:  "service.lookup",
						Input: rawjson.Message(`{`),
					}},
				}},
				StopReason: "tool_use",
			}, nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Empty(t, out.OutputContractFailure.ModelResponseSHA256)
	require.Zero(t, out.OutputContractFailure.ModelResponseSize)
	encodedOutput, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(encodedOutput), workflowcodec.MaxRecordPayloadBytes)
}

func TestPlanStartActivityFingerprintsCompleteResponseBeforeCloneValidation(t *testing.T) {
	type unsupportedMetadata struct {
		Value string
	}
	type uncopyableStructMetadata struct {
		value string
	}
	tests := []struct {
		name               string
		response           *model.Response
		expectsFingerprint bool
	}{
		{
			name:               "nil part",
			expectsFingerprint: true,
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{nil},
				}},
				StopReason: "end_turn",
			},
		},
		{
			name:               "uncopyable struct metadata",
			expectsFingerprint: true,
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
					Meta: map[string]any{
						"unsupported": uncopyableStructMetadata{value: "value"},
					},
				}},
				StopReason: "end_turn",
			},
		},
		{
			name: "uncopyable metadata",
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
					Meta: map[string]any{
						"unsupported": &unsupportedMetadata{Value: "value"},
					},
				}},
				StopReason: "end_turn",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			providerCalls := 0
			pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.ModelClient("test")
				require.True(t, ok)
				response, err := client.Complete(ctx, &model.Request{Model: "test"})
				require.Nil(t, response)
				require.Error(t, err)
				return finalPlannerResult("planner tried to continue"), nil
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			rt.models["test"] = mustTestModelClient(stubModelClient{
				complete: func(context.Context, *model.Request) (*model.Response, error) {
					providerCalls++
					return test.response, nil
				},
			})

			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "run-123",
				RunContext: run.Context{RunID: "run-123"},
			}, nil))

			requirePlannerOutputContractFailure(t, out, err)
			require.Truef(
				t,
				out.OutputContractFailure.ModelResponsePresent,
				"failure: %#v",
				out.OutputContractFailure,
			)
			if test.expectsFingerprint {
				require.Len(t, out.OutputContractFailure.ModelResponseSHA256, 64)
				require.Positive(t, out.OutputContractFailure.ModelResponseSize)
			} else {
				require.Empty(t, out.OutputContractFailure.ModelResponseSHA256)
				require.Zero(t, out.OutputContractFailure.ModelResponseSize)
			}
			require.Equal(t, 1, providerCalls)
		})
	}
}

func TestPlanStartActivityFingerprintsStreamResponseBeforeCloneValidation(t *testing.T) {
	type unsupportedMetadata struct {
		Value string
	}
	type uncopyableStructMetadata struct {
		value string
	}
	tests := []struct {
		name               string
		response           *model.Response
		expectsFingerprint bool
	}{
		{
			name:               "nil part",
			expectsFingerprint: true,
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{nil},
				}},
				StopReason: "end_turn",
			},
		},
		{
			name:               "uncopyable struct metadata",
			expectsFingerprint: true,
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
					Meta: map[string]any{
						"unsupported": uncopyableStructMetadata{value: "value"},
					},
				}},
				StopReason: "end_turn",
			},
		},
		{
			name: "uncopyable metadata",
			response: &model.Response{
				Content: []model.Message{{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
					Meta: map[string]any{
						"unsupported": &unsupportedMetadata{Value: "value"},
					},
				}},
				StopReason: "end_turn",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			providerCalls := 0
			pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.ModelClient("test")
				require.True(t, ok)
				stream, err := client.Stream(ctx, &model.Request{Model: "test"})
				require.NoError(t, err)
				_, err = planner.ConsumeStream(ctx, stream)
				require.Error(t, err)
				return finalPlannerResult("planner tried to continue"), nil
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			rt.models["test"] = mustTestModelClient(stubModelClient{
				stream: func(context.Context, *model.Request) (model.Streamer, error) {
					providerCalls++
					return &chunkStreamer{
						chunks:   []model.Chunk{model.StopChunk{Reason: "end_turn"}},
						response: test.response,
					}, nil
				},
			})

			out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "run-123",
				RunContext: run.Context{RunID: "run-123"},
			}, nil))

			requirePlannerOutputContractFailure(t, out, err)
			require.Truef(
				t,
				out.OutputContractFailure.ModelResponsePresent,
				"failure: %#v",
				out.OutputContractFailure,
			)
			if test.expectsFingerprint {
				require.Len(t, out.OutputContractFailure.ModelResponseSHA256, 64)
				require.Positive(t, out.OutputContractFailure.ModelResponseSize)
			} else {
				require.Empty(t, out.OutputContractFailure.ModelResponseSHA256)
				require.Zero(t, out.OutputContractFailure.ModelResponseSize)
			}
			require.Equal(t, 1, providerCalls)
		})
	}
}

func TestPlanStartActivityAdvertisesHistoricalContinuation(t *testing.T) {
	search, continuation := continuationTestSpecs()
	actionName := continuationActionName(continuation.Name, "source-1")
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		response, err := client.Complete(ctx, &model.Request{
			Model: "test",
			Tools: input.Agent.AdvertisedToolDefinitions(),
		})
		require.NoError(t, err)
		calls := response.ToolCalls()
		require.Len(t, calls, 1)
		request, err := planner.ToolRequestFromModelCall(calls[0])
		require.NoError(t, err)
		return &planner.PlanResult{ToolCalls: []planner.ToolRequest{request}}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(_ context.Context, request *model.Request) (*model.Response, error) {
			definitions := request.Tools
			require.Len(t, definitions, 2)
			require.Equal(t, actionName.String(), definitions[1].Name)
			require.True(t, definitions[1].NoArguments)
			require.Equal(
				t,
				`Continue the unfinished tools.search query with original input {"query":"alarms"}. The latest page returned 1 items.`,
				definitions[1].Description,
			)
			return testModelResponse(nil, model.ToolCall{
				ID:      "continuation-call",
				Name:    actionName,
				Payload: rawjson.Message(`{}`),
			}), nil
		},
	})
	seedTestToolSpecs(rt, search, continuation)
	seedTestToolDefinitions(rt, search, continuation)
	rt.agentToolSpecs = make(map[agent.Ident][]tools.ToolSpec)
	rt.agentToolSpecs["service.agent"] = []tools.ToolSpec{search, continuation}
	store := newTestStore()
	rt.Store = store
	_, err := createSessionForTest(t.Context(), rt.Store, "session-1")
	require.NoError(t, err)

	appendHistoricalHookEvent(t, store, hooks.NewToolCallScheduledEvent(
		"run-1",
		genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
		"session-1",
		search.Name,
		"source-1",
		rawjson.Message(`{"query":"alarms"}`),
		"",
		"",
		0,
	), "source-call", 1)
	cursor := "opaque-next"
	appendHistoricalHookEvent(t, store, hooks.NewToolResultReceivedEvent(
		"run-1",
		genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
		"session-1",
		"run-1",
		search.Name,
		"source-1",
		"",
		rawjson.Message(`{"items":["page-1"]}`),
		nil,
		nil, "page 1",
		&agent.Bounds{Returned: 1, Truncated: true, NextCursor: &cursor},
		time.Second,
		nil,
		nil,
	), "source-result", 2)

	input := seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-2", RunContext: run.Context{
		RunID:     "run-2",
		SessionID: "session-1",
	}}, []*model.Message{
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Search alarms."}}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.ToolUsePart{
			ID: "source-1", Name: search.Name.String(), Input: rawjson.Message(`{"query":"alarms"}`),
		}}},
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.ToolResultPart{
			ToolUseID: "source-1", Content: map[string]any{"items": []any{"page-1"}},
		}}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.TextPart{Text: "First page."}}},
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Show the next page."}}},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, *(input), nil))

	require.NoError(t, err)
	require.Len(t, out.Result.ToolCalls, 1)
	require.Equal(t, continuation.Name, out.Result.ToolCalls[0].Name)
	require.Equal(t, actionName, out.Result.ToolCalls[0].ModelName)
	require.Equal(t, "source-1", out.Result.ToolCalls[0].ContinuationRootToolCallID)
	require.JSONEq(t, `{"cursor":"opaque-next"}`, string(out.Result.ToolCalls[0].Payload))
}

func TestPlanResumeActivityBindsModelSelectedContinuation(t *testing.T) {
	search, continuation := continuationTestSpecs()
	continuation.ExecutionPayloadCodec = tools.JSONCodec[any]{
		ToJSON: json.Marshal,
		FromJSON: func(data []byte) (any, error) {
			var payload struct {
				Cursor string `json:"cursor"`
			}
			if err := json.Unmarshal(data, &payload); err != nil {
				return nil, err
			}
			if payload.Cursor == "" {
				return nil, errors.New("cursor is required")
			}
			return payload, nil
		},
	}
	actionName := continuationActionName(continuation.Name, "source-1")
	modelCall := model.ToolCall{
		ID:      "continue-call-1",
		Name:    actionName,
		Payload: rawjson.Message(`{}`),
	}
	pl := &stubPlanner{resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
		definitions := input.Agent.AdvertisedToolDefinitions()
		require.Len(t, definitions, 2)
		require.Equal(t, actionName.String(), definitions[1].Name)
		client, ok := input.Agent.PlannerModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{
			Model: "test",
			Tools: definitions,
		})
		require.NoError(t, err)
		return &planner.PlanResult{ToolCalls: stream.ToolCalls}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	seedTestToolSpecs(rt, search, continuation)
	seedTestToolDefinitions(rt, search, continuation)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
		"service.agent": {search, continuation},
	}
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(_ context.Context, request *model.Request) (model.Streamer, error) {
			require.Len(t, request.Tools, 2)
			require.Equal(t, actionName.String(), request.Tools[1].Name)
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.ToolCallChunk{ToolCall: modelCall},
					model.StopChunk{Reason: "tool_use"},
				},
				response: testModelResponse(nil, modelCall),
			}, nil
		},
	})
	require.NoError(t, rt.publishHookErr(
		t.Context(),
		hooks.NewToolCallScheduledEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			search.Name,
			"source-1",
			rawjson.Message(`{"query":"alarms"}`),
			"queue",
			"",
			0,
		),
		"",
	))
	cursor := "opaque-next"
	require.NoError(t, rt.publishHookErr(
		t.Context(),
		hooks.NewToolResultReceivedEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"run-123",
			search.Name,
			"source-1",
			"",
			rawjson.Message(`{"items":["page-1"]}`),
			nil,
			nil, "page 1",
			&agent.Bounds{Returned: 1, Truncated: true, NextCursor: &cursor},
			time.Second,
			nil,
			nil,
		),
		"",
	))

	out, err := rt.PlanResumeActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-123", RunContext: run.Context{RunID: "run-123"}, ToolOutputs: []*api.ToolOutputRef{{
		CallRunID:   "run-123",
		ResultRunID: "run-123",
		ToolCallID:  "source-1",
	}}}, []*model.Message{
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Search alarms."}}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.ToolUsePart{
			ID: "source-1", Name: search.Name.String(), Input: rawjson.Message(`{"query":"alarms"}`),
		}}},
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.ToolResultPart{
			ToolUseID: "source-1", Content: map[string]any{"items": []any{"page-1"}},
		}}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.TextPart{Text: "First page."}}},
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Show the next page."}}},
	}))

	require.NoError(t, err)
	require.NotNil(t, out.Result)
	require.Len(t, out.Result.ToolCalls, 1)
	require.Equal(t, continuation.Name, out.Result.ToolCalls[0].Name)
	require.Equal(t, actionName, out.Result.ToolCalls[0].ModelName)
	require.Equal(t, modelCall.ID, out.Result.ToolCalls[0].ModelToolCallID)
	require.Equal(t, "source-1", out.Result.ToolCalls[0].ContinuationRootToolCallID)
	require.JSONEq(t, `{"cursor":"opaque-next"}`, string(out.Result.ToolCalls[0].Payload))
}

func TestPlanStartActivityReturnsNativeProviderError(t *testing.T) {
	providerErr := model.NewProviderError(
		"anthropic",
		"count_tokens",
		400,
		model.ProviderErrorKindInvalidRequest,
		"",
		"invalid tool ID",
		"req-1",
		false,
		nil,
	)
	pl := &stubPlanner{start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
		return nil, providerErr
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-123", RunContext: run.Context{RunID: "run-123"}}, []*model.Message{{Role: "user", Parts: []model.Part{model.TextPart{Text: "hello"}}}}))

	require.Nil(t, out)
	require.ErrorIs(t, err, providerErr)
}

func TestPlanStartActivityCancelsAndJoinsPendingUnaryInvocation(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan struct{})
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		go func() {
			_, _ = client.Complete(ctx, &model.Request{Model: "pending-unary"})
		}()
		<-started
		return finalPlannerResult("planner returned early"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(ctx context.Context, _ *model.Request) (*model.Response, error) {
			close(started)
			<-ctx.Done()
			close(finished)
			return nil, ctx.Err()
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-pending-unary",
		RunContext: run.Context{RunID: "run-pending-unary"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
	select {
	case <-finished:
	default:
		t.Fatal("unary provider work continued after activity output")
	}
}

func TestPlanStartActivityCancelsClosesAndJoinsPendingStream(t *testing.T) {
	returned := make(chan struct{})
	closed := make(chan struct{})
	streamFinished := make(chan error, 1)
	pl := &stubPlanner{start: func(_ context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(context.Background(), &model.Request{Model: "pending-stream"})
		require.NoError(t, err)
		go func() {
			_, recvErr := stream.Recv()
			streamFinished <- stream.Finalize(recvErr)
		}()
		close(returned)
		return finalPlannerResult("planner returned early"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(ctx context.Context, _ *model.Request) (model.Streamer, error) {
			return &cancellationObservingStreamer{ctx: ctx, closed: closed}, nil
		},
	})

	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-pending-stream",
		RunContext: run.Context{RunID: "run-pending-stream"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
	select {
	case <-returned:
	default:
		t.Fatal("planner did not receive the stream")
	}
	require.ErrorIs(t, <-streamFinished, context.Canceled)
	select {
	case <-closed:
	default:
		t.Fatal("stream provider work continued after activity output")
	}
}

func TestPlanStartActivityPersistsPlannerOriginForPrematureStreamClose(t *testing.T) {
	pl := &stubPlanner{start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
		client, ok := input.Agent.ModelClient("test")
		require.True(t, ok)
		stream, err := client.Stream(ctx, &model.Request{Model: "closed-stream"})
		require.NoError(t, err)
		require.ErrorContains(t, outputContractCause(t, stream.Close()), "planner closed model stream before EOF")
		return finalPlannerResult("planner tried to continue"), nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(context.Context, *model.Request) (model.Streamer, error) {
			return &chunkStreamer{}, nil
		},
	})

	out, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-closed-stream",
		RunContext: run.Context{RunID: "run-closed-stream"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
	require.Equal(t, planner.OutputContractOriginPlanner, out.OutputContractFailure.Origin)
}

func TestPlanActivitiesReturnPlannerOutputFailureEvidence(t *testing.T) {
	contractErr := planner.NewOutputContractError(errors.New("missing required citation"))
	tests := []struct {
		name    string
		planner *stubPlanner
		run     func(*Runtime) (*PlanActivityOutput, error)
	}{
		{
			name: "start",
			planner: &stubPlanner{
				start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
					return nil, contractErr
				},
			},
			run: func(rt *Runtime) (*PlanActivityOutput, error) {
				return rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-start", RunContext: run.Context{RunID: "run-start"}}, []*model.Message{{Role: "user", Parts: []model.Part{model.TextPart{Text: "hello"}}}}))
			},
		},
		{
			name: "resume",
			planner: &stubPlanner{
				resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
					return nil, contractErr
				},
			},
			run: func(rt *Runtime) (*PlanActivityOutput, error) {
				return rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-resume", RunContext: run.Context{RunID: "run-resume"}}, []*model.Message{{Role: "user", Parts: []model.Part{model.TextPart{Text: "hello"}}}}))
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rt := newTestRuntimeWithPlanner("service.agent", test.planner)

			out, err := test.run(rt)

			requirePlannerOutputContractFailure(t, out, err)
		})
	}
}

func TestPlanStartActivityAdvertisesPolicyFilteredTools(t *testing.T) {
	called := false
	pl := &stubPlanner{
		start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
			called = true
			definitions := input.Agent.AdvertisedToolDefinitions()
			require.Len(t, definitions, 1)
			require.Equal(t, "svc.tools.visible", definitions[0].Name)
			require.Equal(t, "Visible tool", definitions[0].Description)
			require.JSONEq(t, `{"type":"object","properties":{"q":{"type":"string"}}}`, string(definitions[0].Input.Contract().Schema))
			return &planner.PlanResult{
				FinalResponse: &planner.FinalResponse{
					Message: &model.Message{
						Role:  "assistant",
						Parts: []model.Part{model.TextPart{Text: "ok"}},
					},
				},
			}, nil
		},
	}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	visible := newAnyJSONSpec("svc.tools.visible")
	visible.Description = "Visible tool"
	visible.Payload.Schema = tools.RawJSON(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	visible.Tags = []string{"system", "profile"}
	blocked := newAnyJSONSpec("svc.tools.blocked")
	blocked.Tags = []string{"system"}
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
		"service.agent": {visible, blocked},
	}
	seedTestToolDefinitions(rt, visible, blocked)
	input := *seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-123", RunContext: run.Context{
		RunID: "run-123",
	}, Policy: &PolicyOverrides{
		TagClauses: []TagPolicyClause{{AllowedAny: []string{"profile"}}},
	}}, []*model.Message{{Role: "user", Parts: []model.Part{model.TextPart{Text: "hello"}}}})
	out, err := rt.PlanStartActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	require.NoError(t, err)
	require.True(t, called)
	require.NotNil(t, out.Result.FinalResponse)
}

func TestPlannerBoundaryOmitsToolResultsField(t *testing.T) {
	t.Parallel()

	planResumeInputType := reflect.TypeOf(planner.PlanResumeInput{})
	_, hasPlannerToolResults := planResumeInputType.FieldByName("ToolResults")
	require.False(t, hasPlannerToolResults, "PlanResumeInput must expose ToolOutputs as its only execution-history field")

	planActivityInputType := reflect.TypeOf(PlanActivityInput{})
	_, hasActivityToolResults := planActivityInputType.FieldByName("ToolResults")
	require.False(t, hasActivityToolResults, "PlanActivityInput must expose ToolOutputs as its only execution-history field")
}

func TestPlanResumeActivityPassesToolOutputs(t *testing.T) {
	called := false
	toolName := tools.Ident("svc.ts.tool")
	resultJSON := rawjson.Message([]byte(`{"status":"ok"}`))
	serverData := rawjson.Message([]byte(`[{"kind":"evidence","audience":"evidence","data":{}}]`))
	total := 17
	bounds := &agent.Bounds{Returned: 10, Total: &total, Truncated: true, RefinementHint: "narrow the window"}
	toolOutputs := []*api.ToolOutputRef{{CallRunID: "run-123", ResultRunID: "run-123", ToolCallID: "call-1"}}
	pl := &stubPlanner{resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
		called = true
		require.NotNil(t, input)
		require.True(t, input.SynthesisOnly)
		require.Len(t, input.ToolOutputs, 1)
		require.Equal(t, toolName, input.ToolOutputs[0].Name)
		require.Equal(t, "call-1", input.ToolOutputs[0].ToolCallID)
		require.JSONEq(t, `{"from":"test"}`, string(input.ToolOutputs[0].Payload))
		require.JSONEq(t, `{"status":"ok"}`, string(input.ToolOutputs[0].Result))
		require.JSONEq(t, `[{"kind":"evidence","audience":"evidence","data":{}}]`, string(input.ToolOutputs[0].ServerData))
		require.NotNil(t, input.ToolOutputs[0].Bounds)
		require.True(t, input.ToolOutputs[0].Bounds.Truncated)
		require.Equal(t, "narrow the window", input.ToolOutputs[0].Bounds.RefinementHint)
		return &planner.PlanResult{
			FinalResponse: &planner.FinalResponse{
				Message: &model.Message{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: "done"}},
				},
			},
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	spec := newAnyJSONSpec(toolName)
	spec.Bounds = &tools.BoundsSpec{}
	spec.CanonicalizeServerData = func(data rawjson.Message) (rawjson.Message, error) {
		return data, nil
	}
	seedTestToolSpecs(rt, spec)
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolCallScheduledEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			toolName,
			"call-1",
			rawjson.Message([]byte(`{"from":"test"}`)),
			"queue",
			"",
			0,
		),
		"",
	))
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolResultReceivedEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"run-123",
			toolName,
			"call-1",
			"",
			resultJSON,
			serverData,
			nil, "preview",
			bounds,
			50*time.Millisecond,
			nil,
			nil,
		),
		"",
	))
	input := PlanActivityInput{
		AgentID:       "service.agent",
		RunID:         "run-123",
		RunContext:    run.Context{RunID: "run-123", Attempt: 3},
		ToolOutputs:   toolOutputs,
		SynthesisOnly: true,
	}
	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	require.NoError(t, err)
	require.True(t, called)
	require.NotNil(t, out.Result.FinalResponse)
}

func TestPlanResumeActivityAdvancesEmptyContinuationBeforePlanner(t *testing.T) {
	const nextCursorValue = "next-page"

	plannerCalled := false
	pl := &stubPlanner{resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
		plannerCalled = true
		return nil, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	historyProvider := &historyCountingClient{}
	compress := Compress(historyTestClient(t, historyProvider), HistoryCompressionConfig{
		CompressAtMaxInputTokens: 30,
		KeepMaxTurns:             1,
	})
	historyCalls := 0
	reg := rt.agents["service.agent"]
	reg.Policy.History = func(ctx context.Context, request *model.Request, counter model.TokenCounter, prior *HistorySummary) (HistoryResult, error) {
		historyCalls++
		return compress(ctx, request, counter, prior)
	}
	rt.agents["service.agent"] = reg
	search, continuation := continuationTestSpecs()
	seedTestToolSpecs(rt, search, continuation)
	seedTestToolDefinitions(rt, search, continuation)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{
		"service.agent": {search, continuation},
	}
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolCallScheduledEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			search.Name,
			"source-1",
			rawjson.Message(`{"query":"alarms"}`),
			"queue",
			"",
			0,
		),
		"",
	))
	nextCursor := nextCursorValue
	resultJSON := rawjson.Message(`{"items":[]}`)
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolResultReceivedEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"run-123",
			search.Name,
			"source-1",
			"",
			resultJSON,
			nil,
			nil, "",
			&agent.Bounds{Returned: 0, Truncated: true, NextCursor: &nextCursor},
			0,
			nil,
			nil,
		),
		"",
	))

	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{AgentID: "service.agent", RunID: "run-123", RunContext: run.Context{RunID: "run-123"}, ToolOutputs: []*api.ToolOutputRef{{
		CallRunID:   "run-123",
		ResultRunID: "run-123",
		ToolCallID:  "source-1",
	}}}, []*model.Message{
		userMsg("Find prior results."),
		assistantTextMsg("Prior results."),
		userMsg("Search the next period."),
		assistantTextMsg("Checking the next page."),
	}))
	require.NoError(t, err)
	require.False(t, plannerCalled)
	require.Zero(t, historyCalls)
	require.Empty(t, historyProvider.countedAll)
	require.Nil(t, historyProvider.summarized)
	require.Len(t, out.Result.ToolCalls, 1)
	require.Equal(t, genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))}, out.Result.ToolCalls[0].Subject)
	_, err = genrunidentity.EncodeRunSubject(&out.Result.ToolCalls[0].Subject)
	require.NoError(t, err)
	require.Equal(t, continuation.Name, out.Result.ToolCalls[0].Name)
	require.Equal(t, "source-1", out.Result.ToolCalls[0].ContinuationRootToolCallID)
	require.JSONEq(t, `{"cursor":"`+nextCursorValue+`"}`, string(out.Result.ToolCalls[0].Payload))
}

func TestPlanResumeActivityAdvertisesOnlyRestrictedCorrectionTool(t *testing.T) {
	first := newAnyJSONSpec("svc.tools.first")
	wrong := newAnyJSONSpec("svc.tools.wrong")
	second := newAnyJSONSpec("svc.tools.second")
	bookkeeping := newBookkeepingSpec("svc.tools.progress")
	specs := []tools.ToolSpec{first, wrong, second, bookkeeping}

	pl := &stubPlanner{resume: func(_ context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
		definitions := input.Agent.AdvertisedToolDefinitions()
		require.Len(t, definitions, 1)
		require.Equal(t, first.Name.String(), definitions[0].Name)
		require.Len(t, input.ToolOutputs, 2)
		return &planner.PlanResult{ToolCalls: []planner.ToolRequest{{
			Name: first.Name, Payload: rawjson.Message(`{"valid":"first"}`),
		}}}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	seedTestToolSpecs(rt, specs...)
	seedTestToolDefinitions(rt, specs...)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{"service.agent": specs}

	for _, failed := range []struct {
		spec   tools.ToolSpec
		callID string
	}{
		{spec: first, callID: "call-1"},
		{spec: second, callID: "call-2"},
	} {
		require.NoError(t, rt.publishHookErr(
			context.Background(),
			hooks.NewToolCallScheduledEvent(
				"run-123",
				genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
				"",
				failed.spec.Name,
				failed.callID,
				rawjson.Message(`{"invalid":true}`),
				"queue",
				"",
				0,
			),
			"",
		))
		require.NoError(t, rt.publishHookErr(
			context.Background(),
			hooks.NewToolResultReceivedEvent(
				"run-123",
				genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
				"",
				"run-123",
				failed.spec.Name,
				failed.callID,
				"",
				nil,
				nil,
				nil, "",
				nil,
				0,
				nil,
				testToolFailure(planner.FailureInvalidCall, planner.RecoveryCorrectCall, "invalid call"),
			),
			"",
		))
	}

	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123", Attempt: 2},
		Policy:     &PolicyOverrides{RestrictToTool: first.Name},
		ToolOutputs: []*api.ToolOutputRef{
			{CallRunID: "run-123", ResultRunID: "run-123", ToolCallID: "call-1"},
			{CallRunID: "run-123", ResultRunID: "run-123", ToolCallID: "call-2"},
		},
	}, nil))
	require.NoError(t, err)
	require.Nil(t, out.OutputContractFailure)
	require.Len(t, out.Result.ToolCalls, 1)
}

func TestPlanResumeActivityEnforcesSynthesisOnly(t *testing.T) {
	pl := &stubPlanner{resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
		return &planner.PlanResult{
			ToolCalls: []planner.ToolRequest{{
				Name:            "svc.other.tool",
				ModelToolCallID: "other-1",
				Payload:         rawjson.Message(`{}`),
			}},
		}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)

	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:       "service.agent",
		RunID:         "run-123",
		RunContext:    run.Context{RunID: "run-123", Attempt: 3},
		SynthesisOnly: true,
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
}

func TestPlanResumeActivityFailsWhenCanonicalToolResultIsMissing(t *testing.T) {
	rt := newTestRuntimeWithPlanner("service.agent", &stubPlanner{})
	seedTestToolSpecs(rt, newAnyJSONSpec("svc.ts.tool"))
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolCallScheduledEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"svc.ts.tool",
			"call-1",
			rawjson.Message([]byte(`{"from":"test"}`)),
			"queue",
			"",
			0,
		),
		"",
	))
	input := PlanActivityInput{
		AgentID: "service.agent",
		RunID:   "run-123",
		RunContext: run.Context{
			RunID:   "run-123",
			Attempt: 1,
		},
		ToolOutputs: []*api.ToolOutputRef{{CallRunID: "run-123", ResultRunID: "run-123", ToolCallID: "call-1"}},
	}

	_, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing canonical tool result in run log")
}

func TestPlanResumeActivityHydratesSuccessfulResultFromCanonicalRunlog(t *testing.T) {
	resultJSON := rawjson.Message(`{"ok":true}`)
	called := false
	pl := &stubPlanner{resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
		called = true
		require.Len(t, input.ToolOutputs, 1)
		require.Equal(t, "call-1", input.ToolOutputs[0].ToolCallID)
		require.JSONEq(t, string(resultJSON), string(input.ToolOutputs[0].Result))
		require.JSONEq(t, `[{"kind":"evidence","audience":"evidence","data":{}}]`, string(input.ToolOutputs[0].ServerData))
		return &planner.PlanResult{ToolCalls: []planner.ToolRequest{{
			Name:            "svc.other.tool",
			ModelToolCallID: "other-1",
			Payload:         rawjson.Message(`{}`),
		}}}, nil
	}}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	source := newAnyJSONSpec("svc.ts.tool")
	source.CanonicalizeServerData = func(data rawjson.Message) (rawjson.Message, error) {
		return data, nil
	}
	other := newAnyJSONSpec("svc.other.tool")
	seedTestToolSpecs(rt, source, other)
	seedTestToolDefinitions(rt, source, other)
	rt.agentToolSpecs = map[agent.Ident][]tools.ToolSpec{"service.agent": {source, other}}
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolCallScheduledEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"svc.ts.tool",
			"call-1",
			rawjson.Message([]byte(`{"from":"test"}`)),
			"queue",
			"",
			0,
		),
		"",
	))
	require.NoError(t, rt.publishHookErr(
		context.Background(),
		hooks.NewToolResultReceivedEvent(
			"run-123",
			genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("service.agent"))},
			"",
			"run-123",
			"svc.ts.tool",
			"call-1",
			"",
			resultJSON,
			rawjson.Message([]byte(`[{"kind":"evidence","audience":"evidence","data":{}}]`)),
			nil, "preview",
			nil,
			0,
			nil,
			nil,
		),
		"",
	))
	input := PlanActivityInput{
		AgentID:     "service.agent",
		RunID:       "run-123",
		RunContext:  run.Context{RunID: "run-123", Attempt: 2},
		ToolOutputs: []*api.ToolOutputRef{{CallRunID: "run-123", ResultRunID: "run-123", ToolCallID: "call-1"}},
	}

	_, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	require.NoError(t, err)
	require.True(t, called)
}

func TestBuildPlannerToolOutputRecordsEncodesCompleteResult(t *testing.T) {
	t.Parallel()
	const runID = "run-123"

	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
	}
	seedTestToolSpecs(rt, newAnyJSONSpec("svc.ts.tool"))

	records := stepToolRecordsForTest(
		t,
		[]ToolCall{
			{
				Name:       "svc.ts.tool",
				ToolCallID: "call-1",
				Payload:    rawjson.Message([]byte(`{"from":"test"}`)),
			},
		},
		[]*planner.ToolResult{
			{
				Name:       "svc.ts.tool",
				ToolCallID: "call-1",
				Result:     map[string]any{"status": "ok"},
				ServerData: rawjson.Message([]byte(`[{"kind":"evidence"}]`)),
			},
		},
	)
	records[0].callRunID = runID
	records[0].resultRunID = runID
	outputs, err := rt.buildPlannerToolOutputRecords(records)
	require.NoError(t, err)
	require.Len(t, outputs, 1)
	require.JSONEq(t, `{"status":"ok"}`, string(outputs[0].Result))
	require.JSONEq(t, `[{"kind":"evidence"}]`, string(outputs[0].ServerData))
}

func TestBuildPlannerToolOutputRecordsSkipsBookkeepingResults(t *testing.T) {
	t.Parallel()
	const runID = "run-123"

	rt := &Runtime{
		logger:  telemetry.NoopLogger{},
		metrics: telemetry.NoopMetrics{},
		tracer:  telemetry.NoopTracer{},
	}
	seedTestToolSpecs(
		rt,
		newAnyJSONSpec("svc.ts.tool"),
		func() tools.ToolSpec {
			spec := newAnyJSONSpec("workflow.progress.set_step_status")
			spec.Bookkeeping = true
			return spec
		}(),
	)

	records := stepToolRecordsForTest(
		t,
		[]ToolCall{
			{
				Name:       "svc.ts.tool",
				ToolCallID: "call-1",
				Payload:    rawjson.Message([]byte(`{"from":"test"}`)),
			},
			{
				Name:       "workflow.progress.set_step_status",
				ToolCallID: "call-2",
				Payload:    rawjson.Message([]byte(`{"step":"verify"}`)),
			},
		},
		[]*planner.ToolResult{
			{
				Name:       "svc.ts.tool",
				ToolCallID: "call-1",
				Result:     map[string]any{"status": "ok"},
			},
			{
				Name:       "workflow.progress.set_step_status",
				ToolCallID: "call-2",
				Result:     map[string]any{"ok": true},
			},
		},
	)
	for i := range records {
		records[i].callRunID = runID
		records[i].resultRunID = runID
	}
	outputs, err := rt.buildPlannerToolOutputRecords(records)
	require.NoError(t, err)
	require.Len(t, outputs, 1)
	require.Equal(t, "call-1", outputs[0].ToolCallID)
	require.Equal(t, tools.Ident("svc.ts.tool"), outputs[0].Name)
}

func TestBuildNextResumeRequestCarriesTurnScopedRecoveryIdentity(t *testing.T) {
	t.Parallel()

	base := &workflowConversation{finalization: &workflowFinalizationState{}, RunContext: run.Context{RunID: "run-123"}}
	nextAttempt := 1
	recovery := []*planner.ToolOutput{{
		Name:       "svc.tools.rejected",
		ToolCallID: "call-rejected",
		Failure: testToolFailure(
			planner.FailureDomainRejection,
			planner.RecoveryReplan,
			"use another capability",
		),
	}}

	req, err := (&Runtime{}).buildNextResumeRequest(
		"service.agent",
		base,
		&PolicyOverrides{RestrictToTool: "svc.tools.first"},
		nil,
		recovery,
		false,
		nil,
		nil,
		&nextAttempt,
	)
	require.NoError(t, err)
	require.Equal(t, tools.Ident("svc.tools.first"), req.Policy.RestrictToTool)
	require.Equal(t, []string{"call-rejected"}, req.RecoveryToolCallIDs)

	recovery[0].ToolCallID = mutatedTestValue
	require.Equal(t, []string{"call-rejected"}, req.RecoveryToolCallIDs)
}

func TestBuildNextResumeRequestRejectsNilToolOutputEntry(t *testing.T) {
	t.Parallel()

	rt := &Runtime{}
	base := &workflowConversation{
		finalization: &workflowFinalizationState{},
		RunContext: run.Context{
			RunID:     "run-123",
			SessionID: "sess-1",
		},
	}
	nextAttempt := 1

	_, err := rt.buildNextResumeRequest(
		"svc.agent",
		base,
		nil,
		[]*planner.ToolOutput{nil},
		nil,
		false,
		nil,
		nil,
		&nextAttempt,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "nil tool output")
}

func TestPlanResumeActivityUsesProviderNeutralTranscriptValidation(t *testing.T) {
	t.Parallel()

	rt := newTestRuntimeWithPlanner("svc.agent", &stubPlanner{})
	input := seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID: "svc.agent", RunID: "run-123",
		RunContext: run.Context{
			RunID:     "run-123",
			SessionID: "sess-1",
		},
	}, []*model.Message{{
		Role:  model.ConversationRoleAssistant,
		Parts: []model.Part{model.ToolUsePart{ID: "call-1", Name: "svc.tool", Input: rawjson.Message(`{}`)}},
	}})
	_, err := rt.PlanResumeActivity(t.Context(), input)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be followed by user tool_result")
	require.NotContains(t, err.Error(), "Bedrock")
}

func TestPlanResumeActivityRejectsEmptyRawJSONPayloads(t *testing.T) {
	pl := &stubPlanner{
		resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
			return &planner.PlanResult{
				ToolCalls: []planner.ToolRequest{
					{
						ModelToolCallID: "tool-call",
						Name:            "svc.other.tool",
						Payload:         rawjson.Message([]byte{}),
					},
				},
				Await: planner.NewAwait(
					planner.AwaitQuestionsItem(&planner.AwaitQuestions{
						ID:              "await-q",
						ToolName:        "assistant.ask_question",
						ModelToolCallID: "call-q",
						Payload:         rawjson.Message([]byte{}),
					}),
					planner.AwaitExternalToolsItem(&planner.AwaitExternalTools{
						ID: "await-ext",
						Items: []planner.AwaitToolItem{
							{
								Name:            "external.one",
								ModelToolCallID: "call-ext",
								Payload:         rawjson.Message([]byte{}),
							},
						},
					}),
				),
			}, nil
		},
	}
	rt := newTestRuntimeWithPlanner("service.agent", pl)
	input := PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}
	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, input, nil))
	requirePlannerOutputContractFailure(t, out, err)
}

func TestPlanResumeActivityRejectsMissingFinalResponseMessage(t *testing.T) {
	pl := &stubPlanner{
		resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
			return &planner.PlanResult{FinalResponse: &planner.FinalResponse{}}, nil
		},
	}
	rt := newTestRuntimeWithPlanner("service.agent", pl)

	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(t, out, err)
}

func TestPlanResumeActivityRejectsPlannerAuthoredToolUseInFinalResponse(t *testing.T) {
	pl := &stubPlanner{
		resume: func(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
			return &planner.PlanResult{
				FinalResponse: &planner.FinalResponse{Message: &model.Message{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{model.ToolUsePart{
						ID:    "call-1",
						Name:  "svc.lookup",
						Input: rawjson.Message(`{}`),
					}},
				}},
			}, nil
		},
	}
	rt := newTestRuntimeWithPlanner("service.agent", pl)

	out, err := rt.PlanResumeActivity(context.Background(), seedTestPlanInput(t, rt, PlanActivityInput{
		AgentID:    "service.agent",
		RunID:      "run-123",
		RunContext: run.Context{RunID: "run-123"},
	}, nil))

	requirePlannerOutputContractFailure(
		t,
		out,
		err,
	)
}

// requirePlannerOutputContractFailure verifies that the activity returns the
// bounded failure identity the workflow must publish before it stops the run.
func requirePlannerOutputContractFailure(
	t *testing.T,
	out *PlanActivityOutput,
	err error,
) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, out)
	require.Nil(t, out.Result)
	require.NotNil(t, out.OutputContractFailure)
	require.Len(t, out.OutputContractFailure.ReasonSHA256, 64)
	require.Positive(t, out.OutputContractFailure.ReasonSize)
	require.Contains(t, []planner.OutputContractOrigin{
		planner.OutputContractOriginModel,
		planner.OutputContractOriginPlanner,
	}, out.OutputContractFailure.Origin)
	if out.OutputContractFailure.ModelResponseSHA256 == "" {
		require.Empty(t, out.OutputContractFailure.ModelResponseFingerprintVersion)
	} else {
		require.Equal(
			t,
			api.ModelResponseFingerprintVersionV2,
			out.OutputContractFailure.ModelResponseFingerprintVersion,
		)
	}
}
