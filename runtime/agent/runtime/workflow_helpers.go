package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/agent/transcript"
)

type toolBatchReminderSpec struct {
	toolUseID      string
	result         *planner.ToolResult
	staticReminder string
	continueTool   string
	cursorField    string
	suppressBounds bool
}

// groupToolCallsByTimeout buckets calls by per-tool timeout override (with `*`
// suffix prefix-match support) or falls back to the default timeout when no
// override applies.
//
// The bucketing is deterministic for workflow replay:
//   - Exact tool-name matches take precedence over prefix matches.
//   - Among prefix matches, the longest prefix wins.
//   - Group ordering follows first appearance in the allowed slice.
func (r *Runtime) groupToolCallsByTimeout(allowed []ToolCall, input *RunInput, defaultTimeout time.Duration) ([][]ToolCall, []time.Duration) {
	var grouped [][]ToolCall
	var timeouts []time.Duration
	if input != nil && input.Policy != nil && len(input.Policy.PerToolTimeout) > 0 {
		type timeoutRule struct {
			prefix  string
			timeout time.Duration
		}
		exact := make(map[string]time.Duration, len(input.Policy.PerToolTimeout))
		prefixes := make([]timeoutRule, 0, len(input.Policy.PerToolTimeout))
		for k, v := range input.Policy.PerToolTimeout {
			kn := string(k)
			if strings.HasSuffix(kn, "*") {
				prefixes = append(prefixes, timeoutRule{
					prefix:  strings.TrimSuffix(kn, "*"),
					timeout: v,
				})
				continue
			}
			exact[kn] = v
		}
		sort.Slice(prefixes, func(i, j int) bool {
			if len(prefixes[i].prefix) != len(prefixes[j].prefix) {
				return len(prefixes[i].prefix) > len(prefixes[j].prefix)
			}
			return prefixes[i].prefix < prefixes[j].prefix
		})

		resolve := func(name tools.Ident) (time.Duration, bool) {
			n := string(name)
			if to, ok := exact[n]; ok {
				return to, true
			}
			for _, r := range prefixes {
				if strings.HasPrefix(n, r.prefix) {
					return r.timeout, true
				}
			}
			return 0, false
		}

		groupIndexByTimeout := make(map[time.Duration]int)
		for _, call := range allowed {
			to := defaultTimeout
			if override, ok := resolve(call.Name); ok && override > 0 {
				to = override
			}
			i, ok := groupIndexByTimeout[to]
			if !ok {
				i = len(grouped)
				groupIndexByTimeout[to] = i
				grouped = append(grouped, nil)
				timeouts = append(timeouts, to)
			}
			grouped[i] = append(grouped[i], call)
		}
	} else {
		grouped = [][]ToolCall{allowed}
		timeouts = []time.Duration{defaultTimeout}
	}
	return grouped, timeouts
}

// executeGroupedToolCalls runs groups of tool calls with their respective
// timeouts and returns all results in the original group order.
func (r *Runtime) executeGroupedToolCalls(
	owner *workflowLoop,
	wfCtx engine.WorkflowContext,
	reg AgentRegistration,
	agentID agent.Ident,
	base *workflowConversation,
	expectedChildren int,
	parentTracker *childTracker,
	finishBy time.Time,
	grouped [][]ToolCall,
	timeouts []time.Duration,
	toolOpts engine.ActivityOptions,
	taskStates map[string]*taskExecution,
) ([]*ToolExecutionResult, bool, error) {
	var out []*ToolExecutionResult
	timedOutAny := false
	var executionErr error
	var recoveryElapsed time.Duration
	if base.providerControl != nil {
		recoveryElapsed = base.providerControl.elapsed
	}
	for i := range grouped {
		opt := toolOpts
		if timeouts[i] > 0 {
			opt.StartToCloseTimeout = timeouts[i]
		}
		groupDeadline := finishBy
		if base.providerControl != nil && !finishBy.IsZero() {
			groupDeadline = finishBy.Add(base.providerControl.elapsed - recoveryElapsed)
		}
		sub, timedOut, err := r.executeToolCalls(owner, wfCtx, reg.ExecuteToolActivity, opt, agentID, &base.RunContext, base.HistoryEndID, grouped[i], expectedChildren, parentTracker, groupDeadline, taskStates)
		out = append(out, sub...)
		if timedOut {
			timedOutAny = true
		}
		if err != nil {
			executionErr = errors.Join(executionErr, err)
		}
	}
	return out, timedOutAny, executionErr
}

// appendUserToolRecordResults appends every provider-correlated tool_result in
// canonical step-record order. Bookkeeping affects resume decisions, never
// provider transcript fidelity.
//
// If any visible tool result has a ResultReminder configured in its spec, a
// system message with the reminder text is appended after the tool results to
// provide backstage guidance to the model.
func (r *Runtime) appendUserToolRecordResults(
	ctx context.Context,
	agentID agent.Ident,
	base *workflowConversation,
	records []stepToolRecord,
	turnID string,
) error {
	if len(records) == 0 {
		return nil
	}

	parts := make([]model.Part, 0, len(records))
	var imageParts []model.Part
	reminderSpecs := make([]toolBatchReminderSpec, 0, len(records))
	for _, record := range records {
		call := record.call
		tr := record.result
		spec, hasSpec, err := r.callSpec(call)
		if err != nil {
			return err
		}
		part, err := toolResultRecordPart(record)
		if err != nil {
			return err
		}
		parts = append(parts, part)
		if hasSpec && tr.Failure == nil {
			sources, err := r.toolImageSources(spec, tr.ServerData)
			if err != nil {
				return err
			}
			if len(sources) > 0 {
				imageParts = append(imageParts, model.TextPart{
					Text: fmt.Sprintf("Image for tool result %q.", transcriptToolCallID(call)),
				})
				imageParts = append(imageParts, sources...)
			}
		}
		if call.TextOnly {
			spec = spec.ForTextOnly()
		}
		entry := toolBatchReminderSpec{
			toolUseID: part.ToolUseID,
			result:    tr,
		}
		if hasSpec && spec.ResultReminder != "" && tr.Failure == nil {
			entry.staticReminder = spec.ResultReminder
		}
		if hasSpec {
			page := false
			if tr.Failure == nil {
				page, err = continuationPageInput(spec, call.Payload)
				if err != nil {
					return err
				}
			}
			if page &&
				call.ModelToolCallID == "" &&
				call.ContinuationRootToolCallID == "" {
				// A direct planner call has no saved source query to continue.
				// Keep its static result reminder, but do not expose its cursor.
				entry.suppressBounds = true
			} else if spec.Bounds != nil && spec.Bounds.Paging != nil {
				entry.cursorField = spec.Bounds.Paging.CursorField
				if spec.Bounds.Paging.ContinueTool != "" &&
					tr.Bounds != nil && tr.Bounds.NextCursor != nil {
					rootToolCallID := call.ToolCallID
					if page {
						rootToolCallID = call.ContinuationRootToolCallID
					}
					entry.continueTool = continuationActionName(
						spec.Bounds.Paging.ContinueTool,
						rootToolCallID,
					).String()
				}
			}
		}
		reminderSpecs = append(reminderSpecs, entry)
	}
	if len(parts) == 0 {
		return nil
	}

	userMessage := &model.Message{
		Role:  model.ConversationRoleUser,
		Parts: append(parts, imageParts...),
	}
	compacted, err := compactToolBatchMessages(userMessage, reminderSpecs, workflowcodec.MaxRecordPayloadBytes)
	if err != nil {
		return err
	}
	return r.appendTranscriptMessages(ctx, agentID, base, turnID, compacted)
}

func compactToolBatchMessages(
	userMessage *model.Message,
	reminderSpecs []toolBatchReminderSpec,
	maxBytes int,
) ([]*model.Message, error) {
	messages := buildToolBatchMessages(userMessage, reminderSpecs, nil)
	compacted, compactedIDs, err := transcript.CompactToolResultsToByteBudget(messages, maxBytes)
	if err != nil || len(compactedIDs) == 0 {
		return compacted, err
	}
	// Replace next-page cursor reminders on compacted results with honest
	// batch-compaction guidance, then re-enforce maxBytes. Accumulate the union
	// of every compacted set seen until a rebuild compacts no unguided
	// ToolUseID; because guidedIDs only grows within reminderSpecs, the loop
	// always terminates.
	guidedIDs := maps.Clone(compactedIDs)
	for {
		rebuilt := buildToolBatchMessages(userMessage, reminderSpecs, guidedIDs)
		nextCompacted, nextIDs, compactErr := transcript.CompactToolResultsToByteBudget(rebuilt, maxBytes)
		if compactErr != nil {
			return nil, compactErr
		}
		compacted = nextCompacted
		grew := false
		for id := range nextIDs {
			if _, ok := guidedIDs[id]; !ok {
				guidedIDs[id] = struct{}{}
				grew = true
			}
		}
		if !grew {
			return compacted, nil
		}
	}
}

func buildToolBatchMessages(
	userMessage *model.Message,
	specs []toolBatchReminderSpec,
	compactedIDs map[string]struct{},
) []*model.Message {
	var reminders []string
	for _, s := range specs {
		if s.staticReminder != "" {
			reminders = append(reminders, s.staticReminder)
		}
		if _, wasCompacted := compactedIDs[s.toolUseID]; wasCompacted {
			paged := !s.suppressBounds && (s.continueTool != "" ||
				(s.result != nil && s.result.Bounds != nil && s.result.Bounds.NextCursor != nil &&
					strings.TrimSpace(*s.result.Bounds.NextCursor) != ""))
			if rem := compactedToolResultReminder(s.result, paged); rem != "" {
				reminders = append(reminders, rem)
			}
			continue
		}
		if s.suppressBounds {
			continue
		}
		if rem := boundsReminder(s.result, s.continueTool, s.cursorField); rem != "" {
			reminders = append(reminders, rem)
		}
	}
	if len(reminders) == 0 {
		return []*model.Message{userMessage}
	}
	seenReminders := make(map[string]struct{}, len(reminders))
	var reminderText strings.Builder
	wroteReminder := false
	for _, rem := range reminders {
		if _, exists := seenReminders[rem]; exists {
			continue
		}
		seenReminders[rem] = struct{}{}
		if wroteReminder {
			reminderText.WriteString("\n\n")
		}
		wroteReminder = true
		reminderText.WriteString("<system-reminder>")
		reminderText.WriteString(rem)
		reminderText.WriteString("</system-reminder>")
	}
	return []*model.Message{
		userMessage,
		{
			Role:  model.ConversationRoleSystem,
			Parts: []model.Part{model.TextPart{Text: reminderText.String()}},
		},
	}
}

// filterResumeRequiredToolRecords returns records whose results require another
// planner turn. All records remain in the provider transcript.
func (r *Runtime) filterResumeRequiredToolRecords(records []stepToolRecord) ([]stepToolRecord, error) {
	if len(records) == 0 {
		return nil, nil
	}
	filtered := make([]stepToolRecord, 0, len(records))
	for _, record := range records {
		if err := validateStepToolRecord("filter resume-required tool records", record); err != nil {
			return nil, err
		}
		if !record.requiresResume &&
			!r.toolResultRequiresResume(record.call, record.result) {
			continue
		}
		filtered = append(filtered, record)
	}
	return filtered, nil
}

// validateStepToolRecord enforces the internal paired call/result contract.
func validateStepToolRecord(context string, record stepToolRecord) error {
	if record.call.ToolCallID == "" {
		return fmt.Errorf("%s: missing call tool_call_id for %s", context, record.call.Name)
	}
	if record.mcpPending != nil {
		if pendingHostInput(record.mcpPending) == nil {
			return fmt.Errorf("%s: Task waiting escaped activity collection", context)
		}
		if record.result != nil || record.clarification != nil || record.childSuspension != nil || record.resultPublished || record.resultRecord != nil {
			return fmt.Errorf("%s: unfinished MCP call has a completed result", context)
		}
		return nil
	}
	if record.result == nil {
		return fmt.Errorf("%s: nil tool result for %s", context, record.call.Name)
	}
	if record.result.ToolCallID == "" {
		return fmt.Errorf("%s: missing result tool_call_id for %s", context, record.result.Name)
	}
	if record.result.ToolCallID != record.call.ToolCallID {
		return fmt.Errorf("%s: result tool_call_id %s does not match call tool_call_id %s", context, record.result.ToolCallID, record.call.ToolCallID)
	}
	if record.result.Name != "" && record.result.Name != record.call.Name {
		return fmt.Errorf("%s: result name %s does not match call %s", context, record.result.Name, record.call.Name)
	}
	return nil
}

// toolResultRequiresResume reports whether an executed result requires another
// planner turn.
func (r *Runtime) toolResultRequiresResume(call ToolCall, result *planner.ToolResult) bool {
	if !r.isBookkeepingCall(call) {
		return true
	}
	return result != nil && result.Failure != nil
}

// appendToolOutputRecords records canonical planner tool outputs from paired
// step records in run-loop state.
func (r *Runtime) appendToolOutputRecords(st *runLoopState, records []stepToolRecord) error {
	outputs, err := r.buildPlannerToolOutputRecords(records)
	if err != nil {
		return err
	}
	if len(outputs) == 0 {
		return nil
	}
	st.ToolOutputs = append(st.ToolOutputs, outputs...)
	return nil
}

// buildNextResumeRequest converts the base plan input into provider-ready
// messages and builds the next PlanActivityInput.
func (r *Runtime) buildNextResumeRequest(
	agentID agent.Ident,
	base *workflowConversation,
	runPolicy *PolicyOverrides,
	toolOutputs []*planner.ToolOutput,
	recovery []*planner.ToolOutput,
	synthesisOnly bool,
	outputRecovery *ModelOutputRecovery,
	invocationRecovery *ModelInvocationRecovery,
	nextAttempt *int,
) (PlanActivityInput, error) {
	attempt := *nextAttempt
	resumeCtx := base.RunContext
	resumeCtx.Attempt = attempt
	// The planner activity loads and validates the complete saved prefix. The
	// workflow holds only new deltas, which can begin inside a tool exchange.
	encodedToolOutputs, err := encodePlannerToolOutputs(toolOutputs)
	if err != nil {
		return PlanActivityInput{}, err
	}
	historyContext, err := cloneHistoryContext(base.HistoryContext)
	if err != nil {
		return PlanActivityInput{}, err
	}
	out := PlanActivityInput{
		AgentID:             agentID,
		RunID:               base.RunContext.RunID,
		HistoryEndID:        base.HistoryEndID,
		HistoryContext:      historyContext,
		RunContext:          resumeCtx,
		Policy:              clonePolicyOverrides(runPolicy),
		ToolOutputs:         encodedToolOutputs,
		RecoveryToolCallIDs: recoveryToolCallIDs(recovery),
		SynthesisOnly:       synthesisOnly,
	}
	if outputRecovery != nil {
		recoveryCopy := *outputRecovery
		out.ModelOutputRecovery = &recoveryCopy
	}
	if invocationRecovery != nil {
		out.ModelInvocationRecovery = cloneModelInvocationRecovery(invocationRecovery)
	}
	if err := enforcePlanActivityInputBudget(out); err != nil {
		return PlanActivityInput{}, err
	}
	base.RunContext.Attempt = attempt
	*nextAttempt = attempt + 1
	return out, nil
}

// recoveryToolCallIDs carries stable identities across the activity boundary;
// the activity reloads canonical failure data from the run log.
func recoveryToolCallIDs(outputs []*planner.ToolOutput) []string {
	ids := make([]string, len(outputs))
	for i, output := range outputs {
		ids[i] = output.ToolCallID
	}
	return ids
}
