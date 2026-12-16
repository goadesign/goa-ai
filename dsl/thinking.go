package dsl

import (
	"goa.design/goa/v3/eval"

	expragents "goa.design/goa-ai/expr/agent"
	"goa.design/goa-ai/runtime/agent/model"
)

// Thinking declares how much reasoning the current agent asks of the model on
// its planner calls. The runtime copies the choice into each request the
// planner sends through PlannerModelClient that does not name its own; other
// model calls, such as history summaries, are not affected. A deployment can
// replace the choice with the Thinking field of the generated agent Config.
//
// The choice is provider-neutral. Each model adapter translates it to that
// provider's own control and fails the call with model.ErrThinkingUnsupported
// when the selected model cannot represent it, so the effort named here must
// be one the agent's models accept.
//
// Thinking must appear inside a RunPolicy expression.
//
// Thinking takes a single argument which is the defining DSL function. The
// function must call Effort and may call Summaries.
//
// Example:
//
//	RunPolicy(func() {
//	    Thinking(func() {
//	        Effort("high")
//	        Summaries()
//	    })
//	})
func Thinking(fn func()) {
	policy, ok := eval.Current().(*expragents.RunPolicyExpr)
	if !ok {
		eval.IncompatibleDSL()
		return
	}
	if policy.Thinking != nil {
		eval.ReportError("Thinking already defined for agent %q", policy.Agent.Name)
		return
	}
	thinking := &expragents.ThinkingExpr{Policy: policy}
	policy.Thinking = thinking
	if fn != nil && !eval.Execute(fn, thinking) {
		// The function already reported what is wrong with its own calls.
		return
	}
	options := model.ThinkingOptions{
		Effort:    model.ThinkingEffort(thinking.Effort),
		Summaries: thinking.Summaries,
	}
	if err := options.Validate(); err != nil {
		eval.ReportError("invalid Thinking: %s", err)
	}
}

// Effort names the reasoning effort the agent requests.
//
// Effort must appear inside a Thinking expression.
//
// Effort takes a single string argument. Valid values:
//   - "default": keep the provider's own effort
//   - "none": ask for no reasoning
//   - "minimal", "low", "medium", "high", "xhigh", "max": increasing effort
//
// No provider accepts every value; see the runtime reference for the values
// each adapter's models take.
//
// Example:
//
//	Thinking(func() {
//	    Effort("medium")
//	})
func Effort(level string) {
	thinking, ok := eval.Current().(*expragents.ThinkingExpr)
	if !ok {
		eval.IncompatibleDSL()
		return
	}
	if thinking.Effort != "" {
		eval.ReportError("Effort already set to %q", thinking.Effort)
		return
	}
	if err := (model.ThinkingOptions{Effort: model.ThinkingEffort(level)}).Validate(); err != nil {
		eval.ReportError("invalid Effort: %s", err)
		return
	}
	thinking.Effort = level
}

// Summaries asks the provider to return readable reasoning text in addition
// to any opaque reasoning it needs to continue the conversation. It cannot be
// combined with Effort("none").
//
// Summaries must appear inside a Thinking expression.
//
// Example:
//
//	Thinking(func() {
//	    Effort("default")
//	    Summaries()
//	})
func Summaries() {
	thinking, ok := eval.Current().(*expragents.ThinkingExpr)
	if !ok {
		eval.IncompatibleDSL()
		return
	}
	thinking.Summaries = true
}
