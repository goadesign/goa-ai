package runtime

// A saved final page closes an exact source query, and so does a release that
// changes or removes the declarations its next page needs. These tests use
// independent runtimes and one store to keep completed pages readable through
// two responses, while unmaterialized results still require current contracts.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/api"
	engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/toolregistry/schema"
)

func TestClosedCheckpointPagingAcrossToolReleases(t *testing.T) {
	for _, removed := range []bool{false, true} {
		for _, closed := range []bool{false, true} {
			t.Run(map[bool]string{false: "changed result", true: "removed tools"}[removed]+"/"+map[bool]string{false: "unfinished", true: "closed"}[closed], func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				store := newTestStore()
				source, page := continuationTestSpecs()
				// Only a result-schema change leaves the static page argument
				// executable. The new build then requests the retained cursor's
				// page once under today's contracts, which closes the query.
				pageAction := !closed && !removed
				oldCalls, oldResumes, newCalls, newResumes := 0, 0, 0, 0
				newRuntime := func(old bool) *Runtime {
					rt := New(store, WithEngine(engineinmem.New()))
					specs := []tools.ToolSpec{source, page}
					if !old {
						if removed {
							specs = nil
						} else {
							for i := range specs {
								specs[i].Result.Schema = rawjson.Message(`{"type":"object","required":["current_items"]}`)
								var err error
								specs[i].Result.Codec, err = schema.Codec(specs[i].Result.Schema)
								require.NoError(t, err)
							}
						}
					}
					require.NoError(t, rt.RegisterToolset(ToolsetRegistration{Name: "tools", Specs: specs, Execute: func(_ context.Context, call *ToolCall) (*ToolExecutionResult, error) {
						if !old {
							require.True(t, pageAction, "retained history must not execute again")
							require.Equal(t, page.Name, call.Name)
							require.Contains(t, string(call.Payload), "accepted-third-page")
							newCalls++
							return &ToolExecutionResult{ToolResult: &planner.ToolResult{Name: call.Name, ToolCallID: call.ToolCallID, Result: map[string]any{"current_items": []string{"third"}}, Bounds: &agent.Bounds{Returned: 1}}}, nil
						}
						oldCalls++
						result := &planner.ToolResult{Name: call.Name, ToolCallID: call.ToolCallID, Result: map[string]any{"old_items": []string{"accepted"}}, Bounds: &agent.Bounds{Returned: 1}}
						switch {
						case call.Name == source.Name:
							result.Bounds.Truncated, result.Bounds.NextCursor = true, new("accepted-next-page")
						case !closed:
							result.Bounds.Truncated, result.Bounds.NextCursor = true, new("accepted-third-page")
						}
						if call.Name == page.Name {
							return &ToolExecutionResult{ToolResult: result, Clarification: &ToolClarification{ID: "first", Question: "Which group?"}}, nil
						}
						return &ToolExecutionResult{ToolResult: result}, nil
					}}))
					var requested model.ToolCall
					require.NoError(t, rt.RegisterModel("local", mustTestModelClient(stubModelClient{complete: func(context.Context, *model.Request) (*model.Response, error) {
						return testModelResponse(nil, requested), nil
					}})))
					names := make([]tools.Ident, 0, len(specs))
					for _, spec := range specs {
						names = append(names, spec.Name)
					}
					definition := NewAgentDefinition(AgentRoute{ID: "records.agent", WorkflowName: "records.workflow", DefaultTaskQueue: "test"}, specs, nil, nil, names, nil, nil)
					require.NoError(t, rt.RegisterAgent(ctx, AgentRegistration{Definition: definition, WorkflowHandler: rt.ExecuteWorkflow, PlanActivityName: "records.plan", ResumeActivityName: "records.resume", ExecuteToolActivity: "records.execute", Planner: &stubPlanner{
						start: func(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
							return &planner.PlanResult{ToolCalls: []planner.ToolRequest{{Name: source.Name, Payload: rawjson.Message(`{"query":"accepted"}`)}}}, nil
						},
						resume: func(ctx context.Context, input *planner.PlanResumeInput) (*planner.PlanResult, error) {
							requestPage := func() (*planner.PlanResult, error) {
								actions := historicalActions(input.Agent)
								require.Len(t, actions, 1)
								requested = model.ToolCall{ID: "page", Name: actions[0], Payload: rawjson.Message(`{}`)}
								client, ok := input.Agent.PlannerModelClient("local")
								require.True(t, ok)
								response, err := client.Complete(ctx, &model.Request{Model: "local", Tools: input.Agent.AdvertisedToolDefinitions()})
								if err != nil {
									return nil, err
								}
								call, err := planner.ToolRequestFromModelCall(response.ToolCalls()[0])
								return &planner.PlanResult{ToolCalls: []planner.ToolRequest{call}}, err
							}
							if old {
								oldResumes++
								return requestPage()
							}
							newResumes++
							if pageAction && newResumes == 1 {
								return requestPage()
							}
							retained := input.ToolOutputs
							if pageAction {
								require.Len(t, retained, 3)
								fresh := retained[2]
								require.Nil(t, fresh.Failure)
								require.Equal(t, retained[0].ToolCallID, fresh.ContinuationRootToolCallID)
								require.Contains(t, string(fresh.Result), `"current_items":["third"]`)
								retained = retained[:2]
							}
							// The fresh final page closes the query; removed tools close
							// it like a final page.
							require.Empty(t, historicalActions(input.Agent))
							require.Len(t, retained, 2)
							for _, output := range retained {
								require.Contains(t, string(output.Result), "old_items")
							}
							if !pageAction && newResumes == 1 {
								return &planner.PlanResult{Await: planner.NewAwait(planner.AwaitClarificationItem(&planner.AwaitClarification{ID: "second", Question: "Which range?"}))}, nil
							}
							return finalPlannerResult("Accepted pages remain available."), nil
						},
					}}))
					return rt
				}
				old := newRuntime(true)
				_, err := createSessionForTest(ctx, store, "paging-session")
				require.NoError(t, err)
				first, err := old.MustClient("records.agent").Run(ctx, "paging-session", nil, WithRunID("old"), WithTurnID("old"))
				require.NoError(t, err)
				require.NotNil(t, first.Suspension)
				checkpoint, err := decodeWorkflowCheckpointState(first.Suspension)
				require.NoError(t, err)
				require.Len(t, checkpoint.State.ToolOutputs, 2)
				require.Equal(t, checkpoint.State.ToolOutputs[0].ToolCallID, checkpoint.State.ToolOutputs[1].ContinuationRootToolCallID)
				before, err := json.Marshal(storedToolResults(t, old, "old"))
				require.NoError(t, err)
				current := newRuntime(false)
				testCheckpointPageMaterialization(t, first.Suspension, current.agents["records.agent"].Definition)
				answers := []string{"first", "second"}
				if pageAction {
					answers = answers[:1]
				}
				previous := "old"
				for i, answer := range answers {
					runID := []string{"new-one", "new-two"}[i]
					prepared, err := current.MustClient("records.agent").PrepareContinuation(ctx, "paging-session", previous, runID, runID, &api.PendingInputResponse{Clarification: &api.ClarificationAnswer{ID: answer, Answer: "selected"}}, WorkflowOptions{})
					require.NoError(t, err)
					handle, err := current.MustClient("records.agent").StartPrepared(ctx, prepared)
					require.NoError(t, err)
					out, err := handle.Wait(ctx)
					require.NoError(t, err)
					if i == 0 {
						testRestoredPageAvailability(t, current, runID, checkpoint.State.ToolOutputs, pageAction)
					}
					if i == len(answers)-1 {
						require.Nil(t, out.Suspension)
					} else {
						require.NotNil(t, out.Suspension)
						again, err := decodeWorkflowCheckpointState(out.Suspension)
						require.NoError(t, err)
						require.Equal(t, checkpoint.State.ToolOutputs, again.State.ToolOutputs)
					}
					previous = runID
				}
				after, err := json.Marshal(storedToolResults(t, current, "old"))
				require.NoError(t, err)
				require.Equal(t, sha256.Sum256(before), sha256.Sum256(after))
				require.Equal(t, 2, oldCalls)
				require.Equal(t, 1, oldResumes)
				require.Equal(t, map[bool]int{false: 0, true: 1}[pageAction], newCalls)
				require.Equal(t, 2, newResumes)
			})
		}
	}
}

// testRestoredPageAvailability asks the recorded availability decision, which a
// failed finish uses before choosing recovery, about the outputs a checkpoint
// restored. It reads history only up to the resumed run's first record, before
// that run requests any page.
func testRestoredPageAvailability(t *testing.T, rt *Runtime, runID string, restored []*planner.ToolOutput, want bool) {
	t.Helper()
	start, err := rt.Store.ListRunRecords(t.Context(), runID, "", 1)
	require.NoError(t, err)
	require.Len(t, start.Events, 1)
	refs := make([]*api.ToolOutputRef, 0, len(restored))
	for _, output := range restored {
		refs = append(refs, &api.ToolOutputRef{CallRunID: output.CallRunID, ResultRunID: output.ResultRunID, ToolCallID: output.ToolCallID})
	}
	available, err := rt.continuationAvailableActivity(t.Context(), &api.ContinuationActivityInput{
		AgentID: "records.agent", RunContext: run.Context{RunID: runID, SessionID: "paging-session"},
		HistoryEndID: start.Events[0].ID, ToolOutputs: refs,
	})
	require.NoError(t, err)
	require.Equal(t, want, available)
}

// testCheckpointPageMaterialization removes transcript progress while keeping
// the accepted page event, then proves an unmaterialized result cannot close the
// source cursor or bypass current input and result validation.
func testCheckpointPageMaterialization(t *testing.T, suspension *api.RunSuspension, definition AgentDefinition) {
	t.Helper()
	for _, materialized := range []bool{false, true} {
		checkpoint, err := decodeWorkflowCheckpointState(suspension)
		require.NoError(t, err)
		checkpoint.Batch.Recorded = 0
		checkpoint.State.ToolOutputs = checkpoint.State.ToolOutputs[:1]
		checkpoint.State.ToolEvents = checkpoint.State.ToolEvents[:1]
		if !materialized {
			checkpoint.Batch.Records[0].ResultRecord = nil
			checkpoint.Batch.Records[0].ResultPublished = false
		}
		uses, err := checkpointInputConsumers(checkpoint)
		require.NoError(t, err)
		source := checkpoint.State.ToolOutputs[0].ToolCallID
		page := checkpoint.Batch.Records[0].Call.ToolCallID
		require.False(t, uses.current[source], "a completed source is history; the page action owns its cursor")
		require.Equal(t, !materialized, uses.current[page])
		if materialized {
			require.NoError(t, validateCheckpointToolValues(checkpoint, definition))
		} else {
			require.Error(t, validateCheckpointToolValues(checkpoint, definition))
		}
	}
}

func TestClosedPagingRetainedOutputsAndLiveCalls(t *testing.T) {
	rt := New(newTestStore())
	source := sourceContinuationOutput("records.find", "source", `{"old_query":"accepted"}`, "next")
	source.CallRunID, source.ResultRunID = "old", "old"
	page := &planner.ToolOutput{Name: "records.page", ToolCallID: "page", ContinuationRootToolCallID: "source", CallRunID: "old", ResultRunID: "old", Bounds: &agent.Bounds{Returned: 1}}
	outputs := []*planner.ToolOutput{source, page}
	input := &resolvedPlanActivityInput{PlanActivityInput: &PlanActivityInput{RunID: "current"}}
	selected, err := rt.selectHistoricalContinuations(input, outputs, nil)
	require.NoError(t, err)
	require.Empty(t, selected)
	page.ResultRunID = "current"
	_, err = rt.selectHistoricalContinuations(input, outputs, nil)
	require.ErrorContains(t, err, "current paging output references unregistered tool")
	page.ResultRunID, page.ContinuationRootToolCallID = "old", "wrong-source"
	_, err = rt.selectHistoricalContinuations(input, outputs, nil)
	require.ErrorContains(t, err, "unknown source tool call")
}
