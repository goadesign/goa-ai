// Package model defines, in this file, the provider-neutral reasoning contract
// carried by Request.Thinking. A caller states how much reasoning it wants as
// one effort level and, separately, whether it wants readable reasoning text.
// Provider adapters translate that choice to their own controls. They never
// substitute a different level or drop a setting: a value the selected model
// cannot represent fails with ErrThinkingUnsupported, and every other value is
// sent so the provider's own answer reaches the caller.
package model

import (
	"errors"
	"fmt"
)

type (
	// ThinkingEffort names how much reasoning one model request asks for. The
	// set is closed. ThinkingEffortDefault leaves the amount to the provider,
	// ThinkingEffortNone asks for no reasoning, and the remaining values order
	// increasing effort from ThinkingEffortMinimal to ThinkingEffortMax. No
	// provider accepts every value; see each adapter for the values its models
	// take.
	ThinkingEffort string

	// ThinkingOptions is a caller's complete reasoning choice for one request.
	//
	// A nil *ThinkingOptions on Request means the caller made no choice: the
	// runtime may supply the agent's declared policy, and otherwise the provider
	// applies its own behavior. A non-nil value is used exactly as written and
	// is never merged with a declared policy.
	//
	// A request asks the model to reason when Effort is between
	// ThinkingEffortMinimal and ThinkingEffortMax or when Summaries is set; see
	// ReasoningRequested. Adapters switch on provider reasoning for such a
	// request where the model leaves it off by default.
	ThinkingOptions struct {
		// Effort is the requested reasoning effort. It is required: the zero
		// value is rejected so that an empty struct cannot silently mean either
		// "off" or "provider default". Use ThinkingEffortDefault to keep the
		// provider's own effort.
		Effort ThinkingEffort

		// Summaries asks the provider to return readable reasoning text in
		// addition to any opaque reasoning it needs for replay. It cannot be
		// combined with ThinkingEffortNone. It does not control which stream
		// audiences receive thinking events; stream.StreamProfile owns that.
		Summaries bool
	}
)

const (
	// ThinkingEffortDefault keeps the provider's own reasoning effort. Adapters
	// send no effort value for it.
	ThinkingEffortDefault ThinkingEffort = "default"

	// ThinkingEffortNone asks for no reasoning. Models that always reason
	// reject it.
	ThinkingEffortNone ThinkingEffort = "none"

	// ThinkingEffortMinimal asks for the least reasoning a model offers short
	// of none.
	ThinkingEffortMinimal ThinkingEffort = "minimal"

	// ThinkingEffortLow asks for light reasoning.
	ThinkingEffortLow ThinkingEffort = "low"

	// ThinkingEffortMedium asks for moderate reasoning.
	ThinkingEffortMedium ThinkingEffort = "medium"

	// ThinkingEffortHigh asks for thorough reasoning.
	ThinkingEffortHigh ThinkingEffort = "high"

	// ThinkingEffortXHigh asks for more reasoning than ThinkingEffortHigh.
	ThinkingEffortXHigh ThinkingEffort = "xhigh"

	// ThinkingEffortMax asks for the most reasoning a model offers.
	ThinkingEffortMax ThinkingEffort = "max"
)

// ErrThinkingUnsupported indicates that the selected model or provider API
// cannot represent the request's ThinkingOptions. Adapters wrap it with the
// model identifier and the rejected setting. They return it only when the
// provider SDK cannot encode the value or the model family is known to refuse
// it; any other rejection is the provider's own error.
var ErrThinkingUnsupported = errors.New("model: thinking setting not supported")

// Validate checks that o is a complete, coherent choice. Request validation,
// agent configuration, and the DSL all apply this one rule.
func (o ThinkingOptions) Validate() error {
	switch o.Effort {
	case ThinkingEffortDefault,
		ThinkingEffortMinimal,
		ThinkingEffortLow,
		ThinkingEffortMedium,
		ThinkingEffortHigh,
		ThinkingEffortXHigh,
		ThinkingEffortMax:
		return nil
	case ThinkingEffortNone:
		if o.Summaries {
			return fmt.Errorf("thinking summaries cannot be requested with effort %q", ThinkingEffortNone)
		}
		return nil
	case "":
		return fmt.Errorf(
			"thinking effort is required; use %q to keep the provider's own effort",
			ThinkingEffortDefault,
		)
	default:
		return fmt.Errorf(
			"unknown thinking effort %q; use one of %q, %q, %q, %q, %q, %q, %q, %q",
			o.Effort,
			ThinkingEffortDefault,
			ThinkingEffortNone,
			ThinkingEffortMinimal,
			ThinkingEffortLow,
			ThinkingEffortMedium,
			ThinkingEffortHigh,
			ThinkingEffortXHigh,
			ThinkingEffortMax,
		)
	}
}

// ReasoningRequested reports whether o asks the model to reason: an effort
// between ThinkingEffortMinimal and ThinkingEffortMax, or readable summaries
// at any effort. A nil receiver, ThinkingEffortNone, and ThinkingEffortDefault
// without summaries do not. Adapters use this one predicate for provider rules
// that depend on reasoning being on.
func (o *ThinkingOptions) ReasoningRequested() bool {
	if o == nil {
		return false
	}
	if o.Summaries {
		return true
	}
	return o.Effort != ThinkingEffortDefault && o.Effort != ThinkingEffortNone
}
