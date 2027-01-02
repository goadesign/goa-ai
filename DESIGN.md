# Goa-AI Design: Agentic Runtime, Toolsets, and MCP Extensions for Goa

**Goa-AI** (`goa.design/goa-ai`) extends the [Goa](https://goa.design) framework with a declarative DSL, code generators, and a durable execution runtime for building AI agents, tool registries, typed evaluations, and Model Context Protocol (MCP) servers and clients in Go.

---

## Table of Contents

1. [What you get](#what-you-get)
2. [How it works](#how-it-works)
3. [Layout](#layout)
4. [Unified Toolset Model](#unified-toolset-model)
   - [Toolset Ownership and Registration](#toolset-ownership-and-registration)
   - [Tool Identification](#tool-identification)
   - [Tool Input Schema](#tool-input-schema)
   - [Consumer Input Binding](#consumer-input-binding)
   - [Presentation, Server Data, and Text-Only Contracts](#presentation-server-data-and-text-only-contracts)
   - [Confirmation, Hints, and Prompt Caching](#confirmation-hints-and-prompt-caching)
   - [Pagination Ownership](#pagination-ownership)
   - [Standalone Value Codecs](#standalone-value-codecs)
5. [Agent Runtime, Operations, and Evaluations](#agent-runtime-operations-and-evaluations)
   - [Direct Agent Operations](#direct-agent-operations)
   - [Service-Owned Typed Completions](#service-owned-typed-completions)
   - [Composable Prompt Management and Template Registry](#composable-prompt-management-and-template-registry)
   - [Generated Evaluations](#generated-evaluations)
   - [Planner Step Contract](#planner-step-contract)
   - [Run Timing and Workflow Continuations](#run-timing-and-workflow-continuations)
6. [Streaming, Model Gateways, Observability, and Engine Activation](#streaming-model-gateways-observability-and-engine-activation)
   - [Agent run lifecycle streaming contract](#agent-run-lifecycle-streaming-contract)
   - [Provider Stream Integrity Contract](#provider-stream-integrity-contract)
   - [Model Clients, Adaptive Rate Limiting, and Capability Gates](#model-clients-adaptive-rate-limiting-and-capability-gates)
   - [GenAI Observability Contract](#genai-observability-contract)
   - [Runtime Tracing Error Contract](#runtime-tracing-error-contract)
   - [Temporal Worker Activation Contract](#temporal-worker-activation-contract)
7. [Registry Integration](#registry-integration)
   - [Deployment Ownership](#deployment-ownership)
   - [Registry Vocabulary](#registry-vocabulary)
   - [Transcript Boundary](#transcript-boundary)
8. [MCP Server Definition](#mcp-server-definition)
   - [Protocol and Ownership](#protocol-and-ownership)
   - [Catalog ownership and generated definitions](#catalog-ownership-and-generated-definitions)
   - [Silent MCP HTTP responses](#silent-mcp-http-responses)
   - [MCP DSL Quick Reference](#mcp-dsl-quick-reference)
   - [Generated Server, Adapter, Client, and Transport](#generated-server-adapter-client-and-transport)
   - [Tasks, Subscriptions, Completions, and Content Blocks](#tasks-subscriptions-completions-and-content-blocks)
9. [Agents Quickstart & Example Scaffold](#agents-quickstart--example-scaffold)
10. [Security considerations](#security-considerations)
    - [Private OAuth credential storage](#private-oauth-credential-storage)
11. [Error code mapping](#error-code-mapping)
12. [Contributing](#contributing)
13. [Summary](#summary)

---

## What you get

- **Declarative Agent, Toolset, Evaluation, and MCP DSLs**: Extend Goa service definitions with agents (`Agent`, `Use`, `Export`), toolsets (`Toolset`, `Tool`), typed operations (`Operation`), evaluation suites (`EvalSuite`, `Scenario`), and MCP capabilities (`MCP`, `Resource`, `Prompt`, `TaskExchange`, `SubscriptionSource`).
- **Compile-Time Specialization and Code Generation**: Emit canonical JSON Schemas, deterministic payload/result/server-data codecs, type transforms, tool specifications, Temporal workflow registrations, evaluation harnesses, and MCP JSON-RPC servers/clients with zero runtime reflection over Goa design expressions.
- **Durable Agent Execution Runtime**: Execute multi-turn agent loops, parallel tool batches, nested agent-as-tool child workflows, and stateless human-in-the-loop suspensions (`await_clarification`, `await_confirmation`, `await_external_tools`) backed by Temporal or an in-memory development engine.
- **Cluster-Wide Tool Registry**: Route tool invocations from agent workers to remote service providers over Redis-backed Pulse streams (`ConnectProvider`) with strict wire-protocol admission (`WireProtocolVersion = 15`) and lease-based health monitoring.
- **Provider-Agnostic Model Gateways**: Connect planners to AWS Bedrock, Anthropic, OpenAI, and Google Gemini through unified streaming adapters with strict stream-integrity verification, provider capability gates, and adaptive token-bucket rate limiting.
- **OpenTelemetry GenAI Observability**: Emit structured spans, metrics, and session-scoped Pulse stream events (`session/<session_id>`) with explicit audience filtering (`RuntimeHostProfile`, `AgentDebugProfile`, `MetricsProfile`).

---

## How it works

1. **Design**: Authors declare services, agents, toolsets, operations, evaluation suites, and MCP surfaces in Goa design packages using `goa.design/goa/v3/dsl` and `goa.design/goa-ai/dsl`.
2. **Evaluate DSL**: Running `goa gen <module>/design` executes the Goa-AI generator plugins (`codegen/agent`, `codegen/mcp`, `codegen/eval`), which evaluate the DSL into roots under `expr/agent/` and `expr/mcp/` and validate cross-expression invariants during the `Prepare` and `Validate` phases.
3. **Generate Code**:
   - The **Agent plugin** (`codegen/agent`) emits per-agent packages (`gen/<service>/agents/<agent>/`), service-shared toolset specifications (`gen/<service>/toolsets/<toolset>/`), operation runners (`gen/<service>/operations/<op>/`), standalone value codecs (`gen/<service>/codecs/<codec>/`), and typed completions (`gen/<service>/completions/`).
   - The **Eval plugin** (`codegen/eval`) emits deterministic evaluation suites (`gen/evals/<suite>/`) and scenario harnesses.
   - The **MCP plugin** (`codegen/mcp`) emits JSON-RPC 2.0 MCP handlers, service-method adapters, typed clients, and SSE/HTTP streamable and newline-delimited stdio transports (`gen/mcp_<service>/` and `gen/jsonrpc/mcp_<service>/`).
4. **Execute**: Application binaries construct `runtime.Runtime` with a workflow engine (`features/engine/temporal` or `features/engine/inmem`), a session store (`features/session/mongo` or in-memory), a Pulse stream sink (`features/stream/pulse`), and model clients, then register generated agents and toolsets before activating workers.

```
┌────────────────────────────────────────────────────────────────────────────┐
│                              Goa + Goa-AI DSL                              │
│   Service / Agent / Toolset / Operation /Completion / EvalSuite / MCP     │
└─────────────────────────────────────┬──────────────────────────────────────┘
                                      │ `goa gen`
                  ┌───────────────────┼───────────────────┐
                  ▼                   ▼                   ▼
        ┌───────────────────┐ ┌───────────────┐ ┌───────────────────┐
        │   codegen/agent   │ │ codegen/eval  │ │    codegen/mcp    │
        │  gen/<svc>/...    │ │ gen/evals/... │ │  gen/mcp_<svc>/   │
        └─────────┬─────────┘ └───────┬───────┘ └─────────┬─────────┘
                  │                   │                   │
                  ▼                   ▼                   ▼
        ┌────────────────────────────────────────────────────────────────────┐
        │                        Goa-AI Runtime Layer                        │
        │  • runtime/agent/runtime (Workflows, Planner Loop, Hook Bus)       │
        │  • runtime/toolregistry  (Pulse Stream Router, Protocol v15)       │
        │  • runtime/mcp           (JSON-RPC Caller, SSE/HTTP Transport)     │
        │  • features/*            (Temporal, Mongo, Pulse, Bedrock/OpenAI)  │
        └────────────────────────────────────────────────────────────────────┘
```

---

## Layout

```
goa-ai/
├── dsl/                          # Public DSL functions (Agent, Toolset, Tool, Operation, Prompt, SystemPrompt, EvalSuite, MCP, ...)
├── expr/
│   ├── agent/                    # Evaluated AST expressions for agents, toolsets, operations, prompts, codecs, evals
│   └── mcp/                      # Evaluated AST expressions for MCP servers, tools, resources, prompts, tasks
├── codegen/
│   ├── agent/                    # Code generator for agents, toolsets, specs, prompts, operations, codecs, completions
│   ├── eval/                     # Code generator for evaluation suites and scenario runners
│   ├── mcp/                      # Code generator for MCP servers, adapters, clients, and JSON-RPC transports
│   ├── ir/                       # Intermediate representation shared across generators
│   ├── naming/                   # Canonical identifier and package naming helpers
│   └── shared/                   # Shared schema, transform, and template helpers
├── runtime/
│   ├── agent/                    # Core agent runtime packages
│   │   ├── api/                  # Workflow engine contracts, storage activity commands, suspension checkpoints
│   │   ├── engine/               # Abstract workflow engine, WorkflowContext, Future, Receiver interfaces
│   │   ├── hooks/                # Strongly typed hook event bus and subscriber interfaces
│   │   ├── interrupt/            # Run cancellation and human-in-the-loop pause/resume controllers
│   │   ├── model/                # Provider-agnostic LLM request, response, chunk, and citation contracts
│   │   ├── memory/               # Transcript persistence store interfaces
│   │   ├── planner/              # Planner interfaces, PlanResult, ToolFailure, RetryHint, FinalTool
│   │   ├── policy/               # Run capability and budget policies
│   │   ├── prompt/               # Prompt registry, template rendering, static AST field validation, sub-prompt composition
│   │   ├── rawjson/              # Immutable raw JSON message wrappers
│   │   ├── reminder/             # System reminder injection for planner turns
│   │   ├── runtime/              # Runtime orchestrator, workflow loop, tool execution, hints/
│   │   ├── session/              # Session, run metadata, seed, preparation, and checkpoint store contracts
│   │   ├── stream/               # Subscriber stream profiles (RuntimeHost, AgentDebug, Metrics) and bridge
│   │   ├── telemetry/            # OpenTelemetry GenAI spans, metrics, and logger interfaces
│   │   ├── tools/                # ToolSpec, TypeSpec, JSONCodec, Ident, and schema validation
│   │   └── transcript/           # Canonical transcript ledger, message conversion, and thought signatures
│   ├── content/                  # Rich MCP content block constructors and validators (Text, Image, Audio, ...)
│   ├── mcp/                      # MCP JSON-RPC runtime, Caller, transport clients, OAuth, and error types
│   ├── toolregistry/             # Registry wire protocol (v15), Pulse stream routing, and admission control
│   └── toolserverdata/           # Typed server-data envelopes and audience enforcement (model/timeline/internal)
├── eval/
│   ├── evidence/                 # Deterministic trajectory and tool-call expectation assertions
│   ├── judge/                    # LLM-as-a-judge rubric evaluators
│   └── runner/                   # Evaluation scenario execution harness
├── features/
│   ├── engine/                   # Workflow engines: temporal/ and inmem/
│   ├── memory/mongo/             # MongoDB transcript backing store
│   ├── model/                    # Model adapters: anthropic/, bedrock/, gemini/, openai/, middleware/, ollama/
│   ├── policy/basic/             # Basic turn/time budget policy implementation
│   ├── prompt/mongo/             # MongoDB prompt override store with exact-scope Reset
│   ├── session/mongo/            # MongoDB session, run, event, seed, and checkpoint store
│   └── stream/pulse/             # Redis Streams (Pulse) sink and subscriber implementation
└── gen/ (emitted in user repos)
    ├── <svc>/
    │   ├── agents/<agent>/       # Agent registration, prompts.go, specs/prompt_schemas.json, workflow definitions, ...
    │   ├── prompts/              # Service-level shared prompts.go and specs/prompt_schemas.json
    │   ├── toolsets/<toolset>/   # Shared toolset specs.go, codecs.go, types.go, transforms.go
    │   ├── operations/<op>/      # Direct operation types, codecs, and runners
    │   ├── completions/          # Service-owned typed completion specs and helpers
    │   └── codecs/<codec>/       # Standalone value codecs
    ├── evals/<suite>/            # Generated evaluation suite runners
    ├── mcp_<svc>/                # Generated MCP server, adapter, client, and notification encoders
    └── jsonrpc/mcp_<svc>/        # Generated JSON-RPC HTTP, SSE, and stdio transport handlers/clients
```

---

## Unified Toolset Model

Goa-AI treats every toolset uniformly through the `Toolset` DSL, regardless of how its tools are executed at runtime.

### Toolset Ownership and Registration

A `Toolset` is declared once—either at the top level or inside its owning `Service`—and consumed by one or more agents via `Use` or exported by an agent via `Export`:

| Toolset Kind | DSL Declaration | Runtime Execution Path | Generated Artifacts |
| :--- | :--- | :--- | :--- |
| **Service-Backed (Method-Bound)** | `Toolset("name", func() { Tool("t", func() { BindTo("Method") }) })` | Dispatched as a Temporal tool activity (`ExecuteToolActivity`), either locally via generated executors or remotely through the Tool Registry (`FromRegistry`) | `gen/<svc>/toolsets/<toolset>/` (`specs.go`, `codecs.go`, `types.go`, `transforms.go`) |
| **Agent-as-Tool (Exported)** | Inside `Agent`: `Export("suite", func() { Tool(...) })`; consumer calls `Use(AgentToolset("svc", "agent", "suite"))` | Executed inline inside the parent workflow as a deterministic child workflow via `ExecuteAgentChild` (never scheduled as an activity) | `gen/<svc>/agents/<agent>/exports/<export>/` and `agenttools/<export>/` |
| **MCP-Backed** | `Toolset(FromMCP("service", "suite"))` or external `FromExternalMCP("server", "suite")` | Routed through the runtime's `mcpruntime.Caller` (`ExecuteToolActivity` -> MCP JSON-RPC `tools/call`) | `gen/<svc>/agents/<agent>/specs/<mcp_suite>/` |
| **Client-Provided / External** | Tools declared without backend service bindings and registered as external | Pauses the workflow with `await_external_tools`, records a suspension checkpoint, and resumes when the caller supplies `ProvideToolResults` | `gen/<svc>/toolsets/<toolset>/` |

#### Service-Shared vs. Agent-Scoped Specs

When a service declares a `Toolset`, `codegen/agent` generates the canonical types, JSON Schemas, and codecs once under `gen/<svc>/toolsets/<toolset>/`. Every agent in that service (or across services) that references the toolset imports those shared definitions, eliminating type duplication. Agent-specific wrappers under `gen/<svc>/agents/<agent>/specs/<toolset>/` re-export or specialize only what differs per consumer (such as consumer input bindings or `UIOnly` projections).

### Tool Identification

Every tool has a canonical, globally unambiguous identifier (`tools.Ident`) formatted as:

```
<toolset_name>.<tool_name>
```

For example, tool `get_forecast` in toolset `weather.read` has canonical ID `weather.read.get_forecast`.
- Generated constants (`const GetForecast tools.Ident = "weather.read.get_forecast"`) are emitted in the toolset's package so callers never construct tool names with string concatenation.
- Because LLM provider APIs (such as AWS Bedrock Converse and OpenAI Function Calling) restrict tool names to `[a-zA-Z0-9_-]{1,64}`, model adapters automatically sanitize `tools.Ident` values at the provider wire boundary (replacing `.` with `_` or hashing overlong names) and reverse-map incoming `ToolUse` blocks back to the canonical `tools.Ident` before returning chunks to the runtime.

### Tool Input Schema

Generated `tools.ToolSpec` factories (`Specs()` and `Spec<Name>()`) produce self-contained tool specifications on demand without reading Goa's `docs.json` at runtime:

Design tooling can inspect the existing per-agent `specs/tool_schemas.json`
catalog, including the exact compiled ordinary, lookup, and text-only input
choices. It reads linked schema data without constructing application values
or installing bindings. See [Agent Specs](docs/dsl.md#agent-specs-specs).

- **Canonical Raw JSON Schemas**: Payload, result, and server-data schemas are emitted at codegen time as immutable `rawjson.Message` (`tools.RawJSON`) byte slices. They are never re-parsed into `map[string]any` in the runtime except inside provider SDK adapters that require untyped map inputs.
- **Structured Field Metadata (`TypeSpec.Fields`)**: Alongside the raw JSON Schema, codegen precomputes `[]tools.FieldSpec` on every `TypeSpec`, capturing each field's dot-path, description, JSON type, enum values, and union (`OneOf`) branch membership. Clarification prompts, retry hints, and UI form builders read `TypeSpec.Fields` directly instead of walking JSON Schema trees at runtime.
- **Two-Stage Boundary Validation**: When a model emits a tool call, the runtime first validates the raw JSON arguments against the exact JSON Schema advertised to the model, and then invokes the generated `JSONCodec.FromJSON` decoder to run Goa's typed validations (patterns, min/max bounds, required non-empty arrays, and `OneOf` discriminated unions). If either check fails, the runtime synthesizes a structured `planner.RetryHint` containing the field-level errors and the generated `InputExample` JSON.

### Consumer Input Binding

When an agent consumes a provider toolset via `Use`, some provider payload fields may represent server-verified context or lookup values that the model should not supply directly or should specify via a simpler key. The **Consumer Input Binding DSL** (`dsl/input_binding.go`) customizes how an agent consumes a tool inside `Use`:

```go
Use(ProviderToolset, func() {
    // Hide account_id on one tool; resolve it at decode time from application state.
    BindInput("update_order_shipping", "account_id")

    // Bind region across every tool in ProviderToolset that declares it, exposing
    // either one string key or a non-empty list of string keys to the model.
    BindField("region", func() {
        Lookup(String, "Region key.", func() {
            MinLength(1)
            Example("us-east")
        })
        MultiLookup(func() {
            MaxLength(20)
            Example([]string{"us-east", "eu-west"})
        })
    })
})
```

- **Context-Bound Fields (`BindInput(tool, fields...)` and `BindField("field")`)**: Omitted from the model-facing JSON Schema and consumer transport struct. Before the provider tool executes, the generated `PrepareInput` closure populates the field from the application's validated bound copy. Every matched tool receives dedicated `Bind<Tool>Input` and `Bind<Tool>SourceInput` installers using its exact Go field type. When all matched tools share an equivalent Go type layout for a `BindField` declaration, toolset-wide `Bind<Field>Input` and `Bind<Field>SourceInput` convenience wrappers are generated; when tools declare distinct Go types, toolset-wide wrappers are omitted.
- **Lookup-Bound Fields (`BindField("field", func() { Lookup(String, ...) })`)**: Replaced in the model-facing schema with the declared `String` lookup key attribute. At decode time, the generated codec validates the model's payload against the lookup JSON Schema, resolves the model's string key through the caller-supplied `map[string]<FieldType>` lookup table, and constructs the canonical provider payload. When `Lookup` omits a description, each key inherits its own provider field description; an explicit lookup description overrides it. Unknown keys return a structured `invalid_enum_value` validation error listing the sorted allowed keys, and model-facing recovery guidance uses only the advertised field description without leaking runtime lookup-table contents. Every matched tool receives `Bind<Tool>Lookup` and `Bind<Tool>SourceLookup` installers (plus toolset-wide `Bind<Field>Lookup` and `Bind<Field>SourceLookup` when bound field types are uniform).
- **Multi-Lookup-Bound Fields (`MultiLookup(fn ...func())` alongside `Lookup`)**: When `MultiLookup` is also declared inside `BindField`, generation keeps emitting the static (`Bind<Tool>Input`) and scalar (`Bind<Tool>Lookup`) installers unchanged and additionally emits `Bind<Tool>MultiLookup` / `Bind<Tool>SourceMultiLookup` (plus toolset-wide `Bind<Field>MultiLookup` / `Bind<Field>SourceMultiLookup` when uniform). The multi-lookup installer requires a non-nil `combine func([]<FieldType>) (<FieldType>, error)` callback and advertises a `oneOf` JSON Schema accepting either the scalar `Lookup` string or a non-empty array of `Lookup` strings (`minItems >= 1`, defaulting to `1`). When the model supplies a string, the decoder resolves that key directly; when the model supplies a string slice, the decoder verifies every key against the lookup table, passes freshly decoded copies of the resolved values to `combine`, validates the combined value against the provider field's Goa constraints, and wraps any `combine` or validation failure into a structured `*tools.ValidationError` for model self-correction. Because `combine` may be invoked both during model-output contract validation and during consumer input preparation, `combine` must be pure, deterministic, and safe for concurrent use, and combination constraints should be stated in the advertised `Lookup` or `MultiLookup` `Description`. When `MultiLookup` is omitted, zero multi-lookup types or installers are emitted.
- **Context-Injected Strings (`Inject`)**: For tool fields that are simple strings fixed at run start (such as `session_id` or `tenant_id`), `Inject("field_name")` hides the field from the model schema and populates it from `run.Context` via `runtime.ToolCallExecutor` interceptors.

### Presentation, Server Data, and Text-Only Contracts

Goa-AI separates data meant for the model's reasoning transcript from rich visual artifacts meant for the user interface or observer timelines.

#### Server-Data Envelopes and Audiences (`runtime/toolserverdata`)

Tools can declare sidecar `ServerData(kind, type, ...)` payloads in the DSL that travel alongside `ToolResult` without inflating the model's context window. Every server-data entry carries an explicit `Audience` (`runtime/toolserverdata`):
- **`AudienceTimeline` (`"timeline"`)**: Visual artifacts (charts, tables, citations, summary cards) persisted to the session stream and rendered in the user interface.
- **`AudienceModel` (`"model"`)**: Compact structured metadata visible to the planner/model boundary when explicitly projected.
- **`AudienceInternal` (`"internal"`)**: Execution-only state (such as pagination continuation tokens or telemetry metrics) consumed by parent finalizers or hooks and stripped before reaching the UI or model.

#### Presentation DSL (`dsl/presentation.go`) and Text-Only Enforcement

For tools or fields that exist solely to drive visual UI components (such as chart layout options or interactive canvas cards), the DSL provides four presentation primitives:
- **`RequiresUI()`**: Marks an entire tool as requiring a graphical user interface.
- **`UIOnly(fields...)`**: Marks specific payload fields on a tool as UI-only presentation controls.
- **`UIInstructions(text)`**: Attaches model-facing system instructions that are included in the prompt only when a UI is present.
- **`UIResultReminder(text)`**: Emits a turn-scoped system reminder after the tool succeeds in a UI-enabled run.

When an agent definition or an individual run sets `TextOnly: true` (for example, headless background jobs, Slack/SMS integrations, or API-only invocations):
1. Tools marked `RequiresUI()` are excluded from the advertised tool catalog and rejected if called.
2. Payload fields marked `UIOnly(...)` are stripped from the model-visible JSON Schema (`codegen/agent/specs_builder_uionly.go`), and `UIInstructions` / `UIResultReminder` strings are suppressed.
3. At the tool-result boundary, `toolserverdata.ValidateTextOnly` inspects all emitted server-data items and fails fast if any item carries `AudienceTimeline`.

### Confirmation, Hints, and Prompt Caching

#### Operator Confirmation (`dsl/confirmation.go`)

Tools that perform state-mutating or destructive actions (such as canceling an order or deleting records) can require explicit user approval in the DSL:

```go
Tool("cancel_order", "Cancel an existing customer order", func() {
    Args(CancelOrderPayload)
    Return(CancelOrderResult)
    Confirmation(func() {
        Title("Confirm Order Cancellation")
        PromptTemplate("Cancel order {{ .OrderID }} for {{ .CustomerName }}?")
        DeniedResultTemplate("User declined canceling order {{ .OrderID }}.")
    })
})
```

When the model invokes a tool with a `Confirmation` policy (or a runtime-registered confirmation rule via `WithToolConfirmation`), the workflow does not execute the tool activity. Instead, it evaluates the confirmation rule against the validated payload:

- If a runtime `ToolConfirmation.Prompt` or `ToolConfirmation.DeniedResult` callback returns an error implementing `planner.ToolFailureProvider`, the runtime refuses the call before prompting. In an agent turn, unconfirmed sibling tool calls still execute, the refused call is recorded as a failed `ToolResult` in original tool-call order without emitting `await_confirmation`, and the workflow resumes the planner directly if no other calls require confirmation. In a direct single-tool operation, the refusal emits scheduled/failed tool events and terminates the operation with the refusal's `ToolError`. Ordinary callback errors that do not implement `planner.ToolFailureProvider` remain fatal workflow errors.
- Otherwise, the workflow renders `PromptTemplate` (or `Prompt`), publishes an `await_confirmation` event, persists a `goa-ai.run-suspension.v15` checkpoint, and exits the workflow cleanly. When the user approves or denies via `ProvideConfirmation`, a new workflow continuation either executes the tool with the exact checkpointed payload or injects the rendered `DeniedResultTemplate` into the transcript.

#### Tool Call and Result Hints (`runtime/agent/runtime/hints`)

To provide human-readable progress labels in streaming UIs (for example, *"Checking forecast for San Francisco..."*), generated specs register deterministic Go `text/template` templates compiled with `missingkey=error` via `hints.RegisterCallHint` / `hints.RegisterResultHint` (and batch helpers `RegisterCallHints` / `RegisterResultHints`). When streaming hook events, the runtime calls `hints.RenderCallHint` and `hints.RenderResultHint` against the typed payload or result.

#### Prompt Caching (`dsl/history.go`)

Agents can configure provider-side prompt cache checkpoints in their DSL Policy block using `Cache`:

```go
Agent("chat", "Conversational assistant", func() {
    RunPolicy(func() {
        Cache(func() {
            AfterSystem()
            AfterTools()
        })
    })
})
```

- `AfterSystem()` places a cache breakpoint immediately after the system prompt preamble.
- `AfterTools()` places a cache breakpoint after the advertised tool catalog definitions (supported on Anthropic and AWS Bedrock Converse for Claude models).

### Pagination Ownership

Tools that query bounded slices of large datasets declare cursor-based pagination in the DSL using `Paginated(cursorField, nextCursorField)` or `BoundedResult`:

- **Model-Facing vs. Runtime-Driven Continuation**: When a tool returns a non-empty `NextCursor` in its `BoundedResult`, the owning toolset or parent agent decides whether pagination is exposed to the model (by advertising `cursor` in the payload schema) or driven automatically by the runtime/finalizer.
- **Guaranteed Termination**: Every paginated tool result must report truthful `Bounds` (`Returned`, `Total`, `Truncated`, `NextCursor`, `RefinementHint`). When a result is truncated and no further cursor is available (or the continuation budget is exhausted), `RefinementHint` tells the model how to narrow its query (for example, by shortening the date range or adding a category filter).

### Standalone Value Codecs

When a service needs deterministic JSON serialization and Goa schema validation for domain types that are not directly bound to a tool payload or result (such as durable workflow state, object-store envelopes, or Redis cache records), authors declare `ValueCodec(name, Type)` in the DSL (`dsl/codec.go`). Codegen emits `gen/<svc>/codecs/<codec>/` containing a standalone `tools.JSONCodec[T]` with `ToJSON` and `FromJSON` functions that enforce all Goa design validations without requiring a tool wrapper.

---

## Agent Runtime, Operations, and Evaluations

### Direct Agent Operations

Not every AI interaction requires an open-ended multi-turn planner loop. For deterministic, single-purpose AI tasks with typed inputs and typed outputs (such as extracting structured metadata from a document, classifying a support ticket, or drafting a summary), Goa-AI provides the `Operation` DSL (`dsl/operation.go`):

```go
Service("documents", func() {
    Operation("extract_metadata", "Extract structured metadata from a document", func() {
        Args(ExtractMetadataPayload)
        Return(ExtractMetadataResult)
        Use(DocumentTools)
    })
})
```

`codegen/agent` generates `gen/<svc>/operations/<op>/` with typed request/response wrappers and registers the operation on the runtime. Operations can be invoked via:
- **`StartOperation` / `EnsureRunCompletion`**: Starts or awaits a durable, session-affiliated operation workflow.
- **`StartOneShotOperation`**: Starts a stateless, sessionless operation workflow.
- **`StartToolOperation` / `StartOneShotToolOperation` / `EnsureToolOperationCompletion` / `EnsureOneShotToolOperationCompletion`**: Executes a single registered tool directly through the runtime's durable workflow and activity machinery without invoking a planner model.

A registered service start saves only its selected tool's execution contract in
`api.RunInput.ServiceContract`: title, argument schema, result schema, bounds,
confirmation, required labels, and server data schemas. The invocation's service
target supplies the provider identity. `internal/registrycontract` owns the
record's encoding and strict decoding, and `runtime/toolregistry/contract`
compiles its codecs with the same functions it uses for complete declarations.
Catalog readers never receive the record. Scheduled tool records use the saved
title as their display hint, and service checkpoints do not repeat the start
request's arguments. A tool that declares a confirmation must declare a result
schema, because a denial is encoded as that result.

Service workers also read the complete Registry binding in requests and
checkpoints written by earlier versions, and such runs keep their original
activity input, checkpoint, and scheduled record shapes so both worker versions
can share a service queue. When the engine holds a service start
accepted before the upgrade, start retries and completion repair rebuild that
earlier request from the same arguments and accept its digest, so hosts need no
format option. Recovery never writes a second start: the bundled engines attach
read-only through `AttachWorkflow`, and other engines recover only a finished
run. Workers deploy before submitters. This fallback and the earlier
binding reader are deleted once every pre-upgrade service run and suspended
checkpoint has finished.

`ValidateOperation`, `ValidateOneShotOperation`, `ValidateToolOperation`, and
`ValidateOneShotToolOperation` build the request with the same constructor as
submission. They check the encoded workflow start against the inclusive
1,048,576-byte engine allowance, and the run-started record against the
1,000,000-byte run-log allowance and its storage command against the engine
allowance. Agent operation validation sizes that record with the caller's labels;
labels added later by provider preparation are outside its reach. Registered service validation also checks the tool-call scheduled
record and, for a declared confirmation, the suspended output and its storage
command. Size rejections wrap `engine.PayloadSizeError`. Validation performs no
provider call, engine start, or storage write.

### Service-Owned Typed Completions

When a service needs a single, schema-constrained structured output from a model without any tool calls or workflow persistence (for example, generating a concise session title or parsing a natural-language filter into a struct), it declares a `Completion(name, description, func() { Return(ResultType) })` in the DSL (`dsl/completion.go`):

- `codegen/agent` emits `gen/<svc>/completions/` with a canonical JSON Schema and typed `JSONCodec` for `ResultType`.
- At runtime, `completion.Complete` / `completion.Stream` invokes the model with constrained decoding (`StructuredOutput` schema enforcement) and validates the response through the generated codec before returning the Go struct to the caller. These helpers preserve the caller's [per-request thinking choice](docs/runtime.md#thinking-effort).
- Completion names must be 1–64 ASCII characters matching `^[A-Za-z0-9_-]+$` so they satisfy every model provider's structured-output schema name rules.

### Composable Prompt Management and Template Registry

Goa-AI provides declarative prompt management spanning design, static compile-time AST validation, code generation, constructor-pure registration, scoped runtime overrides, and per-request OpenTelemetry tracing:

1. **Declarative Prompt AST (`dsl/prompt.go`, `expr/agent/prompt.go`)**:
   - `SystemPrompt(...)`: Declares the baseline system instructions for an agent (`<service>.<agent>.system`, role `"system"`). Supports static text shorthand, parameterized templates with closures and typed `Args`, or full closures.
   - `Prompt(...)` inside `Agent`: Declares agent-owned prompt templates (`<service>.<agent>.<name>`, default role `"user"`).
   - `Prompt(...)` inside `Service`: Declares service-level shared prompt templates (`<service>.<name>`), usable across multiple agents, typed completions, and direct service operations.
   - Sub-prompt composition via `{{ render "<prompt_id>" [data] }}`: Enables modular prompt assembly, forwarding the parent template's root input data when the data argument is omitted.
2. **Compile-Time AST Validation & Code Generation (`codegen/agent`)**:
   - `goa gen` parses every declared template with `text/template` (`missingkey=error`) and traverses the `text/template/parse` AST against the Goa `Args` attribute graph (`*goaexpr.AttributeExpr`, accounting for `Goify` and `struct:field:name` metadata). Undeclared fields in the Goa attribute graph and syntax errors fail fast at generation time; sub-paths beneath external `Meta("struct:field:type", ...)` fields whose members are outside the Goa design graph are treated as dynamic during codegen and verified at runtime against the compiled Go type.
   - `goa gen` parses templates using a stub `render` function to check syntax and AST field paths without evaluating sub-prompts. Recursive composition cycles are rejected at runtime via `prompt.ErrTemplateCycle` during `Registry.Render`.
   - Emits `gen/<svc>/agents/<agent>/prompts.go` and `gen/<svc>/prompts/prompts.go` containing canonical identifier constants, typed argument structs, spec builders (binding `PromptSpec.ArgsType`), package aggregators (`PromptSpecs()`), and typed render helpers (`RenderSystemPrompt`, `Render<Name>Prompt`).
   - Emits `specs/prompt_schemas.json` catalogs for tooling and evaluation analysis.
3. **Constructor-Pure Registration & Preflight Validation (`runtime/agent/runtime`)**:
   - `New<Agent>Registration` attaches `PromptSpecs: PromptSpecs()` without mutating global state.
   - `Register<Agent>Agent` (or `rt.RegisterAgent`) sequentially: (a) preflights all specs with `rt.PromptRegistry.ValidateSpecs` (rejecting duplicates with `prompt.ErrDuplicatePromptSpec` and validating template ASTs against the compiled `PromptSpec.ArgsType` and `Funcs`, including custom external `struct:field:type` fields and methods) before calling the workflow engine, (b) registers workflows and activities with `rt.Engine`, (c) installs each prompt spec via `rt.PromptRegistry.Register(spec)`, and (d) publishes the agent registration into the runtime maps (without a cross-engine transaction). Service prompts are registered once at startup via `prompts.RegisterPrompts(rt.PromptRegistry)`.
4. **Scoped Overrides & Exact-Scope Destructive Reset (`runtime/agent/prompt`)**:
   - `rt.PromptRegistry` resolves baseline specs and integrates with an optional `prompt.Store` (`runtime.WithPromptStore(...)`), supporting in-memory and MongoDB stores.
   - `rt.PromptRegistry.ValidateOverride` (as well as registration and selected-template `Render` parse boundaries) verifies override templates against the registered `PromptSpec.ArgsType` (`reflect.Type`) before persistence or execution.
   - Scope resolution applies three precedence tiers: (1) an override with a `SessionID` beats one without; (2) otherwise, the override with more labels wins; (3) otherwise, the newer override (`CreatedAt`) wins.
   - `ResetOverride` permanently deletes records matching the exact `(promptID, scope)` pair (`SessionID` and exact `Labels` map).
5. **Per-Request Provenance & OpenTelemetry Tracing (`runtime/agent/runtime/model_tracing.go`)**:
   - Renders return `PromptContent` with `Text`, root `Ref`, and `Refs` in composition encounter order.
   - Callers set `PromptRefs: content.Refs` on the `model.Request` carrying `content.Text`. Planners do not stage mutable refs on context, avoiding cross-request contamination.
   - Model client spans record `gen_ai.prompt.ids`, `gen_ai.prompt.versions`, and `goa_ai.prompt.refs`.

### Generated Evaluations

Goa-AI includes a first-class evaluation framework (`dsl/eval.go`, `codegen/eval`, `eval/`) so agent behavior and tool trajectories can be tested deterministically in CI alongside unit tests:

```go
EvalSuite("assistant_evals", func() {
    TargetAgent("assistant", "helper")
    Scenario("weather_forecast_lookup", func() {
        Prompt("What is the current forecast for San Francisco?")
        // Deterministic evidence assertions or LLM-as-a-judge rubrics
    })
})
```

- **Generated Runners (`gen/evals/<suite>/`)**: `codegen/eval` emits typed scenario harnesses that wire the target agent, mock or live tool executors, and transcript collectors (`eval/runner`).
- **Deterministic Evidence Assertions (`eval/evidence`)**: Tests assert exact trajectory invariants over the recorded run using `evidence.Expect`:
  - `ExpectCall(toolIdent)`: Verifies that a specific tool was called and optionally inspects its decoded payload and result.
  - `ExpectFailure(toolIdent, kind)`: Verifies that a tool call failed with the expected `planner.ToolFailure` classification.
  - `ExpectConfirmation(toolIdent)`: Verifies that the run paused to request operator confirmation for the specified tool.
  - `ForbidTools(toolIdents...)`: Verifies that none of the forbidden tools were invoked during the run.
- **Rubric Judges (`eval/judge`)**: Combines deterministic trajectory checks with model-graded rubric evaluations for semantic quality, tone, and completeness.

### Planner Step Contract

Each turn of an agent workflow invokes the agent's `planner.Planner` implementation (`PlanStart` on the initial turn; `PlanResume` after tool execution or human input). The planner returns a `planner.PlanResult` subject to strict mutual-exclusion invariants enforced by the runtime:

1. **Mutually Exclusive Actions**: A `PlanResult` must contain either:
   - Non-empty `ToolCalls` (requesting parallel or sequential execution of domain tools or nested agents), **or**
   - An `Await` specification (`AwaitClarification`, `AwaitConfirmation`, or `AwaitExternalTools`), **or**
   - A `FinalResponse` (or `FinalTool` result for structured agent outputs) that terminates the turn.
   Returning both `ToolCalls` and `FinalResponse` (or `Await`) in the same step is a contract violation and fails the workflow immediately.
2. **Structured Tool Failures and Recovery (`planner.ToolFailure`)**: When a tool call fails, the runtime classifies the error into `invalid_call`, `domain_rejection`, `unavailable`, `rate_limited`, `timeout`, or `malformed_result` and attaches a `Recovery` directive:
   - `correct_call`: Keeps the failed tool in the advertised catalog and provides a `RetryHint` with field-level schema issues and `InputExample` so the model can fix its arguments on the next turn.
   - `replan`: Removes the failed tool from the next turn's catalog so the model chooses an alternative tool.
   - `finish`: Strips domain tools (preserving only active pagination continuations) and forces the planner to synthesize a final response from the evidence gathered so far.

A planner's known local request rejection can supply a safe message through
`RunFailure() *run.Failure` under `model.NewRequestValidationError`. The activity
returns those explicit details in its existing `PlanningFailure` result, even
before assistant text is published. The workflow stores the failure before
terminating. Default rejection messages and other error paths stay unchanged;
see [local model-request rejections](docs/runtime.md#local-model-request-rejections).

### Non-Destructive Tool-Result Batch and Turn Compaction

While each individual successful tool result is bounded to `64 KiB` in model-facing transcript state (`transcript.MaxToolResultContentBytes`) and stored untrimmed up to `1 MB` in chunked `ToolResultReceivedEvent` run-log records, large parallel tool batches can exceed run-log delta or model context budgets in aggregate. Goa-AI bounds aggregate successful `ToolResultPart.Content` payloads non-destructively through `runtime/agent/transcript`:

1. **Run-Log Delta Budget (`1,000,000` bytes)**: When a parallel tool batch's `RunLogMessagesAppended` delta exceeds `workflowcodec.MaxRecordPayloadBytes`, `appendUserToolRecordResults` compacts the largest successful `ToolResultPart.Content` values in $O(N)$ linear time via water-filling fair byte shares in a cloned message slice until the delta fits, preserving 1-to-1 `ToolUseID`, `IsError`, `Blocks`, `bounds`, `preview`, scalar summary fields, leading collection items (with `retained_items` truncation counts, or a UTF-8 JSON preview when a single item exceeds the share), and `{"compacted":true,"reason":"turn_input_budget","original_bytes":...}` while leaving `ToolResultReceivedEvent` records untrimmed. The workflow accumulates the union of compacted `ToolUseID`s across rebuild rounds until stable so every compacted result replaces `NextCursor` / `ContinueTool` next-page reminders with current-page compaction guidance, and planning activities drop generated `continue_<hash>` continuation actions whose latest page was compacted so the model recovers omitted items only by re-querying.
2. **History Compression & Monotonic Context-Window Recovery**: When the newest turn (or `summary + newest`) exceeds `CompressAtMaxInputTokens` or `model.ErrRequestByteCapacity`, `Compress` progressively compacts newest-turn `ToolResultPart.Content` values in at most five bounded `CountTokens` probes per compaction pass (at most two passes when fitting both the newest turn and an added summary) while keeping `HistoryContext` (`HistorySummary`) valid and reusable, and request preparation strips any generated `continue_<hash>` continuation action whose latest page was compacted from `Request.Tools` before sending the request. Historical summary prompts bound quoted successful `ToolResultPart.Content` payloads to `256 KiB` (`4 * transcript.MaxToolResultContentBytes`) and step down locally on `model.ErrRequestByteCapacity` or summary context-window stops without poisoning planner invocation recovery. Forced workflow context-window recovery carries `ContextWindowNewestTurnBytes` across recovery turns so each attempt shrinks strictly below the previous failed attempt's ceiling and terminates once minimal stubs cannot fit.

### Run Timing and Workflow Continuations

#### Bounded Turn and Workflow Budgets

Agent runs separate **Workflow Engine timeouts** from **RunPolicy budgets** (`runtime/agent/policy`):
- `MaxToolCalls`: Maximum total tool invocations permitted across the turn.
- `MaxConsecutiveFailedToolCalls`: Maximum consecutive failed tool steps before the runtime halts tool execution and transitions to finalization.
- `TimeBudget`: Wall-clock budget for active planner and tool execution within a single run segment.

#### Zero-Wait Workflow Suspensions (`goa-ai.run-suspension.v15`)

Goa-AI workflows **never** block inside a Temporal workflow awaiting human input (`await_clarification`, `await_confirmation`, or `await_external_tools`). Holding a workflow open across human think-time ties up worker deployment versions and complicates rollouts. Instead:

1. **Suspend & Checkpoint**: When the planner (or confirmation gate) requests external input, the workflow invokes the `runtime.store` activity with the `Suspension` command, which writes an immutable **`goa-ai.run-suspension.v15`** checkpoint document to the session store (`session.Store`), emits the `await_*` stream event followed by `run_stream_end`, and returns from the Temporal workflow function (`COMPLETED` at the Temporal layer, `suspended` in `session.RunMeta`).
2. **Prepare Continuation**: When the user or external caller supplies input via `ProvideClarification`, `ProvideConfirmation`, or `ProvideToolResults`, the service calls `PrepareContinuation` (`SeedBegin` -> `SeedAppend` -> `SeedPublish` / `PreparationBegin`), validating the supplied response ID and payload against the saved `goa-ai.run-suspension.v15` checkpoint.
3. **Resume on Current Workers**: The runtime launches a fresh Temporal workflow execution for the continuation turn on the currently active `WorkerDeploymentVersion`. The new workflow loads the prior transcript and validated continuation seed from the session store and resumes at `PlanResume`. Because the answer runs on current workers, the checkpoint validates completed tool results as history, including a page whose next cursor remains open. Only work the turn still executes or materializes must satisfy the current contracts; a release that changes or removes the declarations a saved query's next page needs closes that query instead of rejecting the answer.

#### Cancellation, Relinquishment, and Task Consumer Pending Execution

- **`CancelRun`**: Cancels an active or suspended run. If the run is currently executing a Temporal workflow, the runtime signals cancellation and records `Cancellation` in the session store. If the run is suspended at a checkpoint, `CancelRun` transitions `RunMeta` to `canceled` and sets `RunMeta.SuspensionResolution` so late resume attempts are rejected deterministically.
- **`RelinquishRunSuspension`**: Allows an owning orchestrator (such as a parent workflow coordinator) to release a suspended run without executing a resumption turn, recording the resolution reason in `RunMeta.SuspensionResolution`.
- **Single-Flight Storage Activity (`runtime.store`)**: All session and transcript mutations inside a workflow pass through a single local/regular activity (`runtime.store`) multiplexed by `api.StorageActivityCommand`, which enforces exactly one of **14** mutually exclusive command variants per invocation:
  - Run lifecycle starts: `RootStart`, `ChildStart`, `OneShotStart`, `OneShotChildStart`, `SynchronousStart`
  - Continuation preparation & seeding: `PreparationBegin`, `SeedBegin`, `SeedAppend`, `SeedPublish`
  - In-turn and terminal transitions: `Append`, `Cancellation`, `Suspension`, `Terminal`, `UnstartedTerminal`

---

## Streaming, Model Gateways, Observability, and Engine Activation

### Agent run lifecycle streaming contract

Every event emitted during an agent turn flows through the in-process `hooks.Bus` and is projected by `stream.Subscriber` onto a session-owned Pulse stream (`session/<session_id>`):

- **Session-Scoped Stream Ownership**: Both root agent runs and nested agent-as-tool child runs publish to the same `session/<session_id>` stream. Events from nested child runs carry their own `RunID` and are linked to the parent tool call via a preceding `child_run_linked` event and `ToolResult.RunLink`.
- **Explicit Per-Run Termination (`run_stream_end`)**: Every run execution segment (whether it ends in `completed`, `failed`, `canceled`, or pauses in `suspended`) emits a terminal `workflow` phase event followed by a `run_stream_end` marker for its `RunID`. SSE gateways and test runners watch for `run_stream_end` matching the root `RunID` to close the HTTP response stream deterministically without polling.
- **Stream Visibility Profiles (`runtime/agent/stream`)**: Consumers select one of three preconfigured `StreamProfile` projections:
  1. **`stream.RuntimeHostProfile()` (`"runtime-host"`)**: The default profile for product gateways and UI SSE bridges. Emits assistant deltas, thinking blocks, tool call start/update/result notifications, await prompts, workflow status transitions, `child_run_linked` links, and `run_stream_end` markers.
  2. **`stream.AgentDebugProfile()` (`"agent-debug"`)**: Adds internal planner prompts, raw retry hints, and detailed child-run diagnostics for developer debugging tools.
  3. **`stream.MetricsProfile()` (`"metrics"`)**: Emits only lightweight usage, token count, and timing telemetry events.

### Provider Stream Integrity Contract

Streaming adapters for Anthropic, Bedrock, OpenAI Responses, and Vertex enforce a strict state-machine contract over provider token streams before emitting `model.Chunk` values to the planner (`planner.ConsumeStream` / `PlannerModelClient`):

1. **Complete Tool Call Assembly**: Provider adapters accumulate streamed JSON fragments for `ToolUse` blocks internally and emit a `ChunkTypeToolCall` only when the provider signals block completion and the JSON payload is syntactically complete. Truncated or malformed JSON tool deltas fail the stream immediately rather than reaching the tool decoder.
2. **Cryptographic Thought Signatures**: When a reasoning model returns signed or redacted thinking, the adapter preserves the exact signature and opaque bytes in `ThinkingPart`. Subsequent requests to the same provider replay those blocks so the provider can verify them across tool turns.
3. **Explicit Stop Reason and Usage Accounting**: Every valid model stream must close with an explicit `ChunkTypeStop` carrying the canonical stop reason (`end_turn`, `tool_use`, `max_tokens`, `content_filtered`) and reconciled token `Usage` (input, output, cache read, and cache write tokens). Premature EOF without a stop chunk is classified as a transport error.

When the OpenAI Responses API returns an explicit empty text block without
annotations, the adapter omits that placeholder from the reply a caller sees.
A message containing only placeholders leaves any preceding reasoning with
the next output. Both streaming and non-streaming completions retain the
original provider items for visible messages and reasoning so later requests
can replay them in order. The model client rejects a reply with no remaining
assistant content. A placeholder-only answer fails even when the provider
includes reasoning.

### Model Clients, Adaptive Rate Limiting, and Capability Gates

- **Adaptive Token-Bucket Rate Limiter (`features/model/middleware`)**: `AdaptiveRateLimiter` wraps any `model.Client` with cluster-coordinated (Pulse `rmap`) or process-local AIMD (Additive Increase / Multiplicative Decrease) token budgeting:
  - Before invoking the model, `Reserve` estimates input token cost and acquires capacity from the shared token bucket.
  - When the stream finishes, `Settle` reconciles actual provider-reported token usage against the reservation and adjusts the target TPM (tokens per minute) rate—increasing linearly on sustained throughput and backing off multiplicatively when a provider returns `429 TooManyRequests` / throttling exceptions.
- **Claude Capability Gates (`features/model/internal/claudecaps`)**: Anthropic Messages and Bedrock Converse share model detection and thinking translation. The selected model determines the thinking mode, its off setting, and whether the adapter can ask it to reason. Each adapter encodes the result with its provider SDK. The same package owns endpoint-specific model checks for structured output and forced tool choice. Bedrock Messages sends native `output_config.format` for Sonnet 5 and Opus 5; Converse keeps its separate supported-model set. Counting preserves the schema and uses the same transport capability decision as inference.

### Planner thinking policy

An agent can declare its reasoning choice through `Thinking` in the run policy.
Code generation carries that choice into registration, where the generated
configuration can replace it for a deployment. The runtime validates and
copies the registered policy. When a planner calls `PlannerModelClient`, the
runtime fills in a nil `Request.Thinking` before history selection so the token
counter can use the thinking mode for the destination request. The adapter omits
effort from its counting request and translates the full choice for inference.
Calls through `ModelClient`, typed completions, and history summaries use the
thinking choice supplied on their own request. See [thinking effort](docs/runtime.md#thinking-effort)
for the caller and upgrade contracts.

### GenAI Observability Contract

`runtime/agent/telemetry` instruments every run, planner turn, model call, and tool execution following the OpenTelemetry Semantic Conventions for Generative AI (`gen_ai.*`):
- **Span Hierarchy**: `gen_ai.agent.run` (root/child workflow) -> `gen_ai.planner.turn` -> `gen_ai.chat` (model invocation) and `gen_ai.execute_tool` (tool activity or child agent).
- **Recorded Attributes**: `gen_ai.system`, `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, the cache read, cache creation, and reasoning usage attributes described in [token usage](docs/runtime.md#token-usage), `gen_ai.response.finish_reasons`, `gen_ai.tool.name`, `gen_ai.tool.call.id`, and `goa_ai.run_id` / `goa_ai.session_id`.

Opt-in GenAI message capture summarizes typed `ImagePart`, `DocumentPart` and
`CitationsPart` values. Image and document parts keep their order, delivery kind,
modality, MIME type, and known raw byte size instead of their payloads. Document
chunk counts are retained without joining chunks; URI parts omit both the location
and unknown size. Names and document context are omitted from these parts.
Citation parts keep generated answer text and citation count, omitting source
metadata. Reasoning content and signatures are excluded.

Ordinary text, tool arguments and tool results remain sensitive and opt-in.
History compression quotes citation records, including source excerpts, as
ordinary text. Cited summaries also retain document names and URIs as quoted
text. Capture records these values on summary calls and later requests carrying
the summary; media-part summaries do not remove them. Full error recording is
independent of message capture.

### Runtime Tracing Error Contract

Span status and error recording distinguish **recoverable domain/model outcomes** from **infrastructure or invariant failures**:
- When a model emits invalid tool arguments (`invalid_call`) or a tool returns a business-level `domain_rejection` that the planner handles via `RetryHint` or `Recovery`, the `gen_ai.execute_tool` span records the structured failure attributes (`goa_ai.tool.failure.kind`, `goa_ai.tool.recovery.action`) while keeping the parent workflow span healthy (`Unset` / `Ok`).
- Span status is marked `codes.Error` only when an unrecovered infrastructure failure, unhandled activity error, timeout, or runtime invariant violation aborts the operation.

### Temporal Worker Activation Contract

`features/engine/temporal` separates **agent/workflow registration** from **worker polling activation**:
1. During startup, services construct `temporal.Engine` in registration mode (`RegisterWorkflow`, `RegisterActivity`) and register all agents, toolsets, and operations on `runtime.Runtime`.
2. Calling `Engine.Start(ctx)` (or activating worker polling) seals the registration table and starts polling the configured Temporal task queues (`WorkerDeploymentVersion` / build ID routing).
3. Attempting to register an agent, toolset, or workflow after `Start` has been called returns an immediate error, preventing race conditions where a Temporal worker picks up a workflow task before all local activity handlers and codecs are registered.

---

## Registry Integration

The **Tool Registry** (`registry/` and `runtime/toolregistry`) decouples agent workers from domain tool providers across service and process boundaries.

### Deployment Ownership

```
┌─────────────────────────┐         gRPC CallTool         ┌─────────────────────────┐
│      Agent Worker       │ ────────────────────────────► │      Tool Registry      │
│  (Consumes FromRegistry │                               │  (Catalog & Multiplexer │
│       Toolsets)         │ ◄──────────────────────────── │   WireProtocol v15)     │
└─────────────────────────┘          ToolResult           └────────────┬────────────┘
                                                                       │
                                              Pulse Stream             │ ConnectProvider
                                       `toolset:<id>:requests`         │ (Inbound Stream)
                                                                       ▼
                                                          ┌─────────────────────────┐
                                                          │  Domain Tool Provider   │
                                                          │  (Executes Service Method│
                                                          │   & CompleteToolCall)   │
                                                          └─────────────────────────┘
```

- **Provider-Initiated Registration**: Domain services that own tools run a lightweight provider loop (`ConnectProvider`) that registers the toolset's canonical schemas and wire protocol version with the Tool Registry and subscribes to the toolset's request stream (`toolset:<toolset_id>:requests`). The registry never needs outbound network routes or firewall rules to reach domain providers.
- **Strict Wire Protocol Admission (`WireProtocolVersion = 15`)**: Every provider registration, tool dispatch envelope, and result completion message carries `WireProtocolVersion = 15` (`runtime/toolregistry/admission.go`). The registry rejects registrations or calls with mismatched protocol versions at the boundary.
- **Lease and Health Tracking**: Providers send periodic heartbeats over their active stream (`registry:health:<toolset_id>`). If a provider's lease expires without renewal, the registry marks the toolset unhealthy and fails fast with `unavailable` rather than queuing calls into a dead stream.

### Registry Vocabulary

| Term | Meaning |
| :--- | :--- |
| **`ToolsetRegistration`** | The runtime descriptor binding a `Toolset` name, its `[]tools.ToolSpec`, its execution handler (`Execute`), and its origin (`Local`, `Registry`, `Agent`, `MCP`). |
| **`ToolCallMessage`** | The wire envelope published by the registry to `toolset:<toolset_id>:requests`, carrying `ToolUseID`, `Tool` (`tools.Ident`), raw validated `Payload` JSON, `ExecutionContext` headers, and trace context. |
| **`ToolResultMessage`** | The completion envelope returned by the provider via `CompleteToolCall` (or published to `result:<tool_use_id>`), carrying the canonical `Result` JSON, typed `ServerData` items, or structured `ToolFailure`. |

### Transcript Boundary

The Tool Registry is purely a **stateless dispatch and multiplexing bus**—it never reads, writes, or retains conversation transcripts or session history:
- All payload validation against the consumer's schema happens before dispatch, and all result/server-data persistence into the session transcript (`session.Store`) happens inside the calling agent workflow (`runtime.store` activity) after `CallTool` returns.
- Provider processes receive only the single tool call's validated payload and verified `ExecutionContext`, keeping domain services stateless with respect to agent conversations.

---

## MCP Server Definition

Goa-AI provides a complete Model Context Protocol (MCP) implementation (`dsl/mcp.go`, `expr/mcp/`, `codegen/mcp`, `runtime/mcp`, `runtime/content`) that turns any Goa service into a standards-compliant MCP server and generates typed Go MCP clients.

### Protocol and Ownership

- **JSON-RPC 2.0 Transport**: Generated MCP servers expose the standard MCP methods (`initialize`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/templates/list`, `resources/read`, `resources/subscribe`, `resources/unsubscribe`, `prompts/list`, `prompts/get`, `completion/complete`, `tasks/get`, `tasks/result`, `tasks/list`, `tasks/cancel`) over Streamable HTTP, SSE, and newline-delimited stdio (`gen/jsonrpc/mcp_<service>/`).
- **Service-Method Delegation**: Every MCP tool, resource, prompt, completion, or task operation binds to an underlying Goa service `Method`. The generated `MCPAdapter` translates between MCP wire envelopes and the service's native Go payload/result structs so business logic stays transport-agnostic.

### Catalog ownership and generated definitions

The MCP server's advertised catalog (`tools/list`, `resources/list`, `resources/templates/list`, `prompts/list`) is precomputed at codegen time into static definitions in `gen/mcp_<service>/`:
- **Static Service Binding (`BindStaticService` / `CompileStaticService`)**: For services whose MCP catalog is fixed at compile time, `codegen/mcp` emits the exact JSON-RPC catalog descriptors and schema payloads directly into the generated package.
- **Dynamic Filtering**: When tool or resource availability depends on caller principal scopes or runtime feature flags, the generated server applies an optional visibility filter over the static catalog without rebuilding schemas at runtime.

### Silent MCP HTTP responses

Per the MCP JSON-RPC 2.0 specification, inbound JSON-RPC **notifications** (messages without an `id`, such as `notifications/initialized` or `notifications/cancelled`) must not produce a JSON-RPC response body. The generated HTTP transport (`gen/jsonrpc/mcp_<service>/`) returns `202 Accepted` with an empty body for notifications and reserves `200 OK` (`application/json` or `text/event-stream`) for request-response exchanges.

### MCP DSL Quick Reference

| DSL Function | Scope | Purpose |
| :--- | :--- | :--- |
| `MCP(name, version, opts...)` | `Service` | Enables MCP for the service with server name, semver version, and protocol version (`ProtocolVersion`). |
| `ServerInstructions(text)` | `MCP` | Declares guidance on using the server, returned as `instructions` during discovery; clients may add it to the model's system prompt. |
| `MCPTool(name, description, fn)` / `Tool(...)` | `Method` / `Toolset` | Exposes a service method as an MCP tool with generated input/output JSON Schemas. |
| `ToolTitle(title)`, `ReadOnlyHint(b)`, `DestructiveHint(b)`, `IdempotentHint(b)`, `OpenWorldHint(b)` | `Tool` (`dsl/mcp_annotations.go`) | Attaches MCP behavioral annotations (`annotations`) to the advertised tool descriptor. |
| `ToolContent(fn)` | `Method` / `Tool` (`dsl/tool_content.go`) | Maps fields of the method's result type to rich MCP content blocks (`Text`, `Image`, `Audio`, `ResourceLink`, `EmbeddedResource`). |
| `Resource(name, uri, mimeType)` / `WatchableResource(...)` | `Method` | Exposes a method as a static MCP resource (`resources/read`), optionally supporting `resources/subscribe`. |
| `ResourceTemplate(name, uriTemplate, mimeType)` | `Method` | Exposes a parameterized RFC 6570 URI template (`resources/templates/list`). |
| `Prompt(name, description)` / `DynamicPrompt(...)` | `Method` | Exposes a static or method-backed prompt template (`prompts/get`). |
| `PromptCompletion(name)` / `ResourceCompletion(name)` | `Method` (`dsl/prompt_completion.go`, `dsl/resource_completion.go`) | Binds a service method to handle `completion/complete` requests for prompt arguments or resource template parameters. |
| `TaskExchange()` | `Method` | Marks a long-running method as supporting asynchronous MCP task polling and cancellation (`tasks/get`, `tasks/result`, `tasks/cancel`). |
| `SubscriptionSource(name)` | `Method` | Binds a streaming or polling source that emits `notifications/resources/updated` events to subscribed clients. |

### Generated Server, Adapter, Client, and Transport

Goa plugins that generate additional clients can call `codegen/mcp.ToolContract`
after MCP prepares the transport. It returns the tool arguments and structured
result used by the generated adapter, including the selected result view and
the argument fields available after URL binding and authentication. Filtered
named arguments and structured results have distinct type identities. The
contract also reports whether the tool returns a task that the client must
follow to completion.

Running `goa gen` on an MCP-enabled service produces two coordinated packages:
1. **`gen/mcp_<service>/`**:
   - `server.go` & `adapter.go`: The `MCPAdapter` implementing the MCP protocol methods by calling your Goa `Service` interface, validating URI templates, and converting results into MCP content blocks (`content_types.go`).
   - `client.go`: A strongly typed Go `Client` that implements `mcpruntime.Caller` for invoking remote MCP servers from Goa-AI agents.
   - `notification_encode.go`: Encoders for server-initiated notifications (`notifications/resources/updated`, `notifications/tools/list_changed`, progress updates).
2. **`gen/jsonrpc/mcp_<service>/`**:
   - HTTP, SSE, and newline-delimited stdio JSON-RPC 2.0 server entrypoints (`NewServer`, `Mount`, `ServeStdio`) and client transports with session header management (`Mcp-Session-Id`) and protocol version negotiation (`MCP-Protocol-Version`).

### Tasks, Subscriptions, Completions, and Content Blocks

- **Rich Content Blocks (`runtime/content` and `dsl/tool_content.go`)**: Both handwritten and DSL-generated tool handlers construct validated MCP content blocks via `runtime/content` (`NewText`, `NewImage`, `NewAudio`, `NewResourceLink`, `NewEmbeddedTextResource`, `NewEmbeddedBlobResource`). Generated server conversions (`codegen/mcp/content_types.go`) validate MIME types, base64 encodings, and non-empty URIs before serializing the response.
- **Asynchronous Tasks (`TaskExchange`)**: Methods annotated with `TaskExchange()` can return an initial task handle (`TaskId`, `Status: "working"`, `PollInterval`) and complete asynchronously while clients poll `tasks/get` / `tasks/result` or cancel via `tasks/cancel`.
- **Resource Subscriptions (`WatchableResource` & `SubscriptionSource`)**: Clients subscribe to watchable resource URIs via `resources/subscribe`. When the underlying `SubscriptionSource` emits a change event, the generated notifier pushes `notifications/resources/updated` over the client's SSE stream.
- **Argument Completions (`PromptCompletion` & `ResourceCompletion`)**: Routes `completion/complete` requests for `ref/prompt` and `ref/resource` references to the bound service method and returns bounded completion candidates (`Values`, `Total`, `HasMore`).

---

## Agents Quickstart & Example Scaffold

### 1. Define a Service, Toolset, and Agent (`design/design.go`)

```go
package design

import (
    . "goa.design/goa/v3/dsl"
    . "goa.design/goa-ai/dsl"
)

var _ = API("assistant", func() {})

var WeatherToolset = Toolset("weather", func() {
    Tool("get_forecast", "Get the current weather forecast for a city", func() {
        Args(func() {
            Attribute("city", String, "City name, e.g. San Francisco")
            Required("city")
        })
        Return(func() {
            Attribute("summary", String, "Weather summary")
            Attribute("temp_c", Float64, "Temperature in Celsius")
            Required("summary", "temp_c")
        })
        BindTo("get_forecast")
    })
})

var _ = Service("assistant", func() {
    Method("get_forecast", func() {
        Payload( func() {
            Attribute("city", String, "City name")
            Required("city")
        })
        Result(func() {
            Attribute("summary", String, "Weather summary")
            Attribute("temp_c", Float64, "Temperature in Celsius")
            Required("summary", "temp_c")
        })
    })

    Agent("helper", "Weather assistant agent", func() {
        Use(WeatherToolset)
        RunPolicy(func() {
            DefaultCaps(MaxToolCalls(5))
            TimeBudget("2m")
        })
    })
})
```

### 2. Generate Code and Example Scaffold

- Generate the canonical contracts under `gen/`:
  ```bash
  goa gen example.com/assistant/design
  ```
- Optionally generate starter implementation files (`goa example example.com/assistant/design`), which emits:
  - `cmd/<service>/main.go`: Runnable binary entrypoint.
  - `internal/agents/<service>/bootstrap/bootstrap.go`: Runtime construction and agent/toolset registration wiring.
  - `internal/agents/<agent>/planner/planner.go`: Starter `planner.Planner` implementation (`PlanStart` / `PlanResume`).
  - `internal/agents/<agent>/toolsets/<toolset>/execute.go`: Starter local toolset executor bound to the service's methods.
- `goa gen` also writes `AGENTS_QUICKSTART.md` at the module root (unless the `API` declares `DisableAgentDocs()`), a guide to this design's agents, tools and evaluation suites for coding agents. The agent plugin renders it from named sections, one per top-level part, so a Goa plugin that runs after it can replace one part without copying the rest; [`docs/dsl.md`](docs/dsl.md) lists the section names.

---

## Security considerations

- **Single-Edge Authorization and Context Propagation**: Validate OAuth bearer tokens, session ownership, and principal privileges at the HTTP/gRPC ingress boundary before calling `StartRun` or `PrepareContinuation`. Pass verified identity and scope identifiers via `run.Context` (`Inject`) or `ConsumerInputResolver` (`BindInput`) so the model can never forge tenant or account identifiers in tool arguments.
- **Strict Schema and Boundary Rejection**: Never sanitize, coerce, or heuristically rewrite malformed model tool calls. Generated JSON Schemas and Goa codecs reject unknown fields, invalid enum variants, and out-of-range numbers at the boundary before any domain service method is invoked. For an overlong string, correction guidance names the advertised field and includes the schema's maximum, not the submitted string.
- **Confirmation Gates for Mutating Tools**: Any tool that modifies external state or dispatches irreversible commands should declare a `Confirmation` block so the workflow suspends (`goa-ai.run-suspension.v15`) and requires an explicit, authenticated user `ProvideConfirmation` call bound to the exact checkpointed payload.

### Private OAuth credential storage

When an MCP client or remote tool provider authenticates via OAuth 2.0 (`runtime/mcp/oauth`), access tokens, refresh tokens, and PKCE verifiers must be stored in private, encrypted persistence keyed by the authenticated principal and connection ID—never placed in `run.Context`, model-visible tool arguments, `ToolResultPart.Content`, or session stream events (`session/<session_id>`).

---

## Error code mapping

### MCP JSON-RPC 2.0 Server & Protocol Error Codes (`runtime/mcp`)

| JSON-RPC Code | Goa / MCP Condition | Description |
| :--- | :--- | :--- |
| `-32700` | Parse error | Invalid JSON received by the JSON-RPC transport. |
| `-32600` | Invalid Request | The JSON payload is not a valid JSON-RPC 2.0 request object. |
| `-32601` | Method not found | Unknown MCP method or unregistered tool/prompt name. |
| `-32602` | Invalid params | Payload failed Goa schema validation, missing required fields, or invalid URI template arguments (`bad_request`, `invalid_argument`). |
| `-32603` | Internal error | Unhandled server error or downstream dependency failure (`internal`). |
| `-32020` | `HeaderMismatch` | Request session or protocol header conflicts with the established MCP session state. |
| `-32021` | `MissingRequiredClientCapability` | Client omitted a capability required by the server or tool during `initialize`. |
| `-32022` | `UnsupportedProtocolVersion` | Client requested an `MCP-Protocol-Version` not supported by the server. |

### Typed MCP Client Error Hierarchy (`runtime/mcp/errors.go`)

When a Goa-AI agent invokes an MCP server via `mcpruntime.Caller`, errors are classified into typed Go errors so the runtime's retry and recovery engine can distinguish deterministic rejections from ambiguous network failures:
- **`*mcp.ToolExecutionError`**: The MCP server returned a valid result with `isError: true` (domain-level tool rejection).
- **`*mcp.HTTPResponseError`**: The HTTP transport returned a non-2xx status code before a JSON-RPC envelope was produced.
- **`*mcp.MalformedResponseError`**: The server returned invalid JSON or a response violating the MCP schema (`malformed_result`).
- **`*mcp.InternalError`**: The server returned a JSON-RPC error object (such as `-32602` or `-32603`).
- **`*mcp.OutcomeUnknownError`**: The connection dropped or timed out after the request was sent, so the caller cannot know whether a non-idempotent tool side effect occurred.

### Declared Goa Service Error Mapping (`codegen/agent` & `runtime/toolregistry`)

When a non-task Goa service method bound to a tool declares non-fault, non-timeout errors (`Error("name", ...)` without `Fault()` or `Timeout()`), `goa gen` emits a specialized error-name switch in the generated service executor (`service_executor.go`) and tool provider (`provider.go`). Task-backed methods (`TaskExchange`) are excluded. Regenerate with `goa gen` whenever method error declarations change:

- **Precedence**:
  1. Errors implementing `planner.ToolFailureProvider` always take precedence on both in-process and registry paths.
  2. On the remote registry provider path (`toolregistry.NewToolResultDeclaredServiceErrorMessage`), field-level `ValidationIssues(err)` map to `FailureInvalidCall` (`RecoveryCorrectCall`), and reserved wire error codes handled by `defaultToolFailure` (`"stale_registration"` and `"service_unavailable"` -> `FailureUnavailable` + `RecoveryReplan`; `"outcome_unknown"` -> `FailureInternal` + `RecoveryFinish`; `"rate_limited"` -> `FailureRateLimited` + `RecoveryReplan`; `"invalid_input"` -> `FailureDomainRejection` + `RecoveryReplan`; `"invalid_arguments"` -> `FailureInvalidCall` + `RecoveryCorrectCall`; `"timeout"` -> `FailureTimeout` + `RecoveryFinish`) take precedence before declared-error lookup with no runtime `Fault` guard. On the in-process service executor path (`service_executor.go`), tool argument validation runs before the service call, so service-returned errors with `ValidationIssues`, runtime `Fault`, `Timeout`, or `len(History()) > 1` are rejected by `toolregistry.EligibleDeclaredToolFailure` and fall through to `FailureInternal` (`RecoveryFinish`).
  3. When no higher-precedence branch applies (`isDefaultFallthrough` on the remote path), single-cause errors (`Unwrap() []error` excluded) implementing `goa.GoaErrorNamer` whose name matches an eligible declared error (and without runtime `Fault`, `Timeout`, `len(History()) > 1`, or `ValidationIssues`) map to `RecoveryReplan` with `FailureUnavailable` (if declared `Temporary()`) or `FailureDomainRejection` (otherwise).
  4. All other errors map to `FailureInternal` (`RecoveryFinish`).
- **Planner Catalog Effect**: When a tool fails with `RecoveryReplan`, the runtime removes that tool from the next planner turn's advertised catalog so the model replans without immediately re-invoking the rejected tool.

---

## Contributing

- **Requirements**: Go 1.27+ (`go 1.27.3` in `go.mod`) and `golangci-lint`.
- **Standard Workflow**:
  1. Edit DSL (`dsl/`, `expr/`) or generator templates (`codegen/`), keeping codegen specialized at generation time rather than adding runtime reflection.
  2. Build and lint:
     ```bash
     make build
     make lint
     ```
  3. Run unit and end-to-end integration suites:
     ```bash
     make test
     make itest
     ```
- **Documentation Sync**: Any change to user-facing DSL functions, runtime contracts, or generated code layouts must update both this `DESIGN.md` and the documentation pages under `content/en/docs/2-goa-ai/`.

---

## Summary

Goa-AI unifies **Goa's design-first code generation** with a **durable, production-grade agentic runtime**:
- **Single Source of Truth**: Services, toolsets, agents, direct operations, typed completions, evaluation suites, and MCP servers are all declared in Goa DSL and compiled into zero-reflection Go packages.
- **Strong Boundary Contracts**: Model inputs are validated against exact JSON Schemas and generated Goa codecs; human waits use zero-wait `goa-ai.run-suspension.v15` checkpoints; remote tool providers connect over Wire Protocol v15 streams; and real-time session streams (`session/<session_id>`) deliver audience-filtered updates with deterministic `run_stream_end` completion markers.
