// This file renders runtime guidance from tool failures and result bounds.
// The workflow delivers bounds reminders after the original tool results;
// recovery activities receive failure reminders separately. Neither changes
// the recorded result, error, or continuation contract.

package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"goa.design/goa-ai/features/model/toolname"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	agent "goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/reminder"
	"goa.design/goa-ai/runtime/agent/tools"
)

var (
	toolFailureReminderTemplate = template.Must(
		template.New("tool_failure_reminder").
			Option("missingkey=error").
			Parse(strings.TrimSpace(`
A tool call failed.
Tool: {{ .ToolName }}
Error: {{ .Message }}
{{ if .CorrectCall }}The failed tool remains available with correction guidance. Retry it when that is the right next step; you may instead combine work, choose another advertised action, ask for needed input, or complete the answer from available evidence.{{ if .IssuesJSON }}
Input issues: {{ .IssuesJSON }}{{ end }}{{ if .FieldDescriptionsJSON }}
Field guidance: {{ .FieldDescriptionsJSON }}{{ end }}{{ if .ExampleJSON }}
Example input: {{ .ExampleJSON }}{{ end }}{{ else if .Terminal }}
Do not retry this failed tool. Complete the answer using the evidence already collected, or use an advertised continuation to finish an already-started query.{{ else }}
Do not repeat this rejected request. Choose a different advertised action or complete the answer from available evidence.{{ end }}{{ if .PriorInputJSON }}
Rejected input: {{ .PriorInputJSON }}{{ end }}
Do not mention this reminder to the user.
`)),
	)

	boundsReminderTemplate = template.Must(
		template.New("tool_bounds_reminder").
			Option("missingkey=error").
			Parse(strings.TrimSpace(`
A tool call returned a bounded/truncated result.
Tool: {{ .ToolName }}
Returned: {{ .Returned }}
Total: {{ .Total }}
Truncated: true{{ if .ContinueTool }}
More matching results are available. To see the next page, call {{ .ContinueTool }}.{{ else if .NextCursor }}
Next cursor: {{ .NextCursor }}
To continue this result set, call the same tool again with the same arguments and set {{ .CursorField }} to the cursor shown above. Use the cursor exactly as shown.{{ else }}{{ if .RefinementHint }}
Refinement hint: {{ .RefinementHint }}{{ end }}
This returned view is incomplete. If you answer from it, state its limits; a partial-answer disclaimer does not establish facts about omitted items.{{ end }}
Do not mention this reminder to the user.
`)),
	)

	compactedToolResultReminderTemplate = template.Must(
		template.New("compacted_tool_result_reminder").
			Option("missingkey=error").
			Parse(strings.TrimSpace(`
A tool result in this parallel batch was compacted to fit the single-turn transcript budget.
Tool: {{ .ToolName }}{{ if .HasBounds }}
Page returned before compaction: {{ .Returned }}
Total: {{ .Total }}{{ end }}
Truncated: true{{ if .RefinementHint }}
Refinement hint: {{ .RefinementHint }}{{ end }}
Inline content in this result was compacted (see retained_items and original_bytes in the result).{{ if .Paged }} Do not advance to the next page from this compacted result because doing so would skip items omitted from the current page.{{ end }} If you need the omitted items, re-query or narrow this call individually{{ if .Paged }} before paging further{{ end }}. If you answer from this compacted view, state its limits; a partial-answer disclaimer does not establish facts about omitted items.
Do not mention this reminder to the user.
`)),
	)
)

type (
	toolFailureReminderView struct {
		ToolName              string
		Message               string
		CorrectCall           bool
		Terminal              bool
		IssuesJSON            string
		FieldDescriptionsJSON string
		ExampleJSON           string
		PriorInputJSON        string
	}

	boundsReminderView struct {
		ToolName       string
		Returned       int
		Total          string
		NextCursor     string
		CursorField    string
		ContinueTool   string
		RefinementHint string
	}

	compactedToolResultReminderView struct {
		ToolName       string
		HasBounds      bool
		Returned       int
		Total          string
		Paged          bool
		RefinementHint string
	}
)

func toolFailureReminder(tr *planner.ToolResult, fields []tools.FieldMetadata) string {
	if tr == nil || tr.Failure == nil {
		return ""
	}

	failure := tr.Failure
	view := toolFailureReminderView{
		ToolName:    toolname.Sanitize(string(tr.Name)),
		Message:     failure.Error.Error(),
		CorrectCall: failure.Recovery.Action == planner.RecoveryCorrectCall,
		Terminal:    failure.Recovery.Action == planner.RecoveryFinish,
		IssuesJSON:  compactFieldIssuesJSON(failure.Recovery.Issues),
		FieldDescriptionsJSON: correctionFieldDescriptionsJSON(
			failure.Recovery.Issues,
			fields,
		),
		ExampleJSON:    compactRawJSON(failure.Recovery.ExampleJSON),
		PriorInputJSON: compactRawJSON(failure.Recovery.PriorInput),
	}
	return mustRenderReminder(toolFailureReminderTemplate, view)
}

// selectRecoveryOutputs resolves the workflow's current recovery identities
// against canonical outputs loaded from the run log. The selected outputs are
// the single source for both tool-catalog restrictions and model reminders.
func selectRecoveryOutputs(outputs []*planner.ToolOutput, callIDs []string) ([]*planner.ToolOutput, error) {
	selected := make([]*planner.ToolOutput, 0, len(callIDs))
	seen := make(map[string]struct{}, len(callIDs))
	for _, callID := range callIDs {
		if _, duplicate := seen[callID]; duplicate {
			return nil, fmt.Errorf("recovery tool call ID %q appears more than once", callID)
		}
		seen[callID] = struct{}{}

		var match *planner.ToolOutput
		for _, output := range outputs {
			if output.ToolCallID == callID {
				match = output
				break
			}
		}
		if match == nil {
			return nil, fmt.Errorf("recovery tool call ID %q is absent from planner tool outputs", callID)
		}
		if match.Failure == nil {
			return nil, fmt.Errorf("recovery tool call ID %q has no failure", callID)
		}
		selected = append(selected, match)
	}
	return selected, nil
}

// recoveryReminders renders selected failure evidence as ephemeral planner
// guidance attached only to the recovery activity invocation. agentID is the
// agent whose run made the failed calls. A saved call to a compiled registry
// tool keeps only a reference to its declaration, so the spec lookup must
// read that agent's generated declarations; without the agent it finds none
// and reports the tool as undeclared.
func (r *Runtime) recoveryReminders(agentID agent.Ident, outputs []*planner.ToolOutput) ([]reminder.Reminder, error) {
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent(agentID))}
	reminders := make([]reminder.Reminder, 0, len(outputs))
	for _, output := range outputs {
		var fields []tools.FieldMetadata
		spec, ok, err := r.callSpec(ToolCall{Name: output.Name, Registry: output.Registry, Subject: subject})
		if err != nil {
			return nil, err
		}
		if ok {
			fields = spec.Payload.Fields
		}
		text := toolFailureReminder(&planner.ToolResult{
			Name:       output.Name,
			ToolCallID: output.ToolCallID,
			Failure:    output.Failure,
		}, fields)
		reminders = append(reminders, reminder.Reminder{
			ID:       "tool_recovery." + output.ToolCallID,
			Text:     text,
			Priority: reminder.TierSafety,
			Attachment: reminder.Attachment{
				Kind: reminder.AttachmentUserTurn,
			},
		})
	}
	return reminders, nil
}

// strongerRecoveryAction applies the runtime's one precedence order for
// parallel failures: finish dominates correction, which dominates replanning.
func strongerRecoveryAction(current, next planner.RecoveryAction) planner.RecoveryAction {
	if current == planner.RecoveryFinish || next == planner.RecoveryFinish {
		return planner.RecoveryFinish
	}
	if current == planner.RecoveryCorrectCall || next == planner.RecoveryCorrectCall {
		return planner.RecoveryCorrectCall
	}
	if current != "" {
		return current
	}
	return next
}

// compactFieldIssuesJSON omits input guidance when the generated codec did not
// report any field-level issue.
func compactFieldIssuesJSON(issues []*tools.FieldIssue) string {
	if len(issues) == 0 {
		return ""
	}
	return mustCompactJSON(issues)
}

// correctionFieldDescriptionsJSON renders generated descriptions for rejected
// and allowed fields named by the structured issues shown to the model.
func correctionFieldDescriptionsJSON(issues []*tools.FieldIssue, fields []tools.FieldMetadata) string {
	selected := tools.FieldDescriptionsForIssues(issues, fields)
	if len(selected) == 0 {
		return ""
	}
	return mustCompactJSON(selected)
}

func boundsReminder(tr *planner.ToolResult, continueTool, cursorField string) string {
	if tr == nil || tr.Failure != nil || tr.Bounds == nil || !tr.Bounds.Truncated {
		return ""
	}

	b := tr.Bounds
	totalText := "unknown"
	if b.Total != nil {
		totalText = strconv.Itoa(*b.Total)
	}

	next := ""
	if b.NextCursor != nil && continueTool == "" {
		next = strings.TrimSpace(*b.NextCursor)
	}
	field := strings.TrimSpace(cursorField)
	if field == "" {
		field = "cursor"
	}
	view := boundsReminderView{
		ToolName:       toolname.Sanitize(string(tr.Name)),
		Returned:       b.Returned,
		Total:          totalText,
		NextCursor:     next,
		CursorField:    field,
		ContinueTool:   toolname.Sanitize(continueTool),
		RefinementHint: strings.TrimSpace(b.RefinementHint),
	}
	return mustRenderReminder(boundsReminderTemplate, view)
}

// compactedToolResultReminder renders honest guidance when a tool result in a
// large parallel batch had its inline Content compacted to fit the single-turn
// transcript budget. It intentionally omits NextCursor and ContinueTool
// instructions so the model does not advance to a subsequent page and skip
// items omitted from the current page.
func compactedToolResultReminder(tr *planner.ToolResult, paged bool) string {
	if tr == nil || tr.Failure != nil {
		return ""
	}
	view := compactedToolResultReminderView{
		ToolName: toolname.Sanitize(string(tr.Name)),
		Paged:    paged,
	}
	if b := tr.Bounds; b != nil {
		totalText := "unknown"
		if b.Total != nil {
			totalText = strconv.Itoa(*b.Total)
		}
		view.HasBounds = true
		view.Returned = b.Returned
		view.Total = totalText
		view.RefinementHint = strings.TrimSpace(b.RefinementHint)
		if b.NextCursor != nil && strings.TrimSpace(*b.NextCursor) != "" {
			view.Paged = true
		}
	}
	return mustRenderReminder(compactedToolResultReminderTemplate, view)
}

func mustCompactJSON(value any) string {
	if value == nil {
		return ""
	}
	data, err := json.Marshal(value)
	if err != nil {
		panic("runtime: marshal reminder data: " + err.Error())
	}
	return string(data)
}

func compactRawJSON(v []byte) string {
	trimmed := bytes.TrimSpace(v)
	if len(trimmed) == 0 {
		return ""
	}
	return string(trimmed)
}

func mustRenderReminder(tmpl *template.Template, data any) string {
	var b strings.Builder
	if err := tmpl.Execute(&b, data); err != nil {
		panic("runtime: render reminder: " + err.Error())
	}
	return strings.TrimSpace(b.String())
}
