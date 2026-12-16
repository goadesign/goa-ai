package codegen

import (
	"fmt"
	"slices"
	"strings"
	"time"

	ir "goa.design/goa-ai/codegen/ir"
	"goa.design/goa-ai/codegen/jsonschema"
	agentsExpr "goa.design/goa-ai/expr/agent"
	mcpexpr "goa.design/goa-ai/expr/mcp"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa/v3/codegen"
	"goa.design/goa/v3/codegen/service"
	goaexpr "goa.design/goa/v3/expr"
)

type (
	// GeneratorData holds the complete design metadata extracted from Goa DSL
	// expressions and transformed into a template-friendly structure. It groups
	// all declared agents and service-owned completions by their owning Goa
	// services and provides the root import path for generated code.
	//
	// Instances are created by buildGeneratorData during the Goa code generation
	// phase by scanning evaluated agent/completion expressions from the DSL root.
	// The structure is immutable after construction and safe for concurrent
	// template rendering. Services are sorted alphabetically by name, and nested
	// agents/completions are also sorted for deterministic output.
	//
	// If no agents or completions are declared in the design, Services will be
	// empty and the Generate function will skip code generation entirely.
	GeneratorData struct {
		// Genpkg is the Go import path to the generated code root (typically `<module>/gen`).
		Genpkg string
		// DisableAgentDocs reports whether this design omits the generated guide.
		DisableAgentDocs bool
		// Services bundles the agent metadata grouped by Goa service.
		Services []*ServiceAgentsData
	}

	// ServiceAgentsData groups all goa-ai declarations declared under a single Goa
	// service. It bundles the service's core metadata (from Goa's service
	// generators) with the agent- and completion-specific metadata needed for
	// code generation.
	//
	// Each ServiceAgentsData corresponds to one Goa service that declares at least
	// one agent or completion. The structure is created during buildGeneratorData
	// and is immutable after construction. Agents and completions are sorted
	// alphabetically by name for deterministic generation.
	//
	// Templates use this to generate service-scoped agent packages and to access
	// both service-level types (via Service.UserTypes) and agent-level artifacts.
	ServiceAgentsData struct {
		// Genpkg is the root generated package path.
		Genpkg string
		// Service contains the Goa service metadata from the core generators.
		Service *service.Data
		// Agents lists each agent declared within the service DSL.
		Agents []*AgentData
		// Completions lists each typed assistant-output contract declared by the service.
		Completions []*CompletionData
		// Prompts lists each service-level prompt template declared under this service.
		Prompts []*PromptData
		// promptsPlan stores the linked package plan for service-level prompts.
		promptsPlan *promptPackagePlan
		// RegistryClients lists the registry clients written under this service.
		RegistryClients []*RegistryClientData
		// HasMCP indicates whether any agent under this service references external
		// MCP toolsets. Example-phase generators use this to decide whether to emit
		// MCP caller scaffolding/imports.
		HasMCP bool
	}

	// AgentData transforms a single AgentExpr DSL declaration into a template-ready
	// structure with all derived names, paths, and metadata needed for code generation.
	// It bridges the gap between design-time expressions (AgentExpr) and generated
	// runtime artifacts (workflow handlers, activity definitions, configuration types).
	//
	// The structure maintains references to both the original DSL expression (Expr) and
	// the transformed Goa service metadata (Service), enabling templates to access both
	// design-time and codegen-time information.
	//
	// Name variants serve different purposes:
	//   - Name: original DSL identifier (e.g., "chat_assistant")
	//   - GoName: exported Go identifier (e.g., "ChatAssistant")
	//   - Slug: filesystem-safe token (e.g., "chat_assistant")
	//   - ID: service-scoped identifier (e.g., "assistant_service.chat_assistant")
	//
	// Toolsets are categorized by usage:
	//   - UsedToolsets: tools this agent calls (agent-as-consumer)
	//   - ExportedToolsets: tools this agent provides (agent-as-tool)
	//   - AllToolsets: convenience union of both for iteration
	//
	// All slices are sorted for deterministic code generation. Tools flattens all
	// tools across toolsets for easy lookup and global iteration.
	//
	// Created by newAgentData during buildGeneratorData; immutable after construction.
	AgentData struct {
		// Genpkg stores the Go import path to the generated root (module/gen).
		Genpkg string
		// Name is the DSL-provided identifier.
		Name string
		// Description is the DSL-provided description for the agent.
		Description string
		// ID is the service-scoped identifier (`service.agent`).
		ID string
		// GoName is the exported Go identifier derived from Name.
		GoName string
		// Slug is a filesystem-safe version of the agent name.
		Slug string
		// Service is the Goa service metadata this agent belongs to.
		Service *service.Data
		// PackageName is the Go package name for generated agent code.
		PackageName string
		// PathName mirrors PackageName but is tailored for directory names.
		PathName string
		// Dir is the output directory for the agent package.
		Dir string
		// ImportPath is the full Go import path to the agent package.
		ImportPath string
		// PackageNames contains the names chosen for declarations shared across
		// the generated files in this agent package.
		PackageNames AgentPackageNames
		// packageFiles contains imports chosen before the agent files render.
		packageFiles *agentPackageFilesData

		// ConfigType names the generated configuration struct.
		ConfigType string
		// StructName names the generated agent wrapper type.
		StructName string
		// WorkflowFunc is the workflow entry point name.
		WorkflowFunc string
		// WorkflowDefinitionVar stores the exported workflow definition variable name.
		WorkflowDefinitionVar string
		// WorkflowName is the logical workflow identifier registered with the engine.
		WorkflowName string
		// WorkflowQueue is the default workflow task queue.
		WorkflowQueue string
		// ToolSpecsPackage is the package name housing generated tool specs.
		ToolSpecsPackage string
		// ToolSpecsImportPath is the import path for the tool specs package.
		ToolSpecsImportPath string
		// ToolSpecsDir is the filesystem directory containing the tool specs files.
		ToolSpecsDir string
		// RunPolicy captures caps/time budget settings.
		RunPolicy RunPolicyData
		// Prompts contains all baseline prompt templates declared on this agent.
		Prompts []*PromptData
		// promptsPlan stores the linked package plan for agent-level prompts.
		promptsPlan *promptPackagePlan
		// UsedToolsets lists toolsets referenced via `Use`.
		UsedToolsets []*ToolsetData
		// ExportedToolsets lists toolsets declared via `Export`.
		ExportedToolsets []*ToolsetData
		// AllToolsets concatenates consumed and exported toolsets for convenience.
		AllToolsets []*ToolsetData
		// MethodBackedToolsets lists toolsets that contain at least one tool bound
		// to a Goa service method via BindTo.
		MethodBackedToolsets []*ToolsetData
		// Tools flattens every tool declared across the agent's toolsets.
		Tools []*ToolData
		// MCPToolsets lists the distinct external MCP toolsets referenced via MCPToolset/Use.
		// Each entry captures the helper import/path information required to register
		// the toolset with the runtime at agent registration time.
		MCPToolsets []*MCPToolsetMeta
		// Runtime captures derived workflow/activity data used by templates.
		Runtime RuntimeData
		// Methods contains the routing strategies for agent methods.
		Methods []*MethodData
	}

	// AgentPackageNames contains every fixed or derived name rendered into the
	// root of one generated agent package.
	AgentPackageNames struct {
		// AgentID names the agent identifier constant.
		AgentID string
		// WorkflowName names the workflow identifier constant.
		WorkflowName string
		// DefaultTaskQueue names the default task queue constant.
		DefaultTaskQueue string
		// PlanActivity names the planning activity constant.
		PlanActivity string
		// ResumeActivity names the resume activity constant.
		ResumeActivity string
		// ExecuteToolActivity names the tool activity constant.
		ExecuteToolActivity string
		// Constructor names the function that creates the agent wrapper.
		Constructor string
		// RegistrationConstructor creates an unregistered runtime registration.
		RegistrationConstructor string
		// Definition names the function that returns this agent's generated definition.
		Definition string
		// DefinitionValue names the private immutable generated definition.
		DefinitionValue string
		// NewClient names the function that creates a client for this agent.
		NewClient string
		// Register names the function that registers the agent.
		Register string
		// UsedToolsetOptions names the private options type used by RegisterUsedToolsets.
		UsedToolsetOptions string
		// RegisterUsedToolsets names the function that registers directly used toolsets.
		RegisterUsedToolsets string
	}

	// MethodData captures the routing strategy for an agent method.
	MethodData struct {
		// Name is the name of the method (must match a tool name in the agent's exported toolsets).
		Name string
		// Passthrough defines deterministic forwarding to a Goa service method.
		Passthrough *PassthroughData
	}

	// PassthroughData defines deterministic forwarding to a Goa service method.
	PassthroughData struct {
		// Service is the name of the target Goa service.
		Service string
		// Method is the name of the target Goa method.
		Method string
	}

	// PromptData represents one prompt template for code generation.
	PromptData struct {
		// Expr is the underlying PromptExpr AST.
		Expr *agentsExpr.PromptExpr
		// ID is the canonical prompt identifier (e.g., "svc.agent.system").
		ID string
		// AgentID is the enclosing agent ID, or empty for service-level prompts.
		AgentID string
		// ConstantName is the Go constant identifier (e.g. "SystemPromptID" or "PromptTriageID").
		ConstantName string
		// SpecFuncName is the Go factory function name (e.g. "PromptSpecSystem" or "PromptSpecTriage").
		SpecFuncName string
		// RenderFuncName is the Go render helper name (e.g. "RenderSystemPrompt" or "RenderTriagePrompt").
		RenderFuncName string
		// RenderWithRegistryFuncName is the Go render helper name accepting an explicit Registry.
		RenderWithRegistryFuncName string
		// ArgsTypeName is the Go type name for the typed args struct (e.g. "SystemPromptArgs" or "TriagePromptArgs").
		ArgsTypeName string
		// Name is the authored prompt name.
		Name string
		// GoName is the Go identifier derived from Name.
		GoName string
		// Description is human-readable documentation.
		Description string
		// Role is the prompt role (system, user, tool, synthesis).
		Role string
		// Template is the Go text/template string.
		Template string
		// Version is the precomputed sha256:... version.
		Version string
		// HasArgs is true when the prompt declares an Args attribute.
		HasArgs bool
		// ArgsDef is the Go type definition for the Args struct.
		ArgsDef string
		// SchemaJSON is the compiled JSON Schema bytes for the Args attribute.
		SchemaJSON []byte
	}

	// RunPolicyData represents the runtime execution constraints and resource
	// limits configured for an agent via the DSL RunPolicy expression. It
	// defines per-run boundaries for execution time, tool usage, and interrupt
	// handling.
	//
	// The policy is transformed from RunPolicyExpr during agent data
	// construction (newRunPolicyData) and is embedded in AgentData for
	// template access. Generated code uses these values to configure the
	// runtime's policy enforcement (see agents/runtime/policy package).
	//
	// Zero TimeBudget and MaxToolCalls values mean no configured limit. A zero
	// MaxRecoveryTurns value keeps the runtime-owned positive default instead of
	// disabling recovery control. Templates use the authored values to generate
	// registration and validation logic.
	//
	// The policy is enforced by the agent runtime during workflow execution,
	// not at code generation time.
	RunPolicyData struct {
		// TimeBudget is the active-time budget for planner and tool work.
		TimeBudget time.Duration
		// PlanTimeout applies to the Plan and Resume StartToClose timeouts when set.
		PlanTimeout time.Duration
		// ToolTimeout sets the default ExecuteTool StartToClose timeout when set.
		ToolTimeout time.Duration
		// Caps contains the authored tool-call and recovery-turn limits.
		Caps CapsData
		// OnMissingFields controls behavior when validation indicates missing
		// fields. Allowed: "finalize" | "await_clarification" | "resume".
		// Empty means unspecified.
		OnMissingFields string
		// History captures conversational history management configuration (if
		// any). When nil, no history policy is configured and callers retain
		// full history.
		History *HistoryData
		// Cache captures prompt caching configuration (if any). Zero value
		// means no cache policy is configured and providers should not emit
		// cache checkpoints unless explicit CacheCheckpointPart messages are
		// present in requests.
		Cache CacheData
		// Thinking is the design's reasoning choice for planner model calls.
		// Nil means the design declares none, so registration uses only the
		// deployment's Config.Thinking.
		Thinking *ThinkingData
	}

	// HistoryData represents the configured history policy for an agent. It
	// encodes either a KeepRecentTurns sliding window or a Compress policy; at
	// most one mode is set for a given agent.
	HistoryData struct {
		// Mode is "keep_recent" or "compress".
		Mode string
		// KeepRecent is the number of recent turns to retain when Mode ==
		// "keep_recent".
		KeepRecent int
		// CompressAtTurns triggers summarization after this many logical turns
		// when Mode == "compress".
		CompressAtTurns int
		// CompressAtMaxInputTokens triggers summarization when the history
		// model counts system messages, turns, and advertised tools above this
		// input-token threshold and Mode == "compress".
		CompressAtMaxInputTokens int
		// KeepMaxTurns caps exact retention to this many newest logical turns
		// after summarization when Mode == "compress".
		KeepMaxTurns int
		// KeepMaxInputTokens caps exact retention to newest whole turns that fit
		// under this runtime preflight input-token count when Mode == "compress".
		KeepMaxInputTokens int
	}

	// ThinkingData represents the design's reasoning choice for an agent's
	// planner model calls. The DSL has already validated it.
	ThinkingData struct {
		// Effort is the model.ThinkingEffort value written in the design.
		Effort string
		// Summaries reports whether the design asks for readable reasoning text.
		Summaries bool
	}

	// CacheData represents the configured prompt caching policy for an agent.
	// Zero-value means no cache policy is configured.
	CacheData struct {
		// AfterSystem places a cache checkpoint after all system messages.
		AfterSystem bool
		// AfterTools places a cache checkpoint after tool definitions.
		AfterTools bool
	}

	// CapsData captures per-run resource limits that restrict agent tool
	// usage. It prevents runaway execution and excessive resource consumption
	// by capping the number of tool invocations and replacement planner
	// activities allowed within a single agent run.
	//
	// Authored values remain zero when the design does not configure them.
	// EffectiveMaxRecoveryTurns lets generated documentation show the runtime
	// default without writing that implementation default into generated agent
	// registration code.
	//
	// The runtime decrements the remaining tool-call and recovery-turn budgets
	// as it admits tool calls and replacement planner activities.
	CapsData struct {
		// MaxToolCalls caps the number of tool invocations per run (0 = not configured).
		MaxToolCalls int
		// MaxRecoveryTurns is the authored replacement-activity cap (0 = use runtime default).
		MaxRecoveryTurns int
		// EffectiveMaxRecoveryTurns is the configured limit or the runtime default.
		EffectiveMaxRecoveryTurns int
	}

	// ToolsetData captures metadata about a toolset and its relationship to agents
	// and services. Toolsets can be declared inline within an agent's Uses/Exports
	// blocks, or can reference external providers (e.g., MCP servers declared in
	// other services).
	//
	// Service attribution:
	//   - ServiceName: the consuming agent's service (where Uses/Exports appears)
	//   - SourceServiceName: the service that declared the toolset/provider
	//   - SourceService: Goa service metadata for the source (enables type imports)
	//
	// For inline toolsets, ServiceName == SourceServiceName. For external toolsets
	// (MCP providers), they differ: ServiceName is the agent's service, while
	// SourceServiceName/SourceService point to the service declaring the MCP server.
	//
	// Kind determines code generation strategy:
	//   - ToolsetKindUsed: tools consumed by the agent (generates executors)
	//   - ToolsetKindExported: tools provided by the agent (generates adapters + helpers)
	//   - ToolsetKindGlobal: shared toolsets not bound to an agent
	//
	// The AgentTools* fields identify the exact exporter for agent-as-tool
	// references. Export entries own their package; Use entries point to the
	// selected export package.
	//
	// External toolsets have their Tools populated by populateMCPToolset rather than
	// from DSL expressions, reflecting the runtime discovery of MCP capabilities.
	//
	// Created by newToolsetData during agent data construction; immutable afterward.
	ToolsetData struct {
		// definition is the saved toolset whose generated package this reference uses.
		definition *ir.Toolset
		// Expr is the original toolset expression.
		Expr *agentsExpr.ToolsetExpr
		// Name is the DSL-specified toolset identifier.
		Name string
		// Title is a human-friendly display name derived from Name.
		Title string
		// Description captures the DSL description for docs/registries.
		Description string
		// Tags attaches toolset-level tags used by policy/filtering at registration time.
		Tags []string
		// Deferred loads the consumed tools through model tool search.
		Deferred bool
		// ServiceName identifies the owning Goa service (blank for global toolsets).
		ServiceName string
		// SourceServiceName maintains the original service that declared the toolset
		// (used for external providers such as MCP). Defaults to ServiceName.
		SourceServiceName string
		// SourceService points to the Goa service that originally declared the toolset.
		// For external providers (e.g., MCP) this differs from the consuming agent service.
		SourceService *service.Data
		// QualifiedName is the toolset-scoped identifier (`toolset`).
		QualifiedName string
		// TaskQueue is the derived Temporal/engine queue for tool execution.
		TaskQueue string
		// Kind states whether this toolset is consumed, exported, or global.
		Kind ToolsetKind
		// Agent references the owning agent when one exists.
		Agent *AgentData
		// PathName is the filesystem-safe slug for the toolset.
		PathName string
		// PackageName is the Go package name for generated helper code.
		PackageName string
		// PackageImportPath is the Go import path to that helper package.
		PackageImportPath string
		// Dir is the filesystem target for toolset-specific files.
		Dir string
		// SpecsPackageName is the Go package name for per-toolset specs/types/codecs.
		SpecsPackageName string
		// AgentPackageSpecsAlias is the final import name used by the agent package.
		AgentPackageSpecsAlias string
		// SpecsImportPath is the import path for per-toolset specs/types/codecs.
		SpecsImportPath string
		// SpecsDir is the filesystem directory for per-toolset specs/types/codecs.
		SpecsDir string
		// AgentToolsPackage is the package name for exported tool helpers.
		AgentToolsPackage string
		// AgentToolsDir is the filesystem directory for exported tool helpers.
		AgentToolsDir string
		// AgentToolsImportPath is the Go import path for exported agent tool helpers
		// (provider side). It is populated for exported toolsets and propagated to
		// Used toolsets that consume the same provider so consumer agents can
		// reference provider agent-as-tool registrations.
		AgentToolsImportPath string
		// AgentToolAgentID is the identifier of the agent that executes this toolset.
		AgentToolAgentID string
		// RegistrationNameConst names the exported constant for this agent's local
		// route to a directly used toolset.
		RegistrationNameConst string
		// ExecutorOption names the generated option that installs this toolset's executor.
		ExecutorOption string
		// ResultMaterializerOption names the generated option that installs this
		// toolset's result materializer.
		ResultMaterializerOption string
		// GeneratedHintsInstaller names the private function that installs generated hints.
		GeneratedHintsInstaller string
		// AgentToolsRegistrationConstructor names the consumer helper for a toolset
		// exported by another agent.
		AgentToolsRegistrationConstructor string
		// AgentToolsProviderRegistrationConstructor names the registration helper in
		// the exporting agent's generated package.
		AgentToolsProviderRegistrationConstructor string
		// MCPExecutorConstructor names the function that sends this toolset's calls
		// through its configured MCP connection.
		MCPExecutorConstructor string
		// Tools lists the tools defined inside the toolset.
		Tools []*ToolData
		// specs stores the tool names and types selected for this generated specs
		// package before its files are written.
		specs *toolSpecsData
		// agentTools stores the final names written into the exported agent-tool
		// helper package.
		agentTools *agentToolsetFileData
		// agentToolsConsumerImports stores the imports selected for the consuming
		// agent's registration helper.
		agentToolsConsumerImports []*codegen.ImportSpec
		// agentToolsRuntimeAlias names the runtime package in the consuming agent.
		agentToolsRuntimeAlias string
		// agentToolsProviderAlias names the exporting agent's helper package in the
		// consuming agent.
		agentToolsProviderAlias string
		// MCP describes the external MCP helper metadata when this toolset references
		// an MCP server/toolset.
		MCP *MCPToolsetMeta
		// NeedsAdapter indicates whether any method-backed tool in this toolset
		// requires an adapter for payload or result mapping (i.e., the tool
		// payload/result do not alias the bound method types). When false, the
		// generated service toolset can bypass adapters entirely.
		NeedsAdapter bool
		// IsRegistryBacked indicates whether this toolset is sourced from a
		// registry. When true, tool schemas are resolved at runtime via the
		// registry client rather than being generated at compile time.
		IsRegistryBacked bool
		// RequiredLabels lists, sorted and deduplicated, the run label keys that
		// label-backed Inject() fields require across every tool in this
		// toolset. The runtime must reject a run at start time (via
		// WithLabels(...)) when any of these keys are missing, before any
		// planner or tool activity runs. Empty when no tool injects a
		// label-backed field.
		RequiredLabels []string
	}

	// MCPToolsetMeta captures the information required to register an external MCP
	// toolset with the runtime from within an agent package. It records the helper
	// import path, alias, and function name emitted by the MCP plugin as well as
	// the canonical toolset identifier.
	MCPToolsetMeta struct {
		// ServiceName is the Goa service that declared the MCP server/toolset.
		ServiceName string
		// SuiteName is the MCP server/toolset identifier provided in the service DSL.
		SuiteName string
		// Source identifies whether schemas come from Goa MCP or inline DSL.
		Source agentsExpr.MCPSourceKind
		// QualifiedName is the canonical toolset identifier (server/toolset name).
		QualifiedName string
		// ConstName is the generated Go identifier for the agent-local MCP toolset
		// ID constant. Explicit Service/Suite/Alias separators keep provider
		// partitions distinct so different remote bindings cannot collapse into the
		// same Go identifier after sanitization.
		ConstName string
	}

	// ToolConfirmationData captures design-time confirmation requirements for a tool.
	ToolConfirmationData struct {
		// Title is an optional UI title shown when prompting for confirmation.
		Title string
		// PromptTemplate is a Go text/template rendered with the tool payload.
		PromptTemplate string
		// DeniedResultTemplate is a Go text/template rendered with the tool payload.
		// The template must render valid JSON for the tool result type.
		DeniedResultTemplate string
	}

	// ServerDataData captures the code generation metadata for one server-only
	// payload emitted alongside a tool result.
	ServerDataData struct {
		// Kind is the server-data kind identifier.
		Kind string
		// Audience declares who this payload is intended for ("timeline", "internal", "evidence").
		Audience string
		// NativeImage marks an explicitly declared native image source.
		NativeImage bool
		// Schema is the typed schema for the server-data payload.
		Schema *goaexpr.AttributeExpr
		// Description describes the observer-facing rendering contract.
		Description string
		// MethodResultField is the bound method result field name when the payload
		// is sourced from a method result field.
		MethodResultField string
		// MethodResultFieldName is the generated Go selector for MethodResultField.
		MethodResultFieldName string
		// Transform names the generated function that converts the method result field.
		Transform string
		// CodecName names the generated JSON codec for this server data value.
		CodecName string
	}

	// ToolData captures metadata about an individual tool, including its DSL
	// declaration, type information, and code generation directives. Tools are
	// the atomic units of agent capability, representing functions that can be
	// invoked by the agent runtime or by other agents.
	//
	// Name variants serve different purposes:
	//   - Name: original DSL identifier (e.g., "analyze_data")
	//   - ConstName: Go constant name for referencing in code (e.g., "AnalyzeData")
	//   - QualifiedName: globally unique identifier (e.g., "toolset.tool")
	//   - Title: human-readable title (e.g., "Analyze Data")
	//
	// Tool implementation strategies:
	//   - IsMethodBacked=true: tool dispatches to a Goa service method (client call)
	//   - Otherwise the reference decides whether an agent or custom executor runs it
	//
	// Args and Return are Goa attribute expressions that define the tool's input/output
	// schema. Code generation uses these to create type-safe marshalers, validators,
	// and specification builders consumed by local runtimes, generated registry
	// clients, and the runtime/toolregistry wire protocol.
	//
	// Created by newToolData during toolset data construction; immutable afterward.
	ToolData struct {
		// PrivatePage keeps this declaration available to provider code without publishing an operation.
		PrivatePage bool
		// Page is the typed continuation implementation of this public query.
		Page *ToolData

		// Name is the DSL-provided tool identifier.
		Name string
		// ConstName is a Go-safe exported identifier for referencing this tool
		// in generated code (e.g., AnalyzeData for tool name "analyze_data").
		ConstName string
		// InjectFunc names the generated function that fills server-owned fields.
		InjectFunc string
		// DecodeFunc names the generated function that decodes and fills a payload.
		DecodeFunc string
		// SpecVar names the generated variable that stores the tool specification.
		SpecVar string
		// PayloadTypeName names the generated payload type.
		PayloadTypeName string
		// PayloadPointer reports whether generated callers pass the public payload
		// type by pointer.
		PayloadPointer bool
		// PayloadCodecName names the generated payload codec.
		PayloadCodecName string
		// ResultTypeName names the generated result type.
		ResultTypeName string
		// ResultCodecName names the generated result codec.
		ResultCodecName string
		// MethodPayloadTransform names the generated function that builds the service payload.
		MethodPayloadTransform string
		// ToolResultTransform names the generated function that builds the tool result.
		ToolResultTransform string
		// BoundsFunc names the generated function that copies method result bounds.
		BoundsFunc string
		// HelperCallerOption names the option that supplies this tool's service
		// caller to an agent-local executor.
		HelperCallerOption string
		// Description is the DSL description for docs and planners.
		Description string
		// QualifiedName is the toolset-scoped identifier (`toolset.tool`).
		QualifiedName string
		// Title is a human-friendly title for presentation (e.g., "Analyze Data").
		// Defaults to a derived value from Name unless explicitly set in the DSL.
		Title string
		// Tags holds optional metadata tags supplied in the DSL.
		Tags []string
		// Meta carries arbitrary design-time metadata attached to the tool via DSL.
		// Keys map to one or more values, matching Goa's meta conventions.
		Meta map[string][]string
		// Args is the Goa attribute describing the tool payload.
		Args *goaexpr.AttributeExpr
		// Return is the Goa attribute describing the tool result.
		Return *goaexpr.AttributeExpr
		// ServerData enumerates server-only payloads emitted alongside the tool
		// result. Server data is never sent to model providers.
		ServerData []*ServerDataData
		// MethodPayloadAttr is the Goa attribute for the bound service payload
		// (resolved user type). Used to generate the typed payload mapper.
		MethodPayloadAttr *goaexpr.AttributeExpr
		// HasMethodPayload reports whether the bound Goa method accepts a payload
		// argument. Provider templates use it to emit the exact service call arity.
		HasMethodPayload bool

		// MethodResultAttr is the completed branch of an input exchange, or the
		// ordinary native result. Tool transforms and server data read this value.
		MethodResultAttr *goaexpr.AttributeExpr
		// HasMethodResult reports whether the bound Goa method returns a value in
		// addition to an error.
		HasMethodResult bool
		// MethodReturnsView reports a service-selected HTTP view return value. Registry output uses the tool Return instead.
		MethodReturnsView bool

		// Toolset links back to the parent toolset metadata.
		Toolset *ToolsetData
		// HasResult indicates whether the tool produces a result value. It is true
		// when either the tool Return is specified in the DSL or the bound service
		// method defines a non-empty result type.
		HasResult bool
		// IsMethodBacked indicates this tool is bound to a Goa service method via
		// the DSL Method() function. When true, code generation emits client dispatch
		// logic that adapts tool arguments to the method's payload type and maps the
		// method result back to the tool's return type.
		//
		// This enables tools to be implemented by calling existing service endpoints
		// rather than requiring custom executor functions. The binding is established
		// during DSL evaluation (see ToolExpr.Method in expr/toolset.go).
		//
		// Set by newToolData based on expr.Method != nil.
		IsMethodBacked bool
		// MethodGoName is the Goified method name from the bound service method,
		// used to reference the generated client endpoint. For example, if Method()
		// binds to a method named "search_records", MethodGoName will be "SearchRecords",
		// matching the generated client function name.
		//
		// Only populated when IsMethodBacked is true.
		MethodGoName string
		// MethodPayloadTypeName is the exact payload type name for the bound method
		// as generated by Goa (e.g., CatalogSearchRecordsPayload). Empty when not bound.
		MethodPayloadTypeName string
		// MethodResultTypeName is the exact result type name for the bound method
		// as generated by Goa (e.g., CatalogSearchRecordsResult). Empty when not bound.
		MethodResultTypeName string
		// MethodPayloadTypeRef is the fully-qualified reference for the bound method payload type.
		MethodPayloadTypeRef string
		// MethodResultTypeRef is the fully-qualified reference for the bound method result type.
		MethodResultTypeRef string
		// NativeResultTypeRef names the full bound result before selecting completed input exchanges.
		NativeResultTypeRef string
		// FillInputContinuation names the generated function that inserts host answers.
		FillInputContinuation string
		// ReadInputOutcome names the generated function that selects pending or completed output.
		ReadInputOutcome string
		// Task records the declared native methods that continue an existing job.
		Task *nativeTaskCallData
		// MethodPayloadLoc is the Goa location for the payload user type when specified via
		// Meta("struct:pkg:path", ...). Nil when the payload is local to the service package
		// or is not a user type.
		MethodPayloadLoc *codegen.Location
		// MethodResultLoc is the Goa location for the result user type when specified via
		// Meta("struct:pkg:path", ...). Nil when the result is local to the service package
		// or is not a user type.
		MethodResultLoc *codegen.Location

		// Optional hint templates from DSL
		CallHintTemplate   string
		ResultHintTemplate string

		// InjectedFields contains the names of fields marked for injection via DSL.
		InjectedFields []string

		// Injected carries the compiled, per-field resolution for InjectedFields:
		// for each name, whether it is populated directly from ToolCallMeta or
		// from a run label (with typed conversion and validation). Empty when
		// InjectedFields is empty. Populated by newToolData from the effective
		// payload attribute (bound method payload or tool Args).
		Injected []*InjectedFieldData

		// ModelHiddenPayloadFields names payload fields omitted from the model tool
		// schema while remaining present in the generated codec. Continuation handling
		// supplies paging fields before registry delivery. The provider supplies
		// Inject fields after delivery.
		ModelHiddenPayloadFields []string
		RequiresUI               bool
		UIOnlyFields             []string
		UIInstructions           string

		// Bounds describes result limits such as returned rows and a next cursor.
		// Generated helpers read these values without changing the tool result.
		Bounds *ToolBoundsData

		// TerminalRun indicates that once this tool executes, the runtime should
		// complete the run immediately (no follow-up PlanResume/finalize turn).
		TerminalRun bool

		// Bookkeeping indicates this tool is a bookkeeping tool (status / findings /
		// terminal commits) that does not consume the run-level retrieval budget.
		Bookkeeping bool

		// ReplanOnTimeout permits alternative work after this agent tool times out.
		ReplanOnTimeout bool

		// ResultReminder is an optional system reminder injected into the
		// conversation after the tool result is returned. It provides backstage
		// guidance to the model about how to interpret or present the result.
		ResultReminder string

		// UIResultReminder is result guidance omitted from text-only contracts.
		UIResultReminder string

		// Confirmation configures design-time confirmation requirements for this tool.
		Confirmation *ToolConfirmationData

		// PassthroughService is the Goa service name for deterministic forwarding
		// when this tool is part of an exported toolset.
		PassthroughService string
		// PassthroughMethod is the Goa method name for deterministic forwarding
		// when this tool is part of an exported toolset.
		PassthroughMethod string

		// DeclaredErrors lists the errors declared on the bound Goa method.
		DeclaredErrors []*DeclaredErrorData

		// method is the bound Goa method whose finalized plan supplies selectors
		// and type references for generated service calls.
		method *goaexpr.MethodExpr
	}

	// ToolBoundsData captures the generated bounded-result contract for a tool.
	ToolBoundsData struct {
		// Paging optionally describes cursor-based pagination for this bounded tool.
		Paging *ToolPagingData
		// Projection describes how a generated method-backed executor should project
		// canonical bounds metadata from the bound method result.
		Projection *ToolBoundsProjectionData
	}

	// ToolBoundsProjectionData describes canonical bounds fields projected from a
	// bound service method result.
	ToolBoundsProjectionData struct {
		Returned       *ToolBoundsFieldData
		Total          *ToolBoundsFieldData
		Truncated      *ToolBoundsFieldData
		NextCursor     *ToolBoundsFieldData
		RefinementHint *ToolBoundsFieldData
	}

	// ToolBoundsFieldData describes one canonical bounds field on a method result.
	ToolBoundsFieldData struct {
		// Name is the Go field name on the bound method result.
		Name string
		// Required reports whether the field is required in the Goa design.
		Required bool
	}

	ToolPagingData struct {
		// ContinueTool is the canonical tool that advances this result set. It is
		// set to the continuation tool itself on dedicated continuation tools.
		ContinueTool string
		// SourceTool is the canonical query tool whose result set this dedicated
		// continuation advances. It is empty on initial query tools.
		SourceTool string
		// RetainedFields lists execution JSON fields copied from the exact prior
		// call before the runtime adds the next cursor.
		RetainedFields []string
		// CursorField is the model-facing JSON payload field name.
		CursorField string
		// NextCursorField is the model-facing JSON result field name.
		NextCursorField string
	}

	// DeclaredErrorData captures the precomputed planner failure classification
	// for an eligible non-fault, non-timeout error declared on a bound Goa
	// service method.
	DeclaredErrorData struct {
		// Name is the Goa error name declared on the bound service method.
		Name string
		// FailureKindConst is the planner.FailureKind constant identifier
		// ("FailureDomainRejection" or "FailureUnavailable") emitted in generated
		// service executors and providers.
		FailureKindConst string
	}

	// RuntimeData contains the workflow and activity artifacts generated for an agent,
	// mapping DSL-level agent declarations to engine-level registrations. Each agent
	// produces exactly one workflow handler and multiple activity handlers (planner,
	// resume, tool execution).
	//
	// The Workflow field describes the generated workflow entry point (see workflow.go.tpl),
	// which delegates to the runtime's ExecuteWorkflow logic. Activities enumerates all
	// activity handlers to be registered with the engine before workers start.
	//
	// Specialized activity pointers (ExecuteTool, PlanActivity, ResumeActivity) provide
	// direct access to the standard activities for templates that need to reference them
	// by name or queue. These point into the Activities slice and are set during agent
	// initialization (see newAgentData).
	//
	// All activities include retry policies and attempt timeout fields derived from
	// DSL policy expressions or codegen defaults (for example defaultPlannerActivityTimeout).
	RuntimeData struct {
		// Workflow describes the generated workflow definition.
		Workflow WorkflowArtifact
		// Activities enumerates the activity handlers to register.
		Activities []ActivityArtifact
		// ExecuteTool references the activity used to run tools via the workflow engine.
		ExecuteTool *ActivityArtifact
		// PlanActivity references the activity wrapping PlanStart.
		PlanActivity *ActivityArtifact
		// ResumeActivity references the activity wrapping PlanResume.
		ResumeActivity *ActivityArtifact
	}

	// WorkflowArtifact describes the generated workflow entry point for an agent.
	// Each agent produces exactly one workflow function that serves as the durable
	// execution entry point.
	//
	// The workflow function (FuncName) is a thin wrapper that validates input and
	// delegates to the runtime's ExecuteWorkflow logic (see workflow.go.tpl). The
	// definition variable (DefinitionVar) is exported from the generated agent package
	// and used during engine registration.
	//
	// Name is the logical identifier registered with the workflow engine (e.g.,
	// "assistant_service.chat_assistant.workflow"), which must be unique across all
	// agents in the system. Queue is the default Temporal task queue for workflow
	// tasks; workers subscribe to this queue to process workflow executions.
	//
	// Generated by newAgentData during agent data construction.
	WorkflowArtifact struct {
		// FuncName is the Go function name implementing the workflow handler.
		FuncName string
		// DefinitionVar is the exported variable name holding the workflow definition.
		DefinitionVar string
		// Name is the logical workflow identifier registered with the engine.
		Name string
		// Queue is the default workflow task queue.
		Queue string
	}

	// ActivityArtifact captures metadata about a generated activity handler, including
	// its identity, execution constraints, and implementation kind. Activities are
	// short-lived, stateless tasks invoked from workflow handlers.
	//
	// Each agent generates three standard activities:
	//   - Plan (ActivityKindPlan): wraps Planner.Start to initialize the planning loop
	//   - Resume (ActivityKindResume): wraps Planner.Resume to continue after tool execution
	//   - ExecuteTool (ActivityKindExecuteTool): generic tool executor shared across agents
	//
	// The Kind field determines the activity's behavior. Templates use Kind to generate
	// appropriate handler logic (see activities.go.tpl). FuncName and DefinitionVar
	// follow Goa naming conventions and are used during registration and invocation.
	//
	// RetryPolicy and timeout fields control resilience: Plan/Resume activities
	// make one attempt because they may stream model text, while ExecuteTool uses
	// stable tool-call identity and may retry. Queue overrides the default activity
	// queue when set; empty means inherit from the workflow's queue.
	//
	// Generated by newActivity during RuntimeData initialization.
	ActivityArtifact struct {
		// Name is the logical activity identifier registered with the engine.
		Name string
		// FuncName is the Go function implementing the activity handler.
		FuncName string
		// DefinitionVar is the exported variable name storing the activity definition.
		DefinitionVar string
		// Queue overrides the default queue if provided.
		Queue string
		// RetryPolicy describes the activity retry behavior.
		RetryPolicy engine.RetryPolicy
		// ScheduleToStartTimeout bounds how long the activity may wait in the queue.
		ScheduleToStartTimeout time.Duration
		// StartToCloseTimeout bounds a single activity attempt once execution begins.
		StartToCloseTimeout time.Duration
		// HeartbeatTimeout bounds the maximum gap between emitted activity heartbeats.
		HeartbeatTimeout time.Duration
		// Kind categorizes the activity so templates can render concrete logic.
		Kind ActivityKind
	}

	// ToolsetKind categorizes how a toolset relates to an agent, which determines
	// the code generation strategy and registration approach.
	//
	// The kind is set during toolset collection (collectToolsets) based on whether
	// the toolset appears in the agent's Uses block (consumed) or Exports block
	// (provided). Global toolsets declared at the top level have no owning agent.
	//
	// Templates use Kind to decide:
	//   - Used: generate tool executors and runtime registration
	//   - Exported: generate agent-tool adapters and invocation helpers
	//   - Global: generate standalone specs without agent wiring
	ToolsetKind string

	// ActivityKind identifies the semantic purpose of an activity handler, allowing
	// templates to generate appropriate activity logic. The kind is set during
	// RuntimeData initialization (newActivity) and determines retry policies, timeouts,
	// and queue assignments.
	//
	// Every agent gets three standard activities:
	//   - Plan: invokes PlanStart to initialize the planning loop
	//   - Resume: invokes PlanResume to continue after tool execution
	//   - ExecuteTool: generic tool executor shared across all agents
	ActivityKind string
)

const (
	// ToolsetKindUsed labels toolsets in an agent's Uses block. The agent
	// consumes these tools by invoking them through the runtime executor.
	// Code generation creates specs and registers executors.
	ToolsetKindUsed ToolsetKind = "used"

	// ToolsetKindExported labels toolsets in an agent's Exports block. The
	// agent provides these tools to other agents (agent-as-tool pattern).
	// Code generation creates adapters that launch agent workflows when tools
	// are invoked, plus helper functions in the agenttools package.
	ToolsetKindExported ToolsetKind = "exported"

	// ToolsetKindServiceExport labels a toolset exported directly by a Goa service.
	// It produces reusable specs without agent registration helpers.
	ToolsetKindServiceExport ToolsetKind = "service_export"

	// ToolsetKindGlobal labels toolsets declared at the design's top level,
	// not bound to any agent. These represent shared capabilities or external
	// providers (MCP servers) available across all services.
	ToolsetKindGlobal ToolsetKind = "global"

	// ActivityKindPlan identifies the planner initialization activity. It wraps
	// the Planner.Start call with a 2-minute timeout and exponential retry policy.
	ActivityKindPlan ActivityKind = "plan"

	// ActivityKindResume identifies the planner continuation activity. It wraps
	// Planner.Resume with the same retry/timeout as Plan.
	ActivityKindResume ActivityKind = "resume"

	// ActivityKindExecuteTool identifies the generic tool execution activity.
	// Unlike Plan/Resume, it has no default timeout and runs on a global queue
	// (empty queue string) to share capacity across all agents.
	ActivityKindExecuteTool ActivityKind = "execute_tool"
)

const (
	// defaultPlannerActivityTimeout bounds planner activity execution time
	// (both Plan and Resume activities). This prevents runaway LLM calls and
	// ensures the workflow engine can reclaim resources. Activities that exceed
	// this timeout fail after retries and cause the workflow to error.
	//
	// 2 minutes accommodates typical LLM response times with retries while
	// preventing indefinite hangs.
	defaultPlannerActivityTimeout = 2 * time.Minute

	// systemPromptName is the canonical name for an agent's system prompt.
	systemPromptName = "system"
)

// buildGeneratorDataFromIR combines the saved agent design with the service
// types and package names chosen for this command.
func buildGeneratorDataFromIR(
	design *ir.Design,
	servicesData *service.ServicesData,
	mcpRoot *mcpexpr.RootExpr,
) (*GeneratorData, error) {
	if design == nil {
		return &GeneratorData{}, nil
	}
	services := make([]*ServiceAgentsData, 0, len(design.Services))
	for _, svcIR := range design.Services {
		hasServicePrompts := false
		if design.AgentsRoot != nil {
			for _, p := range design.AgentsRoot.Prompts {
				if p.Service != nil && p.Service.Name == svcIR.Name {
					hasServicePrompts = true
					break
				}
			}
		}
		if svcIR == nil || (len(svcIR.Agents) == 0 && len(svcIR.Completions) == 0 && !hasServicePrompts) {
			continue
		}
		svc := &ServiceAgentsData{Service: servicesData.Get(svcIR.Name), Genpkg: design.Genpkg}
		for _, agentIR := range svcIR.Agents {
			agentData, err := newAgentData(design.Genpkg, agentIR, servicesData, mcpRoot)
			if err != nil {
				return nil, err
			}
			svc.Agents = append(svc.Agents, agentData)
			if len(agentData.MCPToolsets) > 0 {
				svc.HasMCP = true
			}
		}
		for _, completionIR := range svcIR.Completions {
			svc.Completions = append(svc.Completions, newCompletionDataFromIR(completionIR))
		}
		if design.AgentsRoot != nil {
			for _, p := range design.AgentsRoot.Prompts {
				if p.Service != nil && p.Service.Name == svcIR.Name {
					pdata, err := newPromptData(p, "")
					if err != nil {
						return nil, err
					}
					svc.Prompts = append(svc.Prompts, pdata)
				}
			}
		}
		services = append(services, svc)
	}
	return &GeneratorData{
		Genpkg:           design.Genpkg,
		DisableAgentDocs: design.AgentsRoot.DisableAgentDocs,
		Services:         services,
	}, nil
}

func newAgentData(
	genpkg string,
	agentIR *ir.Agent,
	servicesData *service.ServicesData,
	mcpRoot *mcpexpr.RootExpr,
) (*AgentData, error) {
	agent := &AgentData{
		Genpkg:                genpkg,
		Name:                  agentIR.Name,
		Description:           agentIR.Description,
		ID:                    agentIR.ID,
		GoName:                codegen.Goify(agentIR.Name, true),
		Slug:                  agentIR.Slug,
		Service:               servicesData.Get(agentIR.Service.Name),
		PackageName:           agentIR.PackageName,
		PathName:              agentIR.PathName,
		Dir:                   agentIR.Dir,
		ImportPath:            agentIR.ImportPath,
		ConfigType:            agentIR.ConfigType,
		StructName:            agentIR.StructName,
		WorkflowFunc:          agentIR.WorkflowFunc,
		WorkflowDefinitionVar: agentIR.WorkflowDefinitionVar,
		WorkflowName:          agentIR.WorkflowName,
		WorkflowQueue:         agentIR.WorkflowQueue,
		ToolSpecsPackage:      agentIR.ToolSpecsPackage,
		ToolSpecsImportPath:   agentIR.ToolSpecsImportPath,
		ToolSpecsDir:          agentIR.ToolSpecsDir,
	}

	agent.Runtime = RuntimeData{
		Workflow: WorkflowArtifact{
			FuncName:      agentIR.WorkflowFunc,
			DefinitionVar: agentIR.WorkflowDefinitionVar,
			Name:          agentIR.WorkflowName,
			Queue:         agentIR.WorkflowQueue,
		},
	}
	// Register default activities (plan/resume) scoped to the workflow queue.
	agent.Runtime.Activities = append(agent.Runtime.Activities,
		newActivity(agent, ActivityKindPlan, "Plan", agentIR.WorkflowQueue),
		newActivity(agent, ActivityKindResume, "Resume", agentIR.WorkflowQueue),
		newActivity(agent, ActivityKindExecuteTool, "ExecuteTool", ""),
	)
	for i := range agent.Runtime.Activities {
		act := agent.Runtime.Activities[i]
		switch act.Kind {
		case ActivityKindExecuteTool:
			if agent.Runtime.ExecuteTool == nil {
				agent.Runtime.ExecuteTool = &agent.Runtime.Activities[i]
			}
		case ActivityKindPlan:
			if agent.Runtime.PlanActivity == nil {
				agent.Runtime.PlanActivity = &agent.Runtime.Activities[i]
			}
		case ActivityKindResume:
			if agent.Runtime.ResumeActivity == nil {
				agent.Runtime.ResumeActivity = &agent.Runtime.Activities[i]
			}
		}
	}

	agent.RunPolicy = newRunPolicyData(agentIR.Expr.RunPolicy)
	// Apply DSL timing overrides to activity artifacts when provided.
	if agent.RunPolicy.PlanTimeout > 0 {
		if agent.Runtime.PlanActivity != nil {
			agent.Runtime.PlanActivity.StartToCloseTimeout = agent.RunPolicy.PlanTimeout
		}
		if agent.Runtime.ResumeActivity != nil {
			agent.Runtime.ResumeActivity.StartToCloseTimeout = agent.RunPolicy.PlanTimeout
		}
	}
	if agent.RunPolicy.ToolTimeout > 0 {
		if agent.Runtime.ExecuteTool != nil {
			agent.Runtime.ExecuteTool.StartToCloseTimeout = agent.RunPolicy.ToolTimeout
		}
	}
	usedToolsets, err := collectToolsets(agent, agentIR.UsedToolsets, servicesData, mcpRoot)
	if err != nil {
		return nil, err
	}
	exportedToolsets, err := collectToolsets(agent, agentIR.ExportedToolsets, servicesData, mcpRoot)
	if err != nil {
		return nil, err
	}
	agent.UsedToolsets = usedToolsets
	agent.ExportedToolsets = exportedToolsets
	agent.AllToolsets = append([]*ToolsetData{}, agent.UsedToolsets...)
	agent.AllToolsets = append(agent.AllToolsets, agent.ExportedToolsets...)

	// Compute method-backed toolsets for convenience in templates.
	for _, ts := range agent.AllToolsets {
		has := false
		for _, t := range ts.Tools {
			if t.IsMethodBacked {
				has = true
				break
			}
		}
		if has {
			agent.MethodBackedToolsets = append(agent.MethodBackedToolsets, ts)
		}
	}

	for _, ts := range agent.AllToolsets {
		agent.Tools = append(agent.Tools, ts.Tools...)
	}
	slices.SortFunc(agent.Tools, func(a, b *ToolData) int {
		return strings.Compare(a.QualifiedName, b.QualifiedName)
	})

	if len(agent.AllToolsets) > 0 {
		mcpMap := make(map[string]*MCPToolsetMeta)
		for _, ts := range agent.AllToolsets {
			if ts.MCP != nil {
				if _, ok := mcpMap[ts.MCP.QualifiedName]; !ok {
					mcpMap[ts.MCP.QualifiedName] = ts.MCP
				}
			}
		}
		for _, meta := range mcpMap {
			agent.MCPToolsets = append(agent.MCPToolsets, meta)
		}
		slices.SortFunc(agent.MCPToolsets, func(a, b *MCPToolsetMeta) int {
			return strings.Compare(a.QualifiedName, b.QualifiedName)
		})
	}

	// Populate methods from exported tools. Each exported tool becomes a method
	// entry keyed by its tool name. Passthrough metadata, when present, marks
	// deterministic forwarding to a Goa service method.
	for _, ts := range agent.ExportedToolsets {
		for _, t := range ts.Tools {
			if t.PrivatePage {
				continue
			}
			md := &MethodData{
				Name: t.Name,
			}
			if t.PassthroughService != "" && t.PassthroughMethod != "" {
				md.Passthrough = &PassthroughData{
					Service: t.PassthroughService,
					Method:  t.PassthroughMethod,
				}
			}
			agent.Methods = append(agent.Methods, md)
		}
	}

	if agentIR.Expr != nil && len(agentIR.Expr.Prompts) > 0 {
		for _, p := range agentIR.Expr.Prompts {
			pdata, err := newPromptData(p, agent.ID)
			if err != nil {
				return nil, err
			}
			agent.Prompts = append(agent.Prompts, pdata)
		}
	}

	return agent, nil
}

// newPromptData converts one PromptExpr into its code-generation representation.
func newPromptData(p *agentsExpr.PromptExpr, agentID string) (*PromptData, error) {
	name := p.Name
	goName := codegen.Goify(name, true)
	version := p.Version()
	id := string(p.ID())

	constantName := "Prompt" + goName + "ID"
	specFuncName := "PromptSpec" + goName
	renderFuncName := "Render" + goName + "Prompt"
	renderWithRegistryFuncName := "Render" + goName + "PromptWithRegistry"
	argsTypeName := goName + "PromptArgs"
	if name == systemPromptName {
		constantName = "SystemPromptID"
		specFuncName = "PromptSpecSystem"
		renderFuncName = "RenderSystemPrompt"
		renderWithRegistryFuncName = "RenderSystemPromptWithRegistry"
		argsTypeName = "SystemPromptArgs"
	}

	data := &PromptData{
		Expr:                       p,
		ID:                         id,
		AgentID:                    agentID,
		ConstantName:               constantName,
		SpecFuncName:               specFuncName,
		RenderFuncName:             renderFuncName,
		RenderWithRegistryFuncName: renderWithRegistryFuncName,
		ArgsTypeName:               argsTypeName,
		Name:                       name,
		GoName:                     goName,
		Description:                p.Description,
		Role:                       string(p.Role),
		Template:                   p.Template,
		Version:                    version,
	}

	if p.Args != nil && p.Args.Type != nil && p.Args.Type != goaexpr.Empty {
		data.HasArgs = true
		scope := codegen.NewNameScope()
		data.ArgsDef = scope.GoTypeDef(p.Args, false, true)
		exampleIdentity := goaexpr.UserTypeExampleIdentity(&goaexpr.UserTypeExpr{
			TypeName:      argsTypeName,
			AttributeExpr: p.Args,
		})
		var api *goaexpr.APIExpr
		if goaexpr.Root != nil {
			api = goaexpr.Root.API
		}
		schema, err := jsonschema.Build(api, p.Args, exampleIdentity)
		if err != nil {
			return nil, fmt.Errorf("build JSON schema for prompt %q args: %w", id, err)
		}
		data.SchemaJSON = schema
	}

	return data, nil
}

// Naming helpers moved to codegen/naming.
