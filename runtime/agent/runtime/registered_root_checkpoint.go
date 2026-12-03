// Package runtime saves one original service invocation and its next provider
// operation in each checkpoint. It saves no planner state, transcript, or
// client-owned cursor.
package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"

	"goa.design/goa-ai/internal/registrycontract"
	"goa.design/goa-ai/internal/tooloperation"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/mcp"
)

type (
	registeredRootState struct {
		queue        string
		title        string
		spec         tools.ToolSpec
		call         api.ToolInput
		pending      *api.PendingExecution
		task         *taskExecution
		confirmation *api.PendingConfirmation
		denied       rawjson.Message
		decision     *api.ConfirmationDecision
		predecessor  string
	}
	registeredRootCheckpoint struct {
		Queue        string
		Input        api.RunInput
		Call         api.ToolInput
		Pending      *api.PendingExecution
		Confirmation *api.PendingConfirmation
		Denied       rawjson.Message
		Task         *taskExecution
	}
)

const registeredRootCheckpointVersion = "service-tool-v1"

// advance retains the invocation and original arguments while selecting exactly
// one new provider operation. Replayed activities reuse the saved sequence.
func (state *registeredRootState) advance(next *api.ExecutionContinuation) error {
	if state.call.ExecutionSequence == ^uint64(0) {
		return errors.New("registered execution sequence exhausted")
	}
	state.call.ExecutionSequence++
	state.call.ExecutionContinuation = next
	return nil
}

// registeredRootCallInput builds the activity input for an independent service
// root. Runs using ServiceContract omit duplicate arguments and bindings because
// ExecuteToolActivity reloads them from Store; legacy ToolRegistry runs retain
// the original activity shape so mixed pre-upgrade activity workers accept them.
func registeredRootCallInput(input *api.RunInput) api.ToolInput {
	root, _ := input.RegisteredInvocation.Invocation.Invocation.AsRoot()
	subject, _ := input.Subject.Executor.AsServiceTool()
	call := api.ToolInput{
		TextOnly:   input.Policy != nil && input.Policy.TextOnly,
		Invocation: *input.RegisteredInvocation.Invocation,
		RunID:      root.RunID,
		Subject:    input.Subject,
		ToolName:   tools.Ident(subject.Tool),
		ToolCallID: root.RunID,
		SessionID:  input.SessionID,
		Labels:     cloneLabels(input.Labels),
	}
	if input.ToolRegistry != nil {
		call.OriginalArguments = input.RegisteredInvocation.Arguments
		call.Payload = input.RegisteredInvocation.Arguments
		call.Registry = input.ToolRegistry.Clone()
	}
	return call
}

// restoreRegisteredRoot validates fresh input or restores one exact suspended
// service invocation. A continuation supplies only its answer or cancellation.
func restoreRegisteredRoot(submitted *api.RunInput) (*api.RunInput, *registeredRootState, error) {
	if submitted == nil {
		return nil, nil, errors.New("registered workflow input is required")
	}
	if submitted.Continuation == nil {
		resolution, err := validateRegisteredRootInput(submitted)
		if err != nil {
			return nil, nil, err
		}
		root, _ := submitted.RegisteredInvocation.Invocation.Invocation.AsRoot()
		if submitted.RunID != root.RunID || submitted.SeedEndID != "" {
			return nil, nil, errors.New("fresh registered root changed its original identity or supplied history")
		}
		input := *submitted
		state := &registeredRootState{
			title: resolution.Title,
			spec:  resolution.Spec,
			call:  registeredRootCallInput(&input),
		}
		return &input, state, nil
	}
	if submitted.TurnID != "" || submitted.RegisteredInvocation != nil || submitted.ToolRegistry != nil || len(submitted.ServiceContract) != 0 || submitted.Operation != nil || submitted.Policy != nil || submitted.Tool != "" || len(submitted.ToolArgs) != 0 || len(submitted.Labels) != 0 || len(submitted.Metadata) != 0 || submitted.SeedEndID != storage.EmptySeedEndID || submitted.ParentRunID != "" || submitted.ParentAgentID != "" || submitted.ParentToolCallID != "" {
		return nil, nil, errors.New("registered continuation cannot supply saved execution state")
	}
	continuation := submitted.Continuation
	if err := validateRunContinuationOperation(continuation); err != nil {
		return nil, nil, err
	}
	checkpoint, resolution, err := decodeRegisteredRootCheckpointWithResolution(continuation.Suspension)
	if err != nil {
		return nil, nil, err
	}
	if !reflect.DeepEqual(submitted.Subject, checkpoint.Input.Subject) || submitted.SessionID != checkpoint.Input.SessionID || submitted.RunID == "" || submitted.RunID == checkpoint.Input.RunID {
		return nil, nil, errors.New("registered continuation changed owner or reused predecessor identity")
	}
	input := checkpoint.Input
	state := &registeredRootState{
		queue:        checkpoint.Queue,
		title:        resolution.Title,
		spec:         resolution.Spec,
		call:         checkpoint.Call,
		pending:      checkpoint.Pending,
		confirmation: checkpoint.Confirmation,
		denied:       checkpoint.Denied,
		task:         cloneTaskExecution(checkpoint.Task),
		predecessor:  input.RunID,
	}
	input.RunID = submitted.RunID
	input.SeedEndID = submitted.SeedEndID
	if continuation.Cancellation != nil {
		if continuation.Cancellation.RunID != state.predecessor {
			return nil, nil, errors.New("service cancellation does not target its saved predecessor")
		}
		return &input, state, nil
	}
	if state.confirmation != nil {
		decision := continuation.Response.Confirmation
		if decision == nil || decision.ID != state.confirmation.ID {
			return nil, nil, errors.New("confirmation response does not match saved request")
		}
		state.decision = decision
		state.confirmation = nil
		if decision.Approved {
			state.denied = nil
		}
		return &input, state, nil
	}
	response := continuation.Response.MCP
	if response == nil || response.ToolCallID != state.call.ToolCallID {
		return nil, nil, errors.New("registered continuation answer does not match pending invocation")
	}
	hostInput := pendingHostInput(state.pending)
	if err := hostInput.ValidateResponses(response.Responses); err != nil {
		return nil, nil, err
	}
	var next *api.ExecutionContinuation
	if id, _, _, task := state.pending.AsTaskInput(); task {
		next, err = tooloperation.NewTaskUpdate(id, response.Responses)
	} else {
		next, err = tooloperation.NewInput(&mcp.CallContinuation{RequestState: hostInput.RequestState, InputResponses: response.Responses})
	}
	if err != nil {
		return nil, nil, err
	}
	if err := state.advance(next); err != nil {
		return nil, nil, err
	}
	return &input, state, nil
}

// registeredRootSuspension saves provider state privately and returns only its
// input questions through the existing public pending-input representation.
// ServiceContract runs omit duplicate argument and binding bytes inside
// Checkpoint; legacy ToolRegistry runs retain the legacy checkpoint shape so
// pre-upgrade continuation workers on a shared queue can decode them.
func registeredRootSuspension(input *api.RunInput, state *registeredRootState) (*api.RunSuspension, error) {
	legacy := input.ToolRegistry != nil
	call := state.call
	var savedConfirmation *api.PendingConfirmation
	if legacy {
		savedConfirmation = state.confirmation
	} else {
		call.OriginalArguments = nil
		call.Payload = nil
		call.Registry = nil
		if state.confirmation != nil {
			copied := *state.confirmation
			copied.Payload = nil
			savedConfirmation = &copied
		}
	}
	checkpoint := registeredRootCheckpoint{
		Queue:        state.queue,
		Input:        *input,
		Call:         call,
		Pending:      state.pending,
		Confirmation: savedConfirmation,
		Denied:       state.denied,
		Task:         cloneTaskExecution(state.task),
	}
	checkpoint.Input.SeedEndID = ""
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	var pending *api.PendingInput
	if state.confirmation != nil {
		canonicalArgs, err := json.Marshal(rawjson.Message(input.RegisteredInvocation.Arguments))
		if err != nil {
			return nil, err
		}
		public := *state.confirmation
		public.Payload = rawjson.Message(canonicalArgs)
		pending = &api.PendingInput{Kind: api.PendingInputKindConfirmation, Confirmation: &public}
	} else {
		pending = &api.PendingInput{Kind: api.PendingInputKindMCP, MCP: &api.PendingMCPInput{ToolName: state.call.ToolName, ToolCallID: state.call.ToolCallID, Requests: pendingHostInput(state.pending).Requests}}
	}
	return &api.RunSuspension{ID: hex.EncodeToString(digest[:]), Version: registeredRootCheckpointVersion, Checkpoint: data, Pending: []*api.PendingInput{pending}, RequiredTools: []tools.Ident{state.call.ToolName}}, nil
}

// decodeRegisteredRootCheckpoint verifies the complete saved identity and the
// public questions against private provider state before accepting an answer.
func decodeRegisteredRootCheckpoint(suspension *api.RunSuspension) (*registeredRootCheckpoint, error) {
	checkpoint, _, err := decodeRegisteredRootCheckpointWithResolution(suspension)
	return checkpoint, err
}

// decodeRegisteredRootCheckpointWithResolution validates both deduplicated and
// legacy service-tool-v1 checkpoints and returns the compiled service contract.
func decodeRegisteredRootCheckpointWithResolution(suspension *api.RunSuspension) (*registeredRootCheckpoint, *registrycontract.ServiceExecution, error) {
	if suspension == nil || suspension.Version != registeredRootCheckpointVersion {
		return nil, nil, errors.New("registered service checkpoint version is required")
	}
	digest := sha256.Sum256(suspension.Checkpoint)
	if suspension.ID != hex.EncodeToString(digest[:]) {
		return nil, nil, errors.New("registered checkpoint identity differs")
	}
	var checkpoint registeredRootCheckpoint
	if err := workflowcodec.DecodeJSON(suspension.Checkpoint, &checkpoint); err != nil {
		return nil, nil, err
	}
	resolution, err := validateRegisteredRootInput(&checkpoint.Input)
	if err != nil {
		return nil, nil, err
	}
	if checkpoint.Queue == "" {
		return nil, nil, errors.New("registered checkpoint requires its worker queue")
	}
	if (checkpoint.Pending == nil) == (checkpoint.Confirmation == nil) {
		return nil, nil, errors.New("registered checkpoint requires one unfinished state")
	}
	arguments := checkpoint.Input.RegisteredInvocation.Arguments
	canonicalArgs, err := json.Marshal(rawjson.Message(arguments))
	if err != nil {
		return nil, nil, err
	}
	legacy := checkpoint.Input.ToolRegistry != nil
	if checkpoint.Pending != nil {
		if len(checkpoint.Denied) != 0 {
			return nil, nil, errors.New("provider input cannot include confirmation result")
		}
		if err := checkpoint.Pending.Validate(); err != nil {
			return nil, nil, err
		}
		if err := validateTaskInputState(checkpoint.Pending, checkpoint.Task); err != nil {
			return nil, nil, err
		}
		if _, _, waiting := checkpoint.Pending.AsTaskWait(); waiting {
			return nil, nil, errors.New("working provider Task cannot suspend for input")
		}
	} else {
		if checkpoint.Task != nil || checkpoint.Call.ExecutionSequence != 0 || checkpoint.Call.ExecutionContinuation != nil {
			return nil, nil, errors.New("confirmation cannot contain provider execution state")
		}
		confirmation := checkpoint.Confirmation
		if legacy {
			if !bytes.Equal(confirmation.Payload, canonicalArgs) && !bytes.Equal(confirmation.Payload, arguments) {
				return nil, nil, errors.New("registered confirmation differs from saved invocation")
			}
		} else {
			if len(confirmation.Payload) != 0 {
				return nil, nil, errors.New("registered confirmation cannot duplicate saved invocation arguments")
			}
		}
		confirmation.Payload = rawjson.Message(canonicalArgs)
		if err := validatePendingInput(&api.PendingInput{Kind: api.PendingInputKindConfirmation, Confirmation: confirmation}); err != nil {
			return nil, nil, err
		}
		if confirmation.ID != checkpoint.Call.ToolCallID+"/confirmation" || confirmation.ToolName != checkpoint.Call.ToolName || confirmation.ToolCallID != checkpoint.Call.ToolCallID {
			return nil, nil, errors.New("registered confirmation differs from saved invocation")
		}
		decode := resolution.Spec.Result.Codec.FromJSON
		if decode == nil {
			if len(checkpoint.Denied) != 0 {
				return nil, nil, errors.New("registered confirmation denied result requires a result schema")
			}
		} else if _, err := decode(checkpoint.Denied); err != nil {
			return nil, nil, err
		}
	}
	if checkpoint.Call.TextOnly && (checkpoint.Confirmation != nil || pendingHostInput(checkpoint.Pending) != nil) {
		return nil, nil, errors.New("text-only operation checkpoint cannot retain host input")
	}
	root, _ := checkpoint.Input.RegisteredInvocation.Invocation.Invocation.AsRoot()
	subject, _ := checkpoint.Input.Subject.Executor.AsServiceTool()
	call := checkpoint.Call
	if call.TextOnly != (checkpoint.Input.Policy != nil && checkpoint.Input.Policy.TextOnly) ||
		call.RunID != root.RunID ||
		call.ToolCallID != root.RunID ||
		call.ToolName.String() != subject.Tool ||
		call.SessionID != checkpoint.Input.SessionID ||
		!reflect.DeepEqual(call.Subject, checkpoint.Input.Subject) ||
		!reflect.DeepEqual(call.Invocation, *checkpoint.Input.RegisteredInvocation.Invocation) ||
		!reflect.DeepEqual(call.Labels, checkpoint.Input.Labels) {
		return nil, nil, errors.New("registered checkpoint call differs from original request")
	}
	if legacy {
		if !reflect.DeepEqual(call.Registry, checkpoint.Input.ToolRegistry) ||
			(!bytes.Equal(call.OriginalArguments, canonicalArgs) && !bytes.Equal(call.OriginalArguments, arguments)) ||
			(!bytes.Equal(call.Payload, canonicalArgs) && !bytes.Equal(call.Payload, arguments)) {
			return nil, nil, errors.New("registered checkpoint call differs from original request")
		}
	} else if call.Registry != nil || len(call.OriginalArguments) != 0 || len(call.Payload) != 0 {
		return nil, nil, errors.New("registered checkpoint call cannot duplicate original request data")
	}
	expected, err := registeredRootSuspension(&checkpoint.Input, &registeredRootState{queue: checkpoint.Queue, call: call, pending: checkpoint.Pending, confirmation: checkpoint.Confirmation, denied: checkpoint.Denied, task: checkpoint.Task})
	if err != nil {
		return nil, nil, err
	}
	if !reflect.DeepEqual(expected.Pending, suspension.Pending) || !reflect.DeepEqual(expected.RequiredTools, suspension.RequiredTools) {
		return nil, nil, errors.New("registered checkpoint input questions differ from saved provider state")
	}
	return &checkpoint, resolution, nil
}
