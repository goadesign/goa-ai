// Package hooks encodes runtime hook events into durable run-log records and
// decodes those records back into typed events for replay consumers. The codec
// preserves record identity, turn, and timestamp metadata while validating
// event-specific payload invariants at the storage boundary.
package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/internal/errorevidence"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/content"
	"goa.design/goa-ai/runtime/mcp"
)

type (
	// EncodeOptions supplies the durable metadata required to transport one hook
	// event through the runtime storage activity.
	EncodeOptions struct {
		TurnID      string
		EventKey    string
		TimestampMS int64
	}

	// runCompletedPayload is used to serialize RunCompletedEvent for transport.
	// It preserves the canonical terminal outcome so hook transport does not
	// infer failures or cancellations from raw error strings.
	runCompletedPayload struct {
		Status       string            `json:"status"`
		Phase        run.Phase         `json:"phase"`
		Failure      *run.Failure      `json:"failure,omitempty"`
		Cancellation *run.Cancellation `json:"cancellation,omitempty"`
		Labels       map[string]string `json:"labels,omitempty"`
	}

	// runStartedPayload is the complete payload stored for a RunStarted record.
	// Run identity remains in the surrounding run-log record.
	runStartedPayload struct {
		ParentRunID      string            `json:"parent_run_id,omitempty"`
		PredecessorRunID string            `json:"predecessor_run_id,omitempty"`
		Labels           map[string]string `json:"labels,omitempty"`
	}

	turnIDSetter interface {
		SetTurnID(string)
	}

	timestampSetter interface {
		SetTimestampMS(int64)
	}

	eventKeySetter interface {
		SetEventKey(string)
	}

	toolResultReceivedPayload struct {
		Blocks           content.Blocks           `json:"blocks,omitempty"`
		CallRunID        string                   `json:"call_run_id"`
		ToolCallID       string                   `json:"tool_call_id"`
		ParentToolCallID string                   `json:"parent_tool_call_id,omitempty"`
		ToolName         tools.Ident              `json:"tool_name"`
		ResultJSON       rawjson.Message          `json:"result_json,omitempty"`
		ResultBytes      int                      `json:"result_bytes,omitempty"`
		ServerData       rawjson.Message          `json:"server_data,omitempty"`
		ResultPreview    string                   `json:"result_preview,omitempty"`
		Bounds           *agent.Bounds            `json:"bounds,omitempty"`
		Duration         time.Duration            `json:"duration"`
		Telemetry        *telemetry.ToolTelemetry `json:"telemetry,omitempty"`
		Failure          *planner.ToolFailure     `json:"failure,omitempty"`
	}
)

// EncodeToRecordInput creates a durable runtime-record envelope from one hook
// event for serialization and transport to the storage activity. It rejects a
// serialized payload larger than 1,000,000 bytes; the complete activity call
// must also fit the workflow engine's separate aggregate allowance.
func EncodeToRecordInput(evt Event, opts EncodeOptions) (*runlog.ActivityInput, error) {
	if evt == nil {
		return nil, errors.New("encode hook record: event is nil")
	}
	subject := evt.Subject()
	if _, err := genrunidentity.EncodeRunSubject(&subject); err != nil {
		return nil, fmt.Errorf("encode hook record subject: %w", err)
	}

	explicitMetadata := opts.EventKey != ""
	eventKey := evt.EventKey()
	timestampMS := evt.Timestamp()
	if explicitMetadata {
		eventKey = opts.EventKey
		timestampMS = opts.TimestampMS
	} else if opts.TimestampMS != 0 {
		timestampMS = opts.TimestampMS
	}
	if eventKey == "" {
		return nil, errors.New("encode hook record: event key is required")
	}
	if !explicitMetadata && timestampMS == 0 {
		return nil, errors.New("encode hook record: timestamp is required")
	}
	turnID := opts.TurnID
	if turnID == "" {
		turnID = evt.TurnID()
	}
	payload, err := EncodeRecordPayload(evt)
	if err != nil {
		return nil, err
	}

	if len(payload) > workflowcodec.MaxRecordPayloadBytes {
		return nil, fmt.Errorf(
			"runtime: hook payload exceeds budget (%d > %d bytes, type=%s, run_id=%s)",
			len(payload),
			workflowcodec.MaxRecordPayloadBytes,
			evt.Type(),
			evt.RunID(),
		)
	}

	return &runlog.ActivityInput{
		Type:        evt.Type(),
		EventKey:    eventKey,
		RunID:       evt.RunID(),
		Subject:     subject,
		SessionID:   evt.SessionID(),
		TurnID:      turnID,
		TimestampMS: timestampMS,
		Payload:     payload,
	}, nil
}

// EncodeRecordPayload serializes the event fields stored in a run-log record.
// The caller supplies the record identity and timestamp separately. Storage
// uses this encoder to combine separately accepted facts without imposing the
// outbound workflow payload allowance on the complete stored event.
func EncodeRecordPayload(evt Event) (rawjson.Message, error) {
	if evt == nil {
		return nil, errors.New("encode hook payload: event is nil")
	}
	switch e := evt.(type) {
	case *ModelOutputRejectedEvent:
		if e.ReasonVersion != "" {
			if err := validateReasonFingerprint(e.ReasonSHA256, e.ReasonSize); err != nil {
				return nil, fmt.Errorf("encode model rejection fingerprint: %w", err)
			}
		}
		if err := errorevidence.ValidateReason(e.ReasonVersion, e.Reason, e.ReasonOmitted, e.ReasonSHA256, e.ReasonSize); err != nil {
			return nil, fmt.Errorf("encode model rejection reason: %w", err)
		}
	case *PlannerOutputRejectedEvent:
		if e.ReasonVersion != "" {
			if err := validateReasonFingerprint(e.ReasonSHA256, e.ReasonSize); err != nil {
				return nil, fmt.Errorf("encode planner rejection fingerprint: %w", err)
			}
		}
		if err := errorevidence.ValidateReason(e.ReasonVersion, e.Reason, e.ReasonOmitted, e.ReasonSHA256, e.ReasonSize); err != nil {
			return nil, fmt.Errorf("encode planner rejection reason: %w", err)
		}
	}
	var payload rawjson.Message
	switch e := evt.(type) {
	case *RunStartedEvent:
		p := runStartedPayload{
			ParentRunID:      e.ParentRunID,
			PredecessorRunID: e.PredecessorRunID,
			Labels:           e.Labels,
		}
		b, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("marshal run started payload: %w", err)
		}
		payload = rawjson.Message(b)
	case *RunCompletedEvent:
		p := runCompletedPayload{
			Status:       e.Status,
			Phase:        e.Phase,
			Failure:      e.Failure,
			Cancellation: e.Cancellation,
			Labels:       e.Labels,
		}
		b, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("marshal run completed payload: %w", err)
		}
		payload = rawjson.Message(b)
	case *ToolResultReceivedEvent:
		if e.Failure != nil && len(e.ResultJSON) > 0 {
			return nil, errors.New("encode tool result payload: failure and result JSON are both set")
		}
		p := toolResultReceivedPayload{
			CallRunID:        e.CallRunID,
			ToolCallID:       e.ToolCallID,
			ParentToolCallID: e.ParentToolCallID,
			ToolName:         e.ToolName,
			ResultJSON:       e.ResultJSON,
			ResultBytes:      e.ResultBytes,
			ServerData:       e.ServerData,
			Blocks:           e.Blocks,
			ResultPreview:    e.ResultPreview,
			Bounds:           e.Bounds,
			Duration:         e.Duration,
			Telemetry:        e.Telemetry,
			Failure:          e.Failure,
		}
		b, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("marshal tool result payload: %w", err)
		}
		payload = rawjson.Message(b)
	default:
		b, err := json.Marshal(evt)
		if err != nil {
			return nil, fmt.Errorf("marshal hook event payload %q: %w", evt.Type(), err)
		}
		payload = rawjson.Message(b)
	}
	return payload, nil
}

// DecodeFromRecordInput reconstructs a hooks.Event from the serialized runtime
// record envelope.
func DecodeFromRecordInput(input *runlog.ActivityInput) (Event, error) {
	if input == nil {
		return nil, errors.New("decode hook record: input is nil")
	}
	if _, err := genrunidentity.EncodeRunSubject(&input.Subject); err != nil {
		return nil, fmt.Errorf("decode hook record subject: %w", err)
	}
	var agentID agent.Ident
	switch input.Type {
	case PromptRendered, PolicyDecision, Usage, ModelOutputRejected, PlannerOutputRejected,
		PlannerNote, ThinkingBlock, AssistantMessage, AssistantTurnCommitted, MemoryAppended:
		executor, ok := input.Subject.Executor.AsAgent()
		if !ok {
			return nil, fmt.Errorf("decode %s: event requires an Agent subject", input.Type)
		}
		agentID = agent.Ident(executor)
	}
	var evt Event
	switch input.Type {
	case RunStarted:
		p, err := decodeRecordPayload[runStartedPayload](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", RunStarted, err)
		}
		evt = NewRunStartedEvent(
			input.RunID,
			input.Subject,
			input.SessionID,
			p.ParentRunID,
			p.PredecessorRunID,
			p.Labels,
		)

	case RunPhaseChanged:
		var p RunPhaseChangedEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", RunPhaseChanged, err)
		}
		evt = NewRunPhaseChangedEvent(input.RunID, input.Subject, input.SessionID, p.Phase)

	case PromptRendered:
		var p PromptRenderedEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", PromptRendered, err)
		}
		evt = NewPromptRenderedEvent(input.RunID, agentID, input.SessionID, p.PromptID, p.Version, p.Scope)

	case RunSuspended:
		p, err := decodeRecordPayload[RunSuspendedEvent](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", RunSuspended, err)
		}
		evt = NewRunSuspendedEvent(input.RunID, input.Subject, input.SessionID, p.SuspensionID, p.Version, p.PendingCount, p.RequiredTools)

	case RunCompleted:
		p, err := decodeRecordPayload[runCompletedPayload](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", RunCompleted, err)
		}
		rc, err := newRunCompletedEventFromPayload(
			input.RunID,
			input.Subject,
			input.SessionID,
			p.Status,
			p.Phase,
			p.Labels,
			p.Failure,
			p.Cancellation,
		)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", RunCompleted, err)
		}
		evt = rc

	case ChildRunLinked:
		p, err := decodeRecordPayload[ChildRunLinkedEvent](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ChildRunLinked, err)
		}
		evt = NewChildRunLinkedEvent(
			input.RunID,
			input.Subject,
			input.SessionID,
			p.ToolName,
			p.ToolCallID,
			p.ChildRunID,
			p.ChildAgentID,
		)

	case AwaitClarification:
		var p AwaitClarificationEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AwaitClarification, err)
		}
		evt = NewAwaitClarificationEvent(input.RunID, input.Subject, input.SessionID, p.ID, p.Question, p.MissingFields, p.RestrictToTool, p.ExampleJSON)

	case AwaitQuestions:
		var p AwaitQuestionsEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AwaitQuestions, err)
		}
		evt = NewAwaitQuestionsEvent(
			input.RunID,
			input.Subject,
			input.SessionID,
			p.ID,
			p.ToolName,
			p.ToolCallID,
			p.Payload,
			p.Title,
			p.Questions,
		)

	case AwaitMCPInput:
		var p AwaitMCPInputEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AwaitMCPInput, err)
		}
		if p.Input.ToolName == "" || p.Input.ToolCallID == "" {
			return nil, fmt.Errorf("decode %s: missing tool identity", AwaitMCPInput)
		}
		requests := &mcp.InputRequired{Requests: p.Input.Requests}
		if len(p.Input.Requests) > 0 {
			if err := requests.Validate(mcp.InputSupport{Form: true, URL: true}); err != nil {
				return nil, fmt.Errorf("decode %s input requests: %w", AwaitMCPInput, err)
			}
		}
		evt = NewAwaitMCPInputEvent(input.RunID, input.Subject, input.SessionID, p.Input)

	case AwaitConfirmation:
		var p AwaitConfirmationEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AwaitConfirmation, err)
		}
		evt = NewAwaitConfirmationEvent(input.RunID, input.Subject, input.SessionID, p.ID, p.Title, p.Prompt, p.ToolName, p.ToolCallID, p.Payload)

	case AwaitExternalTools:
		var p AwaitExternalToolsEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AwaitExternalTools, err)
		}
		evt = NewAwaitExternalToolsEvent(input.RunID, input.Subject, input.SessionID, p.ID, p.Items)

	case ToolAuthorization:
		var p ToolAuthorizationEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ToolAuthorization, err)
		}
		evt = NewToolAuthorizationEvent(input.RunID, input.Subject, input.SessionID, p.ToolName, p.ToolCallID, p.Approved, p.Summary, p.ApprovedBy)

	case AssistantMessage:
		var p AssistantMessageEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", AssistantMessage, err)
		}
		evt = NewAssistantMessageEvent(input.RunID, agentID, input.SessionID, p.Message, p.Structured)

	case PlannerNote:
		var p PlannerNoteEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", PlannerNote, err)
		}
		evt = NewPlannerNoteEvent(input.RunID, agentID, input.SessionID, p.Note, p.Labels)

	case ThinkingBlock:
		var p ThinkingBlockEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ThinkingBlock, err)
		}
		evt = NewThinkingBlockEvent(
			input.RunID,
			agentID,
			input.SessionID,
			p.Text,
			p.Signature,
			p.Redacted,
			p.ContentIndex,
			p.Final,
		)

	case ToolCallScheduled:
		var p ToolCallScheduledEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ToolCallScheduled, err)
		}
		scheduled := NewToolCallScheduledEvent(input.RunID, input.Subject, input.SessionID, p.ToolName, p.ToolCallID, p.Payload, p.Queue, p.ParentToolCallID, p.ExpectedChildrenTotal)
		scheduled.ModelToolCallID = p.ModelToolCallID
		scheduled.DisplayHint = p.DisplayHint
		scheduled.Registry = p.Registry
		scheduled.ContinuationRootToolCallID = p.ContinuationRootToolCallID
		evt = scheduled

	case ToolCallUpdated:
		var p ToolCallUpdatedEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ToolCallUpdated, err)
		}
		evt = NewToolCallUpdatedEvent(input.RunID, input.Subject, input.SessionID, p.ToolCallID, p.ExpectedChildrenTotal)

	case ToolResultReceived:
		var p toolResultReceivedPayload
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ToolResultReceived, err)
		}
		result := NewToolResultReceivedEvent(
			input.RunID,
			input.Subject,
			input.SessionID,
			p.CallRunID,
			p.ToolName,
			p.ToolCallID,
			p.ParentToolCallID,
			p.ResultJSON,
			p.ServerData,
			p.Blocks, p.ResultPreview,
			p.Bounds,
			p.Duration,
			p.Telemetry,
			p.Failure,
		)
		// Preserve the saved count so replay can detect a record whose JSON bytes
		// were changed without updating its integrity metadata.
		result.ResultBytes = p.ResultBytes
		evt = result

	case PolicyDecision:
		var p PolicyDecisionEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", PolicyDecision, err)
		}
		evt = NewPolicyDecisionEvent(input.RunID, agentID, input.SessionID, p.AllowedTools, p.Caps, p.Labels, p.Metadata)

	case MemoryAppended:
		var p MemoryAppendedEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", MemoryAppended, err)
		}
		evt = NewMemoryAppendedEvent(input.RunID, agentID, input.SessionID, p.EventCount)

	case Usage:
		var p UsageEvent
		if err := json.Unmarshal(input.Payload, &p); err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", Usage, err)
		}
		evt = NewUsageEvent(input.RunID, agentID, input.SessionID, p.TokenUsage)

	case ModelOutputRejected:
		p, err := decodeRecordPayload[ModelOutputRejectedEvent](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ModelOutputRejected, err)
		}
		if err := errorevidence.ValidateReason(p.ReasonVersion, p.Reason, p.ReasonOmitted, p.ReasonSHA256, p.ReasonSize); err != nil {
			return nil, fmt.Errorf("decode model rejection reason: %w", err)
		}
		rejected, err := NewModelOutputRejectedEvent(
			input.RunID,
			agentID,
			input.SessionID,
			p.ReasonSHA256,
			p.ReasonSize,
			p.OutputValidationKind,
			p.ModelResponsePresent,
			p.ModelResponseFingerprintVersion,
			p.ModelResponseSHA256,
			p.ModelResponseSize,
		)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", ModelOutputRejected, err)
		}
		rejected.ReasonVersion, rejected.Reason, rejected.ReasonOmitted = p.ReasonVersion, p.Reason, p.ReasonOmitted
		evt = rejected

	case PlannerOutputRejected:
		p, err := decodeRecordPayload[PlannerOutputRejectedEvent](input.Payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", PlannerOutputRejected, err)
		}
		if err := errorevidence.ValidateReason(p.ReasonVersion, p.Reason, p.ReasonOmitted, p.ReasonSHA256, p.ReasonSize); err != nil {
			return nil, fmt.Errorf("decode planner rejection reason: %w", err)
		}
		rejected, err := NewPlannerOutputRejectedEvent(
			input.RunID,
			agentID,
			input.SessionID,
			p.ReasonSHA256,
			p.ReasonSize,
		)
		if err != nil {
			return nil, fmt.Errorf("decode %s payload: %w", PlannerOutputRejected, err)
		}
		rejected.ReasonVersion, rejected.Reason, rejected.ReasonOmitted = p.ReasonVersion, p.Reason, p.ReasonOmitted
		evt = rejected

	default:
		return nil, fmt.Errorf("unsupported hook event type %q", input.Type)
	}

	if input.TurnID != "" {
		stampTurnID(evt, input.TurnID)
	}
	stampTimestamp(evt, input.TimestampMS)
	stampEventKey(evt, input.EventKey)
	return evt, nil
}

// DecodeRunlogEvent reconstructs a hook event from one durable run-log event.
// It preserves the event key, run and session identity, turn, and original
// timestamp that downstream replay consumers observe.
func DecodeRunlogEvent(event *runlog.Event) (Event, error) {
	if event == nil {
		return nil, errors.New("decode runlog hook event: event is nil")
	}
	decoded, err := DecodeFromRecordInput(&runlog.ActivityInput{
		Type:        event.Type,
		EventKey:    event.EventKey,
		RunID:       event.RunID,
		Subject:     event.Subject,
		SessionID:   event.SessionID,
		TurnID:      event.TurnID,
		TimestampMS: event.Timestamp.UnixMilli(),
		Payload:     event.Payload,
	})
	if err != nil {
		return nil, fmt.Errorf("decode runlog hook event %q: %w", event.ID, err)
	}
	return decoded, nil
}

// decodeRecordPayload requires one non-null UTF-8 JSON object that matches the
// durable record shape. It rejects invalid UTF-8 before JSON decoding can replace
// bytes with different text, and rejects unknown fields and trailing values.
func decodeRecordPayload[T any](data []byte) (T, error) {
	var zero T
	if !utf8.Valid(data) {
		return zero, errors.New("record payload contains invalid UTF-8")
	}
	var payload *T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return zero, err
	}
	if payload == nil {
		return zero, errors.New("record payload must not be null")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return zero, errors.New("multiple JSON values")
		}
		return zero, err
	}
	return *payload, nil
}

func stampTurnID(evt Event, turnID string) {
	evt.(turnIDSetter).SetTurnID(turnID)
}

func stampTimestamp(evt Event, timestampMS int64) {
	evt.(timestampSetter).SetTimestampMS(timestampMS)
}

func stampEventKey(evt Event, eventKey string) {
	evt.(eventKeySetter).SetEventKey(eventKey)
}
