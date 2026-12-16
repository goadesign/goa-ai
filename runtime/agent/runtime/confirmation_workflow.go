package runtime

// confirmation_workflow.go implements the workflow-side confirmation policy for
// tool execution.
//
// Some tools require an explicit operator approval before they may execute
// (await_confirmation). The runtime enforces this by splitting candidate tool
// calls into two sets:
// - calls that may execute immediately, and
// - calls that require confirmation in a later workflow before execution.
//
// This file is pure policy + rendering:
// - It decides whether a given tool call requires confirmation (design-time
//   spec vs runtime overrides).
// - It renders the operator-facing prompt and the denied-result payload using
//   templates compiled with missingkey=error so bad templates fail loudly.
//
// It intentionally does NOT execute tools or publish await events; those
// concerns live in the workflow loop/await queue handlers.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"text/template"

	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

type (
	// confirmationAwait holds the rendered confirmation plan and await ID for a
	// tool call that must pause for operator approval before executing.
	confirmationAwait struct {
		awaitID string
		call    ToolCall
		plan    *confirmationPlan
	}

	// confirmationRefusal pairs a tool call with the structured planner failure
	// returned when a pre-confirmation hook refuses execution before prompting.
	confirmationRefusal struct {
		call    ToolCall
		failure *planner.ToolFailure
	}

	// confirmationPlan is the runtime-owned confirmation render plan for a single
	// tool call.
	confirmationPlan struct {
		Title        string
		Prompt       string
		DeniedResult any
		Refusal      *planner.ToolFailure
	}
)

// splitConfirmationCalls partitions allowed tool calls into:
// - calls that may execute immediately,
// - calls that require an await_confirmation boundary before execution, and
// - calls refused by pre-confirmation policy.
func (r *Runtime) splitConfirmationCalls(
	ctx context.Context,
	base *workflowConversation,
	allowed []ToolCall,
	specs []tools.ToolSpec,
) ([]ToolCall, []confirmationAwait, []confirmationRefusal, error) {
	if len(allowed) == 0 {
		return nil, nil, nil, nil
	}

	toExecute := make([]ToolCall, 0, len(allowed))
	toConfirm := make([]confirmationAwait, 0, 1)
	refusals := make([]confirmationRefusal, 0, 1)
	for index, call := range allowed {
		plan, needs, err := r.confirmationPlanForSpec(ctx, &call, specs[index], true)
		if err != nil {
			return nil, nil, nil, err
		}
		if plan != nil && plan.Refusal != nil {
			refusals = append(refusals, confirmationRefusal{
				call:    call,
				failure: plan.Refusal,
			})
			continue
		}
		if !needs {
			toExecute = append(toExecute, call)
			continue
		}
		awaitID := generateDeterministicAwaitID(base.RunContext.RunID, base.RunContext.TurnID, call.Name, call.ToolCallID)
		toConfirm = append(toConfirm, confirmationAwait{
			awaitID: awaitID,
			call:    call,
			plan:    plan,
		})
	}
	return toExecute, toConfirm, refusals, nil
}

// confirmationPlan returns the rendered confirmation prompt/denied-result for
// the given tool call and whether the call requires confirmation.
//
// Contract:
//   - Runtime overrides take precedence over design-time specs.
//   - Text-only calls reject required confirmation before rendering a host question.
//   - When confirmation is not required, the returned plan is nil and needs is false.
//   - Template rendering uses missingkey=error; a missing field is a bug and must
//     fail loudly to surface incorrect tool schemas/templates.
func (r *Runtime) confirmationPlan(ctx context.Context, call *ToolCall) (*confirmationPlan, bool, error) {
	// Runtime override takes precedence and can require confirmation for tools that
	// do not declare design-time Confirmation.
	if r.toolConfirmation != nil && len(r.toolConfirmation.Confirm) > 0 {
		if _, ok := r.toolConfirmation.Confirm[call.Name]; ok {
			return r.confirmationPlanForSpec(ctx, call, tools.ToolSpec{}, false)
		}
	}
	spec, ok, err := r.callSpec(*call)
	if err != nil {
		return nil, false, err
	}
	return r.confirmationPlanForSpec(ctx, call, spec, ok)
}

// confirmationPlanForSpec renders the confirmation prompt and denied-result
// payload using an already-resolved ToolSpec when no runtime override applies.
func (r *Runtime) confirmationPlanForSpec(
	ctx context.Context,
	call *ToolCall,
	spec tools.ToolSpec,
	hasSpec bool,
) (*confirmationPlan, bool, error) {
	if r.toolConfirmation != nil && len(r.toolConfirmation.Confirm) > 0 {
		if h, ok := r.toolConfirmation.Confirm[call.Name]; ok {
			if call.TextOnly {
				return nil, false, errors.New("text-only tools cannot require confirmation")
			}
			prompt, err := h.Prompt(ctx, call)
			if err != nil {
				var provider planner.ToolFailureProvider
				if errors.As(err, &provider) {
					return &confirmationPlan{
						Refusal: planner.CloneToolFailure(provider.ToolFailure(call.Name)),
					}, false, nil
				}
				return nil, false, err
			}
			deniedResult, err := h.DeniedResult(ctx, call)
			if err != nil {
				var provider planner.ToolFailureProvider
				if errors.As(err, &provider) {
					return &confirmationPlan{
						Refusal: planner.CloneToolFailure(provider.ToolFailure(call.Name)),
					}, false, nil
				}
				return nil, false, err
			}
			return &confirmationPlan{
				Title:        "",
				Prompt:       prompt,
				DeniedResult: deniedResult,
			}, true, nil
		}
	}
	if !hasSpec || spec.Confirmation == nil {
		return nil, false, nil
	}
	if call.TextOnly {
		return nil, false, errors.New("text-only tools cannot require confirmation")
	}
	plan, err := renderSpecConfirmation(spec, call.Payload)
	if err != nil {
		return nil, false, err
	}
	return plan, true, nil
}

// renderSpecConfirmation renders and validates a design-time confirmation
// prompt and denied result against the tool's declared result codec.
func renderSpecConfirmation(spec tools.ToolSpec, payload rawjson.Message) (*confirmationPlan, error) {
	decodeResult := spec.Result.Codec.FromJSON
	if decodeResult == nil {
		return nil, fmt.Errorf("confirmation for %q requires a result schema", spec.Name)
	}
	c := spec.Confirmation
	var payloadVal any
	if err := rawjson.Unmarshal(payload, &payloadVal); err != nil {
		return nil, fmt.Errorf("decode payload for confirmation %q: %w", spec.Name, err)
	}

	prompt, err := renderConfirmationTemplate("prompt", c.PromptTemplate, payloadVal)
	if err != nil {
		return nil, fmt.Errorf("render confirmation prompt for %q: %w", spec.Name, err)
	}
	deniedJSON, err := renderConfirmationTemplate("denied_result", c.DeniedResultTemplate, payloadVal)
	if err != nil {
		return nil, fmt.Errorf("render denied result for %q: %w", spec.Name, err)
	}
	deniedRaw := json.RawMessage(deniedJSON)
	if !json.Valid(deniedRaw) {
		return nil, fmt.Errorf("denied result template for %q did not render valid JSON", spec.Name)
	}
	deniedResult, err := decodeResult(deniedRaw)
	if err != nil {
		return nil, fmt.Errorf("decode denied result for %q: %w", spec.Name, err)
	}

	return &confirmationPlan{
		Title:        c.Title,
		Prompt:       prompt,
		DeniedResult: deniedResult,
	}, nil
}

// renderConfirmationTemplate renders a confirmation template against a decoded
// tool payload's canonical JSON value. Both static and discovered tools use
// JSON property names; generated Go types do not affect template rendering.
//
// Templates are compiled with missingkey=error to keep the contract strict:
// if a template references a field not present in the payload, that is a bug
// in the spec/template pairing and must fail loudly.
func renderConfirmationTemplate(name string, src string, data any) (string, error) {
	t, err := template.New(name).
		Option("missingkey=error").
		Funcs(template.FuncMap{
			"json": func(v any) (string, error) {
				b, err := json.Marshal(v)
				if err != nil {
					return "", err
				}
				return string(b), nil
			},
			"quote": func(s string) string {
				return fmt.Sprintf("%q", s)
			},
		}).
		Parse(src)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
