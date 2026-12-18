// Package lifecycle validates the typed records attached to storage lifecycle
// commands.
//
// Workflow code creates these records with the hooks codec. Host storage
// implementations call this package before changing run state so the stored
// state and durable event describe the same run, outcome, labels, and reason.
package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	genrunoutput "goa.design/goa-ai/registry/gen/runoutput"
	agent "goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/storage"
)

type (
	cancellationPayload struct {
		Reason string `json:"reason"`
	}
)

// ValidateOrdinaryRunRecord rejects records that belong to a lifecycle
// operation. Those operations must store the record and matching run state
// together so history can never disagree with the run.
func ValidateOrdinaryRunRecord(record *runlog.Event) error {
	if err := storage.ValidateRunRecord(record); err != nil {
		return err
	}
	switch record.Type {
	case hooks.RunStarted,
		hooks.ChildRunLinked,
		storage.CancellationRecordType,
		hooks.RunSuspended,
		hooks.RunCompleted:
		return fmt.Errorf("record type %q requires a lifecycle operation", record.Type)
	default:
		return nil
	}
}

// ValidateRootRunStart checks that the root start record describes the
// immutable identity accepted by the engine.
func ValidateRootRunStart(command storage.RootRunStart) error {
	if command.RequestDigest == ([32]byte{}) {
		return errors.New("accepted request digest is required")
	}
	if err := session.ValidateRunStart(command.Run, false); err != nil {
		return err
	}
	if err := validateRunStartedRecord(command.Started, command.Run); err != nil {
		return fmt.Errorf("started record: %w", err)
	}
	return nil
}

// ValidateChildRunStart checks that the parent link and child start
// record describe the same child identity.
func ValidateChildRunStart(command storage.ChildRunStart) error {
	if command.RequestDigest == ([32]byte{}) {
		return errors.New("accepted request digest is required")
	}
	if err := session.ValidateRunStart(command.Run, true); err != nil {
		return err
	}
	if err := validateChildLinkRecord(command.ParentLinked, command.Run); err != nil {
		return fmt.Errorf("parent link record: %w", err)
	}
	if err := validateRunStartedRecord(command.Started, command.Run); err != nil {
		return fmt.Errorf("started record: %w", err)
	}
	return nil
}

// ValidateOneShotRunStart checks that a sessionless run and its first record
// carry the same immutable identity.
func ValidateOneShotRunStart(command storage.OneShotRunStart) error {
	if command.RequestDigest == ([32]byte{}) {
		return errors.New("accepted request digest is required")
	}
	return validateSessionlessRootStart(command.Run, command.Started)
}

// ValidateSynchronousRunStart checks the immutable sessionless identity and
// complete first record. A callback has no engine-accepted request digest.
func ValidateSynchronousRunStart(command storage.SynchronousRunStart) error {
	if command.Run.PredecessorRunID != "" {
		return errors.New("synchronous run cannot continue a predecessor")
	}
	return validateSessionlessRootStart(command.Run, command.Started)
}

// ValidateOneShotChildRunStart checks that a sessionless child and both
// relationship records carry the same immutable identity.
func ValidateOneShotChildRunStart(command storage.OneShotChildRunStart) error {
	if command.RequestDigest == ([32]byte{}) {
		return errors.New("accepted request digest is required")
	}
	if err := validateOneShotStart(command.Run, true); err != nil {
		return err
	}
	if err := validateChildLinkRecord(command.ParentLinked, command.Run); err != nil {
		return fmt.Errorf("parent link record: %w", err)
	}
	if err := validateRunStartedRecord(command.Started, command.Run); err != nil {
		return fmt.Errorf("started record: %w", err)
	}
	if command.ParentLinked.EventKey == command.Started.EventKey {
		return errors.New("parent link and started records require different event keys")
	}
	return nil
}

// ValidateRunCancellation checks that the record stores the reason supplied by
// the cancellation command and belongs to the stored run.
func ValidateRunCancellation(command storage.RunCancellation, meta session.RunMeta) error {
	if command.RunID == "" || command.Reason == "" {
		return errors.New("run cancellation requires run id and reason")
	}
	if command.RunID != meta.RunID {
		return errors.New("cancellation command does not match stored run")
	}
	if err := validateRecordOwner(command.Record, meta.RunID, meta.Subject, meta.SessionID); err != nil {
		return fmt.Errorf("cancellation record: %w", err)
	}
	if command.Record.Type != storage.CancellationRecordType {
		return fmt.Errorf("cancellation record has type %q, want %q", command.Record.Type, storage.CancellationRecordType)
	}
	var payload cancellationPayload
	if err := json.Unmarshal(command.Record.Payload, &payload); err != nil {
		return fmt.Errorf("decode cancellation record: %w", err)
	}
	if payload.Reason != command.Reason {
		return errors.New("cancellation record reason does not match command")
	}
	return nil
}

// ValidateRunSuspension checks that the terminal suspension record names the
// checkpoint stored by the same command and belongs to the stored run.
func ValidateRunSuspension(command storage.RunSuspension, meta session.RunMeta) error {
	if command.RunID == "" || command.Suspension.ID == "" || len(command.Suspension.Data) == 0 {
		return errors.New("run suspension requires run id, suspension id, and data")
	}
	if command.RunID != meta.RunID {
		return errors.New("suspension command does not match stored run")
	}
	if meta.StartOutcome == session.RunStartStop {
		return errors.New("stopped start cannot suspend instead of settling cancellation")
	}
	event, err := decodeHookRecord(command.Record, hooks.RunSuspended)
	if err != nil {
		return fmt.Errorf("suspension record: %w", err)
	}
	if err := validateEventOwner(event, meta.RunID, meta.Subject, meta.SessionID); err != nil {
		return fmt.Errorf("suspension record: %w", err)
	}
	suspended := event.(*hooks.RunSuspendedEvent)
	if suspended.SuspensionID != command.Suspension.ID {
		return errors.New("suspension record does not match checkpoint")
	}
	return nil
}

// ValidateRunTerminal checks that a final record carries the requested state,
// the run's immutable labels, and the stored cancellation reason when present.
func ValidateRunTerminal(command storage.RunTerminal, meta session.RunMeta) error {
	_, err := validateRunTerminal(command, meta)
	return err
}

// ValidateNextTurnSource checks that a stored run can supply the history of a
// later ordinary turn in its session. Stores call it with the run's stored
// state and terminal record before they capture the history prefix that ends
// at that record. It accepts only a run that completed or failed, applies the
// same checks as ValidateRunTerminal to its terminal record, and accepts a
// failure only when that record reports a timeout. Running, suspended,
// canceled, and other failed runs do not qualify.
//
// Eligibility does not prove that the prefix can be continued. The runtime
// validates the complete transcript before it publishes the next turn, and the
// caller chooses which eligible run to continue.
func ValidateNextTurnSource(meta session.RunMeta, terminal *runlog.Event) error {
	if meta.Status != session.RunStatusCompleted && meta.Status != session.RunStatusFailed {
		return fmt.Errorf("history source %q has status %q, want completed or a timeout failure", meta.RunID, meta.Status)
	}
	completed, err := validateRunTerminal(storage.RunTerminal{RunID: meta.RunID, Status: meta.Status, Record: terminal}, meta)
	if err != nil {
		return fmt.Errorf("history source %q: %w", meta.RunID, err)
	}
	if meta.Status == session.RunStatusCompleted {
		return nil
	}
	if completed.Failure == nil || completed.Failure.Kind != hooks.ErrorKindTimeout {
		return fmt.Errorf("history source %q terminal record does not report a timeout failure", meta.RunID)
	}
	return nil
}

// ValidateStoredRunStart checks a saved run-started event against the run data
// returned by the store. The predecessor remains in the event because run
// metadata does not keep a second copy of continuation history.
func ValidateStoredRunStart(record *runlog.Event, meta session.RunMeta) error {
	event, err := decodeHookRecord(record, hooks.RunStarted)
	if err != nil {
		return err
	}
	started := event.(*hooks.RunStartedEvent)
	start := session.RunStart{
		Subject:          meta.Subject,
		RunID:            meta.RunID,
		SessionID:        meta.SessionID,
		ParentRunID:      meta.ParentRunID,
		PredecessorRunID: started.PredecessorRunID,
		StartedAt:        meta.StartedAt,
		Labels:           meta.Labels,
	}
	if start.SessionID == "" {
		if err := validateOneShotStart(start, meta.ParentRunID != ""); err != nil {
			return err
		}
	} else if err := session.ValidateRunStart(start, meta.ParentRunID != ""); err != nil {
		return err
	}
	return validateRunStartedEvent(record, event, start)
}

// ValidateStoredChildLink checks a saved parent event against the parent and
// child run data returned by the store.
func ValidateStoredChildLink(record *runlog.Event, parent, child session.RunMeta) error {
	if parent.RunID != child.ParentRunID {
		return errors.New("stored parent run does not match child parent id")
	}
	if parent.SessionID != child.SessionID {
		return errors.New("stored parent and child belong to different sessions")
	}
	event, err := decodeHookRecord(record, hooks.ChildRunLinked)
	if err != nil {
		return err
	}
	if err := validateChildLinkEvent(event, session.RunStart{
		Subject:     child.Subject,
		RunID:       child.RunID,
		SessionID:   child.SessionID,
		ParentRunID: child.ParentRunID,
	}); err != nil {
		return err
	}
	if !reflect.DeepEqual(event.Subject(), parent.Subject) {
		return errors.New("parent subject does not match stored run")
	}
	return nil
}

// ValidateChildContinuationLinks requires the successor to continue the exact
// call selected by the predecessor's historical parent link. Each store also
// validates both links against their own parent and child identities.
func ValidateChildContinuationLinks(previous, current *runlog.Event) error {
	previousEvent, err := decodeHookRecord(previous, hooks.ChildRunLinked)
	if err != nil {
		return err
	}
	currentEvent, err := decodeHookRecord(current, hooks.ChildRunLinked)
	if err != nil {
		return err
	}
	old := previousEvent.(*hooks.ChildRunLinkedEvent)
	next := currentEvent.(*hooks.ChildRunLinkedEvent)
	if old.ToolCallID != next.ToolCallID || old.ToolName != next.ToolName ||
		!reflect.DeepEqual(old.Subject(), next.Subject()) || old.SessionID() != next.SessionID() ||
		old.ChildAgentID != next.ChildAgentID {
		return errors.New("child continuation does not match predecessor parent tool call")
	}
	return nil
}

// validateRunStartedRecord decodes one run-started hook and compares every
// immutable fact supplied when the run was created.
func validateRunStartedRecord(record *runlog.Event, start session.RunStart) error {
	if record != nil && record.EventKey == cancellationEventKey {
		return errors.New("started record uses the reserved cancellation event key")
	}
	event, err := decodeHookRecord(record, hooks.RunStarted)
	if err != nil {
		return err
	}
	return validateRunStartedEvent(record, event, start)
}

// validateRunStartedEvent compares a decoded event with the run start that the
// same storage operation writes.
func validateRunStartedEvent(record *runlog.Event, event hooks.Event, start session.RunStart) error {
	if err := validateEventOwner(event, start.RunID, start.Subject, start.SessionID); err != nil {
		return err
	}
	started := event.(*hooks.RunStartedEvent)
	if !record.Timestamp.Equal(start.StartedAt) {
		return errors.New("timestamp does not match run start")
	}
	if started.ParentRunID != start.ParentRunID {
		return errors.New("parent run id does not match run")
	}
	if started.PredecessorRunID != start.PredecessorRunID {
		return errors.New("predecessor run id does not match run")
	}
	if !maps.Equal(started.Labels, start.Labels) {
		return errors.New("labels do not match run")
	}
	return nil
}

// validateChildLinkRecord checks the child identity stored on its parent run.
func validateChildLinkRecord(record *runlog.Event, start session.RunStart) error {
	event, err := decodeHookRecord(record, hooks.ChildRunLinked)
	if err != nil {
		return err
	}
	return validateChildLinkEvent(event, start)
}

// validateChildLinkEvent checks the parent call and child identity stored in a
// decoded child-link event.
func validateChildLinkEvent(event hooks.Event, start session.RunStart) error {
	linked := event.(*hooks.ChildRunLinkedEvent)
	if linked.RunID() != start.ParentRunID || linked.SessionID() != start.SessionID {
		return errors.New("parent identity does not match child run")
	}
	childAgent, ok := start.Subject.Executor.AsAgent()
	if !ok || linked.ChildRunID != start.RunID || linked.ChildAgentID != agent.Ident(childAgent) {
		return errors.New("child identity does not match run")
	}
	if linked.ToolName == "" || linked.ToolCallID == "" {
		return errors.New("parent tool name and call id are required")
	}
	return nil
}

// decodeHookRecord validates the common envelope before asking the hooks codec
// to validate and materialize the expected event type.
func decodeHookRecord(record *runlog.Event, expected hooks.EventType) (hooks.Event, error) {
	if err := storage.ValidateRunRecord(record); err != nil {
		return nil, err
	}
	if record.Type != expected {
		return nil, fmt.Errorf("record has type %q, want %q", record.Type, expected)
	}
	event, err := hooks.DecodeFromRecordInput(&runlog.ActivityInput{
		Type:        record.Type,
		EventKey:    record.EventKey,
		RunID:       record.RunID,
		Subject:     record.Subject,
		SessionID:   record.SessionID,
		TurnID:      record.TurnID,
		TimestampMS: record.Timestamp.UnixMilli(),
		Payload:     record.Payload,
	})
	if err != nil {
		return nil, err
	}
	return event, nil
}

// validateRecordOwner compares a non-hook record with stored run ownership.
func validateRecordOwner(record *runlog.Event, runID string, subject genrunidentity.RunSubject, sessionID string) error {
	if err := storage.ValidateRunRecord(record); err != nil {
		return err
	}
	if record.RunID != runID || !reflect.DeepEqual(record.Subject, subject) || record.SessionID != sessionID {
		return storage.ErrRunRecordOwnerMismatch
	}
	return nil
}

// validateEventOwner compares the typed hook envelope with stored run
// ownership.
func validateEventOwner(event hooks.Event, runID string, subject genrunidentity.RunSubject, sessionID string) error {
	if event.RunID() != runID || !reflect.DeepEqual(event.Subject(), subject) || event.SessionID() != sessionID {
		return storage.ErrRunRecordOwnerMismatch
	}
	return nil
}

// validateRunTerminal owns the terminal-record checks shared by terminal writes
// and next-turn source reads, and returns the decoded completion so a caller can
// apply its own outcome rule without decoding the record again.
func validateRunTerminal(command storage.RunTerminal, meta session.RunMeta) (*hooks.RunCompletedEvent, error) {
	if command.OperationResult != nil {
		if _, err := genrunoutput.EncodeOperationResult(command.OperationResult); err != nil {
			return nil, fmt.Errorf("terminal operation result: %w", err)
		}
	}
	if command.RunID == "" || !session.IsTerminalRunStatus(command.Status) || command.Status == session.RunStatusSuspended {
		return nil, errors.New("run terminal requires completed, failed, or canceled status")
	}
	if command.RunID != meta.RunID {
		return nil, errors.New("terminal command does not match stored run")
	}
	if meta.StartOutcome == session.RunStartStop && command.Status == session.RunStatusCompleted {
		return nil, errors.New("stopped start cannot complete successfully")
	}
	event, err := decodeHookRecord(command.Record, hooks.RunCompleted)
	if err != nil {
		return nil, fmt.Errorf("terminal record: %w", err)
	}
	if err := validateEventOwner(event, meta.RunID, meta.Subject, meta.SessionID); err != nil {
		return nil, fmt.Errorf("terminal record: %w", err)
	}
	completed := event.(*hooks.RunCompletedEvent)
	expectedStatus, expectedPhase := terminalState(completed.Status)
	if expectedStatus == "" || expectedStatus != command.Status || completed.Phase != expectedPhase {
		return nil, errors.New("terminal record outcome does not match command")
	}
	if !maps.Equal(completed.Labels, meta.Labels) {
		return nil, errors.New("terminal record labels do not match run")
	}
	if command.Status == session.RunStatusCanceled {
		expectedReason := meta.CancellationReason
		if expectedReason == "" {
			expectedReason = run.CancellationReasonEngineCanceled
		}
		if completed.Cancellation.Reason != expectedReason {
			return nil, errors.New("terminal record cancellation reason does not match run")
		}
	}
	return completed, nil
}

// terminalState maps a valid hook outcome onto its storage state and phase.
func terminalState(status string) (session.RunStatus, run.Phase) {
	switch status {
	case "success":
		return session.RunStatusCompleted, run.PhaseCompleted
	case "failed":
		return session.RunStatusFailed, run.PhaseFailed
	case "canceled":
		return session.RunStatusCanceled, run.PhaseCanceled
	default:
		return "", ""
	}
}

// validateSessionlessRootStart owns the identity and record rules shared by
// synchronous callbacks and engine-owned sessionless root workflows.
func validateSessionlessRootStart(start session.RunStart, record *runlog.Event) error {
	if err := validateOneShotStart(start, false); err != nil {
		return err
	}
	if err := validateRunStartedRecord(record, start); err != nil {
		return fmt.Errorf("started record: %w", err)
	}
	return nil
}

// validateOneShotStart checks the immutable fields shared by sessionless
// commands and by saved sessionless start records.
func validateOneShotStart(start session.RunStart, child bool) error {
	if _, err := genrunidentity.EncodeRunSubject(&start.Subject); err != nil {
		return fmt.Errorf("run subject: %w", err)
	}
	if _, ok := start.Subject.Executor.AsAgent(); child && !ok {
		return session.ErrChildAgentIDRequired
	}
	switch {
	case start.RunID == "":
		return errors.New("run id is required")
	case start.SessionID != "":
		return errors.New("one-shot run cannot have session id")
	case child && start.ParentRunID == "":
		return session.ErrParentRunIDRequired
	case !child && start.ParentRunID != "":
		return errors.New("one-shot run cannot have parent run id")
	case start.PredecessorRunID == start.RunID:
		return errors.New("one-shot continuation cannot name itself")
	case start.StartedAt.IsZero():
		return errors.New("started_at is required")
	case !start.StartedAt.Equal(start.StartedAt.Truncate(time.Millisecond)):
		return errors.New("started_at must use millisecond precision")
	default:
		return nil
	}
}
