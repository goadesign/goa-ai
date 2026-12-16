// Package claudecaps translates, in this file, the provider-neutral reasoning
// choice into the two Claude request fields that carry it: `thinking` and
// `output_config.effort`. The Anthropic Messages adapter and the Bedrock
// Converse adapter encode the result with their own SDK types, so both send
// the same decision.
package claudecaps

import (
	"fmt"

	"goa.design/goa-ai/runtime/agent/model"
)

type (
	// ThinkingMode is a value of the Claude `thinking.type` request field.
	ThinkingMode string

	// Thinking is the Claude encoding of one request's reasoning choice. The
	// zero value sends neither field, leaving the model's own behavior.
	Thinking struct {
		// Mode is the `thinking.type` to send. Empty sends no `thinking` field.
		Mode ThinkingMode

		// Summarized sets `thinking.display` to "summarized". It is set only
		// with ThinkingModeAdaptive.
		Summarized bool

		// Effort is the `output_config.effort` to send. Empty sends no effort.
		// Token-counting requests never carry it: Bedrock's counting endpoint
		// rejects the field.
		Effort string
	}
)

const (
	// ThinkingModeAdaptive lets the model decide when and how much to reason.
	ThinkingModeAdaptive ThinkingMode = "adaptive"

	// ThinkingModeDisabled turns reasoning off.
	ThinkingModeDisabled ThinkingMode = "disabled"

	// ThinkingModeBetweenTools is the off setting of the models named by
	// ThinkingOffUsesBetweenTools.
	ThinkingModeBetweenTools ThinkingMode = "between_tools"
)

// ResolveThinking returns the Claude encoding of options for modelID. Options
// are already validated by model.NewRequestContract.
//
// Nil options and model.ThinkingEffortDefault without summaries send nothing.
// model.ThinkingEffortNone sends the model's off setting. Every other choice
// asks the model to reason, so it sends adaptive thinking, which Claude 4.6 to
// 4.8 leave off unless requested, plus the effort when one was named.
//
// It returns model.ErrThinkingUnsupported for model.ThinkingEffortMinimal,
// which no Claude model accepts, and for any request to reason on a model
// named by BudgetOnlyThinking. Other refusals, such as "none" on a model that
// always reasons, come back from the provider.
func ResolveThinking(modelID string, options *model.ThinkingOptions) (Thinking, error) {
	if options == nil {
		return Thinking{}, nil
	}
	if options.Effort == model.ThinkingEffortNone {
		if ThinkingOffUsesBetweenTools(modelID) {
			return Thinking{Mode: ThinkingModeBetweenTools}, nil
		}
		return Thinking{Mode: ThinkingModeDisabled}, nil
	}
	if !options.ReasoningRequested() {
		return Thinking{}, nil
	}
	if options.Effort == model.ThinkingEffortMinimal {
		return Thinking{}, unsupportedEffort(modelID, options.Effort)
	}
	if BudgetOnlyThinking(modelID) {
		if options.Effort == model.ThinkingEffortDefault {
			return Thinking{}, fmt.Errorf(
				"model %q does not support thinking summaries: %w",
				modelID,
				model.ErrThinkingUnsupported,
			)
		}
		return Thinking{}, unsupportedEffort(modelID, options.Effort)
	}
	thinking := Thinking{Mode: ThinkingModeAdaptive, Summarized: options.Summaries}
	if options.Effort != model.ThinkingEffortDefault {
		thinking.Effort = string(options.Effort)
	}
	return thinking, nil
}

// unsupportedEffort names the model and the effort it cannot take.
func unsupportedEffort(modelID string, effort model.ThinkingEffort) error {
	return fmt.Errorf(
		"model %q does not support thinking effort %q: %w",
		modelID,
		effort,
		model.ErrThinkingUnsupported,
	)
}
