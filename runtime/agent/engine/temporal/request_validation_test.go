package temporal

// These tests give Temporal a retry policy and verify that a saved local model
// request rejection stops the activity or child workflow after one attempt.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/temporalerrors"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	agentruntime "goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/session"
	storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
)

type (
	requestFailureMessage struct {
		failure *run.Failure
	}
	requestFailurePlanner struct {
		cause   error
		resume  bool
		starts  atomic.Int32
		resumes atomic.Int32
	}
	requestFailureModel struct {
		calls atomic.Int32
	}
)

func TestRequestValidationActivityIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(func(context.Context) error {
		calls.Add(1)
		return temporalerrors.Wrap(model.NewRequestValidationError(errors.New("invalid request")))
	}, activity.RegisterOptions{Name: "reject-request"})
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: time.Second,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		})
		return temporalerrors.Wrap(workflow.ExecuteActivity(ctx, "reject-request").Get(ctx, nil))
	})
	err := env.GetWorkflowError()
	require.Error(t, err)
	assert.True(t, temporalerrors.IsRequestValidation(err))
	assert.EqualValues(t, 1, calls.Load())
	failure := hooks.RunFailureFromError(err)
	assert.Equal(t, hooks.ErrorKindModelRequest, failure.Kind)
	assert.False(t, failure.Retryable)
}

func TestRequestValidationChildIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(func(workflow.Context) error {
		calls.Add(1)
		return temporalerrors.Wrap(model.NewRequestValidationError(errors.New("invalid child request")))
	}, workflow.RegisterOptions{Name: "reject-child-request"})
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
			WorkflowExecutionTimeout: time.Minute,
			RetryPolicy:              &temporal.RetryPolicy{MaximumAttempts: 3},
		})
		return temporalerrors.Wrap(workflow.ExecuteChildWorkflow(ctx, "reject-child-request").Get(ctx, nil))
	})
	err := env.GetWorkflowError()
	require.Error(t, err)
	assert.True(t, temporalerrors.IsRequestValidation(err))
	assert.EqualValues(t, 1, calls.Load())
	failure := hooks.RunFailureFromError(err)
	assert.Equal(t, hooks.ErrorKindModelRequest, failure.Kind)
	assert.False(t, failure.Retryable)
}

// Explicit validation messages must reach stored completion through actual
// planner activity serialization, including a rejection on a later turn.
func TestRequestValidationPlannerPreservesExplicitFailure(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.SetTestTimeout(10 * time.Second)
			env.SetDataConverter(NewAgentDataConverter())
			eng := newTestEngine(t)
			eng.workerFactory = func(_ client.Client, _ string, opts worker.Options) worker.Worker {
				env.SetWorkerOptions(opts)
				return &boundedCompletionWorker{env: env}
			}
			store := storageinmem.New()
			_, err := store.CreateSession(t.Context(), "validation-session", time.Now().UTC())
			require.NoError(t, err)
			rt := agentruntime.New(store, agentruntime.WithEngine(eng), agentruntime.WithLogger(telemetry.NoopLogger{}))
			modelProvider := &requestFailureModel{}
			modelClient, err := model.NewClient(modelProvider)
			require.NoError(t, err)
			require.NoError(t, rt.RegisterModel("synthetic", modelClient))
			failure := &run.Failure{
				Message: "The query option is invalid.", DebugMessage: "private validation sentinel",
				Kind: hooks.ErrorKindModelRequest,
			}
			pl := &requestFailurePlanner{
				resume: resume,
				cause:  fmt.Errorf("prepare query: %w", model.NewRequestValidationError(&requestFailureMessage{failure: failure})),
			}
			spec := anyJSONToolSpec("catalog.lookup")
			require.NoError(t, rt.RegisterToolset(agentruntime.ToolsetRegistration{
				Name: "catalog", Specs: []tools.ToolSpec{spec},
				Execute: func(context.Context, *agentruntime.ToolCall) (*agentruntime.ToolExecutionResult, error) {
					return &agentruntime.ToolExecutionResult{ToolResult: &planner.ToolResult{Result: map[string]any{"found": true}}}, nil
				},
			}))
			require.NoError(t, rt.RegisterAgent(t.Context(), agentruntime.AgentRegistration{
				Definition: testTemporalAgentDefinition("validation.agent", "validation.workflow", "default.queue", []tools.ToolSpec{spec}),
				Planner:    pl, WorkflowHandler: rt.ExecuteWorkflow,
				PlanActivityName: "validation.plan", ResumeActivityName: "validation.resume", ExecuteToolActivity: "validation.tool",
				Policy: agentruntime.RunPolicy{MaxToolCalls: 2, MaxRecoveryTurns: 2},
			}))
			input := &api.RunInput{
				Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent("validation.agent"))},
				RunID:   "validation-run", SessionID: "validation-session", TurnID: "validation-turn",
			}
			input.SeedEndID = publishTemporalTestSeed(t, store, "validation.agent", input.RunID, input.SessionID)
			input = prepareAcceptedTestWorkflow(t, env, "validation.workflow", "default.queue", input)
			env.ExecuteWorkflow("validation.workflow", input)
			require.Error(t, env.GetWorkflowError())
			assert.True(t, temporalerrors.IsRequestValidation(env.GetWorkflowError()))
			assert.EqualValues(t, 1, pl.starts.Load())
			assert.Zero(t, modelProvider.calls.Load())
			if resume {
				assert.EqualValues(t, 1, pl.resumes.Load())
			} else {
				assert.Zero(t, pl.resumes.Load())
			}
			meta, err := store.LoadRun(t.Context(), input.RunID)
			require.NoError(t, err)
			assert.Equal(t, session.RunStatusFailed, meta.Status)
			// Read persisted records twice; neither the returned workflow error nor
			// an in-memory carrier substitutes for the saved caller outcome.
			for range 2 {
				page, err := rt.ListRunEvents(t.Context(), input.RunID, "", 100)
				require.NoError(t, err)
				require.Empty(t, page.NextCursor)
				var completed *hooks.RunCompletedEvent
				for _, record := range page.Events {
					if record.Type == hooks.RunCompleted {
						event, err := hooks.DecodeRunlogEvent(record)
						require.NoError(t, err)
						completed = event.(*hooks.RunCompletedEvent)
					}
				}
				require.NotNil(t, completed)
				require.NotNil(t, completed.Failure)
				assert.Equal(t, *failure, *completed.Failure)
				assert.NotContains(t, completed.Failure.Message, "private validation sentinel")
			}
		})
	}
}

func (e *requestFailureMessage) Error() string {
	return e.failure.DebugMessage
}

func (e *requestFailureMessage) RunFailure() *run.Failure {
	return e.failure
}

func (p *requestFailurePlanner) PlanStart(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
	p.starts.Add(1)
	if !p.resume {
		return nil, p.cause
	}
	return &planner.PlanResult{ToolCalls: []planner.ToolRequest{{Name: "catalog.lookup", Payload: rawjson.Message(`{}`)}}}, nil
}

func (p *requestFailurePlanner) PlanResume(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
	p.resumes.Add(1)
	return nil, p.cause
}

func (p *requestFailureModel) Complete(context.Context, *model.Request) (*model.Response, error) {
	p.calls.Add(1)
	return nil, errors.New("unexpected model request")
}

func (p *requestFailureModel) Stream(context.Context, *model.Request) (model.Streamer, error) {
	p.calls.Add(1)
	return nil, errors.New("unexpected model request")
}
