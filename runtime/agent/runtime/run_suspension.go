package runtime

// run_suspension.go owns durable storage of the private checkpoint before a
// workflow reports successful suspension. The workflow sends canonical JSON to
// the storage activity; the runtime store preserves those bytes without
// interpreting runtime state.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"time"

	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/session"
)

const (
	runSuspensionRecordType       runlog.Type = "runtime.run_suspension"
	repairedRunSuspensionEventKey string      = "runtime/repaired-suspension"
)

var (
	// ErrRunSuspensionNotReady indicates that a running or paused run has not
	// durably recorded a RunSuspended event.
	ErrRunSuspensionNotReady = errors.New("run suspension not ready")
	// ErrRunSuspensionCorrupt indicates that a run recorded as suspended has no
	// valid checkpoint from which a continuation can start.
	ErrRunSuspensionCorrupt = errors.New("run suspension corrupt")
)

// persistRunSuspension stores the checkpoint, suspended record, and terminal
// state together before the workflow is allowed to complete successfully.
func (r *Runtime) persistRunSuspension(wfCtx engine.WorkflowContext, input *RunInput, suspension *api.RunSuspension) error {
	command, err := buildRunSuspensionCommand(input, suspension, recordDispatchMetadataForContext(wfCtx.Context()))
	if err != nil {
		return err
	}
	_, err = r.executeStorageWithRetry(wfCtx.Context(), command)
	return err
}

// buildRunSuspensionCommand encodes the checkpoint and suspended hook record
// together and checks the workflow payload byte limit before storage dispatch.
func buildRunSuspensionCommand(input *RunInput, suspension *api.RunSuspension, meta recordDispatchMetadata) (*api.StorageActivityCommand, error) {
	records, err := prepareRunSuspensionRecordsWithMetadata(input, suspension, meta)
	if err != nil {
		return nil, err
	}
	command := &api.StorageActivityCommand{Suspension: &api.RunSuspensionCommand{
		Checkpoint: records[0],
		Suspended:  records[1],
	}}
	encodedRecord, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("encode run suspension record: %w", err)
	}
	if len(encodedRecord) > engine.MaxPayloadBytes {
		return nil, fmt.Errorf(
			"run suspension records exceed workflow payload limit %d bytes: %w",
			engine.MaxPayloadBytes,
			&engine.PayloadSizeError{Limit: engine.MaxPayloadBytes},
		)
	}
	return command, nil
}

// prepareRunSuspensionRecords builds the private checkpoint and matching public
// event that the store commits together.
func prepareRunSuspensionRecords(ctx context.Context, input *RunInput, suspension *api.RunSuspension) ([]*RecordActivityInput, error) {
	return prepareRunSuspensionRecordsWithMetadata(
		input,
		suspension,
		recordDispatchMetadataForContext(ctx),
	)
}

// prepareRunSuspensionRecordsAt builds repair records at the time the engine
// completed the workflow.
func prepareRunSuspensionRecordsAt(input *RunInput, suspension *api.RunSuspension, completedAt time.Time) ([]*RecordActivityInput, error) {
	return prepareRunSuspensionRecordsWithMetadata(input, suspension, recordDispatchMetadata{
		EventKey: repairedRunSuspensionEventKey, TimestampMS: completedAt.UnixMilli(),
	})
}

// prepareRunSuspensionRecordsWithMetadata builds both records from one public
// event identity and occurrence time.
func prepareRunSuspensionRecordsWithMetadata(input *RunInput, suspension *api.RunSuspension, meta recordDispatchMetadata) ([]*RecordActivityInput, error) {
	data, err := json.Marshal(suspension)
	if err != nil {
		return nil, fmt.Errorf("encode run suspension for storage: %w", err)
	}
	record := &RecordActivityInput{
		Type:      runSuspensionRecordType,
		RunID:     input.RunID,
		Subject:   input.Subject,
		SessionID: input.SessionID,
		Payload:   data,
	}
	suspendedRecord, err := prepareHookRecordInputWithMetadata(
		hooks.NewRunSuspendedEvent(
			input.RunID,
			input.Subject,
			input.SessionID,
			suspension.ID,
			suspension.Version,
			len(suspension.Pending),
			suspension.RequiredTools,
		),
		input.TurnID,
		meta,
	)
	if err != nil {
		return nil, err
	}
	return []*RecordActivityInput{record, suspendedRecord}, nil
}

// decodeRunSuspensionRecord validates the private activity variant and returns
// the exact bytes that must be committed with the suspended record.
func (r *Runtime) decodeRunSuspensionRecord(input *RecordActivityInput) (session.RunSuspension, error) {
	if _, err := genrunidentity.EncodeRunSubject(&input.Subject); err != nil {
		return session.RunSuspension{}, fmt.Errorf("suspension record subject: %w", err)
	}
	if input.RunID == "" || len(input.Payload) == 0 {
		return session.RunSuspension{}, errors.New("runtime: suspension record requires run and payload")
	}
	if input.EventKey != "" || input.TurnID != "" || input.TimestampMS != 0 {
		return session.RunSuspension{}, errors.New("runtime: suspension record cannot contain run-log event fields")
	}
	var suspension api.RunSuspension
	if err := decodeStoredRunSuspension(input.Payload, &suspension); err != nil {
		return session.RunSuspension{}, fmt.Errorf("decode run suspension storage payload: %w", err)
	}
	if _, serviceTool := input.Subject.Executor.AsServiceTool(); serviceTool {
		checkpoint, err := decodeRegisteredRootCheckpoint(&suspension)
		if err != nil {
			return session.RunSuspension{}, err
		}
		if checkpoint.Input.RunID != input.RunID || checkpoint.Input.SessionID != input.SessionID || !reflect.DeepEqual(checkpoint.Input.Subject, input.Subject) {
			return session.RunSuspension{}, errors.New("runtime: service-tool suspension record identity does not match checkpoint")
		}
	} else {
		executor, _ := input.Subject.Executor.AsAgent()
		checkpoint, err := decodeWorkflowCheckpointState(&suspension)
		if err != nil {
			return session.RunSuspension{}, err
		}
		if checkpoint.AgentID != string(executor) || checkpoint.SessionID != input.SessionID || checkpoint.PreviousRunID != input.RunID {
			return session.RunSuspension{}, errors.New("runtime: suspension record identity does not match checkpoint")
		}
	}
	return session.RunSuspension{
		ID:   suspension.ID,
		Data: append([]byte(nil), input.Payload...),
	}, nil
}

// LoadRunSuspension returns a checkpoint only for a canonically suspended run.
// Other terminal outcomes permanently have no suspension.
func (r *Runtime) LoadRunSuspension(ctx context.Context, runID string) (*api.RunSuspension, error) {
	run, err := r.Store.LoadRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	switch run.Status {
	case session.RunStatusSuspended:
	case session.RunStatusCompleted, session.RunStatusFailed, session.RunStatusCanceled:
		return nil, session.ErrRunSuspensionNotFound
	case session.RunStatusRunning:
		return nil, fmt.Errorf(
			"%w: run %q has status %q",
			ErrRunSuspensionNotReady,
			runID,
			run.Status,
		)
	default:
		panic("runtime: unsupported session run status: " + string(run.Status))
	}
	stored, err := r.Store.LoadRunSuspension(ctx, runID)
	if errors.Is(err, session.ErrRunSuspensionNotFound) {
		return nil, fmt.Errorf("%w: run %q has no stored checkpoint", ErrRunSuspensionCorrupt, runID)
	}
	if err != nil {
		return nil, err
	}
	suspension, err := validateStoredRunSuspension(stored, run)
	if err != nil {
		return nil, fmt.Errorf("%w: run %q checkpoint: %w", ErrRunSuspensionCorrupt, runID, err)
	}
	return suspension, nil
}

// validateStoredRunSuspension checks the saved suspension, its current private
// checkpoint and run identity before execution or proof of no saved work.
// Historical result reads use validateHistoricalSuspension instead.
func validateStoredRunSuspension(stored session.RunSuspension, run session.RunMeta) (*api.RunSuspension, error) {
	var suspension api.RunSuspension
	if err := decodeStoredRunSuspension(stored.Data, &suspension); err != nil {
		return nil, fmt.Errorf("decode checkpoint envelope: %w", err)
	}
	if suspension.ID != stored.ID {
		return nil, errors.New("stored checkpoint id does not match payload")
	}
	// Direct service-tool checkpoints retain their complete accepted input. The
	// decoder checks their private state before these stored identities are used.
	if _, serviceTool := run.Subject.Executor.AsServiceTool(); serviceTool {
		checkpoint, err := decodeRegisteredRootCheckpoint(&suspension)
		if err != nil {
			return nil, fmt.Errorf("decode service-tool checkpoint state: %w", err)
		}
		if checkpoint.Input.RunID != run.RunID || checkpoint.Input.SessionID != run.SessionID || checkpoint.Input.ParentRunID != run.ParentRunID || !reflect.DeepEqual(checkpoint.Input.Subject, run.Subject) {
			return nil, errors.New("stored service-tool checkpoint identity does not match run")
		}
		if !reflect.DeepEqual(*checkpoint.Input.RegisteredInvocation.Invocation, run.Origin) {
			return nil, errors.New("stored service-tool invocation does not match run origin")
		}
		return &suspension, nil
	}
	checkpoint, err := decodeWorkflowCheckpointState(&suspension)
	if err != nil {
		return nil, fmt.Errorf("decode checkpoint state: %w", err)
	}
	if checkpoint.PreviousRunID != run.RunID {
		return nil, fmt.Errorf("stored checkpoint belongs to run %q instead of %q", checkpoint.PreviousRunID, run.RunID)
	}
	executor, isAgent := run.Subject.Executor.AsAgent()
	if !isAgent || checkpoint.AgentID != string(executor) {
		return nil, errors.New("stored Agent checkpoint does not match run subject")
	}
	if checkpoint.SessionID != run.SessionID {
		return nil, fmt.Errorf("stored checkpoint session %q does not match run session %q", checkpoint.SessionID, run.SessionID)
	}
	if invocation := checkpoint.Context.RegisteredInvocation; invocation != nil && !reflect.DeepEqual(invocation.Invocation, &run.Origin) {
		return nil, errors.New("stored Agent invocation does not match run origin")
	}
	if checkpoint.Context.ParentRunID != run.ParentRunID {
		return nil, fmt.Errorf("stored checkpoint parent %q does not match run parent %q", checkpoint.Context.ParentRunID, run.ParentRunID)
	}
	return &suspension, nil
}

// decodeStoredRunSuspension accepts exactly the runtime-owned suspension
// fields. Unknown or trailing data indicates incompatible stored state.
func decodeStoredRunSuspension(data []byte, suspension *api.RunSuspension) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(suspension); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("run suspension has trailing data")
	}
	return nil
}
