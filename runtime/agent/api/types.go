// Package api defines shared types that cross workflow/activity boundaries in the
// agent runtime.
package api

import (
	"encoding/json"
	"time"

	"goa.design/goa-ai/internal/tooloperation"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	genrunterminal "goa.design/goa-ai/registry/gen/runterminal"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/internal/responseevidence"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/prompt"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/content"
	"goa.design/goa-ai/runtime/mcp"
)

type (
	// ExecutionContinuation retains one workflow-selected later operation. Its
	// accessors expose copied input or exact Task identifiers, never model arguments.
	ExecutionContinuation = tooloperation.Continuation

	// PendingExecution retains exactly one unfinished input or Task outcome.
	// Accessors return copies; completed data cannot be added to its branch.
	PendingExecution = tooloperation.Pending

	// RunInput captures everything an initial or continuation workflow needs.
	// Initial history has already been published; engine commands carry its
	// position plus caller-provided control values.
	RunInput struct {
		// Subject identifies the Agent or service tool that owns this execution.
		Subject genrunidentity.RunSubject

		// RunID is the durable workflow execution identifier.
		RunID string

		// SessionID groups related runs (for example, multi-turn conversations).
		SessionID string

		// TurnID identifies the conversational turn (optional). When set, all events
		// produced during this run are tagged with this TurnID for UI grouping.
		TurnID string

		// ParentToolCallID identifies the parent tool call when this run represents a
		// nested agent execution (agent-as-tool). Empty for top-level runs. Used to
		// correlate ToolCallUpdated events and propagate parent-child relationships.
		ParentToolCallID string

		// ParentRunID identifies the run that scheduled this nested execution. Empty for
		// top-level runs. When set, tool events emitted by this run can be attributed to
		// the parent run.
		ParentRunID string

		// ParentAgentID identifies the agent that invoked this nested execution. Empty for
		// top-level runs. When set with ParentRunID, tool events can retain the parent agent
		// identity even though execution happens in a child agent.
		ParentAgentID agent.Ident

		// Tool identifies the selected Agent operation for a direct or delegated
		// call. It is empty for message-based runs. Parent identity is recorded
		// separately and is never invented for a direct operation.
		Tool tools.Ident

		// ToolArgs retains the operation's original validated JSON input. Direct
		// calls select Operation; delegated calls can select ToolRegistry.
		ToolArgs rawjson.Message

		// RegisteredInvocation retains the original identity, selected operation,
		// and arguments for an independent registered operation. Resumed runs use
		// this input even when their current workflow identity changes.
		RegisteredInvocation *genregistry.RegisteredInvocation `json:",omitempty"` //nolint:tagliatelle // Saved records retain Go field names.

		// Operation retains the generated declaration for a direct Agent call.
		// Delegated calls retain ToolRegistry instead; callers cannot supply both.
		Operation *genregistry.ToolSchema `json:",omitempty"` //nolint:tagliatelle // Saved records retain Go field names.

		// ToolRegistry retains the exact registered declaration for a registered
		// Agent operation, delegated call, or legacy independent service run.
		ToolRegistry *tools.RegistryBinding `json:",omitempty"` //nolint:tagliatelle // Persisted records retain Go field names.

		// ServiceContract retains the selected execution contract for an independent
		// service operation. It excludes ToolRegistry, Operation, and Continuation.
		ServiceContract rawjson.Message `json:",omitempty"` //nolint:tagliatelle // Persisted records retain Go field names.

		// SeedEndID identifies this run's exact published initial history.
		SeedEndID string

		// Labels contains caller-provided metadata (account, priority, etc.).
		Labels map[string]string

		// Metadata allows orchestrators to attach arbitrary structured data.
		Metadata map[string]any

		// Policy carries optional per-run policy overrides applied on every planner turn.
		// These options allow callers to set caps and tool filters without modifying
		// the agent registration defaults.
		Policy *PolicyOverrides

		// Continuation restores a run that previously ended because it required
		// external input. It is nil for the first workflow in a turn chain.
		Continuation *RunContinuationInput
	}

	// CancellationRequest identifies one run and the first accepted cancellation
	// reason. Runtime callers and workflow engines use the same contract.
	CancellationRequest struct {
		// RunID identifies the run whose unfinished work must be canceled.
		RunID string
		// Reason records why cancellation was requested.
		Reason string
	}

	// RunContinuationInput restores one exact suspended run to answer its first
	// pending request or cancel saved work. Exactly one operation is required.
	RunContinuationInput struct {
		// Suspension is the terminal result returned by the preceding workflow.
		Suspension *RunSuspension
		// Response satisfies the first pending request and excludes Cancellation.
		Response *PendingInputResponse
		// Cancellation selects the saved run or one of its suspended descendants.
		// It excludes Response and never supplies an answer to a pending request.
		Cancellation *CancellationRequest
	}

	// TagPolicyClause describes one tag-filtering clause for a run.
	//
	// Contract:
	//   - A tool passes the clause when AllowedAny is empty or intersects the tool tags.
	//   - A tool fails the clause when any DeniedAny tag intersects the tool tags.
	//   - Runtimes apply all configured clauses with logical AND.
	TagPolicyClause struct {
		// AllowedAny allows a tool when at least one listed tag is present. Empty
		// means this clause does not constrain allowed tags.
		AllowedAny []string

		// DeniedAny rejects a tool when any listed tag is present. Empty means
		// this clause does not constrain denied tags.
		DeniedAny []string
	}

	// PolicyOverrides configures per-run policy constraints. All fields are optional;
	// zero values mean no override.
	PolicyOverrides struct {
		// TextOnly restricts this accepted run to ordinary messages and domain data.
		// Child runs inherit it and cannot restore interactive UI capabilities.
		TextOnly bool `json:",omitempty"` //nolint:tagliatelle // Saved execution records retain Go field names.
		// RestrictToTool restricts tool execution to the given tool identifier.
		RestrictToTool tools.Ident

		// CompletionTool identifies the budgeted tool whose first successful
		// execution completes this run without a final planner response. The run
		// fails rather than synthesizing a substitute response if it terminates
		// before this tool succeeds.
		CompletionTool tools.Ident

		// TagClauses applies explicit tag-policy clauses using logical AND.
		TagClauses []TagPolicyClause

		// MaxToolCalls caps the total number of budgeted (non-bookkeeping) tool
		// calls a run may execute.
		MaxToolCalls int

		// MaxRecoveryTurns caps consecutive additional planner activities
		// scheduled after rejected tool or model output. Successful budgeted
		// tool work resets the count.
		MaxRecoveryTurns int

		// TimeBudget caps active planner and tool work. External-input waits do
		// not consume this budget.
		TimeBudget time.Duration

		// ProviderRetryBudget caps failed provider work and durable retry waits
		// across this run and its external-input continuations. Zero disables
		// provider recovery. Recovery never repeats accepted tool work or live
		// model output and does not consume TimeBudget.
		ProviderRetryBudget time.Duration `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// PlanTimeout overrides the per-turn plan/resume activity timeout.
		PlanTimeout time.Duration

		// ToolTimeout overrides the default per-tool execution timeout.
		ToolTimeout time.Duration

		// PerToolTimeout overrides tool execution timeouts for specific tools.
		PerToolTimeout map[tools.Ident]time.Duration

		// FinalizerGrace extends the active TimeBudget deadline into the Hard
		// deadline available to finalization and bookkeeping.
		FinalizerGrace time.Duration

		// LimitTerminalPlans supplies one terminal tool call for each way a run
		// can exhaust its configured limits. When nil, the planner writes the
		// final response from saved messages.
		LimitTerminalPlans *LimitTerminalPlans
	}

	// LimitTerminalPlans contains the complete set of calls a workflow may
	// select after normal work reaches a configured limit.
	LimitTerminalPlans struct {
		// TimeBudget runs when active planner and tool work exhausts TimeBudget.
		TimeBudget LimitTerminalCall

		// ToolCallCap runs when budgeted tool calls exhaust MaxToolCalls.
		ToolCallCap LimitTerminalCall

		// RecoveryCap runs when replacement planner activities exhaust
		// MaxRecoveryTurns.
		RecoveryCap LimitTerminalCall
	}

	// LimitTerminalCall contains only the application-selected terminal tool
	// and its validated JSON payload. Goa-AI adds run identifiers, labels, the
	// limit reason, and a tool-call identifier when it executes the call.
	LimitTerminalCall struct {
		// Name identifies a registered terminal bookkeeping tool.
		Name tools.Ident

		// Payload is canonical JSON for the tool's generated payload type.
		Payload rawjson.Message
	}

	// RunOutput represents the terminal outcome returned by one workflow,
	// including either a completed result or a suspension, tool statistics, and
	// planner notes. Read complete tool history with Runtime.ListRunEvents.
	RunOutput struct {
		// Subject identifies the Agent or service tool that owns this execution.
		Subject genrunidentity.RunSubject

		// RunID echoes the workflow execution identifier.
		RunID string

		// Final is the canonical assistant message for observers. A typed operation
		// result may include this message; a result without observer text leaves it nil.
		Final *model.Message

		// FinalToolResult is the typed result that completed the selected operation.
		// Direct and delegated Agent operations use the same result contract.
		// Final may retain that outcome's canonical message for observers.
		// Terminal and required completion tools also place their result here.
		//
		// Contract:
		// - This uses a workflow-safe envelope because it crosses a workflow boundary.
		// - Result bytes are canonical JSON for the selected operation's result schema.
		// - The complete execution history remains in the runtime Store.
		FinalToolResult *ToolEvent

		// ToolCount counts results across the complete invocation, including failed
		// attempts and history restored from a preceding suspension.
		ToolCount int

		// ToolTelemetry combines tool token and duration totals. Model is set only
		// when all nonempty model names agree. Individual Extra metadata remains in
		// the Store; typed parent results retain FinalToolResult.Telemetry instead.
		ToolTelemetry *telemetry.ToolTelemetry

		// Notes aggregates planner annotations produced during the final turn.
		Notes []*planner.PlannerAnnotation

		// Usage aggregates model-reported token usage during the run when available.
		Usage *model.TokenUsage

		// Suspension is set instead of Final when the run ended because it needs
		// external input. The caller continues by starting a new workflow with this
		// value and one matching PendingInputResponse.
		Suspension *RunSuspension
	}

	// RunSuspension is the complete workflow-safe result of stopping for external
	// input. Applications must keep the complete value in trusted server-side
	// storage; Checkpoint may contain private transcript and execution state and
	// may only be decoded by goa-ai.
	RunSuspension struct {
		// ID uniquely identifies the exact checkpoint and visible pending requests.
		ID string

		// Version identifies the checkpoint schema understood by the runtime.
		Version string

		// Checkpoint contains canonical JSON owned exclusively by the runtime. It
		// must never be sent to an untrusted client.
		Checkpoint rawjson.Message

		// Pending lists required inputs in the exact order they must be supplied.
		Pending []*PendingInput

		// RequiredTools lists the registered tools referenced by the saved state.
		// A continuation worker must register every name; its generated codecs then
		// validate the concrete saved payloads and results during restoration.
		RequiredTools []tools.Ident
	}

	// PendingInputKind identifies the one response shape accepted for a pending
	// external-input request.
	PendingInputKind string

	// PendingInput describes one exact external input requested by the runtime.
	// Exactly one payload field must be set and must match Kind.
	PendingInput struct {
		// MCP is set for input needed by an unfinished remote tool invocation.
		MCP *PendingMCPInput
		// Kind selects the required response shape.
		Kind PendingInputKind

		// Confirmation is set for a tool authorization decision.
		Confirmation *PendingConfirmation

		// Await is set for planner-authored clarification, questions, or external
		// tools. Tool-bound awaits carry the runtime ToolCallID used by callers
		// and the provider ModelToolCallID retained for transcript reconstruction.
		Await *planner.AwaitItem
	}

	// PendingMCPInput contains host interactions for one unfinished tool call.
	// Server state remains in the trusted checkpoint and never reaches a model.
	PendingMCPInput struct {
		// ToolName names the remote tool being completed.
		ToolName tools.Ident
		// ToolCallID distinguishes concurrent invocations of the same tool.
		ToolCallID string
		// Requests preserves the server's exact interaction IDs and contracts.
		Requests map[string]mcp.InputRequest
	}
	// MCPInputResponse supplies one host response for each requested interaction.
	MCPInputResponse struct {
		// ToolCallID selects the exact pending invocation from the suspension.
		ToolCallID string
		// Responses maps server IDs to accepted input, decline, or cancellation.
		Responses map[string]json.RawMessage
	}

	// PendingConfirmation describes one tool call that cannot execute until a
	// person explicitly approves or denies it.
	PendingConfirmation struct {
		// ID uniquely identifies this request.
		ID string

		// Title is the short heading displayed with the decision.
		Title string

		// Prompt explains the decision being requested.
		Prompt string

		// ToolName is the exact tool awaiting authorization.
		ToolName tools.Ident

		// ToolCallID is the runtime-owned execution identifier.
		ToolCallID string

		// Payload is the exact canonical tool input awaiting authorization.
		Payload rawjson.Message
	}

	// PendingInputResponse supplies exactly one response to the first pending
	// request in a RunSuspension. Exactly one field must be set.
	PendingInputResponse struct {
		// MCP supplies host answers for the exact unfinished invocation.
		MCP *MCPInputResponse
		// Clarification supplies free-form user text.
		Clarification *ClarificationAnswer

		// Confirmation supplies an approval or denial decision.
		Confirmation *ConfirmationDecision

		// ToolResults supplies structured question answers or external tool results.
		ToolResults *ToolResultsSet
	}

	// ToolEvent carries a tool result through workflow execution without losing
	// its generated Go type. Result and ServerData remain JSON bytes while the
	// workflow engine transports them. The runtime decodes Result with the
	// registered tool codec before giving it to a planner. This is necessary for
	// nested agents because workflow engines decode arbitrary Go values as
	// generic maps.
	ToolEvent struct {
		// Blocks retains ordered text, media and resource descriptions for this
		// invocation, including when execution failed.
		Blocks content.Blocks

		// Name is the fully-qualified tool identifier that produced this result.
		Name tools.Ident

		// Result is the JSON result encoded with the generated tool result codec.
		Result rawjson.Message

		// ServerData carries server-only data emitted alongside the tool result.
		// It is never sent to model providers.
		ServerData rawjson.Message

		// Bounds, when non-nil, describes how the result has been bounded relative
		// to the full underlying data set (for example, list/window/graph caps).
		Bounds *agent.Bounds

		// Failure is the structured tool failure when execution did not produce a
		// result.
		Failure *planner.ToolFailure

		// Telemetry contains tool execution metrics (duration, token usage, model).
		Telemetry *telemetry.ToolTelemetry

		// ToolCallID is the correlation identifier for this tool invocation.
		ToolCallID string

		// ChildrenCount records how many nested tool results were observed when this
		// result came from an agent-as-tool execution.
		ChildrenCount int

		// RunLink links this tool result to a nested agent run when it was produced by
		// an agent-as-tool. Nil for service-backed tools.
		RunLink *run.Handle
	}

	// ToolOutputRef is the workflow-boundary safe reference to one canonical tool
	// output stored in the run log.
	//
	// Contract:
	// - This is a pure identity envelope for planner resume/finalization.
	// - The runtime hydrates all planner-visible tool state from canonical run-log
	//   events before invoking planners.
	ToolOutputRef struct {
		// CallRunID identifies the run log containing ToolCallScheduled.
		CallRunID string

		// ResultRunID identifies the run log containing ToolResultReceived.
		ResultRunID string

		// ToolCallID is the correlation identifier for this tool invocation.
		ToolCallID string
	}

	// RecoveryCatalog records the exact tools advertised by a recovery planner
	// activity. Its presence lets the workflow enforce the same catalog after
	// the activity returns. Recovery turns require this catalog.
	RecoveryCatalog struct {
		// Tools lists canonical tool identifiers in advertised order. An empty
		// list means the recovery turn required a tool-free result.
		Tools []tools.Ident
	}

	// HistorySummary describes a summary of an ordered non-System history prefix.
	// The original transcript remains unchanged; only model requests use the summary.
	HistorySummary struct {
		// SourceMessages counts the original non-System messages summarized.
		SourceMessages int
		// ReplacedMessages counts the original non-System messages omitted from requests.
		ReplacedMessages int
		// Message contains the complete summary message.
		Message model.Message
		// PolicyFingerprint binds the summary policy and any request-only context
		// it used. Compress includes historical System messages and their positions.
		PolicyFingerprint string
	}

	// HistoryContext carries a runtime-verified summary between activities of one workflow.
	// It is derived context, never a replacement for the saved conversation.
	HistoryContext struct {
		// Summary describes the exact source prefix and its replacement.
		Summary HistorySummary
		// SourceSHA256 binds the summary to the complete original non-System source messages.
		SourceSHA256 string
		// SourcePositionsSHA256 binds source references to their original model-request indices.
		SourcePositionsSHA256 string
	}

	// PlanActivityInput carries the planner input for PlanStart and PlanResume activities.
	PlanActivityInput struct {
		// AgentID identifies which agent is being planned.
		AgentID agent.Ident

		// RunID identifies the run being planned.
		RunID string

		// HistoryEndID identifies the committed end record of this run's exact
		// transcript. The activity loads those messages from the runtime store.
		HistoryEndID string

		// HistoryContext is the last selected invocation's reusable summary, if any.
		HistoryContext *HistoryContext `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// RunContext carries nested-run metadata (parent IDs, tool identifiers, etc.).
		RunContext run.Context

		// Policy snapshots the per-run policy visible to the planner activity.
		// Runtimes use this to shape the planner-visible advertised tool list.
		Policy *PolicyOverrides

		// ToolOutputs is the accumulated executed tool-call history for the run so far.
		//
		// Contract:
		// - This is the sole planner-facing execution-history field across the
		//   workflow/activity boundary.
		// - Entries are references only; they do not inline planner-visible tool data.
		// - The runtime rehydrates canonical tool input, result, server data, and
		//   planner-visible metadata from the run event log before invoking planners.
		ToolOutputs []*ToolOutputRef

		// RecoveryToolCallIDs selects the failed outputs whose recovery directives
		// shape this planner turn. The activity uses these stable identities to
		// derive failed-tool contracts and recovery guidance from canonical
		// run-log outputs, alongside current authorized agent choices.
		// PlanStart and ordinary PlanResume omit this empty field because they
		// have no failed output to recover.
		RecoveryToolCallIDs []string `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ModelOutputRecovery requests replacement of one rejected planner output.
		// Rejected answers become synthesis-only turns; rejected output from a
		// tool-capable planning turn retains its current executable catalog and
		// any restrictions selected by RecoveryToolCallIDs. During
		// finalization, the existing final response or terminal-tool contract
		// remains in force.
		ModelOutputRecovery *ModelOutputRecovery `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ModelInvocationRecovery requests a replacement after input validation
		// rejects a response or its generation reaches the context limit. Exactly
		// one recovery variant is present. Ordinary turns retain their executable
		// catalog and active RecoveryToolCallIDs; finalization retains its
		// restricted terminal contract.
		ModelInvocationRecovery *ModelInvocationRecovery `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// SynthesisOnly requires the planner to produce a final response without
		// new tool calls after completed tool work.
		SynthesisOnly bool

		// Finalize requests a terminal turn with no further domain tool work.
		// The planner may return a final response or terminal bookkeeping calls.
		Finalize *planner.Termination
	}

	// ModelOutputRecovery contains bounded guidance for replacing one rejected
	// planner output. Kind states whether PlanResume must advertise ordinary
	// tools or require a replacement answer without them.
	ModelOutputRecovery struct {
		// Kind identifies whether the model must replace a final answer or output
		// from a tool-capable planning turn.
		Kind planner.ModelOutputRecoveryKind

		// Correction tells the planner which output contract the replacement
		// response must satisfy.
		Correction string
	}

	// ModelInvocationRecovery contains exactly one outcome needed to replace
	// model output rejected before any of its calls could execute. This value
	// is recorded in workflow activity history, never accepted conversation history.
	ModelInvocationRecovery struct {
		// ContextWindow requests history compaction after the selected provider
		// response reached its context limit. Its tool calls never execute.
		ContextWindow bool `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ContextWindowNewestTurnBytes records the remaining compactable JSON
		// byte ceiling of newest-turn ToolResultPart payloads sent in the
		// context-stopped request (0 when minimal compaction stubs were already
		// sent). Present only when ContextWindow is true and the newest turn
		// carries successful ToolResultPart payloads.
		ContextWindowNewestTurnBytes *int `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ToolInput retains every call from a complete rejected response and
		// the generated correction for its immediate replacement.
		ToolInput *ModelToolInputRecovery

		// NoCallBodyCorrection contains generated guidance only when the
		// typed rejection has no complete retained response. Failed copying,
		// encoding or budget checks must not produce this outcome.
		NoCallBodyCorrection string

		// UnadvertisedToolName is the exact provider-returned name that was absent
		// from the tools advertised for the failed request. It contains no tool
		// arguments, call identifier, response text, or copied catalog.
		UnadvertisedToolName string
	}

	// ModelToolInputRecovery keeps submitted data separate from instructions.
	// Every call in the rejected response is required, including valid siblings.
	ModelToolInputRecovery struct {
		// Calls contains all rejected response calls in their original order.
		// None of these calls executed.
		Calls []RejectedToolCall
		// Correction contains only generated input constraints, without
		// submitted values.
		Correction string
	}

	// RejectedToolCall is the exact submitted call data shown to one replacement
	// attempt. It is not an executable tool request or accepted history.
	RejectedToolCall struct {
		// Name is the name from the rejected model call, not a transport ID.
		Name tools.Ident
		// ArgumentsJSON preserves the original argument text, including
		// whitespace, malformed JSON and empty text. It is quoted as untrusted
		// data rather than decoded or repaired.
		ArgumentsJSON string
	}

	// PlannerEventRecord is one accepted planner event awaiting workflow-owned
	// identity and durable publication.
	PlannerEventRecord struct {
		// Type identifies the record variant.
		Type runlog.Type
		// Payload contains the encoded event fields.
		Payload rawjson.Message
	}

	// ToolCall is one validated tool invocation prepared by the runtime for
	// workflow execution. Planner implementations cannot construct this type
	// through their PlanResult contract.
	ToolCall struct {
		// ExecutionContinuation selects the workflow-owned next operation on this
		// invocation. It is never advertised as a model-authored argument.
		ExecutionContinuation *ExecutionContinuation
		// ExecutionSequence identifies each new operation on this invocation.
		// The workflow saves it so duplicate activity delivery keeps one identity.
		ExecutionSequence uint64
		// TextOnly is derived from the accepted run policy and disables UI interaction.
		TextOnly bool `json:",omitempty"` //nolint:tagliatelle // Saved execution records retain Go field names.
		// Registry retains the binding for an Agent registry call or a legacy
		// service root. Local tools and service roots using RunInput.ServiceContract
		// leave it nil. The Subject identifies the registry and tool of a service root.
		Registry *tools.RegistryBinding
		// Name is the fully-qualified tool identifier the runtime will execute.
		Name tools.Ident

		// Payload is the canonical JSON payload sent to the tool.
		Payload rawjson.Message

		// ModelName is the model-facing tool identifier preserved when runtime
		// compilation changes Name. Empty means the transcript identity is Name.
		ModelName tools.Ident

		// ModelPayload is the exact model payload preserved before the runtime
		// adds or replaces execution fields. Empty means the transcript payload is
		// Payload.
		ModelPayload rawjson.Message

		// Subject identifies the Agent or service tool that owns this execution.
		Subject genrunidentity.RunSubject

		// RunID identifies the run that owns this call.
		RunID string

		// SessionID identifies the logical session that owns this call.
		SessionID string

		// Labels carries runtime-assigned metadata used by policies and prompts.
		Labels map[string]string

		// TurnID identifies the conversational turn that owns this call.
		TurnID string

		// ToolCallID uniquely identifies this invocation across runtime records.
		ToolCallID string

		// ModelToolCallID is the provider correlation ID preserved only for
		// rebuilding a model transcript. It is empty for planner-authored calls.
		ModelToolCallID string

		// ParentToolCallID identifies the parent call for nested execution.
		ParentToolCallID string

		// ContinuationRootToolCallID identifies the original bounded query
		// advanced by this continuation call.
		ContinuationRootToolCallID string
	}

	// PlanResult is the runtime-owned, workflow-safe result of one accepted
	// planner activity. ToolCalls have already passed planner-result validation
	// and contain execution metadata unavailable to planner implementations.
	PlanResult struct {
		// ToolCalls are the validated tool invocations to execute next.
		ToolCalls []ToolCall

		// SynthesizeAfterTools requires the next successful planner turn to return
		// a final response without new tool calls.
		SynthesizeAfterTools bool

		// FinalResponse ends the run with a final assistant message.
		FinalResponse *planner.FinalResponse

		// FinalToolResult ends a nested run with a canonical parent tool result.
		FinalToolResult *planner.FinalToolResult

		// Await requests external input before planning resumes.
		Await *planner.Await

		// ExpectedChildren records the planner's expected nested result count.
		ExpectedChildren int

		// Notes are planner annotations surfaced to subscribers.
		Notes []planner.PlannerAnnotation
	}

	// PlanActivityOutput carries one runtime-owned result from a planner
	// activity across the Temporal activity/workflow boundary.
	//
	// Internal runtime contract:
	//   - Before encoding, the complete value must fit a conservative 1 MiB
	//     upper bound for its JSON/Temporal payload and require at most 100,000
	//     reflection visits. The bound includes escaped strings and field names,
	//     scalar text, base64 byte slices, collection punctuation, type
	//     envelopes, Result, Transcript, PlannerEvents, failure metadata, and
	//     every nested message, tool payload, result, label, and dynamic
	//     metadata value.
	//   - The runtime checks this contract before returning an activity result.
	//     An oversized success becomes a planner-origin OutputContractFailure
	//     with no partial Result or PlannerEvents.
	//   - When model output was already rejected, an oversized auxiliary event
	//     batch is removed while numeric Usage, model origin, and bounded model
	//     response evidence remain intact.
	PlanActivityOutput struct {
		// PublicationBatchID uniquely identifies this planner activity. The
		// activity generates it before planner or model work begins. It identifies
		// live fragments and committed assistant messages from the activity's
		// model response, and it namespaces the activity's other durable events.
		PublicationBatchID string

		// Result contains the accepted planner decision after tool intents have
		// been converted to runtime-owned execution calls.
		Result *PlanResult

		// Transcript contains the provider-visible transcript produced by the planner.
		Transcript []*model.Message

		// HistoryContext is derived from the selected or recoverable model invocation.
		// Omission leaves the workflow's existing summary unchanged.
		HistoryContext *HistoryContext `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// PublishedAssistantText is the exact text already sent to session
		// subscribers when this activity does not return an executable PlanResult.
		// The workflow commits it before recovery or failure so published text is
		// never discarded.
		PublishedAssistantText string `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// Usage is the token usage reported by the model provider when available.
		Usage model.TokenUsage

		// PlannerEvents contains accepted events for the workflow to publish with
		// deterministic identities after this activity succeeds.
		PlannerEvents []*PlannerEventRecord

		// RecoveryCatalog is present only for a recovery-aware resume activity
		// and records the exact executable catalog shown to that planner turn.
		RecoveryCatalog *RecoveryCatalog `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// OutputContractFailure is present when model or planner output was
		// rejected. The workflow publishes Usage and PlannerEvents from this
		// successful activity result before recovering or terminating the run.
		OutputContractFailure *OutputContractFailure `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// PlanningFailure is present when model or planner execution failed after
		// assistant text reached session subscribers. The workflow commits the
		// published text before terminating with these standardized failure details.
		PlanningFailure *run.Failure `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ProviderFailure is a failed model invocation whose complete phase
		// results prove that retry is safe: a temporary provider failure, clean
		// shutdown, no accepted response, and no observed model output. It is
		// exclusive with every other result variant. The workflow publishes
		// failed-attempt usage before deciding whether its recovery budget allows
		// another activity. An activity error alone never permits recovery.
		// Certification does not depend on the configured recovery allowance.
		// The engine converter preserves provider facts and diagnostic cause text,
		// not the identity or concrete type of a provider SDK cause.
		ProviderFailure *model.ProviderError `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ModelInvocationRecovery is present instead of OutputContractFailure
		// when input validation or a selected context-stopped response produced
		// exactly one safe replacement fact for the rejected invocation.
		ModelInvocationRecovery *ModelInvocationRecovery `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
	}

	// OutputContractFailure preserves rejected model or planner evidence across
	// the activity boundary without returning a result beside an activity error.
	OutputContractFailure struct {
		// ReasonVersion identifies exact-or-omitted diagnostic text. Empty is
		// reserved for historical records that saved only a fingerprint.
		ReasonVersion string `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
		// Reason contains exact fingerprinted UTF-8 cause text. Current v2 has
		// no per-reason length limit; historical v1 retained at most 3072 bytes.
		// The complete enclosing workflow value still has its own byte limit.
		Reason string `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
		// ReasonOmitted is invalid_utf8 when source bytes cannot cross text
		// transport. Historical v1 may also use size_limit. Empty means exact text.
		ReasonOmitted string `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
		// Origin identifies whether model output or the planner result failed its
		// contract.
		Origin planner.OutputContractOrigin

		// ModelOutputValidationKind identifies the first mechanical response
		// rule that rejected output. It is present only when the rejection came
		// from model.OutputValidationError. Planner-authored policy rejections
		// and histories written before categories existed leave it empty.
		ModelOutputValidationKind model.OutputValidationKind `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// ReasonSHA256 identifies the original selected validation-cause text,
		// including historical or invalid-text records without retained Reason.
		ReasonSHA256 string

		// ReasonSize is the number of bytes covered by ReasonSHA256.
		ReasonSize int64

		// ModelResponsePresent reports whether the provider returned a complete
		// response before the rejection.
		ModelResponsePresent bool

		// ModelResponseSHA256 identifies the exact versioned encoding of complete
		// provider responses rejected by the activity. It is empty when no
		// complete response existed or when invalid metadata could not be
		// encoded; ModelResponsePresent distinguishes those cases.
		ModelResponseSHA256 string

		// ModelResponseFingerprintVersion identifies the encoding covered by
		// ModelResponseSHA256.
		ModelResponseFingerprintVersion string

		// ModelResponseSize is the number of bytes covered by
		// ModelResponseSHA256.
		ModelResponseSize int64

		// ModelOutputRecovery identifies the rejected response kind and contains
		// bounded replacement guidance. Nil means the rejection is terminal.
		ModelOutputRecovery *ModelOutputRecovery `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
	}

	// RecordActivityInput is the canonical workflow-to-activity envelope for
	// durable runtime records.
	RecordActivityInput = runlog.ActivityInput

	// StorageActivityCommand selects exactly one durable state change. Workflow
	// code freezes records before scheduling the activity, and retries reuse the
	// complete command without rebuilding it.
	StorageActivityCommand struct {
		// UnstartedTerminal records an engine-owned failure before the Run starts.
		UnstartedTerminal *UnstartedTerminalCommand
		// PreparationBegin binds the original invocation before provider resolution.
		PreparationBegin *storage.RunPreparationBegin
		// SeedBegin reserves a child's initial history before engine submission.
		SeedBegin *storage.SeedDeclaration
		// SeedAppend writes one bounded record in the child's initial history.
		SeedAppend *storage.SeedAppend
		// SeedPublish makes the child's complete initial history executable.
		SeedPublish *storage.SeedPublication
		// Append stores ordinary records without changing run lifecycle state.
		Append *AppendRecordsCommand
		// RootStart stores the start of a session root run. An ended session also
		// stores cancellation intent; the workflow settles inherited work before closing.
		RootStart *RootRunStartCommand
		// ChildStart stores a parent link and the start of a child run. An ended
		// session also stores cancellation intent; the workflow settles inherited
		// work before closing.
		ChildStart *ChildRunStartCommand
		// OneShotStart stores the first record for a sessionless run.
		OneShotStart *OneShotRunStartCommand
		// OneShotChildStart stores a parent link and start for a sessionless child.
		OneShotChildStart *OneShotChildRunStartCommand
		// SynchronousStart stores a callback's exact prepared start.
		SynchronousStart *SynchronousRunStartCommand
		// Cancellation stores the first cancellation reason and its record.
		Cancellation *RunCancellationCommand
		// Suspension stores a continuation checkpoint and its suspended record.
		Suspension *RunSuspensionCommand
		// Terminal stores a terminal record and final run status.
		Terminal *RunTerminalCommand
	}

	// UnstartedTerminalCommand supplies an engine-owned outcome and exactly one
	// original-invocation source. Fresh operations select Root; prepared runs
	// select the exact published seed whose owner supplies the original identity.
	UnstartedTerminalCommand struct {
		RunID         string
		Subject       genrunidentity.RunSubject
		SessionID     string
		RequestDigest []byte
		Time          genrunterminal.ExecutionTerminalTime
		Outcome       genrunterminal.UnstartedExecutionOutcome
		Root          *struct{}
		PublishedSeed *SeedPositionResult
	}

	// AppendRecordsCommand carries one non-empty immutable ordered record list.
	AppendRecordsCommand struct {
		// Records preserves workflow-assigned event keys, timestamps, and order.
		Records []*RecordActivityInput
	}

	// RootRunStartCommand carries the frozen start record for a session root run.
	RootRunStartCommand struct {
		// SeedEndID is the publication attached by this accepted start.
		SeedEndID string
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest []byte
		// Started is the run-started record.
		Started *RecordActivityInput
	}

	// ChildRunStartCommand carries the records that link and start a child run.
	ChildRunStartCommand struct {
		// SeedEndID is the publication attached by this accepted start.
		SeedEndID string
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest []byte
		// ParentLinked is stored on the parent run.
		ParentLinked *RecordActivityInput
		// Started is stored on the child run when its session is active.
		Started *RecordActivityInput
	}

	// OneShotRunStartCommand carries the frozen start record for a sessionless run.
	OneShotRunStartCommand struct {
		// SeedEndID is the publication attached by this accepted start.
		SeedEndID string
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest []byte
		// Started is the run-started record.
		Started *RecordActivityInput
	}

	// OneShotChildRunStartCommand carries the frozen records for a sessionless child.
	OneShotChildRunStartCommand struct {
		// SeedEndID is the publication attached by this accepted start.
		SeedEndID string
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest []byte
		// ParentLinked is stored on the sessionless parent run.
		ParentLinked *RecordActivityInput
		// Started is stored on the child run.
		Started *RecordActivityInput
	}

	// SynchronousRunStartCommand carries a callback's immutable start record.
	// It has no engine request digest and permits only exact command retries.
	SynchronousRunStartCommand struct {
		// SeedEndID is the publication attached by this exact callback start.
		SeedEndID string
		// Started preserves the invocation's original event, owner and time.
		Started *RecordActivityInput
	}

	// RunCancellationCommand carries the frozen cancellation-intent record.
	RunCancellationCommand struct {
		// Record contains the write-once cancellation reason.
		Record *RecordActivityInput
	}

	// RunSuspensionCommand carries one checkpoint and its matching suspended record.
	RunSuspensionCommand struct {
		// Checkpoint contains the opaque continuation state.
		Checkpoint *RecordActivityInput
		// Suspended records that the workflow stopped with this checkpoint.
		Suspended *RecordActivityInput
	}

	// RunTerminalCommand carries one completion record and its selected result.
	RunTerminalCommand struct {
		// FailureFromOperation identifies the service workflow error created from
		// this command's selected operation failure. The activity restores its
		// diagnostic from that result before storing the completion record.
		FailureFromOperation bool `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.
		// OperationResult contains generated-encoded OperationResult JSON. The
		// activity decodes it before writing the typed result with the record.
		// Empty bytes mean that this run produced no selected operation result.
		OperationResult rawjson.Message
		// Record is the final run-completed record.
		Record *RecordActivityInput
	}

	// StorageActivityResult reports the result matching the selected command.
	// Exactly one field is set, and it must match the command field.
	StorageActivityResult struct {
		// UnstartedTerminal reports the stored outcome or an already started Run.
		UnstartedTerminal *genrunterminal.UnstartedExecutionTerminalResult
		// PreparationBegin returns the owner decision after binding the invocation.
		PreparationBegin *genrunterminal.PreparationDecision
		// SeedBegin reports the immutable declaration and captured source.
		SeedBegin *storage.RunSeed
		// SeedAppend reports the accepted record position.
		SeedAppend *SeedPositionResult
		// SeedPublish reports the exact published position.
		SeedPublish *SeedPositionResult
		// Append reports ordinary record writes.
		Append *AppendRecordsResult
		// RootStart reports the root-start decision.
		RootStart *StartRunResult
		// ChildStart reports the child-start decision.
		ChildStart *StartRunResult
		// OneShotStart reports the one-shot start decision.
		OneShotStart *StartRunResult
		// OneShotChildStart reports the sessionless child start writes.
		OneShotChildStart *StartRunResult
		// SynchronousStart reports the callback's exact start and current state.
		SynchronousStart *StartRunResult
		// Cancellation reports whether the cancellation reason was accepted.
		Cancellation *RunCancellationResult
		// Suspension reports the suspended record write.
		Suspension *RecordWriteResult
		// Terminal reports the terminal record write.
		Terminal *RecordWriteResult
	}

	// SeedPositionResult returns one store-assigned initial-history position.
	SeedPositionResult struct {
		// EndID is the accepted append or publication position.
		EndID string
	}

	// AppendRecordsResult reports ordinary writes in command order.
	AppendRecordsResult struct {
		// Records contains store results in durable commit order.
		Records []storage.AppendResult
	}

	// StartRunResult reports the original start decision, current run state,
	// and every stored start record.
	StartRunResult struct {
		// RenderedPrompts contains prompt facts attached from the publication.
		RenderedPrompts []prompt.RenderEvent
		// Outcome is the original decision, exactly proceed or stop.
		Outcome session.RunStartOutcome
		// RunStatus is required and records the run state observed by the store.
		RunStatus session.RunStatus
		// CancellationReason is session_ended only when Outcome is stop.
		CancellationReason string
		// Records contains committed start records in order. A closed proceed
		// replay returns only records whose Inserted field is false.
		Records []storage.AppendResult
	}

	// RunCancellationResult reports the result of storing a cancellation reason.
	RunCancellationResult struct {
		// Outcome is exactly accepted or conflict.
		Outcome RunCancellationOutcome
		// Record contains the accepted write result. It is zero when Outcome is
		// conflict because the stored reason belongs to an earlier command.
		Record storage.AppendResult
	}

	// RecordWriteResult reports one suspension or terminal record write.
	RecordWriteResult struct {
		// Record is the durable store result.
		Record storage.AppendResult
	}

	// RunCancellationOutcome reports whether the write-once reason was accepted.
	RunCancellationOutcome string

	// ToolInput carries the execution payload for one tool call from workflow
	// code to its activity, together with the original validated arguments.
	ToolInput struct {
		// Invocation identifies the original root or tool call across later workflows.
		Invocation genregistry.ExecutionInvocation
		// OriginalArguments retains the validated input before runtime enrichment.
		// Permission decisions compare these bytes across later execution steps.
		OriginalArguments rawjson.Message
		// ExecutionContinuation selects the saved next operation on this unfinished
		// invocation. The original tool arguments stay in Payload.
		ExecutionContinuation *ExecutionContinuation
		// ExecutionSequence identifies each new operation on this invocation.
		// The workflow saves it so duplicate activity delivery keeps one identity.
		ExecutionSequence uint64
		// TextOnly is derived from the accepted run policy and disables UI interaction.
		TextOnly bool `json:",omitempty"` //nolint:tagliatelle // Saved execution records retain Go field names.
		// Registry carries the binding for an Agent registry call or a legacy
		// service root. It is nil for local tools and service roots whose activity
		// loads RunInput.ServiceContract from the saved start.
		Registry *tools.RegistryBinding
		// RunID identifies the run that first issued this invocation. Later Task
		// and input operations retain it; the workflow owns new result records.
		RunID string

		// Subject identifies the Agent or service tool that owns this execution.
		Subject genrunidentity.RunSubject

		// ToolsetName identifies the owning toolset when known; it may be empty when inferred by ToolName.
		ToolsetName string

		// ToolName is the fully-qualified tool identifier.
		ToolName tools.Ident

		// ToolCallID uniquely identifies the tool invocation for correlation across events.
		ToolCallID string

		// Payload is the execution-enriched JSON sent to the tool.
		Payload rawjson.Message

		// SessionID is the logical session identifier (for example, a chat conversation).
		SessionID string

		// Labels carries caller-defined run metadata dimensions used by runtime
		// policies and prompt scoping.
		Labels map[string]string

		// TurnID identifies the conversational turn that produced this tool call.
		TurnID string

		// ParentToolCallID is the identifier of the parent tool call when this invocation is nested.
		ParentToolCallID string
	}

	// AgentOperationActivityResult returns either the published input or the
	// owner's saved stop request. Both branches at once are invalid.
	AgentOperationActivityResult struct {
		Prepared *RunInput
		Stopped  *CancellationRequest
	}

	// AgentChildActivityInput carries the exact parent state needed to prepare
	// one child-agent run outside workflow code.
	AgentChildActivityInput struct {
		// Origin is the original issuing run and call, before execution is retargeted.
		Origin genregistry.ExecutionInvocation
		// Call is the validated agent-tool invocation that starts the child.
		Call ToolCall

		// HistoryEndID identifies the committed end record of the parent
		// transcript that the child-call validator must receive.
		HistoryEndID string

		// ParentRun identifies the run that issued Call.
		ParentRun run.Context
	}

	// AgentChildActivitySuccess contains the publication and control values
	// recorded in workflow history after child preparation succeeds.
	AgentChildActivitySuccess struct {
		// Metadata contains fixed provider facts retained with the published history.
		Metadata map[string]any
		// SeedEndID identifies the child's published initial history.
		SeedEndID string
		// Labels supplies the child configuration's execution labels.
		Labels map[string]string `json:",omitempty"` //nolint:tagliatelle // Activity history retains Go field names.
		// Policy supplies the child configuration's per-run tool and model policy.
		Policy *PolicyOverrides `json:",omitempty"` //nolint:tagliatelle // Activity history retains Go field names.
	}

	// AgentChildActivityOutput contains exactly one preparation result. Workflow
	// replay reuses a recorded success without rendering the prompt again.
	AgentChildActivityOutput struct {
		// Stopped preserves the owner-selected reason without invoking the provider.
		Stopped *CancellationRequest
		// Success contains the prepared messages and prompt versions.
		Success *AgentChildActivitySuccess

		// Failure is the canonical correction returned when the model-authored
		// tool payload cannot start a child.
		Failure *planner.ToolFailure
	}

	// ToolOutput is returned by tool executors after invoking the tool implementation.
	ToolOutput struct {
		// Blocks retains ordered text, media and resource descriptions for this
		// invocation, including when execution failed.
		Blocks content.Blocks

		// PendingExecution is an unfinished outcome, mutually exclusive with every final
		// result field. The workflow saves it before requesting host interaction.
		PendingExecution *PendingExecution
		// Payload is the tool result encoded as JSON. The runtime decodes it using the registered tool codec.
		Payload rawjson.Message

		// ServerData carries server-only data emitted alongside the tool result. It is
		// never forwarded to model providers, but it must cross workflow/activity
		// boundaries so in-process subscribers (persistence, metrics, UIs) can
		// consume it.
		//
		// Contract:
		//   - This is canonical JSON (typically a JSON array of server data items).
		//   - Tool implementations may return nil when no server data is present.
		ServerData rawjson.Message

		// Bounds carries canonical bounded-result metadata across workflow/activity
		// boundaries when the tool contract declares an out-of-band bounds channel.
		Bounds *agent.Bounds

		// Telemetry contains execution timing and provider usage metadata when available.
		Telemetry *telemetry.ToolTelemetry

		// Failure is the structured tool failure when execution did not produce a
		// result.
		Failure *planner.ToolFailure

		// OutcomeUnknown accompanies Failure when the registry executor has exact
		// evidence that a call's effect may or may not have occurred: a terminal
		// with code outcome_unknown (normally the registry's settlement), or the
		// executor could not establish whether the call was admitted or observe
		// its terminal. A one-shot registered operation's workflow uses it to
		// store a final failure that must not be retried. Activity
		// results decode strictly, so a worker that predates this field rejects it
		// when set: follow the documented worker-build routing rules.
		OutcomeUnknown bool `json:",omitempty"` //nolint:tagliatelle // Temporal payloads retain Go field names.

		// Clarification carries an optional user question emitted with this tool
		// result.
		//
		// Contract:
		//   - This survives the tool activity boundary so the workflow can end with
		//     a continuation request before the next planner call.
		//   - The runtime consumes it from the current batch only and does not
		//     persist it into cumulative planner ToolOutputs history.
		Clarification *ToolClarification
	}

	// ToolClarification requests free-form user input after a tool result and
	// before the runtime's next planner call.
	ToolClarification struct {
		// ID uniquely identifies this clarification request.
		ID string

		// Question is the operator-facing prompt to present.
		Question string
	}

	// ClarificationAnswer carries a typed answer for a suspended clarification request.
	ClarificationAnswer struct {
		// ID is the clarification await identifier.
		ID string

		// Answer is the free-form clarification text provided by the actor.
		Answer string

		// Labels carries optional metadata associated with the clarification answer.
		Labels map[string]string
	}

	// ConfirmationDecision carries a typed decision for a confirmation await.
	ConfirmationDecision struct {
		// ID is the confirmation await identifier.
		ID string

		// Approved is true when the operator approved the pending action.
		Approved bool

		// RequestedBy identifies the logical actor that provided the decision.
		RequestedBy string

		// Labels carries optional metadata associated with the decision.
		Labels map[string]string

		// Metadata carries arbitrary structured data for audit trails (for example, ticket IDs or justification codes).
		Metadata map[string]any
	}

	// ProvidedToolResult carries one externally supplied tool result into a
	// continuation workflow.
	//
	// Contract:
	// - This is a raw input envelope from an external actor (for example, a
	//   user-interface service), not the runtime's canonical `ToolEvent` representation.
	// - Result bytes must use the tool's generated result codec and remain
	//   canonical JSON, but server-only sidecars are never provided here; the
	//   runtime materializes them after decoding.
	ProvidedToolResult struct {
		// Blocks retains ordered text, media and resource descriptions for this
		// invocation, including when execution failed.
		Blocks content.Blocks

		// Name is the fully-qualified tool identifier that produced this result.
		Name tools.Ident

		// ToolCallID correlates the result with the original awaited tool call.
		ToolCallID string

		// Success is set exactly when external execution produced a result.
		Success *ProvidedToolSuccess

		// Failure is the externally observed failure when execution did not
		// produce a result. Exactly one of Success and Failure must be set.
		Failure *ProvidedToolFailure
	}

	// ProvidedToolSuccess carries a successful external result and its optional
	// bounded-result metadata.
	ProvidedToolSuccess struct {
		// Result contains canonical JSON for the tool's result contract. It must
		// be empty when the registered tool has no result contract. A tool with a
		// result contract must decode to one non-nil value.
		Result rawjson.Message

		// Bounds carries bounded-result metadata when the tool contract requires it.
		Bounds *agent.Bounds
	}

	// ProvidedToolFailure carries the failure facts owned by an external tool
	// executor. The runtime combines these facts with the awaited call and
	// registered tool metadata to construct a canonical planner.ToolFailure.
	ProvidedToolFailure struct {
		// Kind classifies why the external execution failed.
		Kind planner.FailureKind

		// Message describes the external execution failure.
		Message string

		// Action declares the legal next planner transition.
		Action planner.RecoveryAction

		// Issues contains generated field issues when the external boundary
		// rejected model-authored input.
		Issues []*tools.FieldIssue
	}

	// ToolResultsSet carries results for an external-tools or structured-question
	// input request.
	ToolResultsSet struct {
		// ID is the await identifier corresponding to the original AwaitExternalTools event.
		ID string

		// Results contains the tool results provided by an external system.
		//
		// Contract:
		// - This field crosses a workflow continuation boundary. It must be wire-safe and must
		//   not embed planner.ToolResult (which contains `any`) or the runtime-owned
		//   `ToolEvent` envelope.
		// - The runtime owns decoding, result materialization, canonicalization,
		//   and server-side sidecar attachment after the continuation is received.
		Results []*ProvidedToolResult
	}
)

const (
	// RunCancellationAccepted means the command stored this reason or matched
	// the reason stored by an exact retry.
	RunCancellationAccepted RunCancellationOutcome = "accepted"

	// RunCancellationConflict means the run already stores another reason.
	RunCancellationConflict RunCancellationOutcome = "conflict"

	// PendingInputKindClarification requires a Clarification response.
	PendingInputKindClarification PendingInputKind = "clarification"

	// PendingInputKindMCP requires host input for an unfinished MCP invocation.
	PendingInputKindMCP PendingInputKind = "mcp_input"

	// PendingInputKindConfirmation requires a Confirmation response.
	PendingInputKindConfirmation PendingInputKind = "confirmation"

	// PendingInputKindToolResults requires a ToolResults response.
	PendingInputKindToolResults PendingInputKind = "tool_results"

	// RunSuspensionVersion identifies the checkpoint emitted by this runtime.
	// Version 15 stores the cumulative disjoint billing counts. The runtime
	// rejects earlier versions before it can combine usage from different
	// accounting contracts.
	RunSuspensionVersion = "goa-ai.run-suspension.v15"

	// ModelResponseFingerprintVersionV1 identifies the first stable rejected
	// model-response fingerprint encoding stored in workflow payloads.
	ModelResponseFingerprintVersionV1 = responseevidence.VersionV1

	// ModelResponseFingerprintVersionV2 adds the provider-neutral output-limit
	// classification to the rejected model-response fingerprint.
	ModelResponseFingerprintVersionV2 = responseevidence.VersionV2
)

// TranscriptName returns the tool name recorded in the provider transcript.
func (c ToolCall) TranscriptName() tools.Ident {
	if c.ModelName != "" {
		return c.ModelName
	}
	return c.Name
}

// TranscriptPayload returns the tool payload recorded in the provider transcript.
func (c ToolCall) TranscriptPayload() rawjson.Message {
	if len(c.ModelPayload) > 0 {
		return c.ModelPayload
	}
	return c.Payload
}
