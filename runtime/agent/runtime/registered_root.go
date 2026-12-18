// Package runtime executes a retained Registry selection on its declared
// worker. Service roots require no Agent, and the engine owns each request
// before provider work begins.
package runtime

import (
	"context"
	"errors"
	"fmt"

	"goa.design/goa-ai/internal/registrycontract"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/engine/contract"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/storage/lifecycle"
	"goa.design/goa-ai/runtime/agent/tools"
)

type (
	// workflowAttacher is optionally satisfied by engines that can attach
	// read-only to an already-accepted workflow matching an exact start digest.
	workflowAttacher interface {
		AttachWorkflow(ctx context.Context, workflowID string, expectedDigest [32]byte) (engine.WorkflowHandle, error)
	}

	// settledWorkflowHandle returns an already-closed legacy execution observed
	// via QueryRunCompletion without issuing a second StartWorkflow write that
	// could reopen an execution after backend history retention expires.
	settledWorkflowHandle struct {
		completion engine.RunCompletion
	}
)

const (
	registeredRootWorkflow = "runtime.registered_tool"
	registeredRootActivity = "runtime.execute_registered_root"
	// validationTimestampMS is a fixed 13-digit Unix millisecond timestamp used
	// by pure pre-acceptance size checks so every check is deterministic.
	validationTimestampMS = int64(4102444800000)
)

// WithToolWorkflowQueue selects the worker queue that owns service-tool roots.
// Submitters and workers must use the same queue; callers never choose a route.
func WithToolWorkflowQueue(queue string) RuntimeOption {
	return func(options *Options) { options.toolWorkflowQueue = queue }
}

// StartToolOperation durably submits one exact registered operation in
// an existing Session. The engine owns the request before provider work starts.
// WithTextOnly and WithRootExecutionTarget are accepted; other options fail
// before submission.
func (r *Runtime) StartToolOperation(ctx context.Context, sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) (engine.WorkflowHandle, error) {
	if sessionID == "" {
		return nil, ErrMissingSessionID
	}
	return r.startRegisteredRoot(ctx, sessionID, registry, resolved, invocation, labels, memo, opts...)
}

// StartOneShotToolOperation submits one registered operation without a
// Session. Exact retries attach to the original engine request. WithTextOnly
// and WithRootExecutionTarget are accepted in opts.
func (r *Runtime) StartOneShotToolOperation(ctx context.Context, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) (engine.WorkflowHandle, error) {
	return r.startRegisteredRoot(ctx, "", registry, resolved, invocation, labels, memo, opts...)
}

// EnsureToolOperationCompletion delivers the engine's outcome for the exact
// sessionful input, including failure before the workflow recorded its start.
// When the input's retained contract requires a label the input lacks and the
// engine holds no execution for its Run ID, it stores that refusal as the
// execution's failure instead; the store returns ErrRunConflict once another
// execution claimed the destination. Pass the same text-only restriction and
// root target used at start.
func (r *Runtime) EnsureToolOperationCompletion(ctx context.Context, sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	if sessionID == "" {
		return ErrMissingSessionID
	}
	return r.ensureRegisteredRootCompletion(ctx, sessionID, registry, resolved, invocation, labels, memo, opts...)
}

// EnsureOneShotToolOperationCompletion repairs the exact sessionless execution;
// it never starts work or treats missing engine history as successful completion.
// Like EnsureToolOperationCompletion, it stores a missing-label refusal as the
// execution's failure when the engine holds no execution for its Run ID. Pass
// the same text-only restriction and root target used at start.
func (r *Runtime) EnsureOneShotToolOperationCompletion(ctx context.Context, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	return r.ensureRegisteredRootCompletion(ctx, "", registry, resolved, invocation, labels, memo, opts...)
}

// ValidateToolOperation checks the exact sessionful registered start request
// against contract rules, workflow start limits, initial run-log record limits,
// and static confirmation suspension limits. It performs no storage, provider
// call, or engine submission.
func (r *Runtime) ValidateToolOperation(sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	if sessionID == "" {
		return ErrMissingSessionID
	}
	return r.validateRegisteredStart(sessionID, registry, resolved, invocation, labels, memo, opts...)
}

// ValidateOneShotToolOperation checks the exact sessionless registered start
// request against contract rules, workflow start limits, initial run-log record
// limits, and static confirmation suspension limits. It performs no storage,
// provider call, or engine submission.
func (r *Runtime) ValidateOneShotToolOperation(registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	return r.validateRegisteredStart("", registry, resolved, invocation, labels, memo, opts...)
}

// startRegisteredRoot submits the compact request and, only when an existing
// service workflow conflicts because a pre-upgrade submitter started it with
// the legacy direct binding, verifies that legacy digest and attaches read-only.
func (r *Runtime) startRegisteredRoot(ctx context.Context, sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) (engine.WorkflowHandle, error) {
	request, err := r.prepareRegisteredRootRequest(sessionID, registry, resolved, invocation, labels, memo, opts...)
	if err != nil {
		return nil, err
	}
	handle, err := r.startWorkflow(ctx, request)
	if err == nil || !errors.Is(err, engine.ErrWorkflowStartConflict) {
		return handle, err
	}
	if _, service := request.Input.Subject.Executor.AsServiceTool(); !service {
		return nil, err
	}
	// Temporary pre-upgrade recovery: remove once pre-upgrade service starts
	// have completed and no legacy direct-binding starts remain unacknowledged.
	legacyRequest, legacyErr := r.prepareLegacyRegisteredServiceRequest(sessionID, registry, resolved, invocation, labels, memo, opts...)
	if legacyErr != nil {
		return nil, err
	}
	legacySnapshot, snapshotErr := startrecipe.SnapshotRequest(legacyRequest)
	if snapshotErr != nil {
		return nil, err
	}
	if attacher, ok := r.Engine.(workflowAttacher); ok {
		attached, attachErr := attacher.AttachWorkflow(ctx, request.ID, legacySnapshot.Digest)
		if attachErr == nil {
			return attached, nil
		}
		if errors.Is(attachErr, engine.ErrWorkflowStartConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrWorkflowStartFailed, attachErr)
	}
	completion, queryErr := r.Engine.QueryRunCompletion(ctx, request.ID)
	if queryErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkflowStartFailed, queryErr)
	}
	if completion.StartRequestDigest != legacySnapshot.Digest || !isTerminalEngineRunStatus(completion.Status) {
		return nil, err
	}
	if validateErr := validateEngineCompletion(completion, legacySnapshot.Request.Input); validateErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkflowStartFailed, validateErr)
	}
	return settledWorkflowHandle{completion: completion}, nil
}

// ensureRegisteredRootCompletion repairs completion for the compact request or,
// on digest mismatch for a service root, for the exact pre-upgrade legacy
// direct request. A request refused for a missing required label is settled
// as that execution's pre-start failure when the engine holds no execution.
func (r *Runtime) ensureRegisteredRootCompletion(ctx context.Context, sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	request, err := r.prepareRegisteredRootRequest(sessionID, registry, resolved, invocation, labels, memo, opts...)
	var rejected *submissionRejection
	if errors.As(err, &rejected) {
		request = rejected.request
	} else if err != nil {
		return err
	}
	var legacy func() (engine.WorkflowStartRequest, error)
	if _, service := request.Input.Subject.Executor.AsServiceTool(); service {
		legacy = func() (engine.WorkflowStartRequest, error) {
			return r.prepareLegacyRegisteredServiceRequest(sessionID, registry, resolved, invocation, labels, memo, opts...)
		}
	}
	if rejected != nil {
		return r.settleSubmissionRejection(ctx, rejected, legacy)
	}
	return r.ensureOperationCompletionWithFallback(ctx, request, legacy)
}

// validateRegisteredStart checks the same request that submission and repair
// use, plus the deterministic pre-provider records and confirmation suspension
// envelopes that executeRegisteredRootWorkflow emits before calling a provider.
func (r *Runtime) validateRegisteredStart(sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) error {
	request, err := r.prepareRegisteredRootRequest(sessionID, registry, resolved, invocation, labels, memo, opts...)
	if err != nil {
		return err
	}
	if err := engine.ValidateWorkflowStartRequest(request); err != nil {
		return err
	}
	normalized, err := contract.NormalizeRootRequest(request)
	if err != nil {
		return err
	}
	if err := validateRunStartRecordBounds(normalized.Request.Input, normalized.Digest); err != nil {
		return err
	}
	if _, service := normalized.Request.Input.Subject.Executor.AsServiceTool(); service {
		execution, err := validateRegisteredRootInput(normalized.Request.Input)
		if err != nil {
			return err
		}
		if err := validateServiceScheduledRecordBounds(normalized.Request.Input, execution.Title, r.toolWorkflowQueue); err != nil {
			return err
		}
		if execution.Spec.Confirmation != nil {
			if err := validateServiceConfirmationBounds(normalized.Request.Input, execution, r.toolWorkflowQueue); err != nil {
				return err
			}
		}
	}
	return nil
}

// prepareRegisteredRootRequest copies the generated operation request and binds
// its exact native Agent declaration or compact service execution contract.
func (r *Runtime) prepareRegisteredRootRequest(sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) (engine.WorkflowStartRequest, error) {
	settings, err := exactOperationOptions(opts)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	policy := settings.input.Policy
	encoded, err := genregistry.EncodeRegisteredInvocation(invocation)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	retained, err := genregistry.DecodeRegisteredInvocation(encoded)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	root, ok := retained.Invocation.Invocation.AsRoot()
	if !ok {
		return engine.WorkflowStartRequest{}, errors.New("registered root requires root invocation")
	}
	if native, ok := retained.Target.Target.AsNative(); ok {
		resolution, err := registrycontract.Resolve(resolved)
		if err != nil {
			return engine.WorkflowStartRequest{}, err
		}
		if native.Toolset != resolved.Toolset.Name {
			return engine.WorkflowStartRequest{}, errors.New("native target differs from selected revision")
		}
		binding, err := resolution.Select(registry, tools.Ident(native.Tool))
		if err != nil {
			return engine.WorkflowStartRequest{}, err
		}
		for _, declaration := range resolved.Toolset.Tools {
			if declaration.Name != native.Tool {
				continue
			}
			if declaration.ConsumerContract.Agent == nil {
				return engine.WorkflowStartRequest{}, errors.New("native target requires Agent declaration")
			}
			route := declaration.ConsumerContract.Agent
			input := &api.RunInput{Policy: policy, Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent(route.Executor))}, RunID: root.RunID, SessionID: sessionID, RegisteredInvocation: retained, ToolRegistry: binding, Labels: cloneLabels(labels)}
			input.TurnID, err = lifecycle.RegisteredRunTurnID(input.Subject, input.RunID, "")
			if err != nil {
				return engine.WorkflowStartRequest{}, err
			}
			if _, err := registeredAgentDeclaration(input); err != nil {
				return engine.WorkflowStartRequest{}, err
			}
			launch, err := encodeWorkflowLaunch(WorkflowOptions{Memo: memo})
			if err != nil {
				return engine.WorkflowStartRequest{}, err
			}
			return engine.WorkflowStartRequest{ID: root.RunID, Workflow: route.Workflow, TaskQueue: route.Queue, Input: input, Memo: launch.memo, RootExecutionTarget: settings.launch.rootExecutionTarget}, nil
		}
		return engine.WorkflowStartRequest{}, errors.New("native operation absent from retained revision")
	}
	if r.toolWorkflowQueue == "" {
		return engine.WorkflowStartRequest{}, errors.New("service-tool workflow queue is required")
	}
	source, ok := retained.Target.Target.AsService()
	if !ok {
		return engine.WorkflowStartRequest{}, errors.New("registered service root requires service target")
	}
	resolution, err := registrycontract.Resolve(resolved)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	if source.Toolset != resolved.Toolset.Name || source.RegistrationToken != resolved.RegistrationToken {
		return engine.WorkflowStartRequest{}, errors.New("registered target differs from selected registration")
	}
	serviceContract, err := resolution.SelectServiceContract(tools.Ident(source.Tool), policy != nil && policy.TextOnly)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorServiceTool(&genrunidentity.ServiceToolSubject{Registry: registry, Tool: source.Tool})}
	turnID, err := lifecycle.RegisteredRunTurnID(subject, root.RunID, "")
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	input := &api.RunInput{
		Policy:               policy,
		Subject:              subject,
		RunID:                root.RunID,
		SessionID:            sessionID,
		TurnID:               turnID,
		RegisteredInvocation: retained,
		ServiceContract:      serviceContract,
		Labels:               cloneLabels(labels),
	}
	launch, err := encodeWorkflowLaunch(WorkflowOptions{Memo: memo})
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	request := engine.WorkflowStartRequest{
		ID:                  root.RunID,
		Workflow:            registeredRootWorkflow,
		TaskQueue:           r.toolWorkflowQueue,
		Input:               input,
		Memo:                launch.memo,
		RootExecutionTarget: settings.launch.rootExecutionTarget,
	}
	if _, err := validateRegisteredRootInput(input); err != nil {
		if errors.Is(err, ErrMissingLabels) {
			return engine.WorkflowStartRequest{}, &submissionRejection{request: request, err: err}
		}
		return engine.WorkflowStartRequest{}, err
	}
	return request, nil
}

// prepareLegacyRegisteredServiceRequest reconstructs the pre-upgrade direct
// ToolRegistry start request for digest matching on conflict or repair only.
// Remove once all pre-upgrade service starts have reached terminal state.
func (r *Runtime) prepareLegacyRegisteredServiceRequest(sessionID, registry string, resolved *genregistry.ResolvedToolset, invocation *genregistry.RegisteredInvocation, labels map[string]string, memo map[string]any, opts ...RunOption) (engine.WorkflowStartRequest, error) {
	settings, err := exactOperationOptions(opts)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	encoded, err := genregistry.EncodeRegisteredInvocation(invocation)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	retained, err := genregistry.DecodeRegisteredInvocation(encoded)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	root, ok := retained.Invocation.Invocation.AsRoot()
	if !ok {
		return engine.WorkflowStartRequest{}, errors.New("registered root requires root invocation")
	}
	source, ok := retained.Target.Target.AsService()
	if !ok {
		return engine.WorkflowStartRequest{}, errors.New("registered service root requires service target")
	}
	resolution, err := registrycontract.Resolve(resolved)
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	binding, err := resolution.Select(registry, tools.Ident(source.Tool))
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	subject := genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorServiceTool(&genrunidentity.ServiceToolSubject{Registry: registry, Tool: source.Tool})}
	turnID, err := lifecycle.RegisteredRunTurnID(subject, root.RunID, "")
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	input := &api.RunInput{
		Policy:               settings.input.Policy,
		Subject:              subject,
		RunID:                root.RunID,
		SessionID:            sessionID,
		TurnID:               turnID,
		RegisteredInvocation: retained,
		ToolRegistry:         binding,
		Labels:               cloneLabels(labels),
	}
	launch, err := encodeWorkflowLaunch(WorkflowOptions{Memo: memo})
	if err != nil {
		return engine.WorkflowStartRequest{}, err
	}
	return engine.WorkflowStartRequest{
		ID:                  root.RunID,
		Workflow:            registeredRootWorkflow,
		TaskQueue:           r.toolWorkflowQueue,
		Input:               input,
		Memo:                launch.memo,
		RootExecutionTarget: settings.launch.rootExecutionTarget,
	}, nil
}

// validateRegisteredRootInput rejects mixed Agent state and checks the exact
// complete service arguments against the retained execution contract before the
// worker sends the selected operation to its provider. Provider-injected fields
// remain excluded from caller input.
func validateRegisteredRootInput(input *api.RunInput) (*registrycontract.ServiceExecution, error) {
	if input == nil {
		return nil, errors.New("registered input is required")
	}
	if err := validateExactOperationPolicy(input.Policy); err != nil {
		return nil, err
	}
	if _, err := genrunidentity.EncodeRunSubject(&input.Subject); err != nil {
		return nil, fmt.Errorf("registered service subject: %w", err)
	}
	subject, ok := input.Subject.Executor.AsServiceTool()
	if !ok {
		return nil, errors.New("registered service root requires service subject")
	}
	if input.Operation != nil || input.Continuation != nil || input.TurnID != "" || input.ParentRunID != "" || input.ParentAgentID != "" || input.ParentToolCallID != "" || input.Tool != "" || len(input.ToolArgs) != 0 || len(input.Metadata) != 0 {
		return nil, errors.New("registered service root cannot include Agent or duplicate operation state")
	}
	if _, err := genregistry.EncodeRegisteredInvocation(input.RegisteredInvocation); err != nil {
		return nil, err
	}
	request := input.RegisteredInvocation
	root, ok := request.Invocation.Invocation.AsRoot()
	if !ok || root.RunID == "" {
		return nil, errors.New("registered service operation requires original root identity")
	}
	selected, ok := request.Target.Target.AsService()
	if !ok {
		return nil, errors.New("registered service operation requires service target")
	}
	hasContract := len(input.ServiceContract) != 0
	hasBinding := input.ToolRegistry != nil
	if hasContract && hasBinding {
		return nil, errors.New("registered service root cannot include both service contract and registry binding")
	}
	if !hasContract && !hasBinding {
		return nil, errors.New("registered service root requires a service contract or registry binding")
	}
	textOnly := input.Policy != nil && input.Policy.TextOnly
	var (
		resolution *registrycontract.ServiceExecution
		err        error
	)
	if hasContract {
		if subject.Tool != selected.Tool {
			return nil, errors.New("registered service subject and retained target differ")
		}
		resolution, err = registrycontract.ReadServiceContract(input.ServiceContract, tools.Ident(subject.Tool), selected.Toolset, selected.RegistrationToken, textOnly)
		if err != nil {
			return nil, err
		}
	} else {
		// Legacy direct-binding reader: remove once all pre-upgrade service runs
		// and suspended checkpoints have reached terminal state.
		resolution, err = registrycontract.ReadServiceExecution(input.ToolRegistry, tools.Ident(subject.Tool), textOnly)
		if err != nil {
			return nil, err
		}
		if subject.Registry != input.ToolRegistry.Registry || subject.Tool != selected.Tool || selected.Toolset != resolution.Toolset || selected.RegistrationToken != resolution.RegistrationToken {
			return nil, errors.New("registered service subject and retained target differ")
		}
	}
	if _, err := resolution.Spec.ExecutionPayloadCodec.FromJSON(request.Arguments); err != nil {
		return nil, fmt.Errorf("registered arguments: %w", err)
	}
	for _, label := range resolution.RequiredLabels {
		if input.Labels[label] == "" {
			return nil, fmt.Errorf("%w: registered operation requires label %q", ErrMissingLabels, label)
		}
	}
	return resolution, nil
}

// validateRunStartRecordBounds verifies that the RunStarted run-log record and
// its RootStart/OneShotStart storage activity command fit their physical limits.
func validateRunStartRecordBounds(input *api.RunInput, digest [32]byte) error {
	labels := input.Labels
	if _, isAgent := input.Subject.Executor.AsAgent(); isAgent {
		labels = agentStartLabels(labels, input.Policy != nil && input.Policy.TextOnly)
	}
	event := hooks.NewRunStartedEvent(input.RunID, input.Subject, input.SessionID, "", "", labels)
	record, err := encodeValidatedHookRecord(event, input.TurnID, formatWorkflowRecordEventKey(input.RunID, 1))
	if err != nil {
		return err
	}
	copyInput := *input
	if copyInput.SeedEndID == "" {
		copyInput.SeedEndID = storage.EmptySeedEndID
	}
	command, err := runStartStorageCommand(&copyInput, digest, []*RecordActivityInput{record})
	if err != nil {
		return err
	}
	_, err = workflowcodec.NewDataConverter().ToPayload(command)
	return err
}

// validateServiceScheduledRecordBounds verifies that the initial
// ToolCallScheduled record for a service root and its Append storage command
// fit their physical limits before acceptance.
func validateServiceScheduledRecordBounds(input *api.RunInput, title, queue string) error {
	root, _ := input.RegisteredInvocation.Invocation.Invocation.AsRoot()
	subject, _ := input.Subject.Executor.AsServiceTool()
	scheduled := newToolCallScheduledEvent(input.RunID, input.Subject, input.SessionID, ToolCall{
		TextOnly:   input.Policy != nil && input.Policy.TextOnly,
		Name:       tools.Ident(subject.Tool),
		ToolCallID: root.RunID,
		Payload:    input.RegisteredInvocation.Arguments,
	}, queue, "", 0)
	scheduled.DisplayHint = title
	record, err := encodeValidatedHookRecord(scheduled, "", "")
	if err != nil {
		return err
	}
	_, err = workflowcodec.NewDataConverter().ToPayload(appendStorageCommand(record))
	return err
}

// validateServiceConfirmationBounds renders a design-time confirmation plan and
// verifies that both the suspended RunOutput and its Suspension storage command
// fit within engine.MaxPayloadBytes before acceptance.
func validateServiceConfirmationBounds(input *api.RunInput, resolution *registrycontract.ServiceExecution, queue string) error {
	plan, err := renderSpecConfirmation(resolution.Spec, input.RegisteredInvocation.Arguments)
	if err != nil {
		return err
	}
	denied, err := EncodeCanonicalToolResult(resolution.Spec, plan.DeniedResult, nil)
	if err != nil {
		return err
	}
	root, _ := input.RegisteredInvocation.Invocation.Invocation.AsRoot()
	subject, _ := input.Subject.Executor.AsServiceTool()
	state := &registeredRootState{
		queue: queue,
		call:  registeredRootCallInput(input),
		confirmation: &api.PendingConfirmation{
			ID:         root.RunID + "/confirmation",
			Title:      plan.Title,
			Prompt:     plan.Prompt,
			ToolName:   tools.Ident(subject.Tool),
			ToolCallID: root.RunID,
			Payload:    input.RegisteredInvocation.Arguments,
		},
		denied: denied,
	}
	suspension, err := registeredRootSuspension(input, state)
	if err != nil {
		return err
	}
	if _, err := contract.CopyRunOutput(&api.RunOutput{Subject: input.Subject, RunID: input.RunID, Suspension: suspension}); err != nil {
		return err
	}
	command, err := buildRunSuspensionCommand(input, suspension, recordDispatchMetadata{
		TimestampMS: validationTimestampMS,
	})
	if err != nil {
		return err
	}
	_, err = workflowcodec.NewDataConverter().ToPayload(command)
	return err
}

// encodeValidatedHookRecord encodes a hook event for preflight size checking
// and wraps run-log payload budget overflows with *engine.PayloadSizeError.
func encodeValidatedHookRecord(evt hooks.Event, turnID, eventKey string) (*RecordActivityInput, error) {
	payload, err := hooks.EncodeRecordPayload(evt)
	if err != nil {
		return nil, err
	}
	if len(payload) > workflowcodec.MaxRecordPayloadBytes {
		return nil, fmt.Errorf(
			"runtime: hook payload exceeds budget (%d > %d bytes, type=%s, run_id=%s): %w",
			len(payload),
			workflowcodec.MaxRecordPayloadBytes,
			evt.Type(),
			evt.RunID(),
			&engine.PayloadSizeError{Limit: workflowcodec.MaxRecordPayloadBytes},
		)
	}
	return prepareHookRecordInputWithMetadata(evt, turnID, recordDispatchMetadata{
		EventKey:    eventKey,
		TimestampMS: validationTimestampMS,
	})
}

func (h settledWorkflowHandle) Wait(ctx context.Context) (*api.RunOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h.completion.Status == engine.RunStatusCompleted {
		return contract.CopyRunOutput(h.completion.Output)
	}
	if h.completion.WorkflowError != nil {
		return nil, h.completion.WorkflowError
	}
	if h.completion.Status == engine.RunStatusCanceled {
		return nil, context.Canceled
	}
	return nil, errors.New("settled workflow failed without error")
}

func (h settledWorkflowHandle) Cancel(ctx context.Context) error {
	return ctx.Err()
}
