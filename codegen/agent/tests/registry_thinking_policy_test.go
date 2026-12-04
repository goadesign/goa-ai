// This test carries an agent's authored thinking policy through generated
// configuration and registration to the run policy the runtime receives.
package tests

import (
	"os/exec"
	"testing"

	. "goa.design/goa-ai/dsl"
	. "goa.design/goa/v3/dsl"
)

// TestGeneratedRegistrationCarriesThinkingPolicy compiles and runs generated
// code for one agent that declares Thinking and one that does not. A golden
// file cannot show that the emitted model import compiles or which value wins
// when the deployment configuration also names a choice, so this test builds
// the generated module once (about one second with the shared build cache).
func TestGeneratedRegistrationCarriesThinkingPolicy(t *testing.T) {
	files := buildCompleteGeneratedFiles(t, func() {
		API("thinking-policy", func() {})
		Service("desk", func() {
			Agent("analyst", "Reasons before answering.", func() {
				RunPolicy(func() {
					Thinking(func() {
						Effort("high")
						Summaries()
					})
				})
			})
			Agent("clerk", "Answers directly.", func() {})
		})
	})
	root := writeCompleteGeneratedModule(t, files)
	writeGeneratedPackageTest(t, root, "thinkingpolicy/policy_test.go", generatedThinkingPolicyTest)
	runGeneratedGoTestCommand(t, root, exec.CommandContext(t.Context(), "go", "test", "-mod=mod", "./thinkingpolicy"))
}

const generatedThinkingPolicyTest = `package thinkingpolicy

import (
    "context"
    "errors"
    "testing"

    "github.com/stretchr/testify/assert"
    "github.com/stretchr/testify/require"
    genanalyst "generated.local/gen/desk/agents/analyst"
    genclerk "generated.local/gen/desk/agents/clerk"
    engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
    "goa.design/goa-ai/runtime/agent/model"
    "goa.design/goa-ai/runtime/agent/planner"
    "goa.design/goa-ai/runtime/agent/runtime"
    storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
)

type idlePlanner struct{}

func (idlePlanner) PlanStart(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
    return nil, errors.New("unexpected start")
}

func (idlePlanner) PlanResume(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
    return nil, errors.New("unexpected resume")
}

func TestRegistrationThinkingPolicy(t *testing.T) {
    rt := runtime.New(storageinmem.New(), runtime.WithEngine(engineinmem.New()))
    deployment := &model.ThinkingOptions{Effort: model.ThinkingEffortLow}

    // The design's choice is the default for the agent that declares one.
    analyst, err := genanalyst.NewAnalystAgentRegistration(rt, genanalyst.AnalystAgentConfig{Planner: idlePlanner{}})
    require.NoError(t, err)
    require.NotNil(t, analyst.Policy.Thinking)
    assert.Equal(t, model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true}, *analyst.Policy.Thinking)

    // The deployment's choice replaces the whole design value, summaries included.
    analyst, err = genanalyst.NewAnalystAgentRegistration(rt, genanalyst.AnalystAgentConfig{
        Planner:  idlePlanner{},
        Thinking: deployment,
    })
    require.NoError(t, err)
    require.NotNil(t, analyst.Policy.Thinking)
    assert.Equal(t, model.ThinkingOptions{Effort: model.ThinkingEffortLow}, *analyst.Policy.Thinking)

    // An agent without a declared policy has none unless the deployment sets it.
    clerk, err := genclerk.NewClerkAgentRegistration(rt, genclerk.ClerkAgentConfig{Planner: idlePlanner{}})
    require.NoError(t, err)
    assert.Nil(t, clerk.Policy.Thinking)
    clerk, err = genclerk.NewClerkAgentRegistration(rt, genclerk.ClerkAgentConfig{
        Planner:  idlePlanner{},
        Thinking: deployment,
    })
    require.NoError(t, err)
    require.NotNil(t, clerk.Policy.Thinking)
    assert.Equal(t, model.ThinkingOptions{Effort: model.ThinkingEffortLow}, *clerk.Policy.Thinking)
}

func TestConfigRejectsInvalidThinking(t *testing.T) {
    for name, thinking := range map[string]*model.ThinkingOptions{
        "missing effort":              {},
        "unknown effort":              {Effort: "extreme"},
        "summaries without reasoning": {Effort: model.ThinkingEffortNone, Summaries: true},
    } {
        t.Run(name, func(t *testing.T) {
            for _, err := range []error{
                genanalyst.AnalystAgentConfig{Planner: idlePlanner{}, Thinking: thinking}.Validate(),
                genclerk.ClerkAgentConfig{Planner: idlePlanner{}, Thinking: thinking}.Validate(),
            } {
                require.Error(t, err)
                assert.ErrorContains(t, err, "thinking: ")
            }
        })
    }
    require.NoError(t, genanalyst.AnalystAgentConfig{Planner: idlePlanner{}}.Validate())
    require.NoError(t, genclerk.ClerkAgentConfig{
        Planner:  idlePlanner{},
        Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
    }.Validate())
}
`
