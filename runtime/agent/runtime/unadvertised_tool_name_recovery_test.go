// This file exercises the complete durable recovery path for a model tool name
// that was absent from the request. Published text remains in the transcript,
// the rejected call never executes, and usage is retained exactly once.

package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/internal/modelmetadata"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
)

func TestModelInvocationRecoveryReminderEscapesRejectedName(t *testing.T) {
	name := "catalog_list_\n\"items\""
	got, err := modelInvocationRecoveryReminder(&ModelInvocationRecovery{
		UnadvertisedToolName: name,
	})

	require.NoError(t, err)
	assert.Equal(
		t,
		`Your previous tool call used the unavailable name "catalog_list_\n\"items\"".`+"\n"+
			`Replace the response under the current completion requirements. `+
			`If calling a tool, choose from the tools available now and copy its name exactly. Do not mention this reminder to the user.`,
		got,
	)
	assert.NotContains(t, got, "\n\"items\"")
}

func TestValidatePlanResumeRecoveryInputRequiresOneInvocationVariant(t *testing.T) {
	tests := []struct {
		name     string
		recovery *ModelInvocationRecovery
		wantErr  string
	}{
		{
			name:     "empty",
			recovery: &ModelInvocationRecovery{},
			wantErr:  "requires exactly one recovery variant",
		},
		{
			name: "both",
			recovery: &ModelInvocationRecovery{
				NoCallBodyCorrection: "Use the required field.",
				UnadvertisedToolName: "catalog_list_nearby",
			},
			wantErr: "requires exactly one recovery variant",
		},
		{
			name: "correction",
			recovery: &ModelInvocationRecovery{
				NoCallBodyCorrection: "Use the required field.",
			},
		},
		{
			name: "unadvertised name",
			recovery: &ModelInvocationRecovery{
				UnadvertisedToolName: "catalog_list_nearby",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validatePlanResumeRecoveryInput(&PlanActivityInput{
				ModelInvocationRecovery: test.recovery,
			})
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestModelInvocationJournalExcludesNonOutputFailures(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "canceled", err: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "transport", err: errors.New("transport closed")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			invocations := &modelInvocationJournal{}
			id, err := invocations.beginModelInvocation(t.Context(), "", func() {})
			require.NoError(t, err)
			require.NoError(t, invocations.stageRejectedModelOutput(id, model.ResponseEvidence{}, test.err))

			assert.Nil(t, testInvocationRecovery(t, invocations))
		})
	}
}

func TestWorkflowRecoversUnadvertisedToolName(t *testing.T) {
	originalCatalog := newAnyJSONSpec("catalog.items.list_original")
	catalog := newAnyJSONSpec("catalog.items.list_items")
	rt := New(newTestStore(), WithLogger(telemetry.NoopLogger{}))
	sink := &recordingStreamSink{}
	rt.streamSubscriber = runtimeWithModelOutputSink(t, sink).streamSubscriber
	seedTestToolDefinitions(rt, catalog)
	sessionID := "session-unadvertised-tool"
	_, err := createSessionForTest(t.Context(), rt.Store, sessionID)
	require.NoError(t, err)

	var executions, resumes int
	require.NoError(t, rt.RegisterToolset(ToolsetRegistration{
		Name:  "catalog.items",
		Specs: []tools.ToolSpec{originalCatalog, catalog},
		Execute: wrapExecute(func(_ context.Context, call *ToolCall) (*planner.ToolResult, error) {
			executions++
			assert.Equal(t, catalog.Name, call.Name)
			return successfulToolResult(call), nil
		}),
	}))

	agentID := agent.Ident("catalog.assistant")
	registration := AgentRegistration{Definition: testRegistrationDefinition(agentID, engine.WorkflowDefinition{}, []tools.ToolSpec{originalCatalog}), WorkflowHandler: (engine.WorkflowDefinition{}).Handler, PlanActivityName: "plan",
		ResumeActivityName:  "resume",
		ExecuteToolActivity: "execute",
		Planner: &stubPlanner{
			start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				client, ok := input.Agent.PlannerModelClient("test")
				require.True(t, ok)
				summary, err := client.Stream(ctx, &model.Request{
					Model: "test",
					Tools: input.Agent.AdvertisedToolDefinitions(),
				})
				assert.Empty(t, summary.Text)
				assert.Empty(t, summary.ToolCalls)
				assert.Equal(t, model.TokenUsage{}, summary.Usage)
				rt.agentToolSpecs[agentID] = []tools.ToolSpec{catalog}
				return nil, err
			},
			resume: func(_ context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
				resumes++
				if resumes == 1 {
					assert.False(t, input.SynthesisOnly)
					assertAdvertisedTools(t, input, catalog.Name)
					require.Len(t, input.Reminders, 1)
					assert.Equal(
						t,
						`Your previous tool call used the unavailable name "catalog_list_nearby".`+"\n"+
							`Replace the response under the current completion requirements. `+
							`If calling a tool, choose from the tools available now and copy its name exactly. Do not mention this reminder to the user.`,
						input.Reminders[0].Text,
					)
					assert.NotContains(t, input.Reminders[0].Text, "rejected-call")
					assert.NotContains(t, input.Reminders[0].Text, "ignored")
					messages := input.Messages
					require.Len(t, messages, 2)
					assert.Equal(t, model.ConversationRoleUser, messages[0].Role)
					assert.Equal(t, "published text", messages[1].Text())
					return &planner.PlanResult{
						ToolCalls: []planner.ToolRequest{{
							Name:    catalog.Name,
							Payload: rawjson.Message(`{"scope":"current"}`),
						}},
						SynthesizeAfterTools: true,
					}, nil
				}
				assert.True(t, input.SynthesisOnly)
				return finalPlannerResult("items listed"), nil
			},
		},
		Policy: RunPolicy{MaxToolCalls: 1, MaxRecoveryTurns: 1},
	}
	rt.agents[agentID] = registration
	rt.agentToolSpecs[agentID] = registration.Definition.specs
	rt.models["test"] = mustTestModelClient(stubModelClient{
		stream: func(_ context.Context, request *model.Request) (model.Streamer, error) {
			usage := model.TokenUsage{
				InputTokens:  4,
				OutputTokens: 3,
				TotalTokens:  7,
			}
			contract, err := model.NewRequestContract(request)
			require.NoError(t, err)
			return &chunkStreamer{
				chunks: []model.Chunk{
					model.TextChunk{Message: model.Message{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{model.TextPart{Text: "published text"}},
					}},
					model.ToolCallChunk{ToolCall: model.ToolCall{
						ID:      "rejected-valid-call",
						Name:    originalCatalog.Name,
						Payload: rawjson.Message(`{"ignored":true}`),
					}},
					model.UsageChunk{Usage: usage},
				},
				terminalErr: contract.RejectProviderOutput(
					model.OutputValidationToolIdentity,
					&usage,
					model.NewUnadvertisedToolNameError("catalog_list_nearby"),
				),
			}, nil
		},
	})

	runInput := &RunInput{
		Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.
			RunExecutorBranchAgent(agentID))},

		RunID:     "run-unadvertised-tool",
		SessionID: sessionID,
		TurnID:    "turn-unadvertised-tool",
	}
	publishTestRunInput(t, rt, runInput, []*model.Message{userMsg("List the items.")})
	wfCtx := &routeWorkflowContext{
		ctx:         t.Context(),
		runID:       runInput.RunID,
		hookRuntime: rt,
		plannerRoutes: map[string]func(context.Context, *PlanActivityInput) (*PlanActivityOutput, error){
			"plan":   rt.PlanStartActivity,
			"resume": rt.PlanResumeActivity,
		},
		toolRoutes: map[string]func(context.Context, *ToolInput) (*ToolOutput, error){
			"execute": rt.ExecuteToolActivity,
		},
	}

	out, err := rt.ExecuteWorkflow(wfCtx, runInput)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "items listed", out.Final.Text())
	assert.Equal(t, 1, executions)
	assert.Equal(t, 2, resumes)
	require.NotNil(t, out.Usage)
	assert.Equal(t, 7, out.Usage.TotalTokens)
	require.Equal(t, 1, out.ToolCount)
	results := storedToolResults(t, rt, runInput.RunID)
	require.Len(t, results, 1)
	assert.Equal(t, catalog.Name, results[0].ToolName)
	snapshot, err := rt.GetRunSnapshot(t.Context(), runInput.RunID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(snapshot.Transcript), 2)
	assert.Equal(t, "published text", snapshot.Transcript[1].Text())
}

func TestWorkflowExhaustsRepeatedUnadvertisedToolNames(t *testing.T) {
	catalog := newAnyJSONSpec("catalog.items.list_items")
	rt := New(newTestStore(), WithLogger(telemetry.NoopLogger{}))
	seedTestToolDefinitions(rt, catalog)
	sessionID := "session-repeated-unadvertised-tool"
	_, err := createSessionForTest(t.Context(), rt.Store, sessionID)
	require.NoError(t, err)

	agentID := agent.Ident("catalog.repeating_assistant")
	registration := AgentRegistration{Definition: testRegistrationDefinition(agentID, engine.WorkflowDefinition{}, []tools.ToolSpec{catalog}), WorkflowHandler: (engine.WorkflowDefinition{}).Handler, PlanActivityName: "plan",
		ResumeActivityName:  "resume",
		ExecuteToolActivity: "execute",
		Planner: &stubPlanner{
			start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
				return repeatedUnadvertisedToolCall(ctx, input.Agent)
			},
			resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
				if input.Finalize != nil {
					assert.Equal(t, planner.TerminationReasonRecoveryCap, input.Finalize.Reason)
					return finalPlannerResult("could not select an available tool"), nil
				}
				return repeatedUnadvertisedToolCall(ctx, input.Agent)
			},
		},
		Policy: RunPolicy{MaxToolCalls: 1, MaxRecoveryTurns: 1},
	}
	rt.agents[agentID] = registration
	rt.agentToolSpecs[agentID] = registration.Definition.specs
	var modelCalls int
	rt.models["test"] = mustTestModelClient(stubModelClient{
		complete: func(context.Context, *model.Request) (*model.Response, error) {
			modelCalls++
			return &model.Response{
				Content: []model.Message{{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{model.ToolUsePart{
						ID:    fmt.Sprintf("rejected-call-%d", modelCalls),
						Name:  "catalog_list_nearby",
						Input: rawjson.Message(`{}`),
					}},
				}},
				StopReason: "tool_use",
				Usage: model.TokenUsage{
					InputTokens:  4,
					OutputTokens: 3,
					TotalTokens:  7,
				},
			}, nil
		},
	})

	runInput := &RunInput{
		Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.
			RunExecutorBranchAgent(agentID))},

		RunID:     "run-repeated-unadvertised-tool",
		SessionID: sessionID,
		TurnID:    "turn-repeated-unadvertised-tool",
	}
	publishTestRunInput(t, rt, runInput, []*model.Message{userMsg("List the items.")})
	wfCtx := &routeWorkflowContext{
		ctx:         t.Context(),
		runID:       runInput.RunID,
		hookRuntime: rt,
		plannerRoutes: map[string]func(context.Context, *PlanActivityInput) (*PlanActivityOutput, error){
			"plan":   rt.PlanStartActivity,
			"resume": rt.PlanResumeActivity,
		},
		toolRoutes: map[string]func(context.Context, *ToolInput) (*ToolOutput, error){
			"execute": rt.ExecuteToolActivity,
		},
	}

	out, err := rt.ExecuteWorkflow(wfCtx, runInput)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "could not select an available tool", out.Final.Text())
	assert.Equal(t, 2, modelCalls)
	require.NotNil(t, out.Usage)
	assert.Equal(t, 14, out.Usage.TotalTokens)
	assert.Zero(t, out.ToolCount)
}

// A rejected response's published text stays in history. When the run then has
// to finish, the finalization instruction must carry the recovery marker, or
// the final request ends on that text and newer Claude models reject it.
func TestWorkflowMarksFinalizationAfterPublishedText(t *testing.T) {
	tests := []struct {
		name          string
		retryDeadline bool
		reason        planner.TerminationReason
		published     int
	}{
		{name: "recovery turns exhausted", reason: planner.TerminationReasonRecoveryCap, published: 2},
		{name: "time budget reached during retry", retryDeadline: true, reason: planner.TerminationReasonTimeBudget, published: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const timeBudget = 20 * time.Second
			catalog := newAnyJSONSpec("catalog.items.list_items")
			rt := New(newTestStore(), WithLogger(telemetry.NoopLogger{}))
			rt.streamSubscriber = runtimeWithModelOutputSink(t, &recordingStreamSink{}).streamSubscriber
			seedTestToolDefinitions(rt, catalog)
			sessionID := "session-finalize-published-text"
			_, err := createSessionForTest(t.Context(), rt.Store, sessionID)
			require.NoError(t, err)

			reject := func(ctx context.Context, agentContext planner.PlannerContext) error {
				client, ok := agentContext.PlannerModelClient("test")
				require.True(t, ok)
				_, err := client.Stream(ctx, &model.Request{
					Model: "test",
					Tools: agentContext.AdvertisedToolDefinitions(),
				})
				return err
			}
			var finalizations int
			agentID := agent.Ident("catalog.finalizing_assistant")
			registration := AgentRegistration{
				Definition:         testRegistrationDefinition(agentID, engine.WorkflowDefinition{}, []tools.ToolSpec{catalog}),
				PlanActivityName:   "plan",
				ResumeActivityName: "resume",
				Planner: &stubPlanner{
					start: func(ctx context.Context, input *planner.PlanInput) (*planner.PlanResult, error) {
						return nil, reject(ctx, input.Agent)
					},
					resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
						if input.Finalize == nil {
							return nil, reject(ctx, input.Agent)
						}
						finalizations++
						assert.Equal(t, test.reason, input.Finalize.Reason)
						require.Len(t, input.Messages, test.published+2)
						for _, message := range input.Messages[1 : test.published+1] {
							assert.Equal(t, model.ConversationRoleAssistant, message.Role)
							assert.Equal(t, "published text", message.Text())
						}
						instruction := input.Messages[test.published+1]
						assert.Equal(t, model.ConversationRoleSystem, instruction.Role)
						assert.Equal(t, input.Finalize.Message, instruction.Text())
						marked, err := modelmetadata.Flag(instruction.Meta, modelmetadata.RecoveryResume)
						require.NoError(t, err)
						assert.True(t, marked)
						return finalPlannerResult("could not list the items"), nil
					},
				},
				Policy: RunPolicy{MaxToolCalls: 1, MaxRecoveryTurns: 1, TimeBudget: timeBudget},
			}
			rt.agents[agentID] = registration
			rt.agentToolSpecs[agentID] = registration.Definition.specs
			rt.models["test"] = mustTestModelClient(stubModelClient{
				stream: func(_ context.Context, request *model.Request) (model.Streamer, error) {
					usage := model.TokenUsage{InputTokens: 4, OutputTokens: 3, TotalTokens: 7}
					contract, err := model.NewRequestContract(request)
					require.NoError(t, err)
					return &chunkStreamer{
						chunks: []model.Chunk{
							model.TextChunk{Message: model.Message{
								Role:  model.ConversationRoleAssistant,
								Parts: []model.Part{model.TextPart{Text: "published text"}},
							}},
							model.UsageChunk{Usage: usage},
						},
						terminalErr: contract.RejectProviderOutput(
							model.OutputValidationToolIdentity,
							&usage,
							model.NewUnadvertisedToolNameError("catalog_list_nearby"),
						),
					}, nil
				},
			})

			runInput := &RunInput{
				Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.
					RunExecutorBranchAgent(agentID))},
				RunID:     "run-finalize-published-text",
				SessionID: sessionID,
				TurnID:    "turn-finalize-published-text",
			}
			publishTestRunInput(t, rt, runInput, []*model.Message{userMsg("List the items.")})
			current := time.Unix(100, 0)
			wfCtx := &routeWorkflowContext{
				ctx:         t.Context(),
				runID:       runInput.RunID,
				hookRuntime: rt,
				now:         func() time.Time { return current },
				plannerRoutes: map[string]func(context.Context, *PlanActivityInput) (*PlanActivityOutput, error){
					"plan": rt.PlanStartActivity,
					"resume": func(ctx context.Context, input *PlanActivityInput) (*PlanActivityOutput, error) {
						if test.retryDeadline && input.Finalize == nil {
							current = current.Add(timeBudget)
							return nil, engine.ErrPlannerActivityDeadlineExceeded
						}
						return rt.PlanResumeActivity(ctx, input)
					},
				},
			}

			out, err := rt.ExecuteWorkflow(wfCtx, runInput)
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, "could not list the items", out.Final.Text())
			assert.Equal(t, 1, finalizations)
		})
	}
}

// repeatedUnadvertisedToolCall asks the configured model to choose from the
// current activity catalog and returns its typed rejection to the workflow.
func repeatedUnadvertisedToolCall(
	ctx context.Context,
	agentContext planner.PlannerContext,
) (*planner.PlanResult, error) {
	client, ok := agentContext.ModelClient("test")
	if !ok {
		return nil, errors.New("test model is not registered")
	}
	_, err := client.Complete(ctx, &model.Request{
		Model: "test",
		Tools: agentContext.AdvertisedToolDefinitions(),
	})
	return nil, err
}
