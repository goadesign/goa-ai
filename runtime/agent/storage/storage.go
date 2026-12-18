// Package storage defines the durable state changes used by agent workflows.
//
// A Store owns run metadata, continuation checkpoints, and ordered run records.
// Each lifecycle method writes the state change and its records together. Host
// applications own session creation, ending, and permanent deletion outside
// this worker-facing contract.
package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	genrunoutput "goa.design/goa-ai/registry/gen/runoutput"
	genrunterminal "goa.design/goa-ai/registry/gen/runterminal"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/session"
)

type (
	// ContractError reports a command that cannot succeed because it conflicts
	// with stored state or violates the Store contract. Activity runners must not
	// retry it. Cause remains available through errors.Is and errors.As.
	ContractError struct {
		cause error
	}

	// Store persists the complete runtime history needed by agent workflows.
	// Mutation methods return ContractError when retrying the same command cannot
	// change the result. Implementations use lifecycle.ValidateOrdinaryRunRecord
	// for ordinary appends and the other storage/lifecycle validators for
	// lifecycle changes.
	// Every start result includes the current RunStatus observed in that same
	// atomic operation. Exact retries preserve the original decision and
	// record IDs, even when the run has since closed.
	// The four engine starts atomically bind RequestDigest to the first actual
	// start. A matching closed request selects its original validated records
	// despite a newly proposed time. Running starts still require exact time and
	// record equality. Missing proof is an error, never permission to restart.
	// StartSynchronousRun has separate lifetime identity and requires the exact
	// original command at every retry; it cannot recover a new execution.
	//
	// StartRootRun and StartChildRun accept a continuation when
	// Run.PredecessorRunID is set. Before either method writes the successor run,
	// its RunStarted record, or a child parent link, the predecessor must exist,
	// be suspended, and have the same session ID, execution subject, and root or child
	// topology as the successor. Child continuations preserve the exact parent
	// tool call, tool name and parent agent from the predecessor's stored link.
	// The execution parent may change only after the runtime has proved the
	// first pending child in that parent's accepted continuation checkpoint.
	// The first valid start also sets the predecessor's ContinuedSuspension
	// resolution in the same atomic write. Relinquishment also permanently excludes a successor.
	// A different successor is rejected with ErrRunConflict
	// before any run or record is written. Exact retries keep the chosen ID.
	// A fresh child still requires its execution parent to be running; exact
	// closed-start retries select the original records. A failed check writes
	// nothing. RunStarted stores the
	// predecessor run ID; implementations must not copy it into RunMeta or guess
	// it from record order or timestamps.
	// Temporary database and network failures remain unwrapped.
	Store interface {
		// RecordUnstartedExecutionTerminal stores an accepted execution's failure
		// before its first Run record. A concurrent start or earlier terminal
		// outcome remains authoritative and is returned to the caller. A
		// submission rejection is stored only while no preparation, seed or Run
		// claimed the destination; a claimed destination returns ErrRunConflict.
		// This does not resolve a predecessor's suspension: only an actual Run
		// start transfers saved work to a continued run.
		RecordUnstartedExecutionTerminal(context.Context, genrunterminal.UnstartedExecutionTerminal) (genrunterminal.UnstartedExecutionTerminalResult, error)
		// BeginRunPreparationOperation binds the original invocation before provider
		// resolution. Another command or origin cannot reuse the destination Run.
		BeginRunPreparationOperation(context.Context, RunPreparationBegin) (genrunterminal.PreparationDecision, error)
		// BeginRunSeed freezes one destination's owner and exact source. It does
		// not create a run. Exact retries return the same declaration and source.
		BeginRunSeed(context.Context, SeedDeclaration) (RunSeed, error)
		// AppendRunSeed appends one bounded record after its exact predecessor.
		// An exact retry returns the original position even after publication.
		AppendRunSeed(context.Context, SeedAppend) (string, error)
		// PublishRunSeed makes the complete accepted chain immutable and usable.
		// The supplied end must equal the current end; prefixes cannot publish.
		PublishRunSeed(context.Context, SeedPublication) error
		// FindRunPreparation returns the original command's accepted value.
		// False is expected absence, not permission to abandon an uploader.
		FindRunPreparation(context.Context, PreparationOperation) (RunPreparation, bool, error)
		// SettleRunPreparation returns an accepted value or permanently closes
		// the exact attempt, even when its first begin has not arrived yet.
		// False with no error proves that this attempt cannot publish.
		SettleRunPreparation(context.Context, PreparationAttempt) (RunPreparation, bool, error)
		// ListRunPreparationRecords reads bounded compiled-start parts from the
		// accepted body. These records are never exposed as transcript history.
		ListRunPreparationRecords(ctx context.Context, runID, endID, afterID string, limit int) (SeedPage, error)
		// LoadRunSeed loads the exact published history while its owner exists.
		// Unpublished data is unavailable to execution and transcript readers.
		LoadRunSeed(ctx context.Context, runID, endID string) (RunSeed, error)
		// ListRunSeedRecords returns bounded records from one exact publication.
		// Cursors belong to that publication; each nonterminal page advances.
		ListRunSeedRecords(ctx context.Context, runID, endID, afterID string, limit int) (SeedPage, error)
		// StartRootRun records the first state and record for a session root run.
		StartRootRun(context.Context, RootRunStart) (RootRunStartResult, error)
		// StartChildRun records the parent link and first child state together. A
		// new child requires a running parent. An exact retry remains valid after
		// the parent stops.
		StartChildRun(context.Context, ChildRunStart) (ChildRunStartResult, error)
		// StartOneShotRun records a sessionless run before it does any work.
		StartOneShotRun(context.Context, OneShotRunStart) (OneShotRunStartResult, error)
		// StartOneShotChildRun records a sessionless parent link and child start together.
		StartOneShotChildRun(context.Context, OneShotChildRunStart) (OneShotChildRunStartResult, error)
		// StartSynchronousRun stores a callback's sessionless start. Retries must
		// preserve the complete original command, including its timestamp.
		// Synchronous and engine starts cannot share a Run ID.
		StartSynchronousRun(context.Context, SynchronousRunStart) (OneShotRunStartResult, error)
		// AppendRunRecord stores an ordinary record without changing run state.
		AppendRunRecord(context.Context, *runlog.Event) (AppendResult, error)
		// RecordRunCancellation stores the first cancellation reason and record.
		RecordRunCancellation(context.Context, RunCancellation) (AppendResult, error)
		// RecordRunSuspension stores the checkpoint, record, and suspended state.
		RecordRunSuspension(context.Context, RunSuspension) (AppendResult, error)
		// RecordRunTerminal stores a terminal record and terminal state.
		RecordRunTerminal(context.Context, RunTerminal) (AppendResult, error)
		// RepairRunSuspension stores a missing suspension only while the run is
		// active. Its result distinguishes an exact retry from another terminal
		// record that already owns the run.
		RepairRunSuspension(context.Context, RunSuspension) (RunRepairResult, error)
		// RepairRunTerminal stores a missing terminal result only while the run is
		// active. Its result distinguishes an exact retry from another terminal
		// record that already owns the run.
		RepairRunTerminal(context.Context, RunTerminal) (RunRepairResult, error)
		// RelinquishRunSuspension closes a root suspension after the runtime has
		// decoded its exact checkpoint and proved it owns no unfinished work.
		// The store compares the suspension ID and atomically chooses between
		// relinquishment and continuation admission. It returns the permanent
		// resolution, including a successor that won the race regardless of the
		// predecessor's reason. Unresolved cancellation intent and relinquishment
		// reject a different reason; exact closure retries preserve the first time.
		// This does not append or replace a historical record or require execution proof.
		RelinquishRunSuspension(context.Context, RunSuspensionRelinquishment) (session.SuspensionResolution, error)
		// LoadRun returns durable lifecycle facts for one run. Reading historical
		// identity and resolution does not require accepted execution proof.
		LoadRun(context.Context, string) (session.RunMeta, error)
		// LoadSessionStatus returns whether the Session currently accepts event
		// delivery. Sessionless runs return ErrSessionNotFound.
		LoadSessionStatus(context.Context, string) (session.SessionStatus, error)
		// LoadRunSuspension returns the exact checkpoint stored for one run,
		// including historical runs without accepted execution proof. It does not
		// certify that the checkpoint can execute.
		LoadRunSuspension(context.Context, string) (session.RunSuspension, error)
		// ListRunRecords returns one ordered page for a run.
		ListRunRecords(context.Context, string, string, int) (runlog.Page, error)
		// ListRunTranscriptRecords returns only transcript seed and append records
		// through an exact committed record belonging to the run. The end record
		// may be RunStarted for an empty history. A nonempty cursor must identify
		// a transcript record within that prefix. Missing owners and invalid
		// positions are errors; later appends never change an earlier page.
		ListRunTranscriptRecords(ctx context.Context, runID, throughRecordID, afterRecordID string, limit int) (runlog.Page, error)
		// ListSessionRunRecords returns one ordered page across a session.
		ListSessionRunRecords(context.Context, string, string, int) (runlog.Page, error)
	}

	// SynchronousStore persists a callback's empty initial history, prompt records,
	// and final result. It does not require engine starts, Sessions, or suspension.
	SynchronousStore interface {
		BeginRunPreparationOperation(context.Context, RunPreparationBegin) (genrunterminal.PreparationDecision, error)
		BeginRunSeed(context.Context, SeedDeclaration) (RunSeed, error)
		AppendRunSeed(context.Context, SeedAppend) (string, error)
		PublishRunSeed(context.Context, SeedPublication) error
		LoadRunSeed(context.Context, string, string) (RunSeed, error)
		StartSynchronousRun(context.Context, SynchronousRunStart) (OneShotRunStartResult, error)
		AppendRunRecord(context.Context, *runlog.Event) (AppendResult, error)
		LoadRun(context.Context, string) (session.RunMeta, error)
		RecordRunTerminal(context.Context, RunTerminal) (AppendResult, error)
	}

	// RootRunStart contains the records stored for a session root run.
	RootRunStart struct {
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest [32]byte
		// Run is the immutable identity of the accepted workflow.
		Run session.RunStart
		// Started is stored for every accepted workflow.
		Started *runlog.Event
	}

	// ChildRunStart contains the parent link and child lifecycle records.
	ChildRunStart struct {
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest [32]byte
		// Run is the immutable identity of the accepted child workflow.
		Run session.RunStart
		// ParentLinked records which parent accepted the child.
		ParentLinked *runlog.Event
		// Started is stored after ParentLinked for every accepted workflow.
		Started *runlog.Event
	}

	// OneShotRunStart contains the identity and first record for a sessionless
	// workflow.
	OneShotRunStart struct {
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest [32]byte
		// Run is the immutable identity of the accepted workflow. SessionID and
		// ParentRunID must be empty.
		Run session.RunStart
		// Started is the first durable record.
		Started *runlog.Event
	}

	// OneShotChildRunStart contains the relationship and start records for a
	// sessionless child workflow.
	OneShotChildRunStart struct {
		// RequestDigest binds this start to the complete request accepted by the engine.
		RequestDigest [32]byte
		// Run is the immutable child identity. SessionID and PredecessorRunID must
		// be empty, and ParentRunID must name an existing sessionless run.
		Run session.RunStart
		// ParentLinked records which parent tool call accepted the child.
		ParentLinked *runlog.Event
		// Started is stored on the child after ParentLinked.
		Started *runlog.Event
	}

	// SynchronousRunStart contains a callback's immutable sessionless start.
	// It supports exact command retries, not recovery by another execution.
	// The Store permanently distinguishes this start from an engine start for
	// the lifetime of the Run, even when every other command field matches.
	SynchronousRunStart struct {
		// Run is the callback's identity. SessionID, ParentRunID and
		// PredecessorRunID must be empty.
		Run session.RunStart
		// Started is prepared once before the callback and reused on retries.
		Started *runlog.Event
	}

	// RunCancellation stores one immutable cancellation reason and its record.
	RunCancellation struct {
		// RunID identifies the run being canceled.
		RunID string
		// Reason records why cancellation was requested.
		Reason string
		// Record is the durable cancellation-intent record.
		Record *runlog.Event
	}

	// RunSuspension stores one checkpoint and the record that makes it usable.
	RunSuspension struct {
		// RunID identifies the suspended run.
		RunID string
		// Suspension contains the opaque continuation checkpoint.
		Suspension session.RunSuspension
		// Record is the terminal suspended record.
		Record *runlog.Event
	}

	// RunSuspensionRelinquishment identifies the immutable root checkpoint the
	// runtime has validated before canceling without executing saved work.
	RunSuspensionRelinquishment struct {
		// RunID identifies the suspended root run.
		RunID string
		// SuspensionID identifies the exact checkpoint inspected by the runtime.
		SuspensionID string
		// Reason is the requested cancellation reason.
		Reason string
	}

	// RunTerminal stores one final status, metadata record, and selected result together.
	RunTerminal struct {
		// OperationResult preserves the selected operation's exact public result.
		// It is absent when execution ended before selecting a result or the run
		// is a conversation without a selected operation.
		OperationResult *genrunoutput.OperationResult
		// RunID identifies the terminal run.
		RunID string
		// Status is completed, failed, or canceled.
		Status session.RunStatus
		// Record is the matching terminal record.
		Record *runlog.Event
	}

	// RunRepairOutcome reports which record owns the terminal state observed by
	// a repair operation.
	RunRepairOutcome string

	// RunRepairResult reports whether a repair record was newly stored, already
	// stored by an exact earlier call, or rejected because another record owns the
	// terminal state.
	RunRepairResult struct {
		// Outcome identifies the record that owns the terminal state.
		Outcome RunRepairOutcome
		// Status is the terminal state stored for the run.
		Status session.RunStatus
		// Record identifies the supplied repair record when Outcome is
		// RunRepairStored or RunRepairAlreadyStored.
		Record AppendResult
	}

	// RootRunStartResult reports the original root start and the current run state.
	RootRunStartResult struct {
		// CancellationReason is the owner-selected reason only when Outcome is stop.
		CancellationReason string
		// Outcome is the immutable decision made when the run first started.
		Outcome session.RunStartOutcome
		// RunStatus is the run state observed in the same atomic operation.
		RunStatus session.RunStatus
		// Started is the run-started record stored for every outcome.
		Started AppendResult
		// Cancellation is the intent record stored only when Outcome is stop.
		Cancellation AppendResult
	}

	// ChildRunStartResult reports the original child start and the current child state.
	ChildRunStartResult struct {
		// CancellationReason is the owner-selected reason only when Outcome is stop.
		CancellationReason string
		// Outcome is the immutable decision made when the child first started.
		Outcome session.RunStartOutcome
		// RunStatus is the child state observed in the same atomic operation.
		RunStatus session.RunStatus
		// ParentRecord is the child-link record stored on the parent run.
		ParentRecord AppendResult
		// Started is the child run-started record stored for every outcome.
		Started AppendResult
		// Cancellation is the child intent record stored only when Outcome is stop.
		Cancellation AppendResult
	}

	// OneShotRunStartResult reports the first record and current sessionless run state.
	OneShotRunStartResult struct {
		// CancellationReason is the owner-selected reason only when Outcome is stop.
		CancellationReason string
		// Outcome is the immutable decision made when the run first started.
		Outcome session.RunStartOutcome
		// Cancellation identifies the stop record, present only for a stopped start.
		Cancellation AppendResult
		// RunStatus is the run state observed in the same atomic operation.
		RunStatus session.RunStatus
		// Record is the run-started record.
		Record AppendResult
	}

	// OneShotChildRunStartResult reports the original records and current child state.
	OneShotChildRunStartResult struct {
		// CancellationReason is the owner-selected reason only when Outcome is stop.
		CancellationReason string
		// Outcome is the immutable decision made when the run first started.
		Outcome session.RunStartOutcome
		// Cancellation identifies the stop record, present only for a stopped start.
		Cancellation AppendResult
		// RunStatus is the child state observed in the same atomic operation.
		RunStatus session.RunStatus
		// ParentRecord is the child-link record stored on the parent run.
		ParentRecord AppendResult
		// Started is the run-started record stored on the child run.
		Started AppendResult
	}

	// AppendResult reports the stored record and session state observed in the
	// same write. SessionStatus is empty for sessionless runs.
	AppendResult struct {
		// ID is the store-assigned ordered record identifier.
		ID string
		// Inserted reports whether this call inserted the record.
		Inserted bool
		// SessionStatus is the owning session state observed during the write.
		SessionStatus session.SessionStatus
	}
)

const (
	// CancellationRecordType identifies the record that stores the first
	// accepted cancellation reason for a run.
	CancellationRecordType runlog.Type = "runtime.cancellation_intent"

	// RunRepairStored means this call stored the supplied repair record and
	// terminal state. Record.Inserted is true.
	RunRepairStored RunRepairOutcome = "stored"
	// RunRepairAlreadyStored means an earlier call stored this exact repair
	// record. Record identifies that write and Inserted is false.
	RunRepairAlreadyStored RunRepairOutcome = "already_stored"
	// RunRepairDifferentTerminal means another record owns the terminal state and
	// the supplied repair record was not stored.
	RunRepairDifferentTerminal RunRepairOutcome = "different_terminal"
)

var (
	// ErrRunRecordOwnerMismatch means a record names a different agent or
	// session than the stored run.
	ErrRunRecordOwnerMismatch = errors.New("run record owner does not match stored run")
	// ErrInvalidTranscriptPosition means an end record or page cursor does not
	// identify the requested run's committed transcript prefix.
	ErrInvalidTranscriptPosition = errors.New("invalid transcript position")
)

// NewContractError marks cause as a permanent Store contract rejection.
func NewContractError(cause error) *ContractError {
	return &ContractError{cause: cause}
}

// ValidateRunRecord checks the fields every Store requires before it can
// assign an ordered identifier and persist the record.
func ValidateRunRecord(record *runlog.Event) error {
	switch {
	case record == nil:
		return errors.New("run record is required")
	case record.RunID == "":
		return errors.New("run id is required")
	case record.EventKey == "":
		return errors.New("event key is required")
	case record.Type == "":
		return errors.New("record type is required")
	case len(record.Payload) == 0:
		return errors.New("record payload is required")
	case record.Timestamp.IsZero():
		return errors.New("record timestamp is required")
	case !record.Timestamp.Equal(record.Timestamp.Truncate(time.Millisecond)):
		return errors.New("record timestamp must use millisecond precision")
	default:
		if _, err := genrunidentity.EncodeRunSubject(&record.Subject); err != nil {
			return fmt.Errorf("record subject: %w", err)
		}
		return nil
	}
}

// Error implements error.
func (e *ContractError) Error() string {
	return e.cause.Error()
}

// Unwrap returns the specific contract failure.
func (e *ContractError) Unwrap() error {
	return e.cause
}
