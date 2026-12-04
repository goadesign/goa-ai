package dsl_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	. "goa.design/goa-ai/dsl"
	agentsexpr "goa.design/goa-ai/expr/agent"
	. "goa.design/goa/v3/dsl"
)

// TestThinkingRecordsEffortAndSummaries verifies that the Thinking DSL records
// the agent's reasoning choice on its run policy and that a design without it
// declares none.
func TestThinkingRecordsEffortAndSummaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking func()
		want     *agentsexpr.ThinkingExpr
	}{
		{name: "not declared"},
		{
			name:     "effort only",
			thinking: func() { Thinking(func() { Effort("xhigh") }) },
			want:     &agentsexpr.ThinkingExpr{Effort: "xhigh"},
		},
		{
			name: "provider effort with summaries",
			thinking: func() {
				Thinking(func() {
					Effort("default")
					Summaries()
				})
			},
			want: &agentsexpr.ThinkingExpr{Effort: "default", Summaries: true},
		},
		{
			name:     "no reasoning",
			thinking: func() { Thinking(func() { Effort("none") }) },
			want:     &agentsexpr.ThinkingExpr{Effort: "none"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runDSL(t, thinkingDesign(tc.thinking))

			require.Len(t, agentsexpr.Root.Agents, 1)
			policy := agentsexpr.Root.Agents[0].RunPolicy
			require.NotNil(t, policy)
			if tc.want == nil {
				assert.Nil(t, policy.Thinking)
				return
			}
			require.NotNil(t, policy.Thinking)
			assert.Same(t, policy, policy.Thinking.Policy)
			assert.Equal(t, tc.want.Effort, policy.Thinking.Effort)
			assert.Equal(t, tc.want.Summaries, policy.Thinking.Summaries)
		})
	}
}

// TestThinkingRejectsIncompleteOrInvalidChoices verifies every refusal of the
// Thinking DSL: values outside the closed effort set, a missing effort,
// summaries without reasoning, and repeated declarations.
func TestThinkingRejectsIncompleteOrInvalidChoices(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking func()
		want     string
	}{
		{
			name:     "unknown effort",
			thinking: func() { Thinking(func() { Effort("extreme") }) },
			want:     `invalid Effort: unknown thinking effort "extreme"; use one of "default", "none", "minimal"`,
		},
		{
			name:     "empty effort",
			thinking: func() { Thinking(func() { Effort("") }) },
			want:     `invalid Effort: thinking effort is required; use "default" to keep the provider's own effort`,
		},
		{
			name:     "effort omitted",
			thinking: func() { Thinking(func() { Summaries() }) },
			want:     `invalid Thinking: thinking effort is required; use "default" to keep the provider's own effort`,
		},
		{
			name:     "empty declaration",
			thinking: func() { Thinking(func() {}) },
			want:     `invalid Thinking: thinking effort is required`,
		},
		{
			name: "summaries without reasoning",
			thinking: func() {
				Thinking(func() {
					Effort("none")
					Summaries()
				})
			},
			want: `invalid Thinking: thinking summaries cannot be requested with effort "none"`,
		},
		{
			name: "effort set twice",
			thinking: func() {
				Thinking(func() {
					Effort("low")
					Effort("high")
				})
			},
			want: `Effort already set to "low"`,
		},
		{
			name: "declared twice",
			thinking: func() {
				Thinking(func() { Effort("low") })
				Thinking(func() { Effort("high") })
			},
			want: `Thinking already defined for agent "agent"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runDSLWithError(t, thinkingDesign(tc.thinking))

			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.NotContains(t, strings.TrimSpace(err.Error()), "\n", "one mistake is reported once")
		})
	}
}

// TestThinkingFunctionsRejectOtherContexts verifies that Thinking, Effort, and
// Summaries are accepted only where the DSL documents them.
func TestThinkingFunctionsRejectOtherContexts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent func()
	}{
		{name: "Thinking outside RunPolicy", agent: func() { Thinking(func() { Effort("low") }) }},
		{name: "Effort outside Thinking", agent: func() { RunPolicy(func() { Effort("low") }) }},
		{name: "Summaries outside Thinking", agent: func() { RunPolicy(func() { Summaries() }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runDSLWithError(t, func() {
				API("test", func() {})
				Service("svc", func() {
					Agent("agent", "desc", tc.agent)
				})
			})

			require.Error(t, err)
			assert.ErrorContains(t, err, "invalid use of")
		})
	}
}

// thinkingDesign returns a one-agent design whose run policy holds the given
// declarations. A nil argument produces a run policy without Thinking.
func thinkingDesign(thinking func()) func() {
	return func() {
		API("test", func() {})
		Service("svc", func() {
			Agent("agent", "desc", func() {
				RunPolicy(func() {
					if thinking != nil {
						thinking()
					}
				})
			})
		})
	}
}
