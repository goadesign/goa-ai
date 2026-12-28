// Package runtime implements the core orchestration engine for goa-ai agents.
// It coordinates workflow execution, planner invocations, tool scheduling, policy
// enforcement, memory persistence, and event streaming. The Runtime instance serves
// as the central registry for agents, toolsets, models, and manages their lifecycle
// through durable workflow execution (typically via Temporal).
//
// Key responsibilities:
//   - Agent and toolset registration with validation
//   - Workflow lifecycle management (start, execute, resume)
//   - Policy enforcement (caps, timeouts, tool filtering)
//   - Memory persistence via hook subscriptions
//   - Event streaming and telemetry integration
//   - Tool execution and JSON codec management
//
// The Runtime is thread-safe and can be used concurrently to register agents
// and execute workflows. Production deployments typically configure the Runtime
// with a durable workflow engine, one host-provided runtime store, and a
// durable memory store.
//
// Example usage: use AgentClient for execution.
//
//	rt := runtime.New(runtimeStore, runtime.WithEngine(temporalEngine))
//	if err := rt.RegisterAgent(ctx, agentReg); err != nil {
//		log.Fatal(err)
//	}
//	client := rt.MustClient(agent.Ident("service.agent"))
//	out, err := client.Run(ctx, "s1", messages)
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"

	genregistry "goa.design/goa-ai/registry/gen/registry"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	bedrock "goa.design/goa-ai/features/model/bedrock"
	openai "goa.design/goa-ai/features/model/openai"
	vertexprovider "goa.design/goa-ai/features/model/vertex"
	"goa.design/goa-ai/internal/registrycall"
	"goa.design/goa-ai/internal/registrycontract"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	agent "goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/engine"
	engineinmem "goa.design/goa-ai/runtime/agent/engine/inmem"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
	"goa.design/goa-ai/runtime/agent/memory"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/policy"
	"goa.design/goa-ai/runtime/agent/prompt"
	"goa.design/goa-ai/runtime/agent/reminder"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/runlog"
	rthints "goa.design/goa-ai/runtime/agent/runtime/hints"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/storage"
	"goa.design/goa-ai/runtime/agent/stream"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
	"google.golang.org/genai"
)

type (
	// HintOverrideFunc can override the call hint for a tool invocation.
	//
	// Contract:
	//   - Returning (hint, true) selects hint as the DisplayHint, even when a DSL
	//     template exists.
	//   - Returning ("", false) indicates no override applies and the runtime should
	//     use its default behavior.
	//   - The payload value is the typed payload decoded via the tool payload codec
	//     when possible; it may be nil when decoding fails.
	HintOverrideFunc func(ctx context.Context, tool tools.Ident, payload any) (hint string, ok bool)

	// ToolMetadataLookup resolves canonical policy metadata for a tool identifier.
	// Generated registrations should provide this so the runtime can reuse
	// generation-time metadata instead of reconstructing it from specs.
	ToolMetadataLookup func(name tools.Ident) (policy.ToolMetadata, bool)

	// Runtime orchestrates agent workflows, policy enforcement, memory persistence,
	// and event streaming. It serves as the central registry for agents, toolsets,
	// and models. All public methods are thread-safe and can be called concurrently.
	//
	// The Runtime coordinates with several subsystems:
	//   - Workflow engine (Temporal) for durable execution
	//   - Policy engine for runtime caps and tool filtering
	//   - Memory store for transcript persistence
	//   - Event bus (hooks) for observability and streaming
	//   - Telemetry subsystems (logging, metrics, tracing)
	//
	// Lifecycle:
	//  1. Construct with New()
	//  2. Register agents, toolsets, and models
	//  3. Start workflows via AgentClient (Run or Start)
	//
	// The Runtime automatically subscribes to hooks for memory persistence and
	// stream publishing when MemoryStore or WithStream are configured.
	Runtime struct {
		toolWorkflowQueue string
		// Engine is the workflow backend adapter (Temporal by default).
		Engine engine.Engine
		// MemoryStore persists run transcripts and annotations.
		Memory memory.Store
		// PromptRegistry resolves prompt specs and optional scoped overrides.
		PromptRegistry *prompt.Registry
		// Store persists run lifecycle state, continuation checkpoints, and
		// ordered run records in one transaction boundary.
		Store storage.Store
		// Policy evaluates allowlists and caps per planner turn.
		Policy policy.Engine
		// Bus is the bus used for streaming runtime events.
		Bus hooks.Bus
		// streamSubscriber sends selected hook events to the sink configured with
		// WithStream. It is invoked from hookActivity so stream emission can be
		// made fatal while a session is active.
		streamSubscriber *stream.Subscriber
		// registryCallOptions applies this runtime's telemetry and stream
		// configuration to every dynamically selected registry executor.
		registryCallOptions []registrycall.Option

		logger  telemetry.Logger
		metrics telemetry.Metrics
		tracer  telemetry.Tracer

		// captureGenAIMessages records chat messages with typed media summaries
		// on model spans when enabled via WithCaptureGenAIMessages.
		captureGenAIMessages bool

		mu        sync.RWMutex
		agents    map[agent.Ident]AgentRegistration
		toolsets  map[string]ToolsetRegistration
		toolSpecs map[tools.Ident]tools.ToolSpec
		// registryDeclarations holds the pre-compiled generated registry
		// declaration that registered agents supplied for each tool name.
		registryDeclarations    map[tools.Ident]*registrycontract.CompiledDeclaration
		imageSources            *imageSourceRegistry
		registries              map[string]registryConnection
		agentToolResolvers      map[agent.Ident]AgentToolResolver
		agentOperationProviders map[agent.Ident]agentOperationProvider
		// toolDefinitions retains the ordinary and supported text-only input
		// validators compiled when a tool specification is first registered.
		toolDefinitions map[tools.Ident]compiledToolDefinition
		// toolsetNames maps each global tool name to the one registered toolset
		// that executes it in this runtime.
		toolsetNames map[tools.Ident]string
		// policyToolMetadata stores canonical per-tool policy metadata resolved at
		// registration time from generated lookups or, for manual registrations,
		// derived once from the supplied specs.
		policyToolMetadata map[tools.Ident]policy.ToolMetadata
		// parsed tool payload schemas cached by tool name for hint building
		toolSchemas map[string]map[string]any
		models      map[string]model.Client

		// Per-agent tool specs registered during agent registration for introspection.
		agentToolSpecs map[agent.Ident][]tools.ToolSpec

		// registrationMu keeps registration methods serialized from
		// validation through engine callbacks and registry updates.
		registrationMu contextLock

		// registrationClosed rejects new registrations when Seal begins. An
		// already-admitted registration may finish while Seal waits for it.
		registrationClosed atomic.Bool

		// activationComplete caches successful sealing. Failed calls leave this
		// false so a later caller can invoke the engine sealer again.
		activationComplete atomic.Bool

		// sealMu permits one engine sealer call at a time. Other Seal callers
		// can end their wait when their own contexts end.
		sealMu contextLock

		// storageActivityRegistered tracks whether the runtime storage activity has
		// been registered with the engine.
		storageActivityRegistered bool
		// agentChildActivitiesRegistered records which Agents have input preparation
		// installed on their declared worker queue.
		agentChildActivitiesRegistered map[agent.Ident]struct{}
		// continuationActivityRegistered makes the saved-page read available
		// before workflows choose recovery or finalization.
		continuationActivityRegistered bool

		// storageActivityTimeout overrides the StartToClose timeout used for
		// `runtime.store`. Zero means use the runtime default.
		storageActivityTimeout time.Duration

		// reminders manages run-scoped system reminders used for backstage
		// guidance (safety, correctness, workflow) injected into prompts by
		// planners. It is internal to the runtime; planners interact with it
		// via PlannerContext.
		reminders *reminder.Engine

		// toolConfirmation configures runtime-enforced confirmation for selected tools.
		// It is used to require explicit operator approval before executing certain tools.
		// See ToolConfirmationConfig for details.
		toolConfirmation *ToolConfirmationConfig

		hintOverrides map[tools.Ident]HintOverrideFunc
	}

	// Options configures the Runtime instance. All fields are optional except Engine
	// for production deployments. Noop implementations are substituted for nil Logger,
	// Metrics, and Tracer. A default in-memory event bus is created if Hooks is nil.
	Options struct {
		toolWorkflowQueue string
		imageSources      *imageSourceRegistry
		// Engine is the workflow backend adapter (Temporal by default).
		Engine engine.Engine
		// MemoryStore persists run transcripts and annotations.
		MemoryStore memory.Store
		// PromptStore resolves scoped prompt overrides. When nil, prompt rendering
		// uses baseline registered PromptSpecs only.
		PromptStore prompt.Store
		// Policy evaluates allowlists and caps per planner turn.
		Policy policy.Engine
		// Hooks is the Pulse-backed bus used for streaming runtime events.
		Hooks hooks.Bus
		// Logger emits structured logs (usually backed by Clue).
		Logger telemetry.Logger
		// Metrics records counters/histograms for runtime operations.
		Metrics telemetry.Metrics
		// Tracer emits spans for planner/tool execution.
		Tracer telemetry.Tracer

		// CaptureGenAIMessages records input and accepted output chat messages on
		// model spans, plus retained tool arguments on model-rejection error
		// events. Typed media parts omit their payloads and source metadata.
		// Captured text and tool values can include quoted media information
		// from history compression. Reasoning and signatures are excluded.
		// Capture is disabled by default; applications own the decision to record
		// user content and tool arguments. Full errors, including validation
		// causes, are recorded independently of this option without filtering.
		CaptureGenAIMessages bool

		// StorageActivityTimeout overrides the StartToClose timeout for
		// `runtime.store`. Zero means use the runtime default.
		StorageActivityTimeout time.Duration

		// ToolConfirmation configures runtime-enforced confirmation overrides for selected
		// tools (for example, requiring explicit operator approval before executing
		// additional tools that are not marked with design-time Confirmation).
		ToolConfirmation *ToolConfirmationConfig

		// HintOverrides optionally overrides DSL-authored call hints for specific tools
		// when streaming tool_start events.
		HintOverrides map[tools.Ident]HintOverrideFunc

		streamSink    stream.Sink
		streamProfile stream.StreamProfile
	}

	// RuntimeOption configures the runtime via functional options passed to NewWith.
	RuntimeOption func(*Options)

	// AgentRegistration bundles the generated assets for an agent. This struct is
	// produced by codegen and passed to RegisterAgent to make an agent available
	// for execution.
	AgentRegistration struct {
		// Definition is the immutable generated contract shared with callers.
		Definition AgentDefinition
		// Planner is the concrete planner implementation for the agent.
		Planner planner.Planner
		// WorkflowHandler runs the agent workflow on the local worker.
		WorkflowHandler engine.WorkflowFunc
		// PlanActivityName names the activity used for PlanStart.
		PlanActivityName string
		// PlanActivityOptions describes retry/timeout behavior for the PlanStart activity.
		PlanActivityOptions engine.ActivityOptions
		// ResumeActivityName names the activity used for PlanResume.
		ResumeActivityName string
		// ResumeActivityOptions describes retry/timeout behavior for the PlanResume activity.
		ResumeActivityOptions engine.ActivityOptions
		// ExecuteToolActivity is the logical name of the registered ExecuteTool activity.
		ExecuteToolActivity string
		// ExecuteToolActivityOptions describes retry/timeout/queue for the ExecuteTool activity.
		// When set, these options are applied to all service-backed tool activities
		// scheduled by this agent. Agent-as-tool executions run as child workflows.
		ExecuteToolActivityOptions engine.ActivityOptions
		// Policy configures caps, time budgets, and missing-field behavior for the agent.
		Policy RunPolicy
		// PromptSpecs lists baseline prompt declarations owned by this agent.
		// RegisterAgent validates and registers them in Runtime.PromptRegistry.
		PromptSpecs []prompt.PromptSpec
	}

	// ToolsetRegistration holds the metadata and execution logic for a toolset.
	// Ordinary toolsets provide Execute for every tool in the set. Agent toolsets
	// provide AgentTool instead, so the workflow can prepare and start child runs
	// with its exact saved history. Codegen generates both kinds of registration.
	//
	// The Execute function is the core dispatch mechanism for toolsets that run
	// inside activities or other non-workflow contexts. For inline toolsets, the
	// runtime may invoke Execute directly from the workflow loop.
	ToolsetRegistration struct {
		// Name is the qualified toolset name (e.g., "service.toolset_name").
		Name string

		// Description provides human-readable context for tooling.
		Description string

		// ToolMetadataLookup resolves canonical policy metadata for tools in this
		// registration. Generated toolsets should provide this so runtime policy
		// evaluation can consume generation-time metadata directly.
		ToolMetadataLookup ToolMetadataLookup

		// Execute invokes the concrete tool implementation for a given tool call.
		// Returns the durable tool result plus an optional current-batch user
		// clarification request owned by the runtime.
		//
		// For service-based tools, codegen generates this function to call service clients.
		// For agent-tools (Exports), generated registrations set Inline=true and
		// populate AgentTool so the workflow runtime can start nested agents as child
		// workflows and adapt their RunOutput into a ToolResult. Execute must be nil
		// for those registrations.
		// For custom/server-side tools, users provide their own implementation.
		Execute func(ctx context.Context, call *ToolCall) (*ToolExecutionResult, error)

		// Specs enumerates the codecs associated with each tool in the set.
		// Used by the runtime for JSON marshaling/unmarshaling and schema validation.
		Specs []tools.ToolSpec

		// ActivityRetryPolicy overrides the agent policy for this executable binding.
		// Nil uses the agent policy. Remote MCP bindings use one total attempt so
		// an uncertain network outcome cannot repeat a side effect automatically.
		ActivityRetryPolicy *engine.RetryPolicy

		// TaskQueue optionally overrides the queue used when scheduling this toolset's activities.
		TaskQueue string

		// Inline indicates that tools in this toolset execute inside the workflow
		// context (not as activities). For agent-as-tool, the workflow starts the
		// provider as a child workflow. Service-backed
		// toolsets should leave this false so calls run as activities (isolation/retries).
		Inline bool

		// CallHints optionally provides precompiled templates for call display hints
		// keyed by tool ident. The runtime installs these with the toolset so sinks
		// can render concise, domain-authored labels.
		CallHints map[tools.Ident]*template.Template

		// ResultHints optionally provides precompiled templates for result previews
		// keyed by tool ident. Templates receive the runtime-owned preview wrapper
		// where semantic data is available under `.Result` and bounded metadata
		// under `.Bounds`. The runtime installs these with the toolset so sinks can
		// render concise result previews.
		ResultHints map[tools.Ident]*template.Template

		// ResultMaterializer enriches typed tool results before the runtime encodes
		// them for hooks, workflow boundaries, or callers. When nil, the runtime
		// publishes the tool result exactly as produced by the executor.
		ResultMaterializer ResultMaterializer

		// DecodeInExecutor instructs the runtime to pass raw JSON payloads through to
		// the executor without pre-decoding. The executor must decode using generated
		// codecs. Defaults to false.
		DecodeInExecutor bool

		// TelemetryBuilder can be provided to build or enrich telemetry consistently
		// across transports. When set, the runtime may invoke it with timing/context.
		TelemetryBuilder func(ctx context.Context, meta ToolCallMeta, tool tools.Ident, start, end time.Time, extras map[string]any) *telemetry.ToolTelemetry

		// AgentTool, when non-nil, carries configuration for agent-as-tool toolsets.
		// It is populated by NewAgentToolsetRegistration so the workflow runtime can
		// start nested agent runs with the exact parent history. Registrations with
		// AgentTool must not also set Execute.
		AgentTool *AgentToolConfig
	}

	// RunPolicy configures per-agent runtime behavior (caps and time budgets).
	// These values are evaluated during workflow execution to enforce limits and prevent
	// runaway tool loops or budget overruns.
	RunPolicy struct {
		// MaxToolCalls caps the total number of budgeted (non-bookkeeping) tool
		// invocations per run. Zero means the cap is not configured.
		MaxToolCalls int

		// MaxRecoveryTurns caps consecutive additional planner activities
		// scheduled to recover rejected tool or model output. Successful budgeted
		// tool work resets the count. Zero uses the runtime default of three.
		MaxRecoveryTurns int

		// TimeBudget is the active-time budget for planner and tool work within
		// the run (0 = unlimited). The workflow runtime enforces this deadline;
		// time between continuation workflows does not consume it and no engine
		// run timeout is derived.
		TimeBudget time.Duration

		// FinalizerGrace reserves time to produce a last assistant message after
		// TimeBudget is exhausted. Zero uses the runtime default.
		FinalizerGrace time.Duration

		// OnMissingFields controls behavior when validation indicates missing fields:
		// "finalize" | "await_clarification" | "resume"
		OnMissingFields MissingFieldsAction

		// History transforms messages in each actual model request using that
		// request's destination counter. It can truncate or compress
		// history while preserving system prompts and logical turn boundaries.
		History HistoryPolicy

		// Cache configures automatic prompt cache checkpoint placement.
		Cache CachePolicy

		// Thinking is the agent's reasoning choice for its planner model calls.
		// The runtime copies it into each request sent through
		// planner.PlannerContext.PlannerModelClient that leaves Request.Thinking
		// nil. A request that names its own Thinking is sent unchanged, and
		// requests sent through ModelClient, typed completions, and history
		// summaries never receive it. Nil leaves the choice to each request and
		// then to the provider. Registration rejects an invalid value and keeps
		// its own copy.
		Thinking *model.ThinkingOptions
	}

	// CachePolicy configures automatic cache checkpoint placement for an agent.
	// The runtime applies this policy to model requests by populating
	// model.Request.Cache when it is nil so planners do not need to thread
	// CacheOptions through every call site. Providers that do not support
	// caching ignore these options.
	CachePolicy struct {
		// AfterSystem places a checkpoint after all system messages.
		AfterSystem bool

		// AfterTools places a checkpoint after tool definitions. Not all
		// providers support tool-level checkpoints (e.g., Nova does not).
		AfterTools bool
	}

	// RunOption configures one run and the settings used to launch its workflow.
	// Only options returned by this package can implement this interface, which
	// keeps the option contract stable when private preparation details change.
	// Exact-operation methods accept WithTextOnly and WithRootExecutionTarget.
	// Other options, including nil, are rejected. Nil options panic for ordinary runs.
	RunOption interface {
		apply(*runStart)
	}

	// runOption adapts the package's option functions to RunOption.
	runOption func(*runStart)

	// textOnlyOption identifies the one caller restriction accepted by exact operations.
	textOnlyOption bool

	// rootExecutionTargetOption carries the exact worker build for a root start.
	rootExecutionTargetOption engine.WorkerDeploymentVersion

	// preparationOption cannot change checkpoint-owned continuation values.
	preparationOption struct{ commandID, attemptID string }

	// workflowLaunchSettings contains the queue and encoded metadata submitted
	// to the workflow engine. These values never become workflow input.
	workflowLaunchSettings struct {
		rootExecutionTarget *engine.WorkerDeploymentVersion
		taskQueue           string
		memo                map[string]engine.EncodedValue
		searchAttributes    map[string]any
	}

	// runStart keeps engine launch settings separate from the workflow input.
	runStart struct {
		preparationCommand    string
		preparationAttempt    string
		input                 RunInput
		messages              []*model.Message
		renderedPrompts       []prompt.RenderEvent
		options               WorkflowOptions
		launch                workflowLaunchSettings
		withoutPriorReasoning bool
	}
)

// MissingFieldsAction controls behavior when a tool validation error indicates
// missing fields.  It is string-backed for JSON friendliness. Empty value means
// unspecified (planner decides).
type MissingFieldsAction string

const (
	// MissingFieldsFinalize instructs the runtime to finalize immediately
	// when fields are missing.
	MissingFieldsFinalize MissingFieldsAction = "finalize"
	// MissingFieldsAwaitClarification ends the workflow with a user clarification request.
	MissingFieldsAwaitClarification MissingFieldsAction = "await_clarification"
	// MissingFieldsResume instructs the runtime to continue and surface hints to the planner.
	MissingFieldsResume MissingFieldsAction = "resume"
)

const (
	// Opinionated defaults applied when activity timeouts are unspecified.
	defaultPlanActivityTimeout        = 2 * time.Minute
	defaultResumeActivityTimeout      = 2 * time.Minute
	defaultExecuteToolActivityTimeout = 2 * time.Minute
	defaultAgentChildActivityTimeout  = 2 * time.Minute
	defaultStorageActivityTimeout     = 15 * time.Second
)

// defaultRetriedActivityPolicy returns the runtime's standard infrastructure
// retry policy for activities whose logical work is now replay-safe by
// contract. Planner/tool business errors still surface in typed results rather
// than escaping as activity failures.
func defaultRetriedActivityPolicy() engine.RetryPolicy {
	return engine.RetryPolicy{
		MaxAttempts:        3,
		InitialInterval:    time.Second,
		BackoffCoefficient: 2,
	}
}

var (
	// Typed error sentinels for common invalid states.
	ErrAgentNotFound       = errors.New("agent not found")
	ErrEngineNotConfigured = errors.New("runtime engine not configured")
	ErrInvalidConfig       = errors.New("invalid configuration")
	ErrMissingSessionID    = errors.New("session id is required")
	ErrSessionNotAllowed   = errors.New("session id is not allowed")
	// ErrPreparedRunRejected means a prepared run could not be serialized for
	// storage, its stored bytes are invalid, or its request does not match the
	// client that will start it. Prepare and PrepareOneShot return request
	// validation errors directly because no stored bytes have been created or
	// parsed yet.
	ErrPreparedRunRejected = errors.New("prepared run rejected before workflow start")
	// ErrContinuationRejected means the saved checkpoint or submitted response
	// cannot start a successor workflow. The runtime returns it before asking the
	// workflow engine to start that successor.
	ErrContinuationRejected = errors.New("continuation rejected before workflow start")
	ErrWorkflowStartFailed  = errors.New("workflow start failed")
	ErrRegistrationClosed   = errors.New("registration closed after first run")
	ErrMissingLabels        = errors.New("run start: missing required labels")
)

// WithoutPriorReasoning excludes private reasoning from the initial messages of
// a new run. Use it when those messages contain completed conversation turns:
// their visible content and tool exchanges remain, but ThinkingParts and native
// reasoning continuation data do not. Caller messages are never modified.
//
// This option is consumed during preparation, before the initial messages are
// serialized. It does not change how new reasoning is recorded, how an active
// tool exchange continues, or how PrepareContinuation restores a suspended run.
// Without this option, initial reasoning is preserved. It does not translate
// other provider-specific content into a different provider's format.
func WithoutPriorReasoning() RunOption {
	return runOption(func(start *runStart) { start.withoutPriorReasoning = true })
}

// WithPreparation supplies the original application command and upload attempt.
// The application records both before uploading; lease transfers keep the same
// attempt until the preparation owner settles publication versus abandonment.
func WithPreparation(commandID, attemptID string) RunOption {
	if commandID == "" || attemptID == "" {
		panic("runtime: preparation command and attempt IDs are required")
	}
	return preparationOption{commandID: commandID, attemptID: attemptID}
}

// WithRunID sets the RunID on the constructed RunInput.
func WithRunID(id string) RunOption {
	return runOption(func(start *runStart) { start.input.RunID = id })
}

// WithLabels merges the provided labels into the constructed RunInput.
func WithLabels(labels map[string]string) RunOption {
	return runOption(func(start *runStart) { start.input.Labels = mergeLabels(start.input.Labels, labels) })
}

// WithTurnID sets the TurnID on the constructed RunInput.
func WithTurnID(id string) RunOption {
	return runOption(func(start *runStart) { start.input.TurnID = id })
}

// WithMetadata merges the provided metadata into the constructed RunInput.
func WithMetadata(meta map[string]any) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if len(meta) == 0 {
			return
		}
		if in.Metadata == nil {
			in.Metadata = make(map[string]any, len(meta))
		}
		for k, v := range meta {
			in.Metadata[k] = v
		}
	})
}

// WithRenderedPrompts records prompts whose rendered text is already included
// in the published initial history. The accepted workflow records them before
// planner work.
func WithRenderedPrompts(events []prompt.RenderEvent) RunOption {
	return runOption(func(start *runStart) {
		start.renderedPrompts = clonePromptRenderEvents(events)
	})
}

// WithRootExecutionTarget selects the exact worker deployment and build for
// this root workflow start. Retries and completion repair must use the same value.
// Child workflows continue to use their own generated routes.
func WithRootExecutionTarget(target engine.WorkerDeploymentVersion) RunOption {
	return rootExecutionTargetOption(target)
}

// WithTaskQueue sets the worker queue used to launch this run.
func WithTaskQueue(name string) RunOption {
	return runOption(func(start *runStart) {
		start.options.TaskQueue = name
	})
}

// WithMemo adds values to the workflow engine memo for this run.
func WithMemo(m map[string]any) RunOption {
	return runOption(func(start *runStart) {
		if start.options.Memo == nil {
			start.options.Memo = make(map[string]any, len(m))
		}
		for k, v := range m {
			start.options.Memo[k] = v
		}
	})
}

// WithSearchAttributes adds indexed workflow engine values for this run.
func WithSearchAttributes(sa map[string]any) RunOption {
	return runOption(func(start *runStart) {
		if start.options.SearchAttributes == nil {
			start.options.SearchAttributes = make(map[string]any, len(sa))
		}
		maps.Copy(start.options.SearchAttributes, sa)
	})
}

// WithTiming sets run-level timing overrides in a single structured option.
// Budget is the semantic run budget; Plan and Tools are attempt budgets. Zero-
// valued fields are ignored.
func WithTiming(t Timing) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		if t.Budget > 0 {
			in.Policy.TimeBudget = t.Budget
		}
		if t.Plan > 0 {
			in.Policy.PlanTimeout = t.Plan
		}
		if t.Tools > 0 {
			in.Policy.ToolTimeout = t.Tools
		}
		if len(t.PerToolTimeout) > 0 {
			if in.Policy.PerToolTimeout == nil {
				in.Policy.PerToolTimeout = make(map[tools.Ident]time.Duration, len(t.PerToolTimeout))
			}
			for k, v := range t.PerToolTimeout {
				in.Policy.PerToolTimeout[k] = v
			}
		}
	})
}

// WithProviderRetryBudget enables durable recovery of proven temporary model
// failures before output publication. The duration includes failed attempts and
// retry waits across the run and its continuations, separately from active work.
// Planners must keep side effects in runtime-owned tools, not planner code.
func WithProviderRetryBudget(d time.Duration) RunOption {
	return runOption(func(start *runStart) {
		if start.input.Policy == nil {
			start.input.Policy = &PolicyOverrides{}
		}
		start.input.Policy.ProviderRetryBudget = d
	})
}

// WithLimitTerminalPlans sets the complete terminal tool-call set used when
// this run reaches a configured time, tool-call, or recovery-turn limit.
func WithLimitTerminalPlans(plans LimitTerminalPlans) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.LimitTerminalPlans = cloneLimitTerminalPlans(&plans)
	})
}

// WithRunMaxToolCalls sets a per-run cap on total tool executions.
// The caller must supply a positive override value; omit the option to use the
// agent's design default.
func WithRunMaxToolCalls(n int) RunOption {
	if n <= 0 {
		panic("runtime: WithRunMaxToolCalls requires n > 0")
	}
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.MaxToolCalls = n
	})
}

// WithRunMaxRecoveryTurns caps consecutive replacement planner activities for
// one run. The caller must supply a positive override value; omit the option
// to use the agent's design default.
func WithRunMaxRecoveryTurns(n int) RunOption {
	if n <= 0 {
		panic("runtime: WithRunMaxRecoveryTurns requires n > 0")
	}
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.MaxRecoveryTurns = n
	})
}

// WithRunCompletionTool requires one budgeted tool to succeed before the run
// can complete. Its first successful execution ends the run without a final
// planner response; attempts and correctable failures retain normal cap and
// recovery semantics.
func WithRunCompletionTool(id tools.Ident) RunOption {
	if id == "" {
		panic("runtime: WithRunCompletionTool requires a tool identifier")
	}
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.CompletionTool = id
	})
}

// WithRunTimeBudget sets the active-time budget for planner and tool work.
// Time between continuation workflows does not consume the budget, and the
// runtime does not derive an engine run timeout. Zero means no override.
func WithRunTimeBudget(d time.Duration) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.TimeBudget = d
	})
}

// WithRunFinalizerGrace reserves time to produce a final assistant message after
// the run's semantic TimeBudget is exhausted. Zero means no override.
func WithRunFinalizerGrace(d time.Duration) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.FinalizerGrace = d
	})
}

// WithRestrictToTool restricts candidate tools to a single tool for the run.
func WithRestrictToTool(id tools.Ident) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.RestrictToTool = id
	})
}

// WithTextOnly accepts an immutable restriction to ordinary messages and domain
// data for this run. The runtime propagates it to every child and continuation.
func WithTextOnly(enabled bool) RunOption {
	return textOnlyOption(enabled)
}

// WithTagPolicyClauses sets explicit tag-policy clauses on the run policy.
func WithTagPolicyClauses(clauses []TagPolicyClause) RunOption {
	return runOption(func(start *runStart) {
		in := &start.input
		if in.Policy == nil {
			in.Policy = &PolicyOverrides{}
		}
		in.Policy.TagClauses = cloneTagPolicyClauses(clauses)
	})
}

// apply updates the private run values owned by the runtime package.
func (option preparationOption) apply(start *runStart) {
	start.preparationCommand = option.commandID
	start.preparationAttempt = option.attemptID
}

// apply stores the caller restriction in the run input used by ordinary Agent runs.
func (option textOnlyOption) apply(start *runStart) {
	if start.input.Policy == nil {
		start.input.Policy = &PolicyOverrides{}
	}
	start.input.Policy.TextOnly = bool(option)
}

// apply retains an independent exact-build selection outside workflow input.
func (option rootExecutionTargetOption) apply(start *runStart) {
	target := engine.WorkerDeploymentVersion(option)
	start.launch.rootExecutionTarget = &target
}

func (option runOption) apply(start *runStart) {
	option(start)
}

// newFromOptions constructs a Runtime using the provided options. Internal helper
// used by the public New(...RuntimeOption) constructor.
func newFromOptions(store storage.Store, opts Options) *Runtime {
	if store == nil {
		panic("runtime: storage store is required")
	}
	if opts.ToolConfirmation != nil {
		if err := opts.ToolConfirmation.validate(); err != nil {
			panic(err)
		}
	}
	bus := opts.Hooks
	if bus == nil {
		bus = hooks.NewBus()
	}
	eng := opts.Engine
	if eng == nil {
		eng = engineinmem.New()
	}
	metrics := opts.Metrics
	if metrics == nil {
		metrics = telemetry.NoopMetrics{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = telemetry.NoopLogger{}
	}
	tracer := opts.Tracer
	if tracer == nil {
		tracer = telemetry.NoopTracer{}
	}
	rt := &Runtime{
		Engine:                 eng,
		toolWorkflowQueue:      opts.toolWorkflowQueue,
		Memory:                 opts.MemoryStore,
		PromptRegistry:         prompt.NewRegistry(opts.PromptStore),
		Store:                  store,
		Policy:                 opts.Policy,
		Bus:                    bus,
		storageActivityTimeout: opts.StorageActivityTimeout,
		logger:                 logger,
		metrics:                metrics,
		tracer:                 tracer,
		registryCallOptions: []registrycall.Option{
			registrycall.WithLogger(logger),
			registrycall.WithTracer(tracer),
		},
		captureGenAIMessages: opts.CaptureGenAIMessages,
		agents:               make(map[agent.Ident]AgentRegistration),
		toolsets:             make(map[string]ToolsetRegistration),
		toolSpecs:            make(map[tools.Ident]tools.ToolSpec),
		imageSources:         opts.imageSources,
		toolDefinitions:      make(map[tools.Ident]compiledToolDefinition),
		toolsetNames:         make(map[tools.Ident]string),
		policyToolMetadata:   make(map[tools.Ident]policy.ToolMetadata),
		toolSchemas:          make(map[string]map[string]any),
		models:               make(map[string]model.Client),
		agentToolSpecs:       make(map[agent.Ident][]tools.ToolSpec),
		reminders:            reminder.NewEngine(),
		toolConfirmation:     opts.ToolConfirmation,
		hintOverrides:        opts.HintOverrides,
	}
	// Install runtime-owned toolsets before any agent registration so planners
	// and transcripts can rely on a stable tool vocabulary.
	rt.mu.Lock()
	unavailable := toolUnavailableToolsetRegistration()
	rt.addToolsetLocked(unavailable, mustToolDefinitions(unavailable.Specs))
	rt.mu.Unlock()
	if _, err := bus.Register(hooks.SubscriberFunc(rt.recordGenAITelemetryEvent)); err != nil {
		panic(fmt.Errorf("register GenAI telemetry subscriber: %w", err))
	}
	if rt.Memory != nil {
		memSub := hooks.SubscriberFunc(func(ctx context.Context, event hooks.Event) error {
			executor, isAgent := event.Subject().Executor.AsAgent()
			if !isAgent {
				return nil
			}
			var memEvent memory.Event
			switch evt := event.(type) {
			case *hooks.ToolCallScheduledEvent:
				memEvent = memory.NewEvent(time.UnixMilli(evt.Timestamp()), memory.ToolCallData{
					ToolCallID:            evt.ToolCallID,
					ParentToolCallID:      evt.ParentToolCallID,
					ToolName:              evt.ToolName,
					PayloadJSON:           evt.Payload,
					Queue:                 evt.Queue,
					ExpectedChildrenTotal: evt.ExpectedChildrenTotal,
				}, nil)
				return rt.Memory.AppendEvents(ctx, string(executor), evt.RunID(), memEvent)
			case *hooks.ToolResultReceivedEvent:
				errorMessage := ""
				if evt.Failure != nil {
					errorMessage = evt.Failure.Error.Error()
				}
				memEvent = memory.NewEvent(time.UnixMilli(evt.Timestamp()), memory.ToolResultData{
					ToolCallID:       evt.ToolCallID,
					ParentToolCallID: evt.ParentToolCallID,
					ToolName:         evt.ToolName,
					ResultJSON:       evt.ResultJSON,
					Preview:          evt.ResultPreview,
					Bounds:           evt.Bounds,
					Duration:         evt.Duration,
					ErrorMessage:     errorMessage,
				}, nil)
				return rt.Memory.AppendEvents(ctx, string(executor), evt.RunID(), memEvent)
			case *hooks.AssistantMessageEvent:
				memEvent = memory.NewEvent(time.UnixMilli(evt.Timestamp()), memory.AssistantMessageData{
					Message:    evt.Message,
					Structured: evt.Structured,
				}, nil)
				return rt.Memory.AppendEvents(ctx, string(executor), evt.RunID(), memEvent)
			case *hooks.ThinkingBlockEvent:
				memEvent = memory.NewEvent(time.UnixMilli(evt.Timestamp()), memory.ThinkingData{
					Text:         evt.Text,
					Signature:    evt.Signature,
					Redacted:     evt.Redacted,
					ContentIndex: evt.ContentIndex,
					Final:        evt.Final,
				}, nil)
				return rt.Memory.AppendEvents(ctx, string(executor), evt.RunID(), memEvent)
			case *hooks.PlannerNoteEvent:
				memEvent = memory.NewEvent(time.UnixMilli(evt.Timestamp()), memory.PlannerNoteData{
					Note: evt.Note,
				}, evt.Labels)
				return rt.Memory.AppendEvents(ctx, string(executor), evt.RunID(), memEvent)
			}
			return nil
		})
		if _, err := bus.Register(memSub); err != nil {
			rt.logger.Warn(context.Background(), "failed to register memory subscriber", "err", err)
		}
	}
	if opts.streamSink != nil {
		rt.registryCallOptions = append(rt.registryCallOptions,
			registrycall.WithStreamSink(opts.streamSink, opts.streamProfile))
		streamSub, err := stream.NewSubscriber(
			opts.streamSink,
			opts.streamProfile,
		)
		if err != nil {
			panic(fmt.Errorf("runtime: create stream subscriber: %w", err))
		}
		rt.streamSubscriber = streamSub
	}
	return rt
}

// New constructs a Runtime using the required host-owned store and functional
// options. It installs an in-memory engine, no-op telemetry, and an in-process
// event bus when callers do not provide them.
func New(store storage.Store, opts ...RuntimeOption) *Runtime {
	var o Options
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return newFromOptions(store, o)
}

// WithEngine sets the workflow engine.
func WithEngine(e engine.Engine) RuntimeOption { return func(o *Options) { o.Engine = e } }

// WithStorageActivityTimeout sets the StartToClose timeout for `runtime.store`.
// This activity applies every runtime Store command outside workflow code.
//
// d must be greater than zero.
func WithStorageActivityTimeout(d time.Duration) RuntimeOption {
	if d <= 0 {
		panic("runtime: storage activity timeout must be greater than zero")
	}
	return func(o *Options) { o.StorageActivityTimeout = d }
}

// WithMemoryStore sets the memory store.
func WithMemoryStore(m memory.Store) RuntimeOption { return func(o *Options) { o.MemoryStore = m } }

// WithPromptStore sets the prompt override store.
func WithPromptStore(s prompt.Store) RuntimeOption { return func(o *Options) { o.PromptStore = s } }

// WithPolicy sets the policy engine.
func WithPolicy(p policy.Engine) RuntimeOption { return func(o *Options) { o.Policy = p } }

// WithStream sets the stream sink and selects which runtime events it receives.
// It panics when sink is nil or profile enables no events because either value
// would leave the runtime unable to honor the configured stream contract.
func WithStream(s stream.Sink, profile stream.StreamProfile) RuntimeOption {
	if s == nil {
		panic("runtime: stream sink is required")
	}
	if profile == (stream.StreamProfile{}) {
		panic("runtime: stream profile must enable at least one event")
	}
	return func(o *Options) {
		o.streamSink = s
		o.streamProfile = profile
	}
}

// WithHooks sets the event bus.
func WithHooks(b hooks.Bus) RuntimeOption { return func(o *Options) { o.Hooks = b } }

// WithLogger sets the logger.
func WithLogger(l telemetry.Logger) RuntimeOption { return func(o *Options) { o.Logger = l } }

// WithMetrics sets the metrics recorder.
func WithMetrics(m telemetry.Metrics) RuntimeOption { return func(o *Options) { o.Metrics = m } }

// WithTracer sets the tracer.
func WithTracer(t telemetry.Tracer) RuntimeOption { return func(o *Options) { o.Tracer = t } }

// WithCaptureGenAIMessages enables input and accepted output chat-message
// recording on model spans, and retained tool arguments on model-rejection
// error events. Typed media parts omit their payloads and source metadata.
// Text and tool values remain verbatim, including citation records and document
// locations quoted by history compression. Reasoning and signatures are excluded.
// Applications own capture, sampling, exporter limits, and retention policy for
// these potentially sensitive values. Full errors, including validation causes,
// are recorded independently of this option without filtering.
func WithCaptureGenAIMessages(enabled bool) RuntimeOption {
	return func(o *Options) { o.CaptureGenAIMessages = enabled }
}

// WithToolConfirmation configures runtime-enforced confirmation for selected tools.
func WithToolConfirmation(cfg *ToolConfirmationConfig) RuntimeOption {
	return func(o *Options) { o.ToolConfirmation = cfg }
}

// WithHintOverrides configures per-tool call hint overrides.
//
// When provided, overrides take precedence over DSL-authored CallHint templates
// when streaming tool_start events. Only tools present in the map are considered.
func WithHintOverrides(m map[tools.Ident]HintOverrideFunc) RuntimeOption {
	return func(o *Options) { o.HintOverrides = m }
}

// Seal closes the registration phase and activates engines that stage worker
// handlers until the runtime is fully configured. Worker deployments should call
// Seal after registering all toolsets and agents, before serving traffic. When
// waiting for registration or another Seal, callers can end their wait through
// ctx. The engine sealer runs synchronously with that same context and must
// honor it. Temporal SDK Start does not accept a context, so the caller starting
// that worker can still wait past its deadline.
//
// Successful Seal calls are idempotent. The first call closes registration so
// later registration calls fail even if this caller's wait or activation fails.
// Already-admitted registration may finish. Callers may retry Seal after a
// context-limited activation failure. A cached success returns nil even when
// the new caller's context has ended.
func (r *Runtime) Seal(ctx context.Context) error {
	r.registrationClosed.Store(true)
	if r.activationComplete.Load() {
		return nil
	}

	if err := r.sealMu.LockContext(ctx); err != nil {
		if r.activationComplete.Load() {
			return nil
		}
		return err
	}
	defer r.sealMu.Unlock()
	if r.activationComplete.Load() {
		return nil
	}
	if err := r.validateSealedRegistration(ctx); err != nil {
		return err
	}

	// Registration is now closed and complete. Call the engine without either
	// registry lock, while keeping other engine sealer calls serialized.
	if sealer, ok := r.Engine.(engine.RegistrationSealer); ok {
		if err := sealer.SealRegistration(ctx); err != nil {
			return err
		}
	}

	r.activationComplete.Store(true)
	return nil
}

// RegisterAgent validates the registration, registers workflows and activities with
// the engine, and stores the agent metadata for later lookup. Returns an error if
// required fields are missing or if engine registration fails.
//
// All agents must be registered before workflows can be started. Generated code
// calls this during initialization.
func (r *Runtime) RegisterAgent(ctx context.Context, reg AgentRegistration) error {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()

	r.mu.RLock()
	if r.registrationClosed.Load() {
		r.mu.RUnlock()
		return ErrRegistrationClosed
	}
	r.mu.RUnlock()
	if !reg.Definition.valid() {
		return fmt.Errorf("%w: missing agent definition", ErrInvalidConfig)
	}
	if reg.Planner == nil {
		return fmt.Errorf("%w: missing planner", ErrInvalidConfig)
	}
	if reg.WorkflowHandler == nil {
		return fmt.Errorf("%w: missing workflow handler", ErrInvalidConfig)
	}
	if reg.ExecuteToolActivity == "" {
		return fmt.Errorf("%w: missing execute tool activity name", ErrInvalidConfig)
	}
	if reg.PlanActivityName == "" {
		return fmt.Errorf("%w: missing plan activity name", ErrInvalidConfig)
	}
	if reg.ResumeActivityName == "" {
		return fmt.Errorf("%w: missing resume activity name", ErrInvalidConfig)
	}
	if err := validateRunPolicy(reg.Policy); err != nil {
		return err
	}
	if reg.Policy.Thinking != nil {
		// Planner activities read the registered policy concurrently, so later
		// writes through the caller's pointer must not reach it.
		thinking := *reg.Policy.Thinking
		reg.Policy.Thinking = &thinking
	}
	if err := requireSingleAttemptPlannerActivity("plan", &reg.PlanActivityOptions); err != nil {
		return err
	}
	if err := requireSingleAttemptPlannerActivity("resume", &reg.ResumeActivityOptions); err != nil {
		return err
	}
	if err := validateSpecs(reg.Definition.specs, reg.Definition.metadataFor); err != nil {
		return err
	}
	definitions, err := r.validateToolSpecRegistrations(toolSpecRegistration{
		specs:  reg.Definition.specs,
		lookup: reg.Definition.metadataFor,
	})
	if err != nil {
		return err
	}
	if err := r.validateRegistryDeclarations(reg.Definition); err != nil {
		return err
	}
	if len(reg.PromptSpecs) > 0 {
		if r.PromptRegistry == nil {
			return fmt.Errorf("%w: prompt registry is not configured", ErrInvalidConfig)
		}
		if err := r.PromptRegistry.ValidateSpecs(reg.PromptSpecs); err != nil {
			return err
		}
	}
	if r.Engine == nil {
		return ErrEngineNotConfigured
	}
	if err := r.ensureStorageActivityRegistered(ctx); err != nil {
		return err
	}
	if err := r.Engine.RegisterAgentOperationActivity(ctx, agentOperationActivityName(reg.Definition.route.ID), engine.ActivityOptions{Queue: reg.Definition.route.DefaultTaskQueue, StartToCloseTimeout: defaultPlanActivityTimeout, RetryPolicy: defaultRetriedActivityPolicy()}, r.prepareAgentOperationActivity); err != nil {
		return err
	}
	if err := r.ensureAgentChildActivityRegistered(ctx, reg.Definition.route); err != nil {
		return err
	}
	if err := r.ensureContinuationActivityRegistered(ctx); err != nil {
		return err
	}

	// Apply runtime-owned attempt defaults after queue rebasing. Engine-specific
	// queue-wait and liveness mechanics are derived inside the engine adapter.
	if reg.PlanActivityOptions.StartToCloseTimeout == 0 {
		reg.PlanActivityOptions.StartToCloseTimeout = defaultPlanActivityTimeout
	}
	if reg.ResumeActivityOptions.StartToCloseTimeout == 0 {
		reg.ResumeActivityOptions.StartToCloseTimeout = defaultResumeActivityTimeout
	}
	if reg.ExecuteToolActivityOptions.StartToCloseTimeout == 0 {
		reg.ExecuteToolActivityOptions.StartToCloseTimeout = defaultExecuteToolActivityTimeout
	}

	// Register untyped workflow; Temporal adapter wraps with workflow.Context and
	// we coerce input to *RunInput inside WorkflowHandler. This preserves engine
	// boundaries and avoids leaking Temporal types here.
	if err := r.Engine.RegisterWorkflow(ctx, engine.WorkflowDefinition{
		Name:      reg.Definition.route.WorkflowName,
		TaskQueue: reg.Definition.route.DefaultTaskQueue,
		Handler:   reg.WorkflowHandler,
	}); err != nil {
		return err
	}
	// Cancellation jobs share this agent's worker queue. The existing one-second
	// infrastructure interval limits observations of one outstanding request;
	// it does not cap cleanup lifetime or remote Task retention.
	cancellationOptions := engine.ActivityOptions{
		Queue:               reg.Definition.route.DefaultTaskQueue,
		StartToCloseTimeout: defaultStorageActivityTimeout,
		RetryPolicy:         defaultRetriedActivityPolicy(),
	}
	cancellationOptions.RetryPolicy.MaxAttempts = 0
	cancellationOptions.RetryPolicy.UnlimitedAttempts = true
	if err := r.Engine.RegisterCancellationWorkflow(ctx, reg.Definition.route.WorkflowName+".cancel", cancellationOptions, r.cancellationActivity); err != nil {
		return err
	}
	// Register typed activities for planner (start/resume) and execute_tool.
	if reg.PlanActivityName != "" {
		if err := r.Engine.RegisterPlannerActivity(ctx,
			reg.PlanActivityName,
			reg.PlanActivityOptions,
			r.PlanStartActivity); err != nil {
			return err
		}
	}
	if reg.ResumeActivityName != "" {
		if err := r.Engine.RegisterPlannerActivity(ctx,
			reg.ResumeActivityName,
			reg.ResumeActivityOptions,
			r.PlanResumeActivity,
		); err != nil {
			return err
		}
	}
	if reg.ExecuteToolActivity != "" {
		if err := r.Engine.RegisterExecuteToolActivity(ctx,
			reg.ExecuteToolActivity,
			reg.ExecuteToolActivityOptions,
			r.ExecuteToolActivity,
		); err != nil {
			return err
		}
	}

	for _, spec := range reg.PromptSpecs {
		if err := r.PromptRegistry.Register(spec); err != nil {
			return err
		}
	}

	r.mu.Lock()
	r.agents[reg.Definition.route.ID] = reg
	r.addToolSpecsLocked(reg.Definition.specs, reg.Definition.metadataFor, definitions)
	r.addRegistryDeclarationsLocked(reg.Definition)
	// Store only tools this agent may execute. Exported tools describe how
	// other agents call this one and must not enter its planner catalog.
	specs := make([]tools.ToolSpec, 0, len(reg.Definition.executableTools))
	for _, name := range reg.Definition.executableTools {
		specs = append(specs, reg.Definition.specByName[name])
	}
	r.agentToolSpecs[reg.Definition.route.ID] = specs
	r.mu.Unlock()

	return nil
}

func requireSingleAttemptPlannerActivity(name string, opts *engine.ActivityOptions) error {
	retry := opts.RetryPolicy
	if retry.UnlimitedAttempts || retry.MaxAttempts > 1 {
		return fmt.Errorf(
			"%w: %s activity cannot retry after streaming model output",
			ErrInvalidConfig,
			name,
		)
	}
	if retry.InitialInterval != 0 || retry.BackoffCoefficient != 0 {
		return fmt.Errorf(
			"%w: %s activity single-attempt policy cannot configure retry backoff",
			ErrInvalidConfig,
			name,
		)
	}
	opts.RetryPolicy = engine.RetryPolicy{MaxAttempts: 1}
	return nil
}

// validateAgentExecutionSupportLocked proves that every tool an agent may
// execute has one registered toolset before workers begin polling.
func (r *Runtime) validateAgentExecutionSupportLocked() error {
	for _, registration := range r.agents {
		for _, name := range registration.Definition.executableTools {
			if _, ok := r.toolsetNames[name]; !ok {
				return fmt.Errorf(
					"%w: agent %q has no executor for tool %q",
					ErrInvalidConfig,
					registration.Definition.route.ID,
					name,
				)
			}
		}
	}
	return nil
}

// validateSealedRegistration waits for admitted registrations and checks their
// complete registry before the engine starts polling.
func (r *Runtime) validateSealedRegistration(ctx context.Context) error {
	if err := r.registrationMu.LockContext(ctx); err != nil {
		return err
	}
	defer r.registrationMu.Unlock()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.validateAgentExecutionSupportLocked()
}

// RegisterAgent owns the registration lock during this call. Release the
// registry state lock before calling the engine, then mark success so later
// agent registrations reuse this activity.
func (r *Runtime) ensureStorageActivityRegistered(ctx context.Context) error {
	r.mu.Lock()
	if r.storageActivityRegistered {
		r.mu.Unlock()
		return nil
	}
	timeout := defaultStorageActivityTimeout
	if r.storageActivityTimeout > 0 {
		timeout = r.storageActivityTimeout
	}
	opts := engine.ActivityOptions{
		StartToCloseTimeout: timeout,
		RetryPolicy:         defaultRetriedActivityPolicy(),
	}
	if opts.StartToCloseTimeout == 0 {
		opts.StartToCloseTimeout = timeout
	}
	r.mu.Unlock()
	if err := r.Engine.RegisterStorageActivity(ctx, storageActivityName, opts, r.executeStorageCommand); err != nil {
		return err
	}
	r.mu.Lock()
	r.storageActivityRegistered = true
	r.mu.Unlock()
	return nil
}

// RegisterAgent owns the registration lock during this call. The engine
// installs the child-input activity without the registry state lock held;
// only a successful call marks the activity registered.
func (r *Runtime) ensureAgentChildActivityRegistered(ctx context.Context, route AgentRoute) error {
	r.mu.Lock()
	if _, registered := r.agentChildActivitiesRegistered[route.ID]; registered {
		r.mu.Unlock()
		return nil
	}
	opts := engine.ActivityOptions{
		Queue:               route.DefaultTaskQueue,
		StartToCloseTimeout: defaultAgentChildActivityTimeout,
		RetryPolicy:         defaultRetriedActivityPolicy(),
	}
	r.mu.Unlock()
	if err := r.Engine.RegisterAgentChildActivity(ctx, agentChildPreparationActivityName(route.ID), opts, r.prepareAgentChildActivity); err != nil {
		return err
	}
	r.mu.Lock()
	if r.agentChildActivitiesRegistered == nil {
		r.agentChildActivitiesRegistered = make(map[agent.Ident]struct{})
	}
	r.agentChildActivitiesRegistered[route.ID] = struct{}{}
	r.mu.Unlock()
	return nil
}

// RegisterToolset registers a toolset outside of agent registration. Feature
// modules use it to expose shared tools. Agent-tool specs are accepted only
// with inline child-agent execution, matching agent identities, and a complete
// child-workflow route. Any invalid spec rejects the whole registration.
func (r *Runtime) RegisterToolset(ts ToolsetRegistration) error {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()

	r.mu.RLock()
	if r.registrationClosed.Load() {
		r.mu.RUnlock()
		return ErrRegistrationClosed
	}
	r.mu.RUnlock()
	if ts.Name == "" {
		return errors.New("toolset name is required")
	}
	if ts.ActivityRetryPolicy != nil {
		if ts.Inline {
			return errors.New("inline toolset cannot configure activity retries")
		}
		if err := engine.ValidateWorkflowLaunchSettings(0, *ts.ActivityRetryPolicy); err != nil {
			return fmt.Errorf("toolset retry policy: %w", err)
		}
	}
	if err := validateToolsetSpecs(ts); err != nil {
		return err
	}
	if ts.AgentTool == nil && ts.Execute == nil {
		return errors.New("toolset execute function is required")
	}
	if ts.AgentTool != nil && ts.Execute != nil {
		return fmt.Errorf("%w: agent toolset %q must not define an execute function", ErrInvalidConfig, ts.Name)
	}
	r.mu.RLock()
	_, exists := r.toolsets[ts.Name]
	r.mu.RUnlock()
	if exists {
		return fmt.Errorf("%w: toolset %q is already registered", ErrInvalidConfig, ts.Name)
	}
	if err := r.validateToolsetRoutes(ts); err != nil {
		return err
	}
	definitions, err := r.validateToolSpecRegistrations(toolSpecRegistration{
		specs:  ts.Specs,
		lookup: ts.ToolMetadataLookup,
	})
	if err != nil {
		return err
	}
	ts = cloneToolsetRegistration(ts)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addToolsetLocked(ts, definitions)
	return nil
}

func validateToolsetSpecs(ts ToolsetRegistration) error {
	if err := validateSpecs(ts.Specs, ts.ToolMetadataLookup); err != nil {
		return err
	}
	if err := validateAgentToolRegistration(ts); err != nil {
		return err
	}
	if ts.AgentTool == nil {
		return nil
	}
	if len(ts.Specs) == 0 {
		agentID := ""
		if ts.AgentTool != nil && ts.AgentTool.Definition.valid() {
			agentID = string(ts.AgentTool.Definition.route.ID)
		}
		if agentID != "" {
			return fmt.Errorf("%w: agent toolset %q (agent=%s) requires tool specs/codecs", ErrInvalidConfig, ts.Name, agentID)
		}
		return fmt.Errorf("%w: agent toolset %q requires tool specs/codecs", ErrInvalidConfig, ts.Name)
	}
	return nil
}

// validateAgentToolRegistration requires every spec and its toolset execution
// configuration to agree on whether the tool runs a child agent. It rejects the
// whole registration when any agent tool lacks one complete child-workflow
// route. Generated specs identify agent tools explicitly; names and toolset
// labels do not determine this behavior.
func validateAgentToolRegistration(ts ToolsetRegistration) error {
	for _, spec := range ts.Specs {
		if ts.AgentTool != nil && !spec.IsAgentTool {
			return fmt.Errorf(
				"%w: agent toolset %q requires tool %q to be marked as an agent tool",
				ErrInvalidConfig,
				ts.Name,
				spec.Name,
			)
		}
		if !spec.IsAgentTool {
			continue
		}
		if ts.AgentTool == nil {
			return fmt.Errorf(
				"%w: agent tool %q requires agent-tool execution configuration",
				ErrInvalidConfig,
				spec.Name,
			)
		}
		if !ts.Inline {
			return fmt.Errorf(
				"%w: agent tool %q requires inline child-agent execution",
				ErrInvalidConfig,
				spec.Name,
			)
		}
		if spec.AgentID == "" {
			return fmt.Errorf(
				"%w: agent tool %q requires a generated agent id",
				ErrInvalidConfig,
				spec.Name,
			)
		}
		cfg := ts.AgentTool
		if !cfg.Definition.valid() {
			return fmt.Errorf(
				"%w: agent tool %q requires a generated agent definition",
				ErrInvalidConfig,
				spec.Name,
			)
		}
		specAgentID := agent.Ident(spec.AgentID)
		if specAgentID != cfg.Definition.route.ID {
			return fmt.Errorf(
				"%w: agent tool %q agent id %q does not match definition %q",
				ErrInvalidConfig,
				spec.Name,
				specAgentID,
				cfg.Definition.route.ID,
			)
		}
	}
	return nil
}

// validateToolsetRoutes rejects two local executors for the same global tool
// name. A planner call names only the tool, so the runtime could not choose
// between different registrations.
func (r *Runtime) validateToolsetRoutes(ts ToolsetRegistration) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, spec := range ts.Specs {
		if registered, ok := r.toolsetNames[spec.Name]; ok && registered != ts.Name {
			return fmt.Errorf(
				"%w: tool %q is already executed by toolset %q and cannot also be registered by %q",
				ErrInvalidConfig,
				spec.Name,
				registered,
				ts.Name,
			)
		}
	}
	return nil
}

func validateSpecs(specs []tools.ToolSpec, lookup ToolMetadataLookup) error {
	for _, spec := range specs {
		if IsGeneratedContinuationToolName(spec.Name) {
			return fmt.Errorf(
				"%w: tool name %q matches the runtime-generated continuation format %q followed by %d lowercase hexadecimal characters",
				ErrInvalidConfig,
				spec.Name,
				continuationToolNamePrefix,
				continuationToolNameHexLength,
			)
		}
		if spec.TerminalRun && !spec.Bookkeeping {
			return fmt.Errorf("%w: terminal tool %q must also declare bookkeeping", ErrInvalidConfig, spec.Name)
		}
		if lookup == nil {
			if strings.TrimSpace(defaultToolTitle(spec.Name)) == "" {
				return fmt.Errorf("%w: tool %q must have a non-empty display title", ErrInvalidConfig, spec.Name)
			}
			continue
		}
		meta, ok := lookup(spec.Name)
		if !ok {
			return fmt.Errorf("%w: missing policy metadata for tool %q", ErrInvalidConfig, spec.Name)
		}
		if meta.ID != spec.Name {
			return fmt.Errorf("%w: policy metadata id %q does not match tool %q", ErrInvalidConfig, meta.ID, spec.Name)
		}
		if strings.TrimSpace(meta.Title) == "" {
			return fmt.Errorf("%w: policy metadata title for tool %q is required", ErrInvalidConfig, spec.Name)
		}
		if meta.BudgetClass != toolBudgetClass(spec.Bookkeeping) {
			return fmt.Errorf(
				"%w: policy metadata budget class %q does not match tool %q bookkeeping=%t",
				ErrInvalidConfig,
				meta.BudgetClass,
				spec.Name,
				spec.Bookkeeping,
			)
		}
	}
	return nil
}

// RegisterModel registers a ModelClient by identifier for planner lookup. Planners
// can retrieve registered models via AgentContext.ModelClient(). Returns an error
// if the ID is empty or the client is nil.
func (r *Runtime) RegisterModel(id string, client model.Client) error {
	if id == "" {
		return errors.New("model id is required")
	}
	if err := model.ValidateClient(client); err != nil {
		return fmt.Errorf("register model %q: %w", id, err)
	}
	r.mu.Lock()
	r.models[id] = client
	r.mu.Unlock()
	return nil
}

// ModelClient returns a registered model client by ID, if present.
// Callers should check the boolean return to confirm presence.
func (r *Runtime) ModelClient(id string) (model.Client, bool) {
	if id == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.models[id]
	return m, ok
}

// BedrockConfig configures the bedrock-backed model client created by the runtime.
type BedrockConfig struct {
	// DefaultModel is the primary model identifier used for default-class requests.
	DefaultModel string
	// HighModel is the model identifier used for high-reasoning requests.
	HighModel string
	// SmallModel is the model identifier used for small/cheap requests.
	SmallModel string
	// MaxTokens is the default completion token cap.
	MaxTokens int
	// Temperature is the default sampling temperature.
	Temperature float32
}

// OpenAIConfig configures the OpenAI-backed model client created by the runtime.
type OpenAIConfig struct {
	// APIKey authenticates requests to the OpenAI-compatible endpoint.
	APIKey string
	// BaseURL optionally overrides the default OpenAI API base URL.
	BaseURL string
	// DefaultModel is the primary model identifier used for default-class requests.
	DefaultModel string
	// HighModel is the model identifier used for high-reasoning requests.
	HighModel string
	// SmallModel is the model identifier used for small/cheap requests.
	SmallModel string
	// MaxTokens is the default completion token cap.
	MaxTokens int
	// Temperature is the default sampling temperature.
	Temperature float32
}

// VertexConfig configures the Vertex-backed model clients created by the
// runtime. ProjectID and Location identify the Vertex endpoint; model IDs
// are provider-specific (Gemini model names for the Gemini factory, Vertex
// Claude publisher IDs for the Anthropic factory).
type VertexConfig struct {
	// ProjectID is the GCP project hosting the Vertex AI endpoint.
	ProjectID string
	// Location is the Vertex AI region (or "global") serving the endpoint.
	Location string
	// DefaultModel is the primary model identifier used for default-class requests.
	DefaultModel string
	// HighModel is the model identifier used for high-reasoning requests.
	HighModel string
	// SmallModel is the model identifier used for small/cheap requests.
	SmallModel string
	// MaxTokens is the default completion token cap.
	MaxTokens int
	// Temperature is the default sampling temperature.
	Temperature float32
}

// NewBedrockModelClient constructs a model.Client backed by AWS Bedrock.
// Callers must supply the complete canonical transcript in Request.Messages.
func (r *Runtime) NewBedrockModelClient(awsrt *bedrockruntime.Client, cfg BedrockConfig) (model.Client, error) {
	opts := bedrock.Options{
		Runtime:      awsrt,
		DefaultModel: cfg.DefaultModel,
		HighModel:    cfg.HighModel,
		SmallModel:   cfg.SmallModel,
		MaxTokens:    cfg.MaxTokens,
		Temperature:  cfg.Temperature,
		Logger:       r.logger,
	}
	return bedrock.New(awsrt, opts)
}

// NewOpenAIModelClient constructs a model.Client backed by the OpenAI Responses
// API using runtime-owned client construction. Callers must supply the complete
// canonical transcript in Request.Messages.
func (r *Runtime) NewOpenAIModelClient(cfg OpenAIConfig) (model.Client, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("openai: api key is required")
	}
	requestOptions := []option.RequestOption{
		option.WithAPIKey(apiKey),
	}
	if baseURL := strings.TrimSpace(cfg.BaseURL); baseURL != "" {
		requestOptions = append(requestOptions, option.WithBaseURL(baseURL))
	}
	client := openaisdk.NewClient(requestOptions...)
	service := client.Responses
	return openai.New(openai.Options{
		Client:              &service,
		DefaultModel:        cfg.DefaultModel,
		HighModel:           cfg.HighModel,
		SmallModel:          cfg.SmallModel,
		MaxCompletionTokens: cfg.MaxTokens,
		Temperature:         cfg.Temperature,
	})
}

// NewVertexGeminiModelClient creates a Gemini-on-Vertex model client using
// Application Default Credentials. The client is not registered; call
// RegisterModel with the returned client.
func (r *Runtime) NewVertexGeminiModelClient(ctx context.Context, cfg VertexConfig) (model.Client, error) {
	if strings.TrimSpace(cfg.ProjectID) == "" {
		return nil, errors.New("vertex: project id is required")
	}
	if strings.TrimSpace(cfg.Location) == "" {
		return nil, errors.New("vertex: location is required")
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		Backend:  genai.BackendVertexAI,
		Project:  cfg.ProjectID,
		Location: cfg.Location,
	})
	if err != nil {
		return nil, err
	}
	return vertexprovider.New(client.Models, vertexprovider.Options{
		DefaultModel: cfg.DefaultModel,
		HighModel:    cfg.HighModel,
		SmallModel:   cfg.SmallModel,
		MaxTokens:    cfg.MaxTokens,
		Temperature:  cfg.Temperature,
	})
}

// NewVertexAnthropicModelClient creates a Claude-on-Vertex model client
// using Application Default Credentials. The client is not registered; call
// RegisterModel with the returned client.
func (r *Runtime) NewVertexAnthropicModelClient(ctx context.Context, cfg VertexConfig) (model.Client, error) {
	return vertexprovider.NewAnthropicClient(ctx, vertexprovider.AnthropicOptions{
		ProjectID:    cfg.ProjectID,
		Region:       cfg.Location,
		DefaultModel: cfg.DefaultModel,
		HighModel:    cfg.HighModel,
		SmallModel:   cfg.SmallModel,
		MaxTokens:    cfg.MaxTokens,
		Temperature:  float64(cfg.Temperature),
	})
}

// agentByID returns the registered agent by ID if present. The boolean indicates
// whether the agent was found. Intended for internal/runtime use and codegen.
func (r *Runtime) agentByID(id agent.Ident) (AgentRegistration, bool) {
	r.mu.RLock()
	agent, ok := r.agents[id]
	r.mu.RUnlock()
	return agent, ok
}

// ExecuteAgentChild starts a provider agent as a child workflow using its
// generated definition. The child executes its own plan and tool loop and
// returns the output adapted by the caller.
func (r *Runtime) ExecuteAgentChild(
	wfCtx engine.WorkflowContext,
	definition AgentDefinition,
	messages []*model.Message,
	nestedRunCtx run.Context,
) (*RunOutput, error) {
	request := agentChildRequest{
		messages:   messages,
		runContext: nestedRunCtx,
	}
	if _, err := agentChildRunInput(definition, request); err != nil {
		return nil, err
	}
	declaration := storage.SeedDeclaration{
		Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent(string(definition.route.ID)))}, RunID: nestedRunCtx.RunID, SessionID: nestedRunCtx.SessionID,
		CommandID: nestedRunCtx.RunID, AttemptID: nestedRunCtx.RunID, Kind: storage.SeedLiteral,
	}
	if _, err := bindHistoryOperation(wfCtx.Context(), workflowSeedWriter{r: r}, declaration, genregistry.ExecutionInvocation{Invocation: genregistry.NewExecutionInvocationKindTool(&genregistry.ToolInvocation{RunID: nestedRunCtx.ParentRunID, ToolCallID: nestedRunCtx.ParentToolCallID})}); err != nil {
		return nil, err
	}
	writer, err := stageLiteralHistory(wfCtx.Context(), workflowSeedWriter{r: r}, declaration, messages)
	if err != nil {
		return nil, err
	}
	request.seedEndID = writer.endID
	compiled, err := json.Marshal(&api.AgentChildActivitySuccess{SeedEndID: writer.endID, Labels: nestedRunCtx.Labels})
	if err != nil {
		return nil, err
	}
	if err := writer.publish(wfCtx.Context(), compiled); err != nil {
		return nil, err
	}
	return r.executeAgentChild(wfCtx, definition, request)
}

// executeAgentChild starts one fully assembled child request. Prompt versions
// travel with the rendered messages and are stored by the child.
func (r *Runtime) executeAgentChild(
	wfCtx engine.WorkflowContext,
	definition AgentDefinition,
	request agentChildRequest,
) (*RunOutput, error) {
	input, err := agentChildRunInput(definition, request)
	if err != nil {
		return nil, err
	}
	if input.SeedEndID == "" {
		return nil, errors.New("child requires published initial history")
	}
	route := definition.route
	handle, err := wfCtx.StartChildWorkflow(wfCtx.Context(), engine.ChildWorkflowRequest{
		ID:        input.RunID,
		Workflow:  route.WorkflowName,
		TaskQueue: route.DefaultTaskQueue,
		Input:     input,
		// RunTimeout left to engine defaults; parent may cap via policy if desired.
	})
	if err != nil {
		return nil, err
	}
	out, err := awaitAgentChild(wfCtx, handle, wfCtx.Context())
	if err != nil {
		return nil, err
	}
	if err := validateWorkflowOutput(out, input.Subject, input.RunID); err != nil {
		return nil, err
	}
	return out, nil
}

// agentChildRunInput builds and validates the immutable input submitted for a
// child workflow. Every child start path uses this function before asking the
// workflow engine to accept the child ID.
func agentChildRunInput(definition AgentDefinition, request agentChildRequest) (*RunInput, error) {
	if !definition.valid() {
		return nil, errors.New("child agent definition is required")
	}
	nested := request.runContext
	if nested.ParentRunID == "" || nested.ParentAgentID == "" ||
		nested.ParentToolCallID == "" || nested.Tool == "" {
		return nil, errors.New("child run context is incomplete")
	}
	if err := validateRequiredLabels(definition, nested.Labels); err != nil {
		return nil, err
	}
	policy := clonePolicyOverrides(request.policy)
	if nested.TextOnly {
		if policy == nil {
			policy = &PolicyOverrides{}
		}
		policy.TextOnly = true
	}
	return &RunInput{
		Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent(definition.route.ID))},

		RunID:            nested.RunID,
		SessionID:        nested.SessionID,
		TurnID:           nested.TurnID,
		ParentToolCallID: nested.ParentToolCallID,
		ParentRunID:      nested.ParentRunID,
		ParentAgentID:    nested.ParentAgentID,
		Tool:             nested.Tool,
		ToolArgs:         nested.ToolArgs,
		ToolRegistry:     nested.ToolRegistry.Clone(),
		Policy:           policy,
		SeedEndID:        request.seedEndID,
		Labels:           nested.Labels,
	}, nil
}

// prepareRunWithDefinition validates one run against the generated agent
// contract and builds its workflow input and launch settings.
func prepareRunWithDefinition(input *RunInput, launch workflowLaunchSettings, definition AgentDefinition, requireSession bool) (engine.WorkflowStartRequest, error) {
	if !definition.valid() {
		return engine.WorkflowStartRequest{}, fmt.Errorf("%w: invalid agent definition", ErrAgentNotFound)
	}
	if err := validateWorkflowRunInput(input); err != nil {
		if input != nil && input.Continuation != nil {
			return engine.WorkflowStartRequest{}, continuationContractError(err)
		}
		return engine.WorkflowStartRequest{}, err
	}
	executor, _ := input.Subject.Executor.AsAgent()
	if agent.Ident(executor) != definition.route.ID {
		return engine.WorkflowStartRequest{}, fmt.Errorf("%w: input agent %q does not match definition %q", ErrAgentNotFound, executor, definition.route.ID)
	}
	if requireSession {
		if strings.TrimSpace(input.SessionID) == "" {
			return engine.WorkflowStartRequest{}, ErrMissingSessionID
		}
	} else if strings.TrimSpace(input.SessionID) != "" {
		return engine.WorkflowStartRequest{}, ErrSessionNotAllowed
	}
	if input.RunID == "" {
		if requireSession {
			return engine.WorkflowStartRequest{}, errors.New("run id is required for a sessionful workflow")
		}
		input.RunID = generateRunID(string(executor))
	}
	runLabels := input.Labels
	effectivePolicy := input.Policy
	providerOwnsValidation := false
	if input.Continuation != nil {
		checkpoint, err := prepareClientContinuation(input, definition)
		if err != nil {
			return engine.WorkflowStartRequest{}, continuationContractError(err)
		}
		runLabels = checkpoint.Context.Labels
		effectivePolicy = checkpoint.Policy
		providerOwnsValidation = checkpoint.Context.Operation != nil || checkpoint.Context.RegisteredInvocation != nil
		if providerOwnsValidation && launch.taskQueue != "" && launch.taskQueue != definition.route.DefaultTaskQueue {
			return engine.WorkflowStartRequest{}, continuationContractError(errors.New("direct continuation cannot override its retained provider queue"))
		}
	}
	if !providerOwnsValidation {
		if err := validateRequiredLabels(definition, runLabels); err != nil {
			if input.Continuation != nil {
				return engine.WorkflowStartRequest{}, continuationContractError(err)
			}
			return engine.WorkflowStartRequest{}, err
		}
		if effectivePolicy != nil {
			if err := validateCompletionToolPolicyForDefinition(definition, effectivePolicy); err != nil {
				if input.Continuation != nil {
					return engine.WorkflowStartRequest{}, continuationContractError(err)
				}
				return engine.WorkflowStartRequest{}, err
			}
			if err := validateLimitTerminalPlansForDefinition(definition, effectivePolicy.LimitTerminalPlans); err != nil {
				if input.Continuation != nil {
					return engine.WorkflowStartRequest{}, continuationContractError(err)
				}
				return engine.WorkflowStartRequest{}, err
			}
		}
	}
	req := engine.WorkflowStartRequest{
		ID:                  input.RunID,
		Workflow:            definition.route.WorkflowName,
		TaskQueue:           definition.route.DefaultTaskQueue,
		RootExecutionTarget: launch.rootExecutionTarget,
		Input:               input,
		// RunTimeout is intentionally left zero (engine-unbounded): active-time
		// enforcement is owned by the workflow's Budget and Hard deadlines
		// (workflow_loop.go). External-input requests end the
		// workflow and store the remaining durations for the next workflow, so an
		// engine-level ceiling would only add a competing mid-turn deadline.
	}
	if launch.taskQueue != "" {
		req.TaskQueue = launch.taskQueue
	}
	req.Memo = launch.memo
	req.SearchAttributes = cloneMetadata(launch.searchAttributes)
	if requireSession {
		if v, ok := req.SearchAttributes["SessionID"]; ok && v != input.SessionID {
			return engine.WorkflowStartRequest{}, fmt.Errorf("workflow search attribute SessionID=%v does not match session id %q", v, input.SessionID)
		}
	} else if req.SearchAttributes != nil {
		if _, ok := req.SearchAttributes["SessionID"]; ok {
			return engine.WorkflowStartRequest{}, fmt.Errorf("workflow search attribute SessionID is not allowed for one-shot runs")
		}
	}
	return req, nil
}

// startWorkflow closes registration and submits one fully validated request.
// Activation and engine failures share the stable workflow start error.
func (r *Runtime) startWorkflow(ctx context.Context, req engine.WorkflowStartRequest) (engine.WorkflowHandle, error) {
	if err := r.Seal(ctx); err != nil {
		return nil, fmt.Errorf("%w: activate workflow engine: %w", ErrWorkflowStartFailed, err)
	}
	handle, err := r.Engine.StartWorkflow(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkflowStartFailed, err)
	}
	return handle, nil
}

// encodeWorkflowLaunch converts caller values into the exact values sent to
// the workflow engine. The workflow input never contains these settings.
func encodeWorkflowLaunch(options WorkflowOptions) (workflowLaunchSettings, error) {
	memo, err := startrecipe.EncodeMemo(options.Memo)
	if err != nil {
		return workflowLaunchSettings{}, err
	}
	return workflowLaunchSettings{
		taskQueue:        options.TaskQueue,
		memo:             memo,
		searchAttributes: cloneMetadata(options.SearchAttributes),
	}, nil
}

// validateRequiredLabels fails fast, before any workflow or activity runs,
// when the caller-supplied run labels omit a key that a label-backed
// Inject() field requires. The generated definition carries the complete list
// to local workers and remote callers, so both reject the same invalid start.
func validateRequiredLabels(definition AgentDefinition, labels map[string]string) error {
	if len(definition.requiredLabels) == 0 {
		return nil
	}
	var missing []string
	for _, key := range definition.requiredLabels {
		if _, ok := labels[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: agent %q requires label(s) %v; call WithLabels(...) with these keys when starting the run",
		ErrMissingLabels, definition.route.ID, missing)
}

// CancelRun delivers the reason to a running workflow or accepts a durable
// cancellation job for saved suspended work. An empty root suspension closes
// continuation directly while preserving its historical result. The job follows the successor
// accepted by storage and performs cleanup without another client request.
// Successful delivery acknowledges ownership; it does not wait for cleanup.
// Repeating cancellation of a relinquished suspension needs no further work.
// Competing requests that are still choosing a cancellation reason conflict.
// A run that never started or already settled needs no further work.
func (r *Runtime) CancelRun(ctx context.Context, req CancelRequest) error {
	if req.RunID == "" {
		return errors.New("run id is required")
	}
	if req.Reason == "" {
		return errors.New("cancel reason is required")
	}
	requester, ok := r.Engine.(engine.CancellationRequester)
	if !ok || requester == nil {
		return errors.New("engine does not support durable cancellation")
	}
	err := requester.RequestCancellation(ctx, req.RunID, req)
	if err == nil {
		return nil
	}
	var conflict *engine.CancellationConflictError
	if errors.As(err, &conflict) {
		return &CancellationReasonConflictError{RunID: req.RunID, Reason: req.Reason}
	}
	if errors.Is(err, engine.ErrWorkflowNotFound) || errors.Is(err, engine.ErrWorkflowCompleted) {
		// A closed engine history cannot accept another command. The durable run
		// state distinguishes an already settled run from an active run whose
		// workflow disappeared unexpectedly.
		meta, loadErr := r.Store.LoadRun(ctx, req.RunID)
		if errors.Is(loadErr, session.ErrRunNotFound) {
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if meta.Status == session.RunStatusSuspended {
			return r.startSuspendedCancellation(ctx, req, meta)
		}
		if !session.IsTerminalRunStatus(meta.Status) {
			return fmt.Errorf("runtime: active run %q has no engine workflow: %w", req.RunID, err)
		}
		if meta.CancellationReason != "" && meta.CancellationReason != req.Reason {
			return &CancellationReasonConflictError{RunID: req.RunID, Reason: req.Reason}
		}
		return nil
	}
	return err
}

// ListRunEvents returns a forward page of canonical run events for the given run.
func (r *Runtime) ListRunEvents(ctx context.Context, runID, cursor string, limit int) (runlog.Page, error) {
	return r.Store.ListRunRecords(ctx, runID, cursor, limit)
}

// GetRunSnapshot derives a compact snapshot of the run state by replaying the
// canonical run log, falling back to the engine's accepted execution metadata
// when a run has been accepted by the engine before its first worker activity
// records StartRootRun.
func (r *Runtime) GetRunSnapshot(ctx context.Context, runID string) (*run.Snapshot, error) {
	return r.loadRunSnapshot(ctx, runID)
}

// loadRunSnapshot replays the canonical run log without changing stored state,
// falling back to accepted workflow metadata when StartRootRun has not yet
// been recorded.
func (r *Runtime) loadRunSnapshot(ctx context.Context, runID string) (*run.Snapshot, error) {
	snapshot, found, err := r.loadRecordedRunSnapshotIfPresent(ctx, runID)
	if err != nil {
		return nil, err
	}
	if found {
		return snapshot, nil
	}
	return r.loadAcceptedRunSnapshot(ctx, runID)
}

// isTerminalRunEventType reports the two durable events that permanently end
// one workflow execution.
func isTerminalRunEventType(eventType runlog.Type) bool {
	return eventType == hooks.RunCompleted || eventType == hooks.RunSuspended
}

// addToolsetLocked registers a toolset, specs, metadata, and hints without
// acquiring the lock.
// Caller must hold r.mu.
func (r *Runtime) addToolsetLocked(
	ts ToolsetRegistration,
	definitions map[tools.Ident]compiledToolDefinition,
) {
	r.toolsets[ts.Name] = ts
	if r.toolsetNames == nil {
		r.toolsetNames = make(map[tools.Ident]string)
	}
	for _, spec := range ts.Specs {
		r.toolsetNames[spec.Name] = ts.Name
	}
	r.addToolSpecsLocked(ts.Specs, ts.ToolMetadataLookup, definitions)
	if len(ts.CallHints) > 0 {
		rthints.RegisterCallHints(ts.CallHints)
	}
	if len(ts.ResultHints) > 0 {
		rthints.RegisterResultHints(ts.ResultHints)
	}
}

// addToolSpecsLocked registers tool specs without acquiring the lock.
// Caller must hold r.mu.
func (r *Runtime) addToolSpecsLocked(
	specs []tools.ToolSpec,
	lookup ToolMetadataLookup,
	definitions map[tools.Ident]compiledToolDefinition,
) {
	if r.toolSpecs == nil {
		r.toolSpecs = make(map[tools.Ident]tools.ToolSpec)
	}
	if r.policyToolMetadata == nil {
		r.policyToolMetadata = make(map[tools.Ident]policy.ToolMetadata)
	}
	if r.toolDefinitions == nil {
		r.toolDefinitions = make(map[tools.Ident]compiledToolDefinition)
	}
	for _, spec := range specs {
		if _, exists := r.toolSpecs[spec.Name]; exists {
			continue
		}
		r.toolSpecs[spec.Name] = spec
		definition := definitions[spec.Name]
		if definition.ordinary == nil {
			panic(fmt.Sprintf("runtime: tool %q has no compiled model definition", spec.Name))
		}
		r.toolDefinitions[spec.Name] = definition
		r.policyToolMetadata[spec.Name] = canonicalToolMetadata(spec, lookup)
	}
}

// spec lets the runtime serve as the lookup for code that has no consuming
// definition. It returns the same value as toolSpec.
func (r *Runtime) spec(name tools.Ident) (tools.ToolSpec, bool) {
	return r.toolSpec(name)
}

// toolSpec retrieves a tool spec by fully qualified name. Thread-safe.
func (r *Runtime) toolSpec(name tools.Ident) (tools.ToolSpec, bool) {
	r.mu.RLock()
	spec, ok := r.toolSpecs[name]
	r.mu.RUnlock()
	return spec, ok
}

// toolsetForTool returns the executable registration that owns name in this
// runtime.
func (r *Runtime) toolsetForTool(name tools.Ident) (string, ToolsetRegistration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	toolsetName, ok := r.toolsetNames[name]
	if !ok {
		return "", ToolsetRegistration{}, false
	}
	toolset, ok := r.toolsets[toolsetName]
	return toolsetName, toolset, ok
}

func (r *Runtime) policyMetadata(name tools.Ident) (policy.ToolMetadata, bool) {
	r.mu.RLock()
	meta, ok := r.policyToolMetadata[name]
	r.mu.RUnlock()
	if ok {
		return meta, true
	}
	if _, ok := r.toolSpec(name); !ok {
		return policy.ToolMetadata{}, false
	}
	panic(fmt.Sprintf("runtime: missing canonical policy metadata for tool %q", name))
}

// ListAgents returns the IDs of registered agents.
func (r *Runtime) ListAgents() []agent.Ident {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.agents) == 0 {
		return nil
	}
	out := make([]agent.Ident, 0, len(r.agents))
	for id := range r.agents {
		out = append(out, id)
	}
	return out
}

// ListToolsets returns the names of registered toolsets.
func (r *Runtime) ListToolsets() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.toolsets) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.toolsets))
	for id := range r.toolsets {
		out = append(out, id)
	}
	return out
}

// ToolSpec returns a detached snapshot of the registered ToolSpec for the given
// tool name. Mutating the returned spec does not change runtime behavior.
func (r *Runtime) ToolSpec(name tools.Ident) (tools.ToolSpec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.toolSpecs[name]
	if !ok {
		return tools.ToolSpec{}, false
	}
	return cloneToolSpec(spec), true
}

// ToolSpecsForAgent returns detached snapshots of the tools listed as
// executable in the agent definition. Mutating the returned specs does not
// change runtime behavior.
func (r *Runtime) ToolSpecsForAgent(agentID agent.Ident) []tools.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := r.agentToolSpecs[agentID]
	if len(specs) == 0 {
		return nil
	}
	return cloneToolSpecs(specs)
}

// addReminder registers a reminder for the given run. It is a no-op when the
// reminders engine is not configured.
func (r *Runtime) addReminder(runID string, rem reminder.Reminder) {
	if r.reminders == nil || runID == "" {
		return
	}
	r.reminders.AddReminder(runID, rem)
}

// removeReminder removes a reminder by ID for the given run. It is a no-op
// when the reminders engine is not configured.
func (r *Runtime) removeReminder(runID, id string) {
	if r.reminders == nil || runID == "" || id == "" {
		return
	}
	r.reminders.RemoveReminder(runID, id)
}

// ToolSchema returns the parsed JSON schema for the tool payload when available.
func (r *Runtime) ToolSchema(name tools.Ident) (map[string]any, bool) {
	r.mu.RLock()
	spec, ok := r.toolSpecs[name]
	r.mu.RUnlock()
	if !ok || len(spec.Payload.Schema) == 0 {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(spec.Payload.Schema, &m); err != nil {
		return nil, false
	}
	// shallow copy to avoid external mutation
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out, true
}

// OverridePolicy applies a best-effort in-process override of the registered
// agent policy. It applies MaxToolCalls, MaxRecoveryTurns, TimeBudget, and
// FinalizerGrace when they are positive and ignores every other field of
// delta, including OnMissingFields, History, Cache, and Thinking: those are
// fixed at registration. Overrides affect subsequent runs and are local to
// this runtime instance.
func (r *Runtime) OverridePolicy(agentID agent.Ident, delta RunPolicy) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := validateMaxRecoveryTurns(delta.MaxRecoveryTurns); err != nil {
		return err
	}
	reg, ok := r.agents[agentID]
	if !ok {
		return ErrAgentNotFound
	}
	if delta.MaxToolCalls > 0 {
		reg.Policy.MaxToolCalls = delta.MaxToolCalls
	}
	if delta.MaxRecoveryTurns > 0 {
		reg.Policy.MaxRecoveryTurns = delta.MaxRecoveryTurns
	}
	if delta.TimeBudget > 0 {
		reg.Policy.TimeBudget = delta.TimeBudget
	}
	if delta.FinalizerGrace > 0 {
		reg.Policy.FinalizerGrace = delta.FinalizerGrace
	}
	r.agents[agentID] = reg
	return nil
}

// validateRunPolicy rejects configuration values outside the runtime-owned
// transition vocabulary before an agent registration becomes executable.
func validateRunPolicy(policy RunPolicy) error {
	if err := validateMaxRecoveryTurns(policy.MaxRecoveryTurns); err != nil {
		return err
	}
	switch policy.OnMissingFields {
	case "", MissingFieldsFinalize, MissingFieldsAwaitClarification, MissingFieldsResume:
	default:
		return fmt.Errorf("%w: unknown missing-fields action %q", ErrInvalidConfig, policy.OnMissingFields)
	}
	if policy.Thinking != nil {
		if err := policy.Thinking.Validate(); err != nil {
			return fmt.Errorf("%w: run policy: %w", ErrInvalidConfig, err)
		}
	}
	return nil
}

// validateMaxRecoveryTurns accepts zero as an omitted public setting and
// rejects negative values. Registration resolves omission to the runtime
// default; per-run and in-process overrides leave the current setting unchanged.
func validateMaxRecoveryTurns(value int) error {
	if value < 0 {
		return fmt.Errorf("%w: max recovery turns cannot be negative", ErrInvalidConfig)
	}
	return nil
}
