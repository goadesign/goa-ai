// These tests cover an agent's thinking policy: which model calls receive it,
// that a request's own choice is sent unchanged, what registration accepts,
// and what the model-call span records.
package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/telemetry"
)

// TestRunPolicyThinkingReachesOnlyPlannerModelCalls runs one planner activity
// per case and checks the request the provider received, the request history
// selection measured, and the thinking attributes on the call's span.
func TestRunPolicyThinkingReachesOnlyPlannerModelCalls(t *testing.T) {
	policy := &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true}
	own := &model.ThinkingOptions{Effort: model.ThinkingEffortLow}
	for _, tc := range []struct {
		name string
		// policy is the agent's registered RunPolicy.Thinking.
		policy *model.ThinkingOptions
		// planner selects PlannerModelClient; otherwise the call uses ModelClient.
		planner   bool
		streaming bool
		// request is the planner's own Request.Thinking.
		request *model.ThinkingOptions
		// want is the choice the provider and history selection must see.
		want *model.ThinkingOptions
		// wantSource is the recorded source; empty means no thinking attributes.
		wantSource string
	}{
		{
			name:   "planner call without a choice receives the policy",
			policy: policy, planner: true,
			want: policy, wantSource: thinkingSourceRunPolicy,
		},
		{
			name:   "planner stream without a choice receives the policy",
			policy: policy, planner: true, streaming: true,
			want: policy, wantSource: thinkingSourceRunPolicy,
		},
		{
			name:   "planner call keeps its own choice",
			policy: policy, planner: true, request: own,
			want: own, wantSource: thinkingSourceRequest,
		},
		{
			name:   "auxiliary call never receives the policy",
			policy: policy,
		},
		{
			name:   "auxiliary call keeps its own choice",
			policy: policy, request: own,
			want: own, wantSource: thinkingSourceRequest,
		},
		{
			name:    "planner call stays unset without a policy",
			planner: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &requestHistoryProvider{}
			tracer := &recordingTelemetryTracer{}
			var measured []*model.ThinkingOptions
			pl := &stubPlanner{start: func(ctx context.Context, in *planner.PlanInput) (*planner.PlanResult, error) {
				req := &model.Request{Model: "destination-model", Messages: in.Messages, Thinking: tc.request}
				var err error
				switch {
				case tc.planner && tc.streaming:
					client, ok := in.Agent.PlannerModelClient("destination")
					require.True(t, ok)
					_, err = client.Stream(ctx, req)
				case tc.planner:
					client, ok := in.Agent.PlannerModelClient("destination")
					require.True(t, ok)
					_, err = client.Complete(ctx, req)
				default:
					client, ok := in.Agent.ModelClient("destination")
					require.True(t, ok)
					_, err = client.Complete(ctx, req)
				}
				require.NoError(t, err)
				assert.Same(t, tc.request, req.Thinking, "the planner's own request is not modified")
				return finalPlannerResult("done"), nil
			}}
			rt := newTestRuntimeWithPlanner("service.agent", pl)
			rt.tracer = tracer
			rt.models["destination"] = historyTestClient(t, provider)
			reg := rt.agents["service.agent"]
			reg.Policy.Thinking = tc.policy
			reg.Policy.History = func(_ context.Context, req *model.Request, _ model.TokenCounter, _ *HistorySummary) (HistoryResult, error) {
				measured = append(measured, req.Thinking)
				return HistoryResult{Messages: req.Messages}, nil
			}
			rt.agents["service.agent"] = reg

			_, err := rt.PlanStartActivity(t.Context(), seedTestPlanInput(t, rt, PlanActivityInput{
				AgentID:    "service.agent",
				RunID:      "test-run",
				RunContext: run.Context{RunID: "test-run"},
			}, []*model.Message{userMsg("question")}))
			require.NoError(t, err)

			require.Len(t, provider.requests, 1)
			sent := provider.requests[0].Thinking
			assert.Equal(t, tc.want, sent)
			require.Len(t, measured, 1)
			assert.Equal(t, tc.want, measured[0], "history selection measures the request the provider receives")
			if tc.policy != nil {
				// History policies are application code and receive the request
				// before it is sent, so it must not alias the registered policy.
				assert.NotSame(t, tc.policy, measured[0], "each request owns its copy of the policy")
			}

			var chat *recordingTelemetrySpan
			for _, span := range tracer.spans {
				if strings.HasPrefix(span.name, telemetry.GenAIOperationChat+" ") {
					require.Nil(t, chat, "one model call starts one chat span")
					chat = span
				}
			}
			require.NotNil(t, chat)
			attrs := attrsByKey(chat.attrs)
			if tc.wantSource == "" {
				assert.NotContains(t, attrs, attribute.Key(attrThinkingEffort))
				assert.NotContains(t, attrs, attribute.Key(attrThinkingSummaries))
				assert.NotContains(t, attrs, attribute.Key(attrThinkingSource))
				return
			}
			assert.Equal(t, string(tc.want.Effort), attrs[attrThinkingEffort].AsString())
			assert.Equal(t, tc.want.Summaries, attrs[attrThinkingSummaries].AsBool())
			assert.Equal(t, tc.wantSource, attrs[attrThinkingSource].AsString())
		})
	}
}

// TestValidateRunPolicyChecksThinking verifies that registration applies the
// model package's one rule for a complete thinking choice.
func TestValidateRunPolicyChecksThinking(t *testing.T) {
	t.Parallel()

	for _, valid := range []*model.ThinkingOptions{
		nil,
		{Effort: model.ThinkingEffortDefault},
		{Effort: model.ThinkingEffortNone},
		{Effort: model.ThinkingEffortMax, Summaries: true},
	} {
		require.NoError(t, validateRunPolicy(RunPolicy{Thinking: valid}))
	}
	for _, tc := range []struct {
		name     string
		thinking model.ThinkingOptions
		want     string
	}{
		{name: "missing effort", want: "thinking effort is required"},
		{name: "unknown effort", thinking: model.ThinkingOptions{Effort: "extreme"}, want: `unknown thinking effort "extreme"`},
		{
			name:     "summaries without reasoning",
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortNone, Summaries: true},
			want:     "thinking summaries cannot be requested",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRunPolicy(RunPolicy{Thinking: &tc.thinking})
			require.ErrorIs(t, err, ErrInvalidConfig)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// TestRegisterAgentKeepsItsOwnThinkingPolicy verifies that a caller cannot
// change a registered agent's thinking policy through the pointer it supplied.
func TestRegisterAgentKeepsItsOwnThinkingPolicy(t *testing.T) {
	const agentID = "svc.agent"
	rt := New(newTestStore(), WithHooks(noopHooks{}))
	workflow := engine.WorkflowDefinition{Name: "wf", Handler: func(engine.WorkflowContext, *RunInput) (*RunOutput, error) {
		return &RunOutput{}, nil
	}}
	supplied := &model.ThinkingOptions{Effort: model.ThinkingEffortMedium}
	require.NoError(t, rt.RegisterAgent(t.Context(), AgentRegistration{
		Definition:          testRegistrationDefinition(agentID, workflow, nil),
		WorkflowHandler:     workflow.Handler,
		Planner:             &stubPlanner{},
		PlanActivityName:    "plan",
		ResumeActivityName:  "resume",
		ExecuteToolActivity: "execute",
		Policy:              RunPolicy{Thinking: supplied},
	}))

	supplied.Effort = model.ThinkingEffortMax

	registered, ok := rt.agentByID(agentID)
	require.True(t, ok)
	require.NotNil(t, registered.Policy.Thinking)
	assert.Equal(t, model.ThinkingEffortMedium, registered.Policy.Thinking.Effort)
}
