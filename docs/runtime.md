# Goa-AI Runtime Reference

The goa-ai runtime is the execution engine that turns your agent designs into running
systems. It coordinates workflows, planners, tools, memory, streaming, and policies
into a cohesive whole. This document explains how the runtime works, how to configure
it, and how the generated code plugs in.

## When to Use This Guide

Read this guide when you need to:

- Bootstrap a runtime for your agents
- Understand the plan → execute → resume loop
- Configure policy enforcement, memory, and streaming
- Implement custom planners or tool executors
- Debug agent behavior or performance issues

For design-time DSL concepts, see [`docs/dsl.md`](dsl.md). For a high-level system
overview, see [`docs/overview.md`](overview.md).

For tools that retain images, [native image sources](native_images.md) describes
the generated producer manifest, current-run reader, saved-message compatibility
and total work across history counting, summarization and final inference.

---

## Mental Model

The runtime operates on three layers:

```
┌─────────────────────────────────────────────────────────────────────┐
│                        Application Layer                            │
│  Services start runs; trusted hosts receive private stream events   │
└────────────────────────────────┬────────────────────────────────────┘
                                 │
┌────────────────────────────────▼────────────────────────────────────┐
│                         Runtime Layer                               │
│  Orchestrates: Planners ↔ Tools ↔ Memory ↔ Hooks ↔ Policy           │
└────────────────────────────────┬────────────────────────────────────┘
                                 │
┌────────────────────────────────▼────────────────────────────────────┐
│                         Engine Layer                                │
│  Workflow execution: Temporal, in-memory, or custom                 │
└─────────────────────────────────────────────────────────────────────┘
```

**Key concepts:**

| Concept | Purpose |
|---------|---------|
| **Runtime** | Central registry and coordinator. Holds agents, toolsets, models, hooks, and stores. |
| **Engine** | Workflow execution, activities, terminal-result queries, and cancellation. Temporal supports durable execution; in-memory execution lasts one process. |
| **Planner** | Decision-maker. Analyzes messages and returns tool calls or a final response. |
| **Toolset** | Collection of tools with shared execution logic. Generated from DSL or registered manually. |
| **Completion** | Service-owned typed direct assistant output. Generated under `gen/<service>/completions` with unary and streaming helpers backed by generated codecs. |
| **Hooks** | Internal event bus. Publishes lifecycle events for memory, streaming, and telemetry. |
| **Stream** | Host event delivery. Transforms selected hook events into typed updates for an application-owned sink. |

---

## Quick Start

### Minimal Example

```go
package main

import (
    "context"
    "fmt"
    "time"

    chat "example.com/assistant/gen/orchestrator/agents/chat"
    "goa.design/goa-ai/runtime/agent/model"
    "goa.design/goa-ai/runtime/agent/runtime"
    storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
)

func main() {
    // 1. Create the local store, session, and runtime.
    ctx := context.Background()
    runtimeStore := storageinmem.New()
    if _, err := runtimeStore.CreateSession(ctx, "session-1", time.Now().UTC()); err != nil {
        panic(err)
    }
    rt := runtime.New(runtimeStore)

    // 2. Register agent with a planner
    if err := chat.RegisterChatAgent(context.Background(), rt, chat.ChatAgentConfig{
        Planner: &MyPlanner{},
    }); err != nil {
        panic(err)
    }

    // 3. Create typed client and run
    client := chat.NewClient(rt)
    out, err := client.Run(context.Background(), "session-1", []*model.Message{{
        Role:  model.ConversationRoleUser,
        Parts: []model.Part{model.TextPart{Text: "Hello!"}},
    }}, runtime.WithRunID("run-1"))
    if err != nil {
        panic(err)
    }

    fmt.Println("Response:", out.Final)
}
```

### Production Configuration

```go
func main() {
    // Temporal engine for durable execution
    temporalEng, err := temporal.NewWorker(temporal.Options{
        ClientOptions: &client.Options{HostPort: "temporal:7233"},
        WorkerOptions: temporal.WorkerOptions{TaskQueue: "assistant"},
    })
    if err != nil {
        log.Fatal(err)
    }
    defer func() {
        if err := temporalEng.Close(); err != nil {
            log.Printf("close Temporal engine: %v", err)
        }
    }()

    // MongoDB memory store for persistent transcript memory.
    // The low-level client is a *mongo.Client from go.mongodb.org/mongo-driver/v2/mongo.
    mongoClient := newMongoClient()
    memClient, _ := memorymongoclient.New(memorymongoclient.Options{
        Client:   mongoClient,
        Database: "agents",
    })
    memStore, _ := memorymongo.NewStore(memClient)

    // Pulse sink for real-time streaming
    pulseSink, _ := pulse.NewSink(pulse.Options{Client: newPulseClient()})

    // Construct runtime with all features
    rt := runtime.New(
        runtimeStore, // Host-owned durable runtime storage
        runtime.WithEngine(temporalEng),
        runtime.WithMemoryStore(memStore),
        runtime.WithStream(pulseSink, stream.RuntimeHostProfile()),
        runtime.WithPolicy(basicpolicy.New()),
        runtime.WithLogger(telemetry.NewClueLogger()),
        runtime.WithMetrics(telemetry.NewClueMetrics()),
        runtime.WithTracer(telemetry.NewClueTracer()),
    )

    // Register toolsets first, then agents, then seal registration.
    if err := chat.RegisterChatAgent(ctx, rt, chat.ChatAgentConfig{
        Planner:      newChatPlanner(),
        HistoryModel: smallModelClient, // for history compression
    }); err != nil {
        panic(err)
    }
    if err := rt.Seal(ctx); err != nil {
        panic(err)
    }

    // Workers poll and execute; clients submit runs from anywhere
}
```

---

## Typed Direct Completions

Not every structured model interaction should be modeled as a tool call. When a
service needs a typed final assistant answer, declare `Completion(...)` in the
DSL and regenerate.

`goa gen` emits a service-owned package at `gen/<service>/completions` with:

- typed result and union types
- public `Spec<Name>()` factories that return fresh typed contracts containing
  each result schema and generated codec
- a narrow `<Name>Example()` accessor that returns an immutable copy of
  canonical JSON when the result has an authored root `Example(...)`
- public `Complete<Name>(ctx, client, req)` wrappers that own unary decoding
- public typed `StreamComplete<Name>(ctx, client, req)` wrappers that own
  streaming validation and decoding

Services may declare completions without declaring any `Agent(...)`. Agent
quickstart/example scaffolding is emitted only for services that actually own
agents.

Those helpers clone the request, attach provider-neutral `StructuredOutput`,
call the underlying `model.Client`, and decode the canonical typed payload
through the generated codec:

```go
resp, err := taskcompletion.CompleteDraftFromTranscript(ctx, modelClient, &model.Request{
    Messages: []*model.Message{{
        Role:  model.ConversationRoleUser,
        Parts: []model.Part{model.TextPart{Text: "Create a startup investigation task."}},
    }},
})
if err != nil {
    panic(err)
}

fmt.Println(resp.Value.Name)
```

Every low-level `model.StructuredOutput` must provide a nonempty `Name` and a
nonempty, compilable JSON Schema. The shared request boundary compiles that
schema once for the private request copy passed through a normal `model.Client`
call. The schema remains raw JSON bytes until the JSON Schema compiler reads it
through its in-memory resource loader; core runtime APIs never expose a
map-shaped schema contract. A raw provider called directly, including through
`CountTokens`, compiles its own request contract before translation. The
validated client checks unary JSON immediately. For streaming, it retains the
final `completion` chunk, drains the provider, validates the complete response,
and requires the exact completion bytes to match before returning the retained
chunk. A generated or caller-supplied completion validator adds checks but
cannot replace schema validation or byte reconciliation. Provider enforcement
and local validation are both required; local validation never substitutes for
a provider that cannot enforce the schema. Generated completion helpers derive
the name and schema from the validated completion DSL.

Unary completion makes exactly one model call. The response is decoded with the
generated codec. If its JSON violates the completion contract, the helper
returns a non-retryable `planner.OutputContractError` and does not ask the model
again. The same error is returned when the provider reports that generation
stopped at its output limit, even if the partial JSON satisfies the schema.
Provider errors and malformed response envelopes are also returned immediately.
On success, `completion.Response.ModelResponse` contains the exact model
response and its token usage. On failure, the response is nil, matching the
`model.Client` contract.

Typed completion helpers use the caller's `Request.Thinking`. Leave it nil
for provider defaults, or set `Effort: model.ThinkingEffortNone` in
`model.ThinkingOptions` to request that a model turn reasoning off.
See [thinking effort](#thinking-effort) for the request contract and model support.

### Forced typed tool output

Use `runtime/agent/tooloutput.Run[T]` when the requested model must return one
typed value through an ordinary tool and may replace invalid arguments. This is
a different contract from a typed completion: the provider forces one named
tool, while the agent runtime owns the bounded replacement turns.

Use `tooloutput.RunAutomatic[T]` when you explicitly want automatic provider
tool selection with the same required typed result. The provider may return
text, but text alone is never decoded as a result. The accepted response must
call the supplied tool exactly once. This helper does not switch to forced tools
or native structured output after a failure, and it does not select a model.
The existing `Run` operation still forces its named tool.

Both operations accept a typed `completion.Spec[T]`, generated from a completion
DSL declaration or built dynamically when the output schema depends on the request.
The spec contains only the output name, description, JSON schema, optional
example, and codec paired with `T`. The helper privately constructs the
ordinary `tools.ToolSpec` and uses the same typed contract for its arguments and
result. Callers therefore cannot attach tags, metadata, execution fields,
confirmation, agent delegation, or any other tool behavior to model output.
The arguments accepted from the model decode to exactly the value returned to
the caller.

Each call creates one in-memory runtime and one sessionless run. The model sees
only the supplied tool, with the choice fixed by the selected operation on every
initial and correction request. One successful tool call completes the run, and
`MaxToolCalls` is one. Malformed tool JSON and
generated schema or typed validation failures receive the runtime's canonical
bounded correction reminder. Cardinality is checked after argument validation:
a response with multiple calls and invalid arguments can be corrected into one
accepted call; none of the rejected calls executes. A validated response with
zero or multiple calls cannot complete the operation. Provider failures and
internal contract failures are terminal. Both operations reject a request that
already sets `Tools`, `ToolChoice`, `StructuredOutput`, or `Stream` before
inference.

On failure, either operation returns a `*tooloutput.RunError`. Its diagnostic
text includes the terminal error followed by the original errors
observed by that private runtime. Its text includes full nested and joined cause
messages, even when workflow records bound or omit those messages. The original
objects remain accessible with `errors.Is` and `errors.As`; exact failure strings
are not a stable contract. This preserves objects actually returned or delivered
to the tracer: tool execution already converts encoder causes to a serializable
`ToolError` chain, so their full messages survive but original encoder sentinel
identity does not. An observed model rejection may appear again at its
enclosing planner operation, so observations are not distinct model attempts.

Use `RunError.TerminalError()` to inspect only the error that ended the call.
For example, invalid arguments followed by a provider connection failure retain
both errors for troubleshooting, but the terminal error is the connection
failure. The returned terminal error may itself wrap or join causes; finding one
model rejection inside a genuinely mixed terminal failure does not make all its
causes model failures. Correction-limit exhaustion retains its existing terminal
error and does not inherit the types of earlier rejected attempts. This method
does not classify failures or change retry policy.

Typed model validation errors add their category, response fingerprint, reported
token usage, and retained response stop reason/output-limit flag when available.
Missing facts remain unknown. These facts do not imply that the original HTTP
response is available, and tool arguments or response messages are not
automatically rendered. Applications choose where to display or retain returned
errors; neither operation configures global tracing or enables body capture.

The returned error is a frozen snapshot. Caller cancellation can return before a
private activity finishes, so only observations already received are included;
later activity work cannot mutate that returned error. This does not change
cancellation or correction policy. A rejected attempt followed by valid output
still returns the accepted value and nil error. Hosted runtimes continue to use
their application-supplied tracers and run records independently of this helper.

Use a generated completion contract directly:

```go
draft, err := tooloutput.Run(
    ctx,
    modelClient,
    request,
    taskcompletion.SpecDraftFromTranscript(),
)
```

The returned value has the generated completion result type. The same factory
can be passed to `completion.Complete` or `completion.Stream` when application
code needs the generic provider-enforced helpers instead of the generated
wrappers.

Choose one generated entry point for each model interaction:

- `completions.Complete<Name>(...)` makes one provider-enforced unary request;
- `completions.StreamComplete<Name>(...)` makes one provider-enforced streaming
  request;
- `tooloutput.Run(..., completions.Spec<Name>())` runs the same typed contract
  as one ordinary forced tool with bounded argument correction;
- `tooloutput.RunAutomatic(..., completions.Spec<Name>())` uses automatic tool
  selection but still requires one accepted typed tool result; and
- `<Name>Example()` returns only the authored example when no schema or codec is
  needed.

Invalid provider-enforced output returns a nil unary response because no
accepted typed completion exists. Exposing a fresh spec factory changes only
the generated Go API; it does not change the model wire format.

Only root examples explicitly authored with Goa `Example(...)` are shown to
models. Codegen emits the annotated schema, the schema without its root example,
and standalone canonical example JSON. Adapters use the provider-native
structured-output example field when one exists; they never promote synthesized
Goa examples.

Streaming completions return a typed `completion.Streamer[T]`. Preview chunks
remain available through `Recv`, while `Value` stays unavailable until the
provider stream ends and its final response matches the final completion chunk:

```go
stream, err := taskcompletion.StreamCompleteDraftFromTranscript(ctx, modelClient, &model.Request{
    Messages: []*model.Message{{
        Role:  model.ConversationRoleUser,
        Parts: []model.Part{model.TextPart{Text: "Create a startup investigation task."}},
    }},
})
if err != nil {
    panic(err)
}
defer stream.Close()

for {
    chunk, err := stream.Recv()
    if errors.Is(err, io.EOF) {
        break
    }
    if err != nil {
        panic(err)
    }
    // Use preview completion_delta chunks here when useful.
    _ = chunk
}
value, ok := stream.Value()
if !ok {
    panic("completion stream ended without a typed value")
}
fmt.Println(value.Name)
```

Typed completion helpers are intentionally strict:

- Unary helpers accept unary requests only.
- Completion names are validated at the DSL boundary: 1-64 ASCII characters,
  letters/digits/`_`/`-` only, and must start with a letter or digit.
- Unary and streaming helpers reject tool-enabled requests and caller-supplied `StructuredOutput`.
- Unary helpers make one provider request. A generated-codec rejection returns a
  non-retryable `planner.OutputContractError` without another model request.
- Streaming providers may emit `completion_delta*` preview fragments and emit exactly one final `completion` chunk, or reject the request explicitly.
- The low-level validated stream holds the final completion and every later
  chunk until the provider ends normally, both final representations satisfy
  the request schema, and their JSON bytes match exactly. Typed helpers then
  decode that accepted value. They never restart after exposing previews; an
  invalid stream returns the same non-retryable
  output-contract error without exposing the final value.
- If a unary or streaming provider reports that generation stopped at its output
  limit (`Response.OutputLimited == true`), a final completion whose JSON bytes
  satisfy the request schema and generated codec is accepted and decoded while
  preserving `Response.OutputLimited == true` on `ModelResponse`. If the
  response stopped at the output limit without a completion or with incomplete,
  schema-invalid, or codec-rejected JSON, previews already returned remain
  provisional, `Value` remains unavailable, and validation rejects the call with
  `model.OutputValidationOutputLimited`.
- `Value` becomes available only after `Recv` reaches and validates the final
  completion; there is no separate decoder that can accept an unchecked chunk.
- Completion streams use their generated typed wrapper directly; do not route
  them through planner streaming helpers, which are for assistant transcript
  text and tool execution events.
- Providers that do not implement structured output surface `model.ErrStructuredOutputUnsupported`.
- Generated schemas are the provider-neutral source of truth. The Gemini
  adapter translates `oneOf` choices to `anyOf` and omits only validation and
  annotation keywords Vertex rejects. The validated client then applies the
  complete original schema to returned tool calls. Unknown structural keywords
  fail before the request is sent; other provider adapters must likewise fail
  explicitly when they cannot preserve the declared contract.

### Unadvertised tool name recovery

Anthropic, Bedrock, OpenAI, and Gemini/Vertex compare every returned tool name
with the exact tools advertised for that model request. If a response names a
different tool, the adapter rejects the complete response. Text, arguments,
call identifiers, and earlier valid tool blocks from that response do not enter
the accepted provider transcript and no tool from the response runs. Assistant
text already delivered is committed separately as a plain assistant message.
After detecting the name, a streaming adapter stops semantic output and drains
to normal provider completion so later cumulative token usage is still counted.
Cancellation, deadline, transport, or incomplete-stream failures remain those
failures instead of becoming recoverable name errors.

Bedrock keeps two name maps for different jobs. The map used to accept a
response contains only tools advertised in the current request. A temporary
copy also contains tool names from transcript history so Bedrock can receive
earlier `tool_use` messages in its required name format. Historical names never
enter response admission. If an advertised and historical name, or two
historical names, produce the same Bedrock identifier, the request fails before
Bedrock is called.

The runtime retains only the untouched returned name and the provider's token
usage. Generic error text is fixed and does not render the name, rejected
payload, schema, validator message, response, or correction guidance. Framework
code that needs the rejected identity uses `model.UnadvertisedToolName`; code
that needs evidence, usage, or correction uses the corresponding typed
`OutputValidationError` accessors. Bedrock may remove its `$FUNCTIONS.` prefix
from a separate copy used for lookup, but recovery keeps the prefixed name. The
next planner activity starts from the last accepted conversation, receives the
tools available for that new request, and gets a fixed reminder to choose one
of those exact names. The runtime does not guess a replacement, apply aliases
or fuzzy matching, copy the catalog into recovery state, or change the
available tools. Correction feedback does not replace active failed-call IDs:
  their restrictions remain in force on the replacement request. The replacement
may use any action permitted by that request's completion contract, including
a final answer when allowed.

Input-correction text describes JSON/schema constraints and any validated
example; it does not require another tool call. The runtime adds replacement
instructions appropriate to the current actions and completion requirements.
Direct model-client users still receive the same typed validation error and
constraint details, and choose their own recovery behavior.

For streams, validation can report the rejected name and valid token usage as
soon as `Recv` detects the bad output. The runtime does not commit recovery at
that point. The validated client keeps provider receive and close results,
validation, incomplete consumption, each observer result, every prepared
`Finish` result, usage recording, staging, and cancellation in separate private
slots. Every receive or close observer gets its own safe copy of the same
provider result. One observer's error never becomes the next observer's input.
Every prepared `Finish` callback likewise receives the same result collected
before any finisher ran. The runtime sees the frozen record only after all
finishers return.

`ValidatedStream.Close` keeps its cleanup-only contract for callers that handle
receive and close results separately. Code that owns the complete operation
passes its exact receive or processing result to `ValidatedStream.Finalize`.
Finalization returns that exact validation when provider cleanup is the only
additional failure, while preserving observer, lifecycle, context, incomplete
stream, and other independent failures. Both methods share the same
exactly-once close work, and `Close` always returns its cleanup result even when
`Finalize` has already determined the complete operation result. `Recv`,
`Close`, and `Finalize` are serialized. An observer callback must not call any
of those methods because each waits for the callback to finish.

The first `Finalize` call owns the operation result. Repeating it with the same
error returns that cached result; a concurrent or later call with a different
error reports misuse without replacing the first result. Passing nil is valid
only after clean EOF. Passing nil before EOF closes the stream and returns the
incomplete-stream failure.

Only the literal `io.EOF` value from the provider marks normal stream
completion. A wrapped EOF is a provider failure, and EOF returned by an
observer is an observer failure. Recovery never searches a joined error for
EOF.

After the planner returns, the activity closes unfinished calls, waits for
their frozen records, and makes one decision. Live text already sent remains
append-only. Before recovery or terminal failure continues, the workflow saves
that exact text as a plain assistant message under the response ID used by its
fragments. Rejected tool calls and other provider-only response parts do not
enter the transcript. The activity commits recovery only when an exact staged validation belongs to
the same model call and every operation that can change that validation
decision is clean. If provider cleanup also fails after validation completed,
the validation remains the operation result and stream tracing records the
cleanup failure separately. An observer, finisher, usage-recording, staging,
ordinary provider-read, or premature-close failure keeps its own failure
category instead of producing `ModelInvocationRecovery`. If text was already
delivered, the activity returns that text with the standardized failure so the
workflow can save the text before ending the run. If no text was delivered, the
original activity error remains an activity error, except for a local request
rejection with explicit failure details as described under
[local model-request rejections](#local-model-request-rejections). Plan and Resume
still make only one attempt. Cancellation and deadline errors remain activity
errors and
do not create a durable partial response. Planner code cannot broaden recovery by ignoring,
joining, or replacing the validation error returned by `Recv`.

Each retry consumes one existing `MaxRecoveryTurns` entry. Repeated misses end
through the normal recovery-cap path. Cancellation, deadlines, transport
failures, malformed output that has no attributable terminal usage, and
complete-answer corrections remain on their existing paths. A provider
translation failure with no complete retained body uses fixed replacement
guidance without inventing a call. Complete responses retain their call data
under the contract below. Provider diagnostics and reasoning remain excluded.
Provider usage from each rejected invocation is counted once.

### Rejected-call recovery and worker upgrades

`api.ModelInvocationRecovery` is recorded on a planner activity result and its
next input. It requires exactly one outcome:

- `ToolInput` contains nonempty `Calls` in original response order and the
  generated `Correction`. Each `RejectedToolCall` contains its exact `Name`
  and `ArgumentsJSON` string. Every call is required, including valid siblings;
  none executed. Empty or malformed argument text remains exact submitted text.
- `NoCallBodyCorrection` contains generated guidance only when the selected
  typed rejection genuinely has no complete retained response. Provider
  translation and trusted error-restoration paths can produce this outcome.
  Copy failure, an empty retained call list, invalid UTF-8 and insufficient
  budget cannot.
- `UnadvertisedToolName` retains the existing exact unknown-name outcome,
  without its arguments or a copied catalog.
- `ContextWindow` records a selected completed response's explicit context
  stop when the agent has a registered history policy, optionally carrying
  `ContextWindowNewestTurnBytes` (the compactable newest-turn `ToolResultPart`
  byte ceiling observed on that failed attempt). It carries no tool
  arguments or model-selected recovery control. The [context-window recovery
  contract](#context-window-recovery) requires compaction before another call.
  Without a history policy, the response remains an immediate typed output
  rejection; the runtime does not schedule a replacement activity.

For validation failures, the invocation journal selects the exact eligible,
finalized model operation by start order before copying its data. Context stops
belong to the exact response selected for planning. Generated correction remains
free of submitted values. One runtime renderer JSON-encodes the calls with argument text
as quoted strings and HTML escaping, explicitly labeling them untrusted,
unexecuted data. This prevents argument text from closing the reminder's
structure; it does not guarantee the model will interpret it correctly.
Runtime correlation does not ask the model to reproduce transport call IDs.
The replacement can choose a different authorized tool or value, ask a valid
question, or answer under its existing completion requirements.

One selected rejection owns this context through its immediate replacement.
Acceptance clears it; a subsequent rejection replaces it with that attempt's
own data. Copies isolate the recorded response, pending workflow state and
activity inputs. The context stays outside accepted `Messages`, tool execution,
run-log tool starts/results, reusable older-turn summaries, suspension
checkpoints and eval `ToolCalls`/`ToolCompletions`.

Decision lifetime does not imply ephemeral storage: submitted arguments now
remain in Temporal activity history under normal access and retention controls.
No automatic telemetry export or public model-gateway body field is added.
The existing 4,096-byte generated-correction bound, bounded response copy,
1 MiB whole-activity output/codec limit and 1,000,000-byte scheduled planner-input
limit remain unchanged. Escaping counts toward those whole-value limits.
Required calls are never truncated or dropped. Large complete-call recoveries
that formerly fit as correction-only values can now fail explicitly.

**Upgrade requirement:** the former flat `Correction` activity field is removed.
Strict workflow decoding rejects it; old code likewise cannot decode the new
complete-call shape. There is no legacy decoder, optional evidence fallback or
workflow-version branch. Old recovery histories must run and replay with their
matching old program. New histories must use the new program and must not be
rolled back to an older decoder. Histories without this recovery value and
ordinary accepted suspension checkpoints keep their existing contracts.
No Goa or client generation is required. Likewise,
`api.ModelInvocationRecovery.ContextWindowNewestTurnBytes` and workflow-level
`> 1 MB` parallel tool-batch compaction (`appendUserToolRecordResults`) alter
Temporal plan-activity payloads and workflow replay history
(`RunLogMessagesAppended` deltas and compacted-result `<system-reminder>`
messages), so deployments using Temporal must roll workers on versioned task
queues or drain in-flight runs before rolling back.

Continuation-availability activity requests now carry the workflow's complete
`run.Context` instead of separate run, session and text-only fields. This lets a
catalog read the accepted native operation and labels before selecting a new
page provider. An unfinished request written with the old fields must execute
with its matching old handler; the new handler does not reconstruct missing
context. Completed boolean decisions remain replayable. If no unfinished query
exists, availability returns without reading the current provider catalog.

Registered tool activity results now carry `api.ToolOutput.OutcomeUnknown`
when the registry or the call executor reports `outcome_unknown`, meaning the
call's effect may have occurred. The field is omitted when false, so a new
workflow still decodes every result an old activity worker wrote. An old
workflow decodes strictly and rejects a result that sets the field, so a new
activity worker must not complete work scheduled by an old workflow build, and
a history that recorded a set field must not replay on an older build after a
rollback.

Use the application's verified worker-build routing to keep existing pinned
work on its old build and start new work on the new build. Applications using
unversioned workers must drain affected work before replacement or isolate the
old queue until it closes. Treat these as three separate release decisions:

1. Stop assigning **new** work to an old build only after verifying the routing
   transition and exact-build routing for existing work.
2. Retire old worker **processes** only after authoritative drain and after
   accounting for supported closed-history queries or resets that execute old
   workflow code. An empty running-work list alone does not prove this.
3. Delete old **binaries, images, source and retention artifacts** only when no
   retained history or supported replay/query/reset obligation still needs
   them, including exported histories. Name the retention owner and concrete
   expiry evidence; do not infer an expiry from worker scale-down.

Keep immutable matching release artifacts while those obligations remain.
They are release assets, not a second decoder in the new runtime. Fresh
running-work, routing and retention evidence is required at application
adoption; the framework change alone grants no production cutover.

### Tool input validation across model gateways

A raw model gateway transports provider chunks and the complete response; it
does not replace the request owner's tool input contract. The consuming process
keeps the exact advertised schema and any attached generated decoder together.
Provider adapters still reject malformed JSON, unknown tool names, invalid
identifiers, illegal event order, incomplete streams, and provider errors
before output crosses the transport. For malformed tool argument JSON, an
adapter may finish reading only terminal completion and usage events, then
return the fixed JSON instruction with the verified input contract name through
the existing typed output rejection.
It never exposes or repairs the malformed bytes.

The consuming `model.Client` retains streamed tool argument fragments and
completed calls, drains the provider through terminal usage and response, and
first reconciles every chunk with that response. It then applies each tool's
advertised schema before its generated payload decoder. The correction and
terminal-error rules are the same as
[Model-Visible Tool Arguments](#model-visible-tool-arguments). The client
exposes no argument fragment or completed call from a rejected response. A
stream mismatch or provider-protocol failure remains terminal and takes
precedence over argument correction.

Provider processes that need adaptive token admission can apply
`AdaptiveRateLimiter.WrapProvider` while preserving this raw gateway contract.
Planner and runtime processes use `AdaptiveRateLimiter.Middleware` when the
limiter belongs beneath a validated client. A shared limiter subscribes before
initializing its Redis capacity and waits for that value to reach the local map.
Use a process-lifetime context: cancellation stops initialization or subsequent
capacity updates and releases the subscription. Failed initialization returns
an error; it does not substitute process-local capacity.

### Model request and output bounds

Every model request is checked before the client copies it or calls observers
and providers. Messages, media, prompt references, tool names and schemas, and
structured-output contracts share one limit of 16 MiB and 100,000 visited
values. Collections are checked before the client allocates their copies.

Every unary model response is checked before the runtime copies, fingerprints,
or decodes it. Model-controlled strings, raw JSON, binary data, citation source
content, metadata keys and values, and tool-result content share one limit of
16 MiB and 100,000 visited values. Each nested metadata or tool-result value may
be at most 64 levels deep. Collections are checked before the runtime allocates
their copies.

A stream applies the same limits to the cumulative chunks and to its complete
response. The complete response is also bounded independently. Before copying
it, reconciliation exempts only text, citations, reasoning, tool calls, usage,
and stop data that exactly repeat accepted chunks. Final-response wrappers,
metadata, and any new or mismatched data consume the remaining shared budget.
Internal fingerprints, ownership copies, observer copies, and planner text
accumulation do not create additional budget charges. A stream that exceeds
either limit fails before growing chunk accumulators or copying its complete
response.

`TokenUsage.Model` records only a concrete model identity reported by the
provider. It remains empty when the provider omits that identity; the client
does not substitute `Request.Model`. `TokenUsage.ModelClass` records the logical
class from the immutable request contract.

Canonical metadata and tool-result values may contain nil, booleans, finite
numbers, valid UTF-8 strings, byte slices, arrays, slices, and maps with valid
UTF-8 string keys. Structs and pointers are not canonical values. A bounded
struct may be retained only inside rejected-response evidence so an observer can
diagnose the contract failure; pointers are unsupported even there because
their target cannot be copied safely. Reference cycles, invalid UTF-8, and
unsupported kinds fail explicitly. The runtime never truncates, coerces,
repairs, or silently omits model output.

### JSON boundary contract

Vertex function-call arguments require valid UTF-8 string values and object
keys, including nested values. Invalid byte sequences are rejected before the
adapter allocates the encoded payload; they are not replaced with different
text. Valid Unicode, including the replacement character U+FFFD itself, is
preserved. The exact encoded argument limit remains 16 MiB, with the existing
depth and value-count limits.

The shared workflow codec checks map keys before encoding new workflow and
activity payloads. Keys must have underlying kind string and must not implement
custom JSON or text encoders. Plain strings and named string types without
those encoders preserve their text. Custom key encoders are rejected before
their methods can run or allocate unchecked output.

Callers using a custom-encoded key type must supply plain string keys or a
named string type without an encoder before writing a new workflow payload.
These map-key write restrictions do not change persisted JSON reads or
stored-data formats and require no stored-data migration.

`hooks.DecodeFromRecordInput` and `hooks.DecodeRunlogEvent` use strict payload
decoding for `RunStarted`, `RunSuspended`, `RunCompleted`, `ChildRunLinked`,
`ModelOutputRejected`, and `PlannerOutputRejected`. Their raw JSON must be valid
UTF-8: malformed byte sequences return an error before JSON decoding can replace
them with U+FFFD. Each payload must still be one non-null object with no unknown
fields or trailing values. Valid non-ASCII text, Unicode and control escapes,
and literal or escaped U+FFFD retain their existing decoding behavior.

Lifecycle validators use this decoder before the store appends records or
changes run state. Previously saved records containing invalid raw UTF-8 now
fail decoding too; the runtime does not normalize, truncate, or rewrite them.
Valid record formats and schema versions are unchanged, and no regeneration or
stored-data migration is required for valid records. This check adds no byte
cap and does not broaden validation of other hook kinds.

---

## Thinking effort

Set `model.Request.Thinking` to choose how much the model reasons and whether
it returns a readable summary. For example, this request asks for high effort
and a summary.

```go
req.Thinking = &model.ThinkingOptions{
    Effort:    model.ThinkingEffortHigh,
    Summaries: true,
}
```

A nil `Thinking` means the caller leaves the choice open. A non-nil
`Thinking` requires an `Effort` value. Use `default` for the provider's
own effort or `none` to request that the model turn reasoning off. The other
values are `minimal`, `low`, `medium`, `high`, `xhigh`, and `max`, in
increasing order of effort. `Summaries: true` asks the provider for readable
reasoning text and is invalid with `none`. The stream profile controls who
receives thinking events.

### Choosing a default for an agent

For calls through `PlannerContext.PlannerModelClient`, the runtime fills in a
nil `Request.Thinking` from the registered `RunPolicy.Thinking`. Set that
policy in the [agent design](dsl.md#thinking-policy) or in the generated
`<Agent>Config.Thinking` at registration. A non-nil config value replaces the
whole design value, including the summary setting. The runtime validates and
copies the resulting policy when it registers the agent. An explicit request
value takes precedence over the whole policy. For example,
`Effort: model.ThinkingEffortDefault` with `Summaries: false` overrides a
high-effort policy and leaves the provider's reasoning behavior in effect.
When both the request and the registered policy leave the choice open, the
provider uses its default.

The runtime applies the choice before measuring the destination request for
history selection. Calls through `ModelClient`, typed completions, and calls
that write history summaries use their own requests. An agent that runs as a
tool of another agent uses its own registered policy, not its caller's. Provider token-counting
requests omit the effort field. A counting endpoint can still receive
provider-specific thinking mode or summary settings.

Adapters translate the choice for the selected model. Known unsupported
settings fail with `model.ErrThinkingUnsupported`. For other rejections, the
adapter returns the provider's error. See the adapter details for
[OpenAI Responses](#openai-adapter-matrix),
[OpenAI Responses on Bedrock](#openai-responses-on-amazon-bedrock),
[Claude](#thinking-and-tool-choice-on-claude), and
[Gemini on Vertex](#thinking-on-gemini-3).

When a traced model call carries a thinking choice, its span records
`goa_ai.request.thinking.effort`, `goa_ai.request.thinking.summaries`, and
`goa_ai.request.thinking.source`. The source is `request` for an explicit
request value or `run_policy` when the runtime supplied the registered policy.

### Upgrading thinking settings

Move each old setting to the request that uses it, or to the agent's thinking
policy for calls through `PlannerModelClient`.

| Removed setting | How to migrate |
| --- | --- |
| `ThinkingOptions.Enable` | For `true`, select an effort the model supports. To leave the amount to the provider and request readable reasoning, use `default` with `Summaries: true`. For `false`, see the adapter list below this table. |
| `ThinkingOptions.Interleaved` | Remove the flag. The provider manages reasoning during tool use. |
| `ThinkingOptions.BudgetTokens` and the `ThinkingBudget` fields on `anthropic.Options`, `bedrock.AnthropicOptions`, `vertex.AnthropicOptions`, `vertex.Options`, and `runtime.VertexConfig` | Choose a supported effort. Effort values do not translate to a fixed token budget. |
| `openai.Options.ThinkingEffort` and `runtime.OpenAIConfig.ThinkingEffort` | Use `ThinkingOptions.Effort` for the request or policy. Set `Summaries` if the caller needs the readable summary. |
| `openai.Options.DisabledThinkingEffort` and `vertex.Options.DisabledThinkingLevel` | Use `none` to request off on a model that supports it. To request the least reasoning a model offers, choose its lowest supported effort. |
| `transcript.ValidateBedrock` | Remove the call. Bedrock Converse handles thinking with the provider's adaptive mode and allows tool turns without a leading thinking block. |

What `Enable: false` sent depended on the adapter, so its replacement does too:

- Anthropic Messages and Bedrock Converse sent nothing. Leave `Thinking` nil.
  `none` now sends an explicit off setting, which Claude models that always
  reason reject.
- OpenAI Responses sent `reasoning.effort: "none"` only when the client set
  `DisabledThinkingEffort: "none"`. Use `none` for those clients and leave
  `Thinking` nil for the others.
- Vertex Gemini sent the client's `DisabledThinkingLevel` on Gemini 3 and a
  zero budget on older models. Use that level as the effort, such as
  `minimal` or `low`. The adapter refuses `none` for Gemini.

The old enabled setting asked the provider for readable reasoning
automatically. If your application displays or stores that text, set
`Summaries: true` on the request or policy. Signed and encrypted reasoning
returned by the provider can still be replayed with summaries disabled.
`Summaries: false` means the adapter does not ask for readable reasoning. A
model that returns it by default can still do so.

The Anthropic Messages and Bedrock Converse adapters return
`model.ErrThinkingUnsupported` before issuing a provider request when a
recognized Claude model requires a manual budget and the caller asks it to
reason. This includes Claude 3, Opus and Sonnet before 4.6, and Haiku before 5.
Goa-AI no longer sends reasoning token budgets. Use an adaptive Claude model
for explicit reasoning with effort or summaries. The `none` setting still
requests the selected model's off behavior where supported.

Upgrade model gateway clients and servers together. The gRPC
`ThinkingOptions` message replaces `enable`, `interleaved`, and
`budget_tokens` with required `effort` and `summaries` fields at new field
numbers. Mixed versions reject requests carrying thinking options.

## Token usage

`model.TokenUsage` reports measured token counts for one model call. Adapters
use the same fields for standard input, cache reads, cache writes, and output.
Prices and any pricing breakdown within those categories depend on the provider.

| Field | Meaning |
| --- | --- |
| `InputTokens` | Input billed at the model's standard input price. It excludes cached input. |
| `CacheReadTokens` | Input the provider read from a prompt cache. |
| `CacheWriteTokens` | Input the provider wrote to a prompt cache. |
| `OutputTokens` | Everything the model generated, including reasoning that was not returned as text. |
| `ReasoningTokens` | The part of `OutputTokens` spent reasoning. It is a breakdown and is never added to a total. |
| `UnclassifiedTokens` | Measured tokens whose input, output, or cache category is unavailable. A search can preserve these tokens alongside classified counts from other requests. |
| `TotalTokens` | The sum of the disjoint counts, including unclassified tokens. A provider that reports only a total can supply it directly. |

The four billing categories and the unclassified count are disjoint. For example,
a request whose 19,687-token system prompt is read from the
cache, followed by a 31-token question and a 504-token answer of which 363
tokens were reasoning, reports:

```go
model.TokenUsage{
    InputTokens:     31,
    CacheReadTokens: 19687,
    OutputTokens:    504,
    ReasoningTokens: 363,
    TotalTokens:     20222,
}
```

`ReasoningTokens` is zero when the provider reports no split. That does not
mean the model did not reason: the reasoning is still counted in
`OutputTokens`. Models that reason by default bill reasoning tokens even when
`Summaries` is off and no reasoning text is returned.

The model client sets `TotalTokens` consistently for responses, stream deltas,
and usage retained on a failed call. When a provider supplies a total alone,
the client preserves that count and leaves the breakdown empty.

### How adapters map provider usage

Providers report overlapping counts in different ways. Each adapter converts
them:

| Adapter | Input | Cache read and write | Reasoning |
| --- | --- | --- | --- |
| Anthropic Messages | `input_tokens`, which already excludes cached input | `cache_read_input_tokens`, `cache_creation_input_tokens` | `output_tokens_details.thinking_tokens` |
| Bedrock Converse | `inputTokens`, which already excludes cached input | `cacheReadInputTokens`, `cacheWriteInputTokens` | The model's native output token details, which the adapter asks Bedrock to return |
| OpenAI Responses | `input_tokens` minus `cached_tokens` and `cache_write_tokens` | `cached_tokens`, `cache_write_tokens` | `output_tokens_details.reasoning_tokens` |
| Vertex Gemini | `promptTokenCount` minus `cachedContentTokenCount`, plus `toolUsePromptTokenCount` | `cachedContentTokenCount`; Gemini bills no cache write | `thoughtsTokenCount`, which the adapter also adds to output |

Bedrock returns the native details for Claude on unary and streaming calls and
for Amazon Ergo on unary calls. Ergo streams carry no reasoning split.

### Where usage is reported

- `model.Response.Usage` and `model.UsageChunk` carry usage for one call.
  Stream deltas add up to the final response usage.
- The runtime publishes one usage event per model call, with the model that
  produced it, and reports the run's sum in `RunOutput.Usage`. A run that
  continues a suspended run includes the usage of the run it continues. An
  agent called as a tool reports usage on its own run, not on its caller's.
- Model-call spans record usage with the OpenTelemetry GenAI attributes.
  Those attributes define input differently: `gen_ai.usage.input_tokens`
  counts all input, so the runtime records
  `InputTokens + CacheReadTokens + CacheWriteTokens` there, beside
  `gen_ai.usage.cache_read.input_tokens` and
  `gen_ai.usage.cache_creation.input_tokens`.
  `gen_ai.usage.reasoning.output_tokens` is recorded when a provider reports
  the split.

Per-request fees that are not tokens, such as a provider's web search or
grounding charge, are not part of `TokenUsage`.

### Upgrading usage consumers

- **OpenAI Responses and Vertex Gemini.** `InputTokens` used to include cached
  input. It now excludes it. For OpenAI Responses, add `CacheReadTokens` and
  `CacheWriteTokens` to compare with the previous input count. Vertex Gemini
  also counts tool-use prompt tokens in `InputTokens`.
- **Anthropic Messages, including Claude on Vertex and
  `bedrock.NewAnthropic`.** `TotalTokens` used to be input plus output only.
  It now includes cache reads and cache writes.
- **Spans.** `gen_ai.usage.input_tokens` on Claude spans now includes cached
  input, as it already did for OpenAI and Gemini.
- **Rate limiting.** Token-capacity reconciliation uses the provider's raw
  load estimate. The model client computes billing totals after middleware.
- **Stored records.** Usage in hook events, run results, and checkpoints keeps
  its field names and adds `ReasoningTokens` and `UnclassifiedTokens` when
  their values are nonzero. Records written before the upgrade keep their
  saved values and provider-specific meanings. Continuation requires
  `goa-ai.run-suspension.v15` so a run cannot add old counters to the new
  billing counts. Resolve outstanding suspensions before upgrading and
  deploy all workers together.
- **Model gateway.** The usage message gains required `reasoning_tokens` and
  `unclassified_tokens` fields. Upgrade gateway servers and clients together.

## OpenAI Adapter Matrix

The `features/model/openai` adapter uses the official `openai-go/v3` Responses
API. The following matrix describes its direct OpenAI constructors (`New`,
`NewProvider` and the API-key conveniences). The strict Bedrock constructor
uses the same tool-schema compiler; Bedrock transport restrictions are described below.

| Capability | Status |
|------------|--------|
| Unary assistant text | Supported |
| Unary tool calls with provider-issued IDs | Supported |
| Runtime-owned factory | Supported via `Runtime.NewOpenAIModelClient(...)` |
| Explicit full transcript input | Supported; callers pass the complete provider-ready transcript in `model.Request.Messages` |
| Assistant `tool_use` + user `tool_result` transcript replay | Supported for OpenAI-representable assistant turns; version 2 function-call metadata retains its canonical agreement payload, so replay validation remains independent of the currently advertised tool catalog. Unversioned persisted metadata keeps the original exact-arguments agreement contract. Unknown versions and malformed combinations fail closed; tool-result errors stay explicit |
| Streaming text | Supported |
| Streaming `tool_call_delta` and final `tool_call` | Supported |
| Streaming usage and stop chunks | Supported |
| Model-class routing (`default`, `high-reasoning`, `small`) | Supported |
| Structured output (`completion_delta` + final `completion`) | Supported via OpenAI `json_schema` response format, but not in combination with tools |
| Strict schemas | Tool and structured-output schemas are sent with `strict:true`; supported optional non-nullable members become required and nullable on the wire, and the adapter removes those null members before original-schema validation. Unsupported presence and object-membership contracts listed below fail before transport. Root unions, unsupported composition and validation keywords, schema-valued `additionalProperties`, more than 5,000 properties, more than 1,000 enum values, more than 120,000 characters across property names, definition names, enum strings, and string constants, or nesting beyond 10 levels are also rejected before the provider call. An enum with more than 250 string values may contain at most 15,000 characters. Fine-tuned model IDs beginning with `ft:` additionally reject unsupported string, numeric, array, and `patternProperties` constraints |
| Cache options / cache checkpoints | Rejected explicitly |
| Thinking | Absent `Request.Thinking` and `ThinkingEffortDefault` without `Summaries` omit `reasoning` so the provider applies its own default. Explicit efforts (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`) map to `reasoning.effort`; `Summaries: true` adds `reasoning.summary:"auto"`. Unsupported model settings return the provider's error unchanged. Explicit request temperature fails fast when reasoning is requested (`minimal`–`max` or `Summaries: true`), and a configured default temperature is omitted then |

The strict compiler preserves two states for optional non-nullable fields:
absence and a value. For example, an optional string accepts `{}` or
`{"label":"ready"}` in the original contract. The strict schema requires
`{"label":null}` or `{"label":"ready"}`; decoding restores `{}` for the first
case. Explicit `false`, `0`, empty strings, empty arrays, and empty objects are
values and are never treated as omission. Required nullable fields keep their
meaningful nulls, including nullability supplied through a reference. Nullable
array elements also remain values.

Strict compilation rejects these contracts before making a provider request:

- An originally optional member that also accepts null. Absence, null, and a
  value are three distinct states; making the member required would lose
  absence. Null acceptance is determined by the compiled original schema,
  including references and enum constraints.
- A concrete object without explicit `additionalProperties:false`. The
  compiler does not infer closure from other constraints, even when a constant
  or composition would imply it. A plain reference or branch-only union
  wrapper relies on its complete, explicitly closed targets or branches.
- A union combined with local `properties`, `patternProperties`,
  `additionalProperties`, or `required`. Shared object rules must be expressed
  in each complete branch; the compiler does not merge separate object
  definitions.
- Reachable reference cycles, or a reference combined with structural siblings
  such as local properties, additional-property rules, required members, items,
  or union branches. This restriction includes redundant structural siblings;
  it describes the compiler's supported subset, not a claim that every such
  composition is impossible to represent. Plain acyclic references, including
  reuse at different optional sites, are supported.
- A `patternProperties` value whose descendants need optional-member null
  removal, or a pattern that forbids the null needed to omit a matching named
  member. Patterns without either conflict remain supported by the local
  compiler. This does not establish acceptance by any particular provider.
- A `const` or `enum` constraint on a value whose own schema needs
  optional-member null removal. This includes constraints beside a reference
  and inside its target. The compiler checks the schema's structure, not each
  fixed value: even populated object literals and fixed empty arrays are
  rejected when their schemas contain descendants that need omission
  conversion. These compositions are outside the supported subset; the
  compiler does not rewrite their literals or compare equivalent constraints.

Scalar constants, required meaningful nulls, and closed object or array
literals whose member schemas require no omission conversion remain supported,
including through references. Making the entire containing field optional is
also supported: a complete constant object can be omitted with an outer null
without changing any member of the constant.

Optional membership follows each object's own `required` list. The pattern
overlap restriction also applies when other constraints, such as an object
constant, would make that locally optional member effectively required. Declare
that requirement explicitly when it is part of the intended object contract.

Closed object unions with required, disjoint string tags preserve each branch's
own omission rules. These checks apply only to strict provider compilation,
including structured output; they do not restrict internal runtime tools or
change complete-schema Bedrock generation.

For function tools and structured responses that need optional-member removal,
the adapter appends this explanation to the provider-facing description:
“In the strict schema, an optional field that should be omitted is represented
by null. Use null when the instructions say to omit a field.”
For structured responses, the response-format description also includes the
caller's authored `StructuredOutput.Description`, which explains the response's
purpose. The adapter preserves that text whether or not omission conversion is
needed. If neither an authored description nor the explanation is needed, the
response-format description remains absent.

The caller's description, schema, examples, and runtime correction guidance
remain in their original form. Those examples describe decoded arguments or
responses; they may omit fields that strict wire JSON must supply as null.
The explanation describes how to follow an instruction to omit a field. It
does not change domain rules or repair an explicit value chosen by the model.

Before upgrading a strict client, check custom tool and structured-output
schemas against these restrictions. If null has no distinct domain meaning,
remove it from an optional member's original allowed values. If absence, clear,
and set are all meaningful, use explicit domain actions or a closed tagged
union that represents them separately. Close objects only when undeclared
members are invalid by design; otherwise redesign their representation before
using strict generation. Put complete object definitions in reference targets
and union branches, and remove redundant structural rules from their wrappers.
There is no automatic fallback or public schema mode.
Supported schemas need no generated-code or stored-data migration.

This adapter boundary lets an inference backend change providers without
changing its planners or runtime flow.

### OpenAI Responses on Amazon Bedrock

`openai.NewBedrock(ctx, region, credentials, opts, requestOpts...)` constructs a
validated client using the official SDK's Bedrock Runtime transport.
`NewBedrockProvider` returns the raw provider for middleware composition before
`model.NewClient`. The arguments are an explicit AWS region, an
`aws.CredentialsProvider`, the existing model `Options`, and optional official
SDK transport settings. `opts.Client` must be absent: this constructor builds
the SDK client instead of silently ignoring an injected client.

The SDK owns AWS Signature Version 4 authentication, credential refresh and
regional endpoint resolution, including AWS partitions. It selects Runtime by
default and honors `AWS_BEDROCK_BASE_URL`. Supported request options include
`option.WithHTTPClient` and `option.WithMaxRetries`; the SDK rejects
`option.WithBaseURL` and authentication overrides when building a request,
before HTTP, for this authenticated client.
SDK retry defaults apply unless the caller explicitly configures them.

This constructor advertises each tool's complete JSON Schema, including
examples, definitions and numeric constraints, with `strict:false`. It does
not project the schema into OpenAI strict form, remove optional nulls or repair
arguments. The validated client checks returned arguments against the complete
original schema and generated decoder. This provides local rejection, **not**
a claim that Bedrock enforces the schema during generation. Direct OpenAI
constructors retain their existing `strict:true` projection.

`NewBedrockStrictProvider` explicitly selects that strict tool-schema contract
with the same Bedrock transport. It returns a provider for middleware and
`model.NewClient`, always sends function tools with `strict:true`, and returns
compilation or provider errors without switching to complete-schema generation.
It shares the existing strict compiler, including its documented subset limits;
it does not extend support to arbitrary custom schemas. Required, disjoint
string tags select each object union branch's own optional-null removal rules.
Original response bytes remain available for provider replay while canonical
arguments undergo the original schema and generated decoder validation.
Bedrock's unary structured-output support, streaming restriction and local token
estimate apply to this constructor too. Existing Bedrock constructors keep their
complete-schema contract unchanged; strictness is never selected per tool or
after a failure.

These constructors share full ordered transcript encoding, text and tool-call
streaming, provider-issued tool IDs, reversible tool names, encrypted reasoning
replay and the existing logical model classes. They use the
[Responses reasoning fields](#openai-adapter-matrix) for the request's effort and
summary choice. Every stateless request includes `reasoning.encrypted_content`
so returned encrypted content is available for replay at any effort. Choose the
model ID for your deployment. For example, use
`global.openai.gpt-5.6-terra` or `us.amazon.ergo-1.0` where those Bedrock
inference profiles are available. See [Amazon Ergo](#amazon-ergo-10-on-bedrock-responses)
for its supported efforts.

Bedrock requests explicitly set `store:false`, `background:false`, disabled
input truncation, and explicit prompt caching without checkpoints. They do not
write prompt caches implicitly. Cache options or inline checkpoints are
rejected before HTTP rather than silently moved or dropped. Provider-reported
cache reads and writes are retained in usage.

Unary `Complete` supports native `StructuredOutput` on models that accept
Responses JSON Schema output. The adapter sends `text.format` with
`type:"json_schema"`, the supplied name, the shared strict schema projection,
and `strict:true`, then validates returned JSON against the original schema.
This is independent of the constructor's function-tool strictness. The same
strict-schema subset and prohibition on combining structured output with tools
apply as for direct OpenAI. Unsupported model or schema settings return errors;
the adapter does not switch to a tool or an unconstrained text response.
For example, the [Bedrock GPT-5.6 Terra contract](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-openai-gpt-56-terra.html)
documents JSON Schema output for non-streaming Responses calls.

`Stream` rejects `StructuredOutput` with `model.ErrStructuredOutputUnsupported`
before HTTP, even when the request's `Stream` hint is false. Direct OpenAI
structured-output streams and ordinary Bedrock text and tool streams retain
their existing behavior.

`CountTokens` prepares the request locally without HTTP and returns `Exact=false`.
Text, tools, structured-output schemas, and opaque replay content use serialized
bytes divided by three, rounded up, plus 500 framing tokens. Native image data
URLs are excluded from that byte calculation. For GPT-5.6 Sol, Terra, and Luna,
each image instead uses
the [documented auto/original dimension rule](https://developers.openai.com/api/docs/guides/images-vision):
fit within 65,535 pixels on each side, count 32-pixel patches, and round up the
1.2 token multiplier. More than 30,000 patches rejects that individual image;
multiple valid images add their counts independently. PNG, JPEG, GIF, and WebP
headers are decoded without altering the image sent for inference.

Other Bedrock Responses models (including GPT-6 Sol, GPT-6.1 Sol, GPT-6.1 Terra,
GPT-6.2 Sol, and newer models) default to a local estimate of 32-pixel patches
times 1.2, rounded up, without applying GPT-5.6 image limits or resizing. This
is an admission and compaction estimate, not a documented billing formula or an
upper bound. AWS validates the actual model and images; accounting uses the
response usage.

Empty model names and unreadable image headers return a counting error.
Completion and streaming keep their existing provider-owned validation and never
depend on local image counting rules. The estimate is neither billing usage nor
a context-window guarantee; exact-count callers must reject it. Direct OpenAI
counting remains unsupported. This is a framework provider integration, not a
complete migration for an application whose history fitting, explicit count API
or rate admission requires exact token counts. Those application contracts must
be resolved separately before switching its production model.

The provider contract follows the [official Go SDK Bedrock
configuration](https://github.com/openai/openai-go/blob/v3.56.0/bedrock/bedrock.go),
the [AWS Terra model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-openai-gpt-56-terra.html),
the [AWS Amazon Ergo 1.0 model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html),
and [AWS explicit prompt caching](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html).

#### Amazon Ergo 1.0 on Bedrock Responses

Amazon Ergo 1.0 runs through `openai.NewBedrock*` without model-specific
branches in the adapter. Configure clients routing to Ergo for the provider's
documented model contract:

- **Inference profile IDs**: invoke Ergo with an inference profile such as
  `us.amazon.ergo-1.0` or `global.amazon.ergo-1.0`. Bedrock rejects direct
  on-demand invocation of the bare foundation model ID (`amazon.ergo-1.0`).
- **Always-on reasoning and effort**: Ergo always performs reasoning and returns
  encrypted reasoning content that the adapter preserves for replay.
  `Request.Thinking` forwards `low`, `medium`, `high`, `xhigh`, and `max` as
  `reasoning.effort`, and `Summaries: true` sends `reasoning.summary:"auto"`
  (live-verified replay-safe across unary and streaming multi-turn tool calls
  alongside `encrypted_content`). Bedrock rejects `ThinkingEffortNone`
  (`reasoning.effort:"none"`) with HTTP 400 (`unsupported_value`), which the
  adapter returns unchanged as a provider error.
- **Temperature**: Ergo accepts `temperature` only with the value `1` and
  rejects other values with HTTP 400 (`invalid_value`). Leave
  `Options.Temperature` and `Request.Temperature` unset.
- **Output limit and `OutputLimited`**: reasoning shares the `max_output_tokens`
  budget. When a small output cap is exhausted during reasoning before visible
  text is emitted, Bedrock returns `status:"incomplete"` with
  `incomplete_details.reason:"max_output_tokens"` and a reasoning-only output
  item. The adapter reports `StopReason:"max_output_tokens"`,
  `OutputLimited:true`, and no visible text for ordinary calls, and
  `OutputValidationOutputLimited` for unary `StructuredOutput`. AWS recommends
  configuring an output limit of at least `8,192` tokens for Ergo.
- **Local `CountTokens` estimate**: Ergo uses the adapter's local byte-based
  estimator (`Exact=false`). Because multi-turn requests serialize opaque
  replayed `encrypted_content` into the request payload, `CountTokens` counts
  those envelope bytes and can overestimate actual provider input tokens, while
  still providing no guaranteed upper bound.

### Upgrading injected OpenAI clients

The adapter now depends on `github.com/openai/openai-go/v3`. API-key convenience
constructors and `Runtime.NewOpenAIModelClient` keep their existing signatures.
Code that injects `Options.Client`, implements `ResponsesClient`, or imports its
SDK parameter/stream types must update those imports from
`github.com/openai/openai-go/...` to `github.com/openai/openai-go/v3/...`.
SDK v1 services no longer satisfy the interface; this is a source compatibility
change, not a wire or persisted-transcript migration. Function-result SDK
parameters now use optional `CallID` and a string/content `Output` union; custom
SDK fakes must follow those v3 types. No DSL regeneration is required.

Model adapters are stateless at the transcript boundary. They never rehydrate
history from a `RunID`; runtime-owned callers must supply the full transcript,
and durable recovery rebuilds that transcript from runlog
`transcript_messages_appended` records.

### Canonical message metadata and citations

`model.Message.Meta` carries provider-authored replay data. Boundaries that
persist or transport that map should use `model.MarshalMetadata` and
`model.UnmarshalMetadata`: metadata is one JSON object, decoded numbers remain
`json.Number`, trailing data and non-object roots are rejected, and nil or an
empty object canonicalizes to nil. Before a response reaches planner code,
copying and fingerprinting reject metadata with reference cycles, more than 64
nested values, or more than 100,000 visited values in one metadata object or
tool-result value. Strings, byte slices, and map keys in one such value may
total at most 16 MiB. Accepted metadata and tool-result values contain nil,
booleans, finite numbers, strings, string-keyed maps, slices, and arrays.
Structs and pointer-shaped values are retained only as bounded rejection
evidence and are not accepted as canonical model data.

Citation replay remains provider-specific because a canonical citation must not
be flattened into ordinary text. Bedrock reconstructs assistant
`CitationsPart` values as native citation content blocks for document character,
chunk, and page locations. Bedrock system citations remain unsupported because
the SDK's system-content union has no citation member. The Anthropic and Vertex
adapters continue to reject canonical citation replay when they cannot
reconstruct every provider-required field from the canonical part.

### Sampling parameters on current-generation Claude models

Anthropic removed the `temperature`/`top_p`/`top_k` sampling parameters from
current-generation Claude models (Opus 4.7 and later, Sonnet 5 and later,
Haiku 5 and later, and the Fable/Mythos generation): a request carrying a non-default value is
rejected with a 400 `invalid_request_error` ("temperature is deprecated for
this model"). The Anthropic adapter (`features/model/anthropic`, which also
backs Claude-on-Vertex) and the Bedrock adapter (`features/model/bedrock`)
share one capability rule and omit `temperature` from the wire request for
those models instead of forwarding a guaranteed failure — the model runs at
its own default sampling behavior, and a configured `Options.Temperature` or
`Request.Temperature` has no effect. The Anthropic adapter records the
omission on the ambient trace span (`gen_ai.request.temperature_omitted`).
Steer output behavior through prompting on these models; older generations
(Opus ≤ 4.6, Sonnet 4.x, and Haiku ≤ 4.5) keep honoring the configured value
unchanged.

### Thinking and tool choice on Claude

Use `Request.Thinking` to choose how much Claude reasons and whether it
returns a readable summary. On models that support adaptive thinking, an
effort from `low` through `max` or a summary request enables adaptive mode.
Choose `default` to use the provider's effort, or `none` to request the
model's off setting. Converse sends explicit effort in Bedrock's output
configuration. Token counting sends the thinking mode only. Claude models
that require a manual budget return `model.ErrThinkingUnsupported` for
requests to reason. Explicit thinking controls for bare `amazon.nova-…`
model IDs also return this error.

Claude has no `minimal` effort, so both adapters return
`model.ErrThinkingUnsupported` for it. `none` sends
`thinking: {"type": "disabled"}`. Claude Sonnet 5.5 is the exception: its off
setting is `{"type": "between_tools"}`, which stops extended thinking but still
returns the short updates the model writes between tool calls as thinking
blocks. Models that always reason, such as Claude Opus 5.5 and Fable 5.2,
reject `disabled`, and the adapter returns that provider error unchanged.

Forced tool choice is a separate capability. Mythos Preview rejects it. On
Bedrock, Fable 5.1 rejects `any` and `tool` for every thinking setting. Both
Bedrock adapters return `model.RequestValidationError` before inference or
delegated counting for those choices. The adapters check the resolved model
and the effective tool choice, including a private structured-output tool
when needed. See the [AWS tool-use contract](https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-tool-use.html).

The direct Anthropic Messages adapter uses native structured output on Claude
Sonnet, Opus, and Haiku 4.5 or later. Bedrock capabilities depend on the transport:

- `bedrock.NewAnthropic` sends native `output_config.format` for Sonnet 5 and
  Opus 5, as well as the supported Claude 4.5 and 4.6 models. Counting sends the
  same output schema with the foundation model ID. Sonnet and Opus 5 minor
  versions, such as 5.5, and other unverified generations remain unsupported.
- Bedrock Converse uses one private forced tool with `strict: true` on Claude
  4.6, so Converse and Runtime `CountTokens` receive the same provider-enforced
  schema. Claude 4.5 uses Bedrock's native JSON Schema output format. Sonnet 5
  and Opus 5 structured output remain unsupported through Converse.

Unsupported model and transport combinations return
`model.ErrStructuredOutputUnsupported` before inference or delegated counting.
The adapter never converts a strict output contract to an ordinary non-strict
tool. For a typed completion, choose a model and transport that enforce its
schema. To use an ordinary tool contract instead, explicitly call
`tooloutput.Run` with a generated completion spec; malformed arguments use its
bounded correction flow. Do not catch the unsupported error and silently
select another model; the caller's selected model is part of the request
contract.

Bedrock may omit tool-input delta events when a model selects a tool without
supplying any arguments. The streaming adapter emits the canonical `{}` payload
only when the tool's exact generated or transported validator accepts `{}`.
Tools with required fields still fail output validation, and supplied optional
arguments remain model-authored input. `ToolDefinition.NoArguments` is
stronger: it means tool selection is the complete model decision, so the
adapter discards any provider-authored argument text and always emits `{}`.

### Amazon Ergo on Bedrock Converse

Use your AWS Bedrock Runtime client with `bedrock.New` or
`Runtime.NewBedrockModelClient`. Set the default, high, or small model to an
inference profile such as `us.amazon.ergo-1.0` or `global.amazon.ergo-1.0`.
The adapter recognizes Ergo from a system-defined profile ID or ARN. An
application inference profile ARN identifies the application profile and
leaves the backing model unknown to the adapter. The bare foundation model ID
`amazon.ergo-1.0` cannot be invoked directly.
Ergo accepts text input only. Converse supports system prompts, client-side
tools, and JSON Schema output. See the [AWS model card](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html).

Ergo reasons on every request. Converse supports the provider's default
effort and explicit `low`, `medium`, `high`, `xhigh`, and `max` effort.
The adapter preserves opaque reasoning on both completion and streaming
calls for replay alongside tool calls and results. Requests for `none`,
`minimal`, or readable reasoning summaries return
`model.ErrThinkingUnsupported`. ConverseStream emits unsigned summary
text separately from the replayable reasoning, which the adapter cannot
replay as a signed thinking block.

Ergo spends part of the output allowance on reasoning. A low `MaxTokens` can
produce a `max_tokens` stop with `OutputLimited` set and no answer text.
AWS recommends allowing at least 8,192 output tokens. The adapter omits
temperature from the request for Ergo. See the
[AWS setup guide](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0-coding-tools.html).

`CountTokens` estimates the request locally and reports `Exact=false`
because Bedrock does not offer native counting for Ergo. History compression
can use this estimate when `AllowEstimatedTokens` is enabled. It is an
approximation of the input size and the provider reports actual usage after
inference.

The adapter forwards cache checkpoints and Bedrock decides which positions to
accept. At launch, Bedrock accepts system and message checkpoints for Ergo and
rejects tool-definition checkpoints with a provider validation error.

### Thinking on Gemini 3

The Vertex Gemini adapter translates `Request.Thinking` directly to
`ThinkingConfig` using `ThinkingLevel` and `IncludeThoughts` across Gemini
models:

- Absent `Request.Thinking` and `ThinkingEffortDefault` with
  `Summaries: false` omit `ThinkingConfig` so Vertex applies the model's
  default behavior.
- `ThinkingEffortDefault` with `Summaries: true` sends `IncludeThoughts: true`
  with no `ThinkingLevel`.
- `ThinkingEffortMinimal`, `ThinkingEffortLow`, `ThinkingEffortMedium`, and
  `ThinkingEffortHigh` send the matching `genai.ThinkingLevel` (`MINIMAL`,
  `LOW`, `MEDIUM`, `HIGH`), paired with `IncludeThoughts: true` when
  `Summaries` is set. Token counting (`CountTokens`) omits `ThinkingLevel` and
  preserves only `IncludeThoughts`.
- `ThinkingEffortNone`, `ThinkingEffortXHigh`, and `ThinkingEffortMax` fail
  locally with `model.ErrThinkingUnsupported` before calling Vertex: the pinned
  `genai` SDK has no `ThinkingLevel` value for `xhigh`, `max`, or off, and live
  probes showed `ThinkingBudget: 0` still generates thoughts on
  `gemini-3.7-flash` and `gemini-3.8-flash` and returns HTTP 400 on
  `gemini-4-argon`.
- Per-model level support is left to Vertex so unsupported values return the
  provider's HTTP 400 `INVALID_ARGUMENT` unchanged. Live probes on Vertex AI
  `location=global` (`google.golang.org/genai v1.77.0`) observed:
  - `LOW`, `MEDIUM`, `HIGH`, and default-level `IncludeThoughts: true` accepted
    by `gemini-3-flash-preview`, `gemini-3.1-pro-preview`,
    `gemini-3.1-pro-preview-customtools`, `gemini-3.1-flash-lite`,
    `gemini-3.5-flash`, `gemini-3.5-flash-lite`, `gemini-3.7-flash`,
    `gemini-3.8-flash`, and `gemini-4-argon`.
  - `MINIMAL` accepted by `gemini-3-flash-preview`, `gemini-3.1-flash-lite`,
    `gemini-3.5-flash`, and `gemini-3.5-flash-lite`, and rejected with HTTP 400
    `INVALID_ARGUMENT` by `gemini-3.1-pro-preview`,
    `gemini-3.1-pro-preview-customtools`, `gemini-3.7-flash`,
    `gemini-3.8-flash`, and `gemini-4-argon`.
  - `gemini-2.5-pro`, `gemini-2.5-flash`, `gemini-2.5-flash-lite` (across
    `global`, `us-central1`, `us-west1`, `us-east4`), `gemini-3-pro-preview`,
    `gemini-3.6-flash`, `gemini-3.1-flash-lite-preview`, and non-preview
    `gemini-3-{pro,flash}` / `gemini-3.1-{pro,flash}` returned HTTP 404
    `NOT_FOUND` and were not verified live.
- API-valid configured and per-request temperatures are forwarded to Vertex
  unchanged.

---

## Runtime Configuration

### Construction Options

Pass the required runtime store to `runtime.New`, followed by functional
options:

```go
rt := runtime.New(
    runtimeStore,                         // Runs, checkpoints, and ordered records
    runtime.WithEngine(engine),          // Workflow backend (required for production)
    runtime.WithMemoryStore(store),      // Transcript persistence
    runtime.WithPromptStore(promptStore),// Scoped prompt overrides
    runtime.WithStream(sink, stream.RuntimeHostProfile()), // Trusted host event processing
    runtime.WithPolicy(engine),          // Policy enforcement
    runtime.WithHooks(bus),              // Custom event bus (rare)
    runtime.WithLogger(logger),          // Structured logging
    runtime.WithMetrics(metrics),        // Counter/histogram recording
    runtime.WithTracer(tracer),          // Distributed tracing
)
```

`WithStream` requires a sink and a profile. The runtime never chooses one
implicitly. Use `RuntimeHostProfile` inside a trusted application that saves,
replays, or presents agent runs. It includes live thinking, and its
`AssistantTurn` events contain exact provider messages. The host must select
and translate fields into an application-owned public contract before sending
them to a browser. Use `AgentDebugProfile` only for a restricted diagnostic
stream. The selected profile does not change the complete provider response
saved in the internal transcript.

The runtime store has no default. When options are omitted, the runtime uses
these defaults:

| Option | Default |
|--------|---------|
| Engine | In-memory (synchronous, non-durable) |
| MemoryStore | None (transcripts not persisted) |
| PromptStore | None (baseline prompt specs only, no scoped overrides) |
| Stream | None (no external event delivery) |
| Policy | None (all tools allowed, caps from agent registration) |
| Hooks | In-process bus |
| Logger/Metrics/Tracer | No-op implementations |

Each generated `AgentDefinition` contains the agent's workflow name and default
task queue. Callers and workers use that same definition. A caller may still
select a different queue for one run with `runtime.WithTaskQueue(...)`.
Semantic planner and tool attempt budgets come from the DSL
(`RunPolicy.Timing`) or per-run overrides (`runtime.WithTiming(...)`). Configure
Temporal queue-wait and liveness behavior on
`temporal.Options.ActivityDefaults` when constructing the engine.

### Prompt Registry and Overrides

See [Composable Prompt Management](prompts.md) for the complete guide.

The runtime always initializes `Runtime.PromptRegistry`. Prompt management has two layers:

- **Baseline specs**: immutable `prompt.PromptSpec` definitions registered in memory.
- **Scoped overrides**: optional session-, tenant-, or environment-scoped overrides stored in a `prompt.Store` (`runtime.WithPromptStore(...)`).

#### Baseline Registration

Baseline prompts are registered automatically from generated code or manually:

1. **Automatic Agent Prompts**: Agents declared with `SystemPrompt` or `Prompt` generate `PromptSpecs()` in `gen/<svc>/agents/<agent>/prompts.go`. In `Register<Agent>Agent` (or `rt.RegisterAgent`), the runtime preflights all specs with `rt.PromptRegistry.ValidateSpecs` before registering workflows and activities with `rt.Engine`, then installs each spec via `rt.PromptRegistry.Register(spec)` and publishes the agent into the runtime maps (sequentially, without a cross-engine transaction). Duplicate prompt IDs return `prompt.ErrDuplicatePromptSpec`.
2. **Service-Level Prompts**: Shared prompts declared on services generate `gen/<svc>/prompts/prompts.go`. Applications register them once at startup:
   ```go
   import "myproject/gen/support/prompts"

   if err := prompts.RegisterPrompts(rt.PromptRegistry); err != nil {
       panic(err)
   }
   ```
3. **Manual Registration**: Applications can also register baseline specs directly:
   ```go
   if err := rt.PromptRegistry.Register(prompt.PromptSpec{
       ID:       "assistant.system",
       AgentID:  "assistant",
       Role:     prompt.PromptRoleSystem,
       Template: "You are {{ .AssistantName }}.",
   }); err != nil {
       return err
   }
   ```

#### Scoped Overrides and Store Lifecycle

To support runtime prompt iteration, A/B experiments, or tenant customizations without redeploying code, configure a `prompt.Store`:

```go
import (
    promptmongo "goa.design/goa-ai/features/prompt/mongo"
    clientmongo "goa.design/goa-ai/features/prompt/mongo/clients/mongo"
    "goa.design/goa-ai/runtime/agent/prompt"
    "goa.design/goa-ai/runtime/agent/runtime"
)

mongoClient, err := clientmongo.New(clientmongo.Options{
    Client:     rawMongoClient,
    Database:   "assistant_runtime",
    Collection: "prompt_overrides",
})
if err != nil {
    return err
}
promptStore, err := promptmongo.NewStore(mongoClient)
if err != nil {
    return err
}

rt := runtime.New(
    runtimeStore,
    runtime.WithPromptStore(promptStore),
)
```

The registry provides lifecycle methods for managing overrides:

- **`ValidateOverride(id, templateSource)`**: Parses the override template and checks field accesses against the registered `PromptSpec.ArgsType` (`reflect.Type`). Untyped manual prompts (`spec.ArgsType == nil`) validate template syntax and declared `Funcs` only.
- **`SetOverride(ctx, id, scope, templateSource, metadata)`**: Validates the template before persisting it to the store.
- **`Resolve(ctx, id, scope)`**: Returns the baseline `PromptSpec` and highest-precedence active `*Override` (or `nil` when baseline is active).
  - An override applies when its `SessionID` (if non-empty) equals the request's `SessionID`, and every label key in the override exists on the request with the same value.
  - When multiple overrides apply: (1) an override with a `SessionID` beats one without; (2) otherwise, the override with more labels wins; (3) otherwise, the newer override (`CreatedAt`) wins.
- **`ResetOverride(ctx, id, scope)`**: Destructively removes stored override records matching the exact `(id, scope)` pair in the store. Subsequent resolutions fall back to the next applicable less-specific override or baseline spec.
- **`History(ctx, id)`**: Returns all remaining stored override records for `id`, ordered newest-first.

#### The Exact-Scope Destructive Reset Contract

`ResetOverride` and `Store.Reset` permanently delete all stored override records matching the **exact** `(promptID, scope)` pair (`SessionID` and exact `Labels` key/value map, including empty, dotted, or `$`-prefixed label keys). Subsequent resolutions for that exact scope fall back to the next applicable less-specific scoped override or baseline spec, and `History` returns only the remaining records.

#### Rendering, Provenance, and Atomic Event Recording

Rendering returns rendered text, the root prompt's `PromptRef`, and `Refs` containing the root and all composed sub-prompts in composition encounter order; it never writes runtime storage.

When a `prompt.RenderRecorder` is present in the context, every successful top-level render records `prompt.RenderEvent` records containing the resolved prompt ID, version, and scope. **A failed render (or failed sub-prompt in a composition chain) records nothing**—event recording is atomic on top-level success.

##### Ordering Distinction: Request Provenance vs. Event Audit

There is an intentional ordering distinction between request provenance, recorded audit events, and run record resolution:
- **`PromptContent.Refs`**: Preserves **composition encounter order** (`[rootPrompt, ...childPrompts]`), reflecting the structural hierarchy of how the prompt was assembled for the model.
- **`RenderRecorder.Events()`**: Sorted **canonically by `(PromptID, Version, SessionID, Scope)`**. Canonical sorting ensures that concurrent sub-prompt evaluation or parallel tool rendering cannot alter workflow start identity or create non-deterministic run replay hashes.
- **`Runtime.ResolvePromptRefs(ctx, sessionID, runID)`**: Returns unique `PromptRef`s in **run-log and parent/child run traversal order**, reconstructing prompt history breadth-first across the execution graph without sorting by prompt ID.

#### Rendering in Planners

Planners call `PlannerContext.RenderPrompt(...)` or generated typed helpers like `RenderSystemPrompt(ctx, in.Agent, args)`. To avoid cross-request contamination when a planner makes multiple model calls in one turn, `PlannerContext.RenderPrompt` does **not** stage mutable prompt references on the planner context. Instead, callers copy `content.Refs` directly onto the `model.Request.PromptRefs` for the model request containing that text:

```go
systemContent, err := genagent.RenderSystemPrompt(ctx, in.Agent, genagent.SystemPromptArgs{
    AssistantName: "Ops Assistant",
})
if err != nil {
    return nil, err
}

messages := []*model.Message{{
    Role:  model.ConversationRoleSystem,
    Parts: []model.Part{model.TextPart{Text: systemContent.Text}},
}}
messages = append(messages, in.Messages...)

mc, ok := in.Agent.PlannerModelClient("anthropic")
if !ok {
    return nil, errors.New("model client anthropic is not configured")
}

sum, err := mc.Stream(ctx, &model.Request{
    Messages:   messages,
    Tools:      in.Agent.AdvertisedToolDefinitions(),
    PromptRefs: systemContent.Refs,
    Stream:     true,
})
if err != nil {
    return nil, err
}
if len(sum.ToolCalls) > 0 {
    return &planner.PlanResult{ToolCalls: sum.ToolCalls}, nil
}
return &planner.PlanResult{FinalResponse: sum.FinalResponse()}, nil
```

The runtime carries recorded turn events with the accepted planner activity result and stores them as `PromptRendered` records in workflow history.

#### Pre-Start Rendering Outside Planners

Callers that render text before `Start` must carry the recorded events with the same run input that contains that text:

```go
recorder := prompt.NewRenderRecorder()
renderCtx := prompt.WithRenderRecorder(ctx, recorder)
content, err := rt.PromptRegistry.Render(renderCtx, "assistant.system", scope, data)
if err != nil {
    return err
}

messages := []*model.Message{{
    Role:  model.ConversationRoleSystem,
    Parts: []model.Part{model.TextPart{Text: content.Text}},
}}
if _, err := client.Start(ctx, sessionID, messages,
    runtime.WithRunID(runID),
    runtime.WithRenderedPrompts(recorder.Events()),
); err != nil {
    return err
}
```

`WithRenderedPrompts` is for initial input whose rendered text is already in
`Messages`; continuations restore their own checkpoint state and reject it. The
runtime also rejects an event without a prompt ID or version, or whose scoped
session differs from the run session. The
accepted root or child workflow stores `RunStarted` and then these prompt events
before planner work. If session ending prevents the run from starting, it stores
the cancellation intent and no prompt events. The workflow settles inherited
Tasks and children before it stores its terminal result; failed cleanup records
failure. Consumer-side agent-tool rendering runs
in an activity and carries its recorded text and events in the child input.
Workflow replay therefore reuses the activity result instead of reading prompt
storage again. `RunOneShot` gives
its callback a recorder context and stores the same events on the one-shot run.
Only the path into the accepted run differs; the event shape and durable
`PromptRendered` record are the same.

### Two Deployment Patterns

**Worker process** — Registers agents and executes workflows:

```go
rt := runtime.New(runtimeStore, runtime.WithEngine(temporalWorker))

// Register agents with planners
if err := chat.RegisterChatAgent(ctx, rt, chat.ChatAgentConfig{
    Planner: myPlanner,
}); err != nil {
    panic(err)
}

// Workers poll task queues and execute runs
```

**Client-only process** — Submits runs without local execution:

```go
rt := runtime.New(runtimeStore, runtime.WithEngine(temporalClient))

// No registration needed; use generated client with route info
client := chat.NewClient(rt)
out, err := client.Run(ctx, "session-1", msgs, runtime.WithRunID("run-1"))
```

The generated `NewClient` function embeds the route (workflow name, task queue) so
client-only processes can submit runs to remote workers.

---

## The Plan → Execute → Resume Loop

Every agent run follows this lifecycle:

```
Start ──► PlanStart ──► Tool Calls? ──► Execute Tools ──► PlanResume ──► ...
                │                                              │
                │                                              │
                └──► Final Response ◄──────────────────────────┘
```

1. **Start** — `client.Run()` or `client.Start()` submits a stable run ID and
   exact request to the engine
2. **PlanStart** — Planner receives messages and decides: answer or call tools?
3. **Execute** — Tools run as activities (parallel by default)
4. **PlanResume** — Planner receives tool results and decides next step
5. **Repeat** — Loop continues until planner returns a `FinalResponse`,
   `FinalToolResult`, or a successful `TerminalRun` tool completes the run

### Workflow Contracts

- **SessionID is required.** `Start` fails fast if `SessionID` is empty.
- **RunID is required for sessionful work.** Supply `WithRunID`; the runtime
  creates an ID only for sessionless one-shot work.
- **Agents must register before sealing or starting runs.** The first `Seal`
  call closes registration, including when its context has already ended.
- **Tool results flow through codecs.** The runtime decodes results centrally and
  provides typed values to planners and hooks.

### Registration and sealing

Register agents, toolsets, registry clients, and agent-tool resolvers before
calling `rt.Seal(ctx)`. Each registration stays serialized through validation,
any engine callbacks, and metadata commit before another can proceed. A registration
already admitted when sealing begins can finish; later valid registrations
return `ErrRegistrationClosed`, even if that Seal caller's context ends.

When Seal waits for an admitted registration or another Seal call, cancellation
or a deadline returns the waiting caller's context error without canceling the
operation already running. The engine sealer runs synchronously with the same
context, one call at a time. An engine error leaves sealing available for a later
call; a successful result is cached, so later calls return nil even with an
already-ended context. Panics from the engine remain on the calling goroutine.

This bounds the runtime's waits, not every engine's startup operation. Custom
engine sealers must honor their context. Temporal SDK `worker.Start()` has no
context parameter, so the caller initiating that startup can still wait past
its deadline. Worker shutdown and fatal-error handling are separate engine
contracts.

### Tool payload codecs and defaults (Feature)

`ToolSpec.Payload.Codec` accepts exactly the input described by `Payload.Schema`,
including its authored example. `ToolSpec.ExecutionPayloadCodec` accepts the
complete input described by `ExecutionPayloadSchema`, after the runtime adds
retained query fields and a cursor. Both codecs are required on registered
tools; generation reuses one implementation when the inputs are identical.

For example, the model selects a dedicated continuation with `{}`. Its model
codec accepts that object, while its execution codec requires the cursor and
any retained query arguments. Runtime execution and saved-workflow restoration
use the execution codec, never the smaller model codec. This includes standalone
registered service operations: `StartToolOperation` and
`StartOneShotToolOperation` accept complete execution arguments, including
retained query fields and a continuation cursor. Submission, saved-checkpoint
validation, and provider dispatch use the same execution contract. Direct and
registered native Agent operations also accept complete execution input. For a
composed paging operation, the same public name accepts either the first query
or a page with its cursor and retained query fields. Existing custom, unpaged
Agent inputs retain their declared shape. This validation correction needs no
schema migration. Upgrade submitting and
worker runtimes that handle these calls: older runtimes still reject execution
inputs that differ from model inputs, including when restoring accepted work.
Finish that work on the fixed runtime before rolling back its workers.
Fields declared with
`Inject` are absent from both JSON inputs and filled inside the provider.
Generated typed payload codecs and typed tool descriptors remain execution
codecs. Model decoding may return that same Go payload type with fields left
unset for the runtime to supply; it does not make that value ready to execute.

When upgrading, regenerate all tool specifications and update handwritten
specifications to supply `ExecutionPayloadCodec`. Change code decoding executed
or saved tool payloads from `Payload.Codec` to `ExecutionPayloadCodec`. Model
validation continues to use `Payload.Codec`. This changes the in-process Go
contract, not registry messages, model schemas, or saved payload formats.

For tools with a dedicated continuation, the generated named initial payload
codec now enforces the already-declared execution contract: the initial request
does not accept a cursor. Decode later-page requests with the actual
continuation tool's execution codec; do not relabel them as initial requests.
Previously accepted initial requests containing a cursor were outside that
contract and are not preserved by this upgrade. Declared execution schemas and
valid saved history remain unchanged; no wire-format or stored-data migration
is introduced.

Tool payloads are decoded using a Goa‑style two‑step model:

1. **Decode JSON into a helper “decode‑body” type** with pointer fields, so the codec can
   distinguish **missing** from **zero** and return precise validation issues.
2. **Transform helper → final payload** using Goa’s `codegen.GoTransform`.

For tool payloads, the generated payload struct uses **default‑aware field shapes**:
optional primitives with defaults become **values** (non‑pointers). During step (2), Goa’s transform
generator injects defaults when helper fields are nil.

This is a hard codegen contract: any generated transforms that read tool payload fields must use
matching AttributeContext default semantics, or the generated code may contain invalid nil checks or
assignments and fail to compile.

See [`docs/tool_payload_defaults.md`](tool_payload_defaults.md) for the full contract.

---

## Planner Contract

Planners implement the decision logic for agents. The runtime invokes planners through
activities and feeds results back into the workflow loop.

### Interface

```go
type Planner interface {
    PlanStart(ctx context.Context, input *PlanInput) (*PlanResult, error)
    PlanResume(ctx context.Context, input *PlanResumeInput) (*PlanResult, error)
}
```

**PlanStart** receives the initial messages; **PlanResume** receives messages plus
recent tool results. Both return a `PlanResult` containing tool calls, a final
response, or an await request.

When the planner receives a reply but rejects it because the reply does not
follow the required rules, it chooses one of three explicit outcomes:

- `planner.NewOutputContractError(violation)` ends planning without another
  model turn.
- `planner.NewRecoverableModelAnswerError(violation, answer, correction)` uses
  one recovery turn to replace the exact rejected final answer. Ordinary tools
  are not advertised on that turn.
- `planner.NewRecoverableModelPlanningError(violation, response, correction)`
  uses one recovery turn to replace output from the exact rejected tool-capable
  planning response. The response may have omitted a required call. The current
  executable tool catalog remains advertised.

Both recoverable constructors require the exact message returned by the model
client and bounded correction guidance. The workflow records its fingerprint
and usage but does not put the rejected body in durable recovery state. Do not
use these errors for model-provider failures, timeouts, canceled work, or
network errors; those keep their existing retry behavior.

The runtime verifies the rejected message by its framework-owned identity, so
the planner must pass the message it received rather than a copy or a rebuilt
one. For a unary `Complete` call that message is the last entry in
`response.Content`. For a streamed turn, `StreamSummary.Message()` returns it
whether the turn ended in prose or in tool calls. `StreamSummary.FinalResponse()`
stays nil for tool-call turns because those turns are never terminal answers;
use `Message()` when a tool-call batch breaks a planner rule and the model
should try again with guidance:

```go
mc, ok := input.Agent.PlannerModelClient("bedrock")
if !ok {
    return nil, errors.New("model not configured")
}
sum, err := mc.Stream(ctx, req)
if err != nil {
    return nil, err
}
if violation := checkBatchRules(sum.ToolCalls); violation != nil {
    return nil, planner.NewRecoverableModelPlanningError(
        violation,
        sum.Message(),
        "Call inventory.reserve on its own. Do not combine it with other tool calls.",
    )
}
```

### Agent timeout recovery

An agent operation that only retrieves evidence may time out while other useful
work is still possible. By default, an execution failure requires the caller to
finish, because the runtime cannot know whether the operation changed anything.
The provider can explicitly permit alternative work for one exported operation:

```go
var Catalog = Toolset("catalog", func() {
    Tool("find", "Find matching records", func() {
        Args(FindInput)
        Return(FindResult)
        ReplanOnTimeout()
    })
})
// The provider exports Catalog; callers consume that generated agent export.
```

`ReplanOnTimeout()` promises that abandoning this operation cannot leave an
unknown external write. Do not apply it to an operation that may change a
setting, send a message, or perform another write whose outcome is unknown.
The promise belongs to the tool definition, not to a consumer's configuration.
It is supported only on generated agent exports and their generated
agent-as-tool consumers, including generated native tools bound to a selected
Agent registration. The generated registry declaration retains the same policy
as the local specification. Direct service, inline, MCP, `FromRegistry`, and
`PublishTo` routes are rejected during generation rather than losing the declaration.

After upgrading for registry timeout-policy preservation, regenerate marked
Agent exports and refresh their registrations. Upgrade the registry, providers,
and consumers together before using those refreshed declarations: older binaries
cannot preserve a `true` policy. Existing declarations without the policy still
mean `false` and retain their fingerprints. Generated JSON encoders omit the
false default, so unmarked saved registry selections remain readable by older
binaries. Saved selections with a true policy require the upgraded readers;
do not resume that work on older binaries. Before rolling back marked exports,
finish or retire work that saved a true policy and restore the previous generated
exports and matching registrations. The registry compiler rejects a true policy
on an ordinary service tool.

The runtime records a typed timeout as `ToolFailure{Kind: "timeout"}`. For the
declared operation its action is `replan`; otherwise its action remains
`finish`. The operation stays failed, with its diagnostic cause intact. This is
not successful evidence or a claim that matching data does not exist. Other
failure kinds, cancellation, overall time limits, and recovery/tool-call limits
keep their existing behavior. No operation is retried automatically.

The existing `replan` rules apply: on the recovery turn the failed tool is
excluded while other authorized tools, questions, and answers remain available.
A same-name `correct_call` failure in the same batch retains its existing
precedence. This is not a permanent prohibition on that tool; ordinary recovery
restrictions end when their episode ends. Required dependent work must still
be reported as incomplete when its evidence could not be obtained.

Temporal's SDK already encodes activity and child-workflow errors with their
timeout type and diagnostic context. The runtime preserves an exact native
SDK chain ending in a timeout with no previous failure. Application errors,
joined errors, arbitrary wrappers, and timeouts carrying a previous failure
retain their existing conversion. It never recognizes timeouts by searching
error messages. Previously saved `goa_ai.generic_error.v3` failures therefore
remain generic, and previously recorded `internal`/`finish` tool results are not
reclassified when loading history.

Regenerate the provider and consumer packages when adopting the declaration.
There is no new result schema, registry field, or stored-data conversion.
Completed histories remain readable; replay does not rewrite their saved
failure records. Keep unfinished workflows with their owning worker version:
adding a recovery declaration can change commands after a previously recorded
native child failure. Do not move those histories between workers with different
declarations or roll new recovery histories back to an older runtime. New calls
need matching generated policy and runtime support; old callers otherwise keep
their conservative finish behavior.

### PlanInput and PlanResumeInput

```go
type PlanInput struct {
    Messages   []*model.Message     // Saved conversation history
    RunContext run.Context           // Run-level identifiers and labels
    Agent      PlannerContext        // Runtime services (memory, models, reminders)
    Events     PlannerEvents         // Streaming event emitter
    Reminders  []reminder.Reminder   // Active system reminders
}

type PlanResumeInput struct {
    Messages    []*model.Message
    RunContext  run.Context
    Agent       PlannerContext
    Events      PlannerEvents
    ToolOutputs []*ToolOutput         // Results from previous tool calls
    SynthesisOnly bool                 // Final response required; tools forbidden
    Finalize    *Termination          // Non-nil when runtime forces finalization
    Reminders   []reminder.Reminder
}
```

Planners receive fully hydrated `ToolOutputs`, but the workflow/activity wire
format no longer carries raw tool payloads or result bodies inline.
`PlanActivityInput.ToolOutputs` ships tool-call references only, and the runtime
rehydrates `Payload`, `Result`, `ServerData`, `ModelToolCallID`, and
planner-visible result metadata from the canonical run log inside
`PlanResumeActivity` before invoking the planner. `ToolCallID` identifies the
runtime execution. `ModelToolCallID` identifies the exact provider transcript
tool-use part that produced the call and is empty for planner-authored calls.
Planners must not use `ModelToolCallID` for execution, retry, or persistence
correlation. A result recorded in the same run must follow its scheduled call.
When supplied external input starts a continuation run, that run may contain the
result without the earlier schedule; hydration loads the schedule from
`CallRunID` and requires the call ID, tool name, and parent call to match exactly.

Bookkeeping exception:

- tools declared with `Bookkeeping()` still execute and still publish durable
  run events,
- every call and result remains in the model-visible provider transcript so
  signed assistant responses are replayed unchanged,
- successful results are omitted from compact
  `PlanResumeInput.ToolOutputs` and do not force another planner turn,
- except when a bookkeeping tool fails with a `ToolFailure` whose
  `AllowsToolTurn()` method returns true: that recoverable failure enters
  `ToolOutputs` so the next resume turn can repair and resend the tool call,
- bookkeeping tools may still request a clarification in the same turn through
  `ToolExecutionResult.Clarification`; that external-input request remains legal
  even when no successful bookkeeping result requires a resume.

Workflow step boundary:

- the runtime treats each admitted `PlanResult` as one workflow step,
- immediate tool execution, confirmations, and await-provided results append to
  one step batch and use the same recorder for durable events and
  planner-visible transcript/tool-output state,
- after the batch is complete, one transition policy decides resume, finish,
  terminal-tool finish, or forced finalization,
- terminal planner payloads are exclusive except for hidden, non-terminal
  bookkeeping side effects that complete successfully in the same step,
- a run may supply `LimitTerminalPlans`, one payload-only `TerminalRun()` call
  for each of the time, tool-call, and recovery-turn limits; before
  the first planner activity, the runtime validates the complete set against
  the agent's registered generated codecs and rejects tools that require
  confirmation,
- when one of those limits is reached, the workflow selects the matching call
  without loading saved messages, adds current run identifiers and labels,
  and executes the call through the existing terminal-tool path,
- when a model returns malformed tool argument JSON, fails an advertised input
  schema, or receives a non-nil `*tools.ValidationError` from its input decoder,
  the model boundary produces replacement guidance; that guidance names the
  request-owned input contract and may repeat an advertised field path, JSON
  type, description, or enum value, but never copies submitted values, dynamic
  keys or indexes, undeclared field names, raw provider output, or provider diagnostics,
- for a generated union inside a JSON object, a missing, non-string or unknown
  discriminator receives its advertised field name and allowed strings. For
  example, an absent `choice.type` can be reported as required with choices
  `"text"` and `"count"`; feedback does not pick either one. Only a recognized
  choice permits guidance about that branch's fields. Other independent field
  failures remain visible, with the existing notice for undetailed errors,
- the workflow ties that guidance to the exact rejected invocation selected in
  invocation start order, records its token usage, keeps the malformed call out
  of transcript history, and schedules one normal resume activity with the
  executable tool catalog still available; ordinary decoder and internal
  errors remain terminal,
- complete rejected calls accompany guidance as quoted data for one replacement.
  Their persisted activity value is intentionally incompatible with the former
  flat correction-only shape. Follow the
  [worker upgrade and retention contract](#rejected-call-recovery-and-worker-upgrades);
  never replay old recovery values with the new decoder or roll new ones back,
- a planner may return `NewRecoverableModelAnswerError` when it rejects a
  completed final answer and can state how the model should replace it; the
  workflow records the rejection and token usage, then schedules a
  synthesis-only resume activity with that guidance,
- a planner may return `NewRecoverableModelPlanningError` when it rejects
  completed output from a tool-capable planning turn and can state how the
  model should replace it; the workflow records the same evidence, then
  schedules a normal resume with the current executable tool catalog,
- model-output recovery histories now require the explicit `answer` or
  `planning` kind. Histories created by an older runtime while such a recovery
  was pending cannot resume on this version. New histories require matching
  workers and cannot be rolled back to an older runtime,
- `MaxRecoveryTurns` counts replacement planner activities scheduled after
  rejected tool output, a rejected model invocation, or a rejected completed
  model response; successful domain work ends an ordinary recoverable episode,
  but successful pagination cannot end an unresolved finish episode or reset
  its count; fetching a successful page does not itself consume a replacement
  attempt, and normal tool/time budgets still apply;
  agents that omit the setting receive three turns; the terminal finalization
  activity that explains or records exhaustion is not a replacement attempt
  and does not consume this budget,
- when the run omitted `LimitTerminalPlans`, or a tool failure requires
  finalization, `PlanResumeInput.Finalize` is non-nil and the planner may close
  through terminal bookkeeping tools instead of prose; the runtime admits only
  `TerminalRun()` calls (`TerminalRun()` implies bookkeeping), executes them
  inside the remaining hard-deadline window, stamps generated tool-call IDs
  with an opaque SHA-256 digest of length-delimited run ID, turn ID, attempt,
  batch index, and exact tool name, and requires every terminal side effect in
  the batch to complete successfully; a rejected finalizer output or terminal
  tool failure marked `correct_call` spends the existing recovery-turn budget
  while retaining finalization, and only the exact failed terminal tool is
  advertised for a tool-call repair,
- before executing either a fixed limit call or a terminal call returned by the
  finalization planner, the runtime writes the exact
  `planner.TerminationReason` to
  `runtime.FinalizationReasonLabel` (`goa-ai.finalization_reason`); run labels,
  policy labels, planner output, and model output cannot replace this value,
- ordinary tool calls do not receive the finalization-reason label; the runtime
  removes that reserved key if a run, policy, planner, or model supplies it,
- a finish failure with still-live queries exposes their generated pagination
  actions alongside registered terminal bookkeeping; the planner receives
  `Finalize` with reason `tool_failure`, may finish immediately, and must never
  combine pagination with terminal submission; successful pages and rejected
  responses preserve the exact active failures and never reopen domain work;
  deadline/cap finalization and terminal-tool payload repair allow no pagination,
- recoverable failures supply one normal planner activity with their structured
  evidence and do not constrain this validated terminal bookkeeping path;
  caller-supplied `WithRestrictToTool` remains run-scoped and still applies,
- deadline checks happen before admitting new work; in-flight tool batches
  still respect the finalizer window and synthesize canceled tool results for
  unfinished calls.

Finish continuity does not change activity or suspension field shapes. Existing
current-version checkpoints retain their failed outputs and recovery catalog.
However, old workflow histories that reopened domain work after a finish failure
are not execution-compatible: a recorded ordinary-tool plan cannot satisfy the
retained finish restriction. Keep those histories with their owning worker
version or complete them before replacing that worker. Do not infer replay
compatibility from successful payload decoding, and do not mix old and new
activity implementations for an affected workflow.

Consumers of fixed-limit and planner-authored finalization calls, including
`tool_failure`, read the termination reason from
`runtime.FinalizationReasonLabel` (`goa-ai.finalization_reason`).

This release renames the old failed-tool setting because the same limit now
applies to replacement answers. Replace
`MaxConsecutiveFailedToolCalls(n)` with `MaxRecoveryTurns(n)` in the DSL and
replace `WithRunMaxConsecutiveFailedToolCalls(n)` with
`WithRunMaxRecoveryTurns(n)` in runtime callers, then regenerate agent code.

The same source-level rename applies to code that builds policy values
directly:

- `runtime.RunPolicy.MaxConsecutiveFailedToolCalls` and
  `runtime.PolicyOverrides.MaxConsecutiveFailedToolCalls` become
  `MaxRecoveryTurns`.
- `api.LimitTerminalPlans.FailedToolCallCap` and
  `runtime.LimitTerminalPlans.FailedToolCallCap` become `RecoveryCap`.
- `policy.CapsState.MaxConsecutiveFailedToolCalls` and
  `RemainingConsecutiveFailedToolCalls` become `MaxRecoveryTurns` and
  `RemainingRecoveryTurns`.
- `planner.TerminationReasonFailureCap` becomes
  `TerminationReasonRecoveryCap`.
- Generator integrations that inspect evaluated or rendered policy data must
  use `expr.CapsExpr.MaxRecoveryTurns` and
  `codegen.CapsData.MaxRecoveryTurns`.

These names and their serialized field names are intentionally breaking.
Suspensions written by this runtime use `goa-ai.run-suspension.v15`. Earlier
versions cannot resume on this runtime. Current checkpoints reference an exact
saved history position; see [Runtime Store](#runtime-store-storagestore) for
preparation and checkpoint upgrade requirements. They retain the recovery contract: the advertised catalog is stored for every accepted recovery
plan that waits for input. Failed tool names cannot derive
the other authorized choices shown during that turn. It
also requires complete successful tool results: a result-bearing tool stores
JSON accepted by its generated codec, while a successful tool without a result
type and a failed tool store no result JSON. Each model-authored await item
stores its runtime `ToolCallID` separately from the provider
`ModelToolCallID`.

Run-scoped completion tool:

- `WithRunCompletionTool(tool_name)` makes one successful execution of the
  named budgeted tool the run's complete result; the runtime ends immediately
  without asking the planner for a final assistant response,
- the completion attempt must be the only action in its planner response; it
  cannot accompany another call or an await request, and no call in a
  completion-policy run may request post-tool synthesis because the required
  next terminal answer cannot complete that run,
- the planner cannot delegate the completion tool through external await work,
  and denying its execution at a confirmation prompt fails the run,
- correctable failures return to the planner while the normal tool-call and
  recovery-turn budgets permit another attempt,
- a planner-authored final response, a non-recoverable tool failure, exhausted
  caps, or an exhausted deadline fails the run when the completion tool has not
  succeeded,
- the named tool must belong to the executing agent, be non-bookkeeping,
  non-terminal, and be allowed by every other run tool policy,
- `CompletionTool` and `LimitTerminalPlans` cannot be set on the same run
  because they assign conflicting outcomes to exhausted limits. This run-scoped
  behavior does not change the tool's behavior in runs that omit the option.

### Planner step and failed-result contracts

```go
type PlanResult struct {
    ToolCalls     []ToolRequest    // Tools to execute; only bookkeeping may accompany a terminal payload
    SynthesizeAfterTools bool      // Synthesize after success; repair remains allowed
    FinalResponse *FinalResponse   // Terminal assistant message
    FinalToolResult *FinalToolResult // Terminal tool result for nested agent runs
    Await         *Await           // Request clarification or external tool results
    ExpectedChildren int           // Optional hint for nested child results
    Notes         []PlannerAnnotation
}

type ToolOutput struct {
    Name            tools.Ident
    ToolCallID      string
    ModelToolCallID string          // Provider transcript ID; empty for planner-authored calls
    Payload         rawjson.Message
    Result          rawjson.Message
    Failure         *ToolFailure    // Mutually exclusive with Result
}
```

These fields answer different questions:

| Contract | Scope | Question answered |
| --- | --- | --- |
| `ToolSpec.Tags` | One tool for every run | Which flat labels are available to generic policy and UI filtering? |
| `ToolSpec.Meta` | One tool for every run | Which inert generated annotations are available to their named consumers? Metadata alone changes no runtime behavior. |
| `ToolSpec.Bookkeeping` | One tool for every run | Does this call consume the tool-call budget, and does its success independently schedule another planner turn? |
| `ToolSpec.TerminalRun` | One tool for every run | Does successful execution itself complete the run? |
| `ToolOutput.Failure.Recovery.Action` | One failed result | Must the planner correct this call, replan, or stop starting new operations? |
| `PlanResult.SynthesizeAfterTools` | One selected batch | If the batch has no recoverable failure, must the next turn answer? |
| `PlanResumeInput.SynthesisOnly` | One planner activity | Must this planner result be terminal and tool-free? |
| `PlanResumeInput.Finalize` | Runtime-forced planner termination | Did an unconfigured cap or deadline, or one tool failure, require the planner to finish? |

The runtime applies them in this order:

| Completed step | Next state |
| --- | --- |
| Configured `CompletionTool` executed successfully | End immediately |
| `CompletionTool` is configured and another terminal condition occurs | Fail because the required tool did not succeed |
| Cap or deadline exhausted with `LimitTerminalPlans` | Execute the matching terminal call |
| Cap or deadline exhausted without either completion policy | Forced `Finalize` turn |
| Successful `TerminalRun` tool without `CompletionTool` | End immediately |
| Any failure permits tools | Runtime-enforced correction or replan turn |
| `SynthesizeAfterTools` requested | `SynthesisOnly` turn |
| Otherwise | Normal continuation turn |

`SynthesizeAfterTools` therefore does not create a second recovery policy.
`ToolFailure.Recovery` is the single transition contract: `correct_call` keeps
the failed tool available and attaches correction evidence without
requiring a retry. Its `PriorInput` is a clone of the exact model-authored
payload; execution keeps the separately compiled or injected `Payload`.
Executors and tool activities return the failure classification, error,
recovery action, and generated field issues without constructing correction
evidence. Before recording the failure, the workflow requires the retained
provider tool-call ID and sets `PriorInput` and `ExampleJSON` from the original
call and registered tool specification. Runtime-authored calls have no provider
tool-call ID, so a `correct_call` result for an automatic continuation is a
contract error and its private execution payload is never shown to the model.
The planner may combine work, call any advertised tool, await input, or answer.
Historical tool calls retain deterministic provider-name projection
independently of the current catalog. `replan` removes the failed tool while
permitting another advertised action, input request, or answer;
`finish` forbids more tools. When the same tool has both correction and replan
failures in one batch, the correctable failure keeps that tool available. A
recovery turn may end with an input suspension; continuing retains the selected
failure evidence. A failed batch clears its earlier synthesis intent; a new
retry batch may request `SynthesizeAfterTools` again.

Saved work must match the current generated `AgentDefinition`. Removing a tool,
changing an incompatible codec, or changing completion policy deliberately
invalidates a suspension that depends on the old contract. Continuation
preparation rejects it before the workflow engine receives the successor run
ID. Goa-AI does not keep a retired tool catalog or use an older worker
registration as a fallback.

`RegisterToolset` validates agent tools before adding any part of the toolset to
the runtime. A registration with agent-tool execution configuration requires
every specification in that toolset to be marked as an agent tool; a marked
specification requires agent-tool execution configuration. Mixed marked and
unmarked specifications are invalid. Each generated agent-tool specification
must name the same agent as the registration's generated `AgentDefinition`.
That definition is the only owner of the child agent ID, workflow name, default
task queue, tool contracts, and required labels. Missing or conflicting values
fail application setup; the runtime never infers the marker or falls back to
ordinary tool activity execution. Generated registrations already satisfy this
contract.
Applications that construct `ToolsetRegistration` directly must update partial
agent-tool registrations before upgrading.

Every accepted `correct_call` recovery reloads each failed output by its saved
call ID, reads the typed recovery action, and derives tool names in
first-failure order while removing later copies of the same name. It requires
each name in the current executable toolset registration. Ordinary correction
combines those exact definitions with the current agent's executable catalog,
deduplicating matching names; conflicting contracts fail. An unknown
tool, a specification without its executable toolset, or a tool the current
registration no longer contains fails before a model call.

Caller restrictions, run tag restrictions and recovery exclusions filter the
combined catalog before the planner runs. A denied correction tool fails before
model invocation rather than being silently dropped or restored after filtering.
Unfinished queries retain their runtime-generated continuation actions; failed
requests do not create continuations. Finalization still offers only the exact
failed terminal tool, and synthesis-only turns remain tool-free.
Runtime policy and authorization implemented by the tool's downstream
executor still evaluate the corrected call. Removing the current registration
revokes recovery immediately.

This recovery does not add an activity, change the resume activity name, or
change workflow command ordering. A turn with no `correct_call` failure
continues to advertise only the agent's current `Specs`, and the first normal
turn after correction returns to those current tools.

Every accepted recovery plan that waits for input stores its advertised names
in the existing `PendingRecoveryCatalog`. The failed outputs cannot reconstruct
the other choices offered at that turn. Resume preserves that plan's catalog,
while current agent-definition and execution-policy checks still apply. The
earlier phase that waits before asking the planner to recover has no accepted
recovery catalog and continues to omit it.

Applications should update workers for every workflow and activity queue
together before accepting new work. This coordinated update keeps one runtime
contract across the application. Saved suspensions must use the current schema;
older suspension versions are rejected. Before upgrading across a suspension
schema change, finish or explicitly end incompatible suspended runs.

The workflow selects current recovery outputs by stable call ID in
`PlanActivityInput`. Empty recovery IDs are omitted from canonical JSON.
Workflow workers and generated callers must use the same input shape. A future
shape change requires a coordinated release that retires incompatible ongoing
work and saved suspensions before the new workers start.

Bookkeeping turn invariant:

- if a planner turn emits any budgeted tool call, the runtime resumes as usual
  from the surviving planner-visible tool outputs,
- if a planner turn emits only successful bookkeeping tool calls, the same `PlanResult`
  must also resolve that turn without another reasoning resume: either a
  terminal outcome (`TerminalRun` tool or `FinalResponse` / `FinalToolResult`),
  or an external-input suspension,
- failed bookkeeping results are the planner-visible exception: the runtime
  resumes through the typed recovery transition; `correct_call` and `replan`
  may use tools, while `finish` resumes without tools for terminal synthesis,
- during forced finalization, a terminal bookkeeping call marked `correct_call`
  may use the bounded recovery-turn budget to replace that exact call; the
  finalization reason remains present and every other terminal failure ends
  finalization,
- otherwise the runtime fails fast instead of scheduling an implicit extra
  `PlanResume`.

### PlannerContext

`PlannerContext` provides read-only access to runtime services:

```go
type PlannerContext interface {
    ID() agent.Ident                      // Agent identifier
    RunID() string                        // Current run identifier
    Memory() memory.Reader                // Read prior turn history
    Logger() telemetry.Logger             // Structured logging
    Metrics() telemetry.Metrics           // Counters and histograms
    Tracer() telemetry.Tracer             // Distributed tracing
    State() AgentState                    // Ephemeral per-run key-value store
    AdvertisedToolDefinitions() []*model.ToolDefinition // Runtime-filtered model-facing tools
    ModelClient(id string) (model.Client, bool)  // Opaque validated model client lookup
    PlannerModelClient(id string) (planner.PlannerModelClient, bool) // Planner-scoped client with selected-response event emission
    RenderPrompt(ctx context.Context, id prompt.Ident, data any) (*prompt.PromptContent, error)
    AddReminder(r reminder.Reminder)      // Register backstage guidance
    RemoveReminder(id string)             // Clear a reminder
}
```

Use `AdvertisedToolDefinitions()` when constructing provider requests inside planners. The
runtime filters registered tool specs before the planner/model sees them and strips tag metadata
from the model-facing `ToolDefinition` values. Provider adapters still encode
historical tool-use and tool-result blocks from the transcript independently of
the tools currently advertised.

Requests copied from a model response keep their provider correlation ID and
must name a tool in that advertised list. Requests constructed by planner code
leave the correlation ID empty and must name a tool in the agent's generated
executable list. Hand-built agent definitions must populate this list; an empty
list means the agent has no executable tools. Ordinary call correction also
retains exact executable contracts for selected failed tools under the same
policy; it never borrows unrelated global registrations. Dedicated
continuation tools remain absent from
the advertised list; trusted planner code may call them with a typed cursor
payload when the agent's generated definition includes them. A direct call
remains standalone and does not create a model-facing continuation action or
expose its next cursor in a reminder.

`ToolDefinition.NoArguments` means choosing the tool is the complete model
decision. The Bedrock streaming adapter still counts provider-emitted argument
text against response bounds, but exposes the canonical payload `{}` rather
than retaining text the runtime does not use. The runtime sets this only for
generated continuation actions whose execution payload is already derived from
saved query state. Request validation checks `{}` against this model-facing
contract; the generated execution decoder validates the separate payload after
the runtime adds the saved cursor.

Generated tool definitions also carry precomputed provider projections. The
DSL-authored top-level Goa `Example(...)` on a payload becomes the only
top-level provider example: providers that consume schema annotations use the
generated schema `example`; direct Anthropic and Claude-on-Vertex use the
generated schema without the root example plus top-level `input_examples`;
Claude through `bedrock.NewAnthropic` retains the schema annotation because
Bedrock Messages rejects `input_examples`.
Runtime code does not parse or rewrite schemas to discover examples. Boundaries
that transport model tools between processes should use `model.ToolInputContract`
so the complete provider-neutral input contract stays intact until the provider
adapter chooses a projection.

Remote model transports must preserve model-output rejection as
`model.OutputValidationError`, separately from provider and internal failures.
The transport must first decode a wire-level output-rejection variant rather
than infer that classification from an arbitrary error. The `cause` passed to
restoration is the error decoded from that output-validation variant; it is not
an independent provider or internal error transmitted alongside the variant.
The variant's restoration metadata is limited to a closed
`OutputValidationKind`, `ResponseEvidence`, validated `TokenUsage`, and, when
advertised input validation already produced it, a separate fixed
`RecoveryCorrection`; it never carries the rejected response body. The kind
contains no response text, provider text, tool names, arguments, identifiers,
or schema paths. Do not derive correction guidance from the kind, rejected
output, cause text, or a schema after transport.

After decoding that variant, call
`model.RestoreOutputValidationError(kind, cause, evidence, usage)`. It validates
the closed kind, cause, evidence, and usage and returns a terminal error with an
empty correction. Empty or unrecognized kinds, provider failures,
unsupported-capability and token-counting sentinels, cancellation, deadlines,
and nested `OutputValidationError` values contradict the decoded variant and
are rejected.
If the wire variant also carried correction guidance, pass the returned
terminal error to
`model.RestoreCorrectableOutputValidationError(restored, correction)`. The
second function accepts only an error produced by the first function, requires
a nonblank, valid UTF-8 correction of at most 4,096 bytes, and preserves
accepted bytes exactly.

Neither function reconstructs or exposes the rejected response. The correction
applies only to that rejected invocation and its immediate replacement planner
turn. The workflow remains responsible for scheduling the replacement and
enforcing `MaxRecoveryTurns`; provider failures, stream failures, and output
failures without fixed replacement guidance remain terminal.

This restoration signature is an API break for custom model transports. Upgrade
the transport producer and consumer together, regenerate application code
against the upgraded framework, and deploy the new binaries as one compatible
set. Built-in gateway validation remains local to each process, so this change
adds no gateway wire field. Runtime activity and hook records add the kind as
an optional JSON field: histories written before the field existed replay with
it absent, as do current planner-authored policy rejections. New mechanical
rejections always write a valid kind. Do not roll a workflow back to a binary
that predates the field after the new binary has written categorized activity
results or hook records; remove legacy-history coverage only after every
retained workflow created by the older binary has expired.

### PlannerEvents

`PlannerEvents` lets planner code publish semantic progress and usage that the
planner produces itself. Model-client output bypasses this interface: the
runtime sends validated text from the designated planner call directly to the
session stream and sends thinking when the selected profile enables it. Partial
tool arguments remain inside model validation until the complete call is
available.

```go
type PlannerEvents interface {
    PlannerThought(ctx context.Context, note string, labels map[string]string)
    UsageDelta(ctx context.Context, usage model.TokenUsage)
}
```

---

## Model-Visible Tool Arguments

Every tool input shown to a model is a JSON object. `Args` may define an inline
object or an object-shaped user type. Primitive, array, map, and `OneOf` roots
are rejected when the design is evaluated. Primitive, array, map, and `OneOf`
fields remain valid inside that object. Omitting `Args` on an unbound tool defines the empty
object `{}`, never `null`. Omitting `Args` on a tool with `BindTo` uses the bound
method payload, which must satisfy the same object-shape rule. This restriction
does not apply to `Return`; tool results may use any Goa type.

Generated input schemas and codecs agree on nested object behavior:

- Generated objects reject properties that the design did not declare.
- Maps remain open and accept keys supplied at runtime.
- A `OneOf` value accepts only `type` and `value`. Both properties are required
  and non-null. `type` must name a declared branch, and `value` must satisfy
  that branch's complete nested contract.

The validated model client checks each complete tool call before planner code
can observe it. It first applies the exact JSON Schema advertised with that
tool, then calls any input decoder attached to the same definition. A
schema rejection is eligible for a replacement turn within the configured
recovery limit. A decoder rejection is eligible only when it returns a non-nil
`*tools.ValidationError`,
the typed error generated decoders use for invalid model-authored fields.
For a tool specification with field metadata, a schema rejection may identify
several advertised field paths and their required, JSON type, enum, array-length,
or maximum string-length rules. Generated tool and completion specifications
include this metadata; callers that construct a `ToolSpec` directly may include
it too.
The runtime gathers independently required constraints, including `allOf`, but
does not treat alternative `anyOf` branches, array `contains` candidates, or
property-name checks as instructions to change every corresponding value.
For a tagged or flat union, only the branch named by a valid string discriminator participates.
A missing, non-string, or unknown discriminator receives no branch-specific
instruction; sound instructions for unrelated fields remain available.
For an untagged union, the submitted JSON kind selects the branch. Generated
metadata retains that branch's position in the advertised schema, so correction
guidance follows its own validator diagnostic. Each array item or map value
selects independently. Supporting a union mapping does not require reading
JSON Schema again at runtime.

Generated tool and completion codecs use the same union constructors and JSON
methods as Goa service types. Use their generated codecs for strict input
decoding; direct union `Validate` calls return Goa's native errors. If you author
field metadata manually, `tools.TaggedUnionBranch` carries a discriminator path
and string value. `tools.UntaggedUnionBranch` carries the union value's path,
JSON kind and zero-based schema branch position. Regenerate registry contracts,
providers and consumers together when adopting this metadata contract.

Instructions are sorted and deduplicated. Different instructions for the same
displayed path are omitted; the runtime does not try to combine their
constraints. This also avoids contradictory guidance when different collection
entries collapse to one `*` path. Unsupported,
ambiguous, or oversized instructions do not erase sound instructions for other
fields. A partial correction states that other schema errors are not detailed;
with no sound instruction, it keeps the generic replacement request. Each
instruction is included whole within the existing correction byte limit.

Array-length guidance uses the validator's inclusive minimum or maximum for
that one array, such as `Field "items" must contain at most 3 items.` Generated
metadata must identify the field as an array. Guidance does not split, truncate,
or rewrite submitted arguments; the original validation error remains available.

Maximum string-length guidance uses the validator's character limit for that
advertised string field, such as
`Field "items.*.note.text" must contain at most 40 characters.` Characters are
Unicode code points, as the validator counts them. Generated metadata must
identify the field as a string. The guidance does not include the rejected
string, a concrete array index, or a submitted map key.

For each eligible rejection, the model client appends the tool's complete,
validated input example after the existing field guidance, with an instruction
to use values and a valid variant appropriate to the request. The example is
copied from the same tool input as the validator before the model call starts;
later request mutation cannot replace it. Each correction can therefore show
the complete argument structure even when successive attempts fail at different
fields. The example does not restrict the next tool choice or require its
sample values or union branch.

The full correction, including the contract heading, instruction and example,
must fit the existing 4,096-byte limit for one rejected model invocation. The runtime appends
an example only when the entire text fits, including UTF-8 bytes. An absent or
oversized example leaves the existing field guidance unchanged; JSON is never
truncated. This limit bounds optional correction context, not tool argument
size or validity. Validation, rejected-response diagnostics, accepted history,
and the configured number of recovery turns remain unchanged.

When one or more advertised calls in the same complete response fail their input
schemas, one replacement receives guidance for all of them. Each section names
the canonical input contract as a diagnostic identifier, not a callable tool
name: providers may spell callable names differently. It also identifies the
call's position in that response, including valid calls when counting positions.
No call in the rejected response executes. A single
invalid call receives the same heading, including when other calls are valid.
The name comes from the tool definition copied before inference; later request
mutation cannot change it. This combines only the current
response's failures; it does not accumulate corrections across attempts.
The combined guidance first includes complete examples. If that exceeds 4,096
bytes, all optional examples are omitted. If all existing per-call field-guidance
blocks still exceed the limit together, the rejection is terminal. Each block
retains the per-call formatter's existing explicit omission rules; full raw
diagnostics are not model instructions. The runtime does not silently discard later
calls to make recovery fit. Full validator causes remain inspectable even in
that case. Any ordinary decoder or internal failure also remains terminal;
combining known schema rejections does not make unrelated errors recoverable.

Malformed JSON uses `model.NewMalformedToolArgumentsError(name, cause)`.
Provider adapters pass the canonical tool name they resolved through the
request's tool-name map and the exact parsing failure. Both arguments are
required. The error retains the name privately; the receiving `RequestContract`
checks that it advertised that name before supplying correction guidance.
Guidance identifies `Input contract "NAME"` as a diagnostic identifier, not a
callable tool name, followed by the fixed JSON instruction. It does not add an
example or invent a call position when translation produced no complete
response. Unknown names, unrelated joined failures, or a heading and instruction
that exceed 4,096 bytes remain terminal argument rejections. No malformed bytes,
call IDs or parser messages enter this guidance.

Custom adapters must update the constructor's former `cause`-only call to pass
the resolved name. No exported error field, generated-code change, stored-data
migration, or wire-format change is required.

Array indexes and caller-chosen map keys appear as `*`. An undeclared field is
reported only against its advertised parent object; the submitted field name is
omitted. Correction text may repeat descriptions and enum values from the
advertised schema. It never includes submitted values, submitted map keys,
array indexes, call IDs, undeclared field names, raw validator messages, or
provider output. An ordinary decoder or internal error is terminal. If an error
combines several causes, the call is correctable only when every cause is an
advertised-schema rejection or a non-nil
`*tools.ValidationError`; one internal cause makes the combined error terminal.
The runtime still enforces its configured recovery-turn limit.

Local callers can inspect the original tool-input validator error through
`errors.As` and `errors.Is`, including recognized errors inside wrappers or
joined errors. `OutputValidationError.Error()` keeps its existing summary;
neither it nor `RecoveryCorrection()` renders the private cause.
Formatting the underlying validator or malformed-argument error includes the
original diagnostic after its existing summary prefix. Applications can record
that cause directly without walking its error tree. Direct callers that format
these underlying errors receive the private detail; the malformed constructor's
name argument does not change the wire fields, restoration rules, or numeric
limits.
`RejectedResponse()` returns an independent copy of the rejected response when
the response passed the existing checks required for bounded copying. This
includes errors with correction guidance. A response that could not be copied
safely, or a provider translation failure with no complete response, still has
no rejected response to return.

This access does not accept rejected output: unary calls return no successful
response, and streams still withhold invalid tool calls and return no successful
final response. Stream observers can inspect an independent rejected response
copy alongside the rejection error, as defined by `StreamObservation.Response`.
The application decides whether and where to record private diagnostics and how
long to retain diagnostic exports. Separately, complete calls selected for
runtime recovery are recorded in Temporal activity history as described in
[rejected-call recovery](#rejected-call-recovery-and-worker-upgrades). The
remote-error restoration contract, public summary and built-in response capture
remain unchanged. This enables no logging or message-capture switch.
Applications already recording the underlying error now receive the original
diagnostic in that error's text.

---

## Streaming Planners

When using model streaming, planners now have two explicit integration styles.
Choose one per planner call.

### Option 1: PlannerModelClient (Recommended)

`PlannerContext.PlannerModelClient(id)` returns a planner-scoped client that
sends validated assistant text to the session stream while its `Stream(...)`
method drains the provider response. It sends thinking when the selected
profile enables it. It returns a
`planner.StreamSummary` containing accumulated text and complete validated tool
calls. Each text fragment is append-only once sent. For an accepted response,
the workflow appends the complete provider transcript and emits
`assistant_turn` with the same response ID and exact ordered messages. Consumers
derive display text from those messages and retain their structured parts and
metadata. For a
rejected response or ordinary failure reported before activity cancellation, it
first appends the exact text already sent as a plain assistant message and emits
the same committed event, then continues recovery or ends the run. Usage
includes every attempted invocation. A planner client is single-use for the
selected response; run probes through `ModelClient` before obtaining it:

```go
func (p *MyPlanner) PlanResume(ctx context.Context, input *PlanResumeInput) (*PlanResult, error) {
    mc, ok := input.Agent.PlannerModelClient("bedrock")
    if !ok {
        return nil, errors.New("model not configured")
    }

    req := &model.Request{
        ModelClass: model.ModelClassHighReasoning,
        Messages:   input.Messages,
        Stream:     true,
    }

    sum, err := mc.Stream(ctx, req)
    if err != nil {
        return nil, err
    }
    if len(sum.ToolCalls) > 0 {
        return &PlanResult{ToolCalls: sum.ToolCalls}, nil
    }
    return &PlanResult{
        FinalResponse: sum.FinalResponse(),
    }, nil
}
```

The planner-scoped client drains the validated model stream and returns the
planner summary. It applies the agent's [thinking policy](#choosing-a-default-for-an-agent)
when the request leaves the choice open.

### Option 2: ConsumeStream with an Opaque Client

When you want direct control over the validated stream, fetch the opaque
`model.Client` from `PlannerContext.ModelClient` and pair it with
`planner.ConsumeStream`. Set any reasoning choice for this call on
`Request.Thinking`.

```go
mc, ok := input.Agent.ModelClient("bedrock")
if !ok {
    return nil, errors.New("model not configured")
}
st, err := mc.Stream(ctx, req)
if err != nil {
    return nil, err
}
sum, err := planner.ConsumeStream(ctx, st)
if err != nil {
    return nil, err
}
```

This helper drains the stream and returns a `StreamSummary` with accumulated
text and complete tool calls. While it drains the designated
`PlannerModelClient` call, the runtime sends each validated text fragment to the
configured sink. It sends thinking fragments only when the sink uses
a profile with `Thoughts` enabled. Only incremental `ThinkingPart` text becomes
a live append event. A part with `Final=true` contains a complete block for the
accepted provider transcript; it does not append that text again. The trusted host decides how to translate
allowed events into its public progress contract.

`ConsumeStream` accepts the `*model.ValidatedStream` returned by every public
model client. Provider and transport adapters capture a `model.RequestContract`
before inference and pass their internal `model.Streamer` to `ValidateStream`;
planner code never wraps or revalidates streams.

Each runtime-managed model call creates an isolated response candidate before
planner code receives the response or stream chunk. Only the one call made
through `PlannerModelClient` may produce live host stream events. The planner activity
allocates one response ID before planner or provider work starts. Every text and
thinking fragment from the designated call carries that ID and bypasses the run
log, hook bus, and memory. There is no response-started or response-discarded
lifecycle. Once a client accepts text, no later validation, planner decision,
or run event can remove or replace it. Assistant and thinking events still pass
through the configured `StreamProfile`.

Generated Plan and Resume activities use one Temporal attempt, and agent
registration rejects retry policies that could execute either activity more
than once. A retry after visible output could generate different text under the
same activity result identity. Tool execution retains its separate retry policy
because stable tool-call identity lets the tool owner replay a completed result
without repeating an external effect. An explicit model-output recovery or
workflow continuation is a new planner activity and therefore receives a new
response ID.

Applications may opt into durable pre-output provider recovery with
`runtime.WithProviderRetryBudget(duration)`. Planners must keep external side
effects in runtime-owned tools. A failed activity is never replay permission:
only a completed activity with `PlanActivityOutput.ProviderFailure` can request
recovery. The activity verifies one fully finished model invocation, a typed
retryable rate-limit or unavailable error, no accepted response or observed
text/thinking/tool/structured-output chunk, and clean observer, validation,
usage, context, and shutdown phases. Other failures remain terminal.

Certification does not depend on the configured allowance. The existing
`ProviderFailure` field contains `*model.ProviderError`: provider, operation,
HTTP status, kind, code, message, request ID, and retryability remain exact.
The engine also preserves rendered diagnostic text and whether a cause was
present, including an empty-text cause. A restored cause carries diagnostic
text only; provider SDK types and cause identity do not cross this boundary.
The exclusive successful activity result is the certificate. A provider error
by itself never authorizes another invocation.

The workflow publishes failed usage, waits on a durable timer, then schedules
the same planning request as a new single-attempt activity with a new response
ID. Completed tools and their outputs remain unchanged. Delays grow from about
30 seconds to five minutes, distributed by run identity for deterministic
replay. Cancellation stops waiting. Failed provider work and waits consume the
separate finite recovery budget; successful work still consumes `TimeBudget`.
External-input checkpoints retain the exact remaining recovery allowance,
including zero when exhausted. No additional engine run timeout is introduced.
An allowance owner's zero setting disables recovery. A disabled owner or an
exhausted allowance returns the typed provider failure without scheduling another
attempt. Plan activities that
made multiple model invocations do not receive retry permission.

Helpers started by an enabled run share that run's remaining allowance. A helper
retains its exact failed planning request and reports the completed certificate
through its actual workflow parents. The allowance owner measures the union of
completed certified failed-activity intervals and actually entered backoff
intervals: overlapping elapsed time is counted once. The failed-activity interval
includes queueing, preparation, model invocation, finalization, and publication;
it does not claim to measure only provider execution. An initial failure can
exceed the remaining allowance, which then becomes zero. Successful attempts
consume active-work time rather than recovery allowance.

A helper with inherited recovery and a default or explicit zero local setting
uses the parent's allowance; zero is not a helper opt-out. A positive local
setting additionally caps that helper's own failed activities and entered waits,
without allocating more time at the owner. Failures forwarded from its
descendants do not consume that local cap. A positive setting without inherited
recovery creates a standalone allowance owner, preserving independent runs.
Checkpoints restore the remaining local cap or owned allowance, including an
exhausted zero, rather than the original maximum.

Before each recovery wait or attempt, the owner issues a finite permission. A
permission does not itself spend time or pause a clock, and it cannot be entered
at or after its expiry. A helper waits for the owner's settlement of that phase
before asking for another phase or returning a successful retry. Lost replies,
native timeouts, and ambiguous cleanup never authorize another model invocation.
Cancellation and a winning deadline remain terminal even if older evidence
arrives later.

Each runtime reports its own measured pause to its immediate parent. A parent
waiting for several branches pauses only while every unfinished branch is known
to be paused. A healthy sibling or unresolved branch keeps that parent's clock
active. Native wrapper workflows retain descendant pause reports without
claiming the same interval as their own pause. These reports neither refill the
recovery allowance nor extend an already-issued permission.

Planner activity outputs use the explicit `json/goa-ai-plan-output-v2`
encoding. Provider facts, cause text, and the rendered diagnostic share the
existing aggregate workflow payload budget with all other output fields and
arguments; they are checked before JSON encoding, without truncation or a
separate per-error limit. The declared historical `json/plain` reader still
accepts old normal outputs. An old non-null `run.Failure` certificate lacks the
canonical facts and is rejected by new workers instead of being reconstructed
from its summary. Keep those histories and their activity producers on their
matching retained worker builds. Verify actual workflow/activity routing before
rollout; worker configuration alone does not prove that isolation. Rollback
must retain workers capable of reading each already-written format.

Accepted root start bytes, settings, memo values, digests, and checkpoint
formats are unchanged. The policy and optional checkpoint state preserve older
checkpoints whose policy disables recovery. Recovery-enabled checkpoints require their matching
remaining-budget record. New activity records and enabled checkpoints require
the updated runtime; do not roll their workers or continuations back to an older
runtime. The consuming application owns verified workflow and activity routing
and retention of matching worker builds. See
[worker upgrade requirements](#rejected-call-recovery-and-worker-upgrades).

Allowed text and thinking fragments are sent as soon as they arrive
because delaying or combining them would remove the real-time behavior. Tool
argument fragments remain inside the model validation boundary: partial JSON is
neither executable nor independently useful, so only the complete validated
tool call reaches the planner and workflow.

Every successful stream ends its typed chunks with clean EOF and
exposes exactly one canonical response through `ValidatedStream.Response()`. The
runtime captures and validates that response before returning EOF to planner
code, including when the provider is behind a model gateway. Incomplete
provider content blocks are contract errors. A validated stream is tied to the
model identity, structured-output contract, tool definitions, and generated
validators copied before provider work begins. Request mutation after that
point cannot change which output the stream accepts.

Tool definitions built from a generated `tools.ToolSpec` retain that tool's
generated payload decoder inside the process. Unary responses and final
streamed tool-call chunks must name a tool present in the request and satisfy
the checks described in
[Model-Visible Tool Arguments](#model-visible-tool-arguments) before planner
code receives them. Caller-authored tools built with
`model.AdvertisedToolInputFromSchema` compile their JSON Schema once and apply
it at the same point. Requests reject tool definitions that carry schema bytes
without an input validator.
When `PlanResult` contains calls from a provider response, the runtime
matches their model-facing IDs, names, and payload bytes to exactly one
candidate and persists that response's unchanged assistant transcript. Calls
from mixed, copied, incomplete, or ambiguous provider outputs fail the planner
activity.
A step may also contain additional planner-authored calls with no
`ModelToolCallID`. The workflow appends declarations for those calls after the
unchanged selected provider messages, using each call's execution ID for its
`tool_use` / `tool_result` pair. It preserves every result, including bookkeeping
results, without duplicating provider call IDs or inventing reasoning signatures.
This uses the existing transcript records and suspension format; it does not
repair previously failed runs. Provider-specific thinking restrictions still
apply to planner-authored declarations.
Selecting a provider message as `FinalResponse` also requires the result to
preserve that response's complete tool-call set; a terminal result cannot
silently discard a provider-requested action.
Provider adapters set `OutputLimited` on the complete `model.Response` and its
terminal `StopChunk` when the provider reports that generated output reached a
token or context limit. The planner decides whether that exact complete final
response is acceptable; the runtime does not replace a planner-accepted answer.
An output-limited tool batch remains invalid because it cannot prove that the
provider completed the requested calls, so no tool from that batch executes.
Call order has no commit semantics: planners may probe with `ModelClient`, then
make exactly one selected call through `PlannerModelClient`. Terminal helpers
return the selected provider message without exposing transcript identity or
matching mechanics. Later session turns therefore replay the provider's signed
thinking while only the selected provider response enters durable history.
Live fragments are not history records themselves. If their response is
rejected or fails after text was delivered, the aggregate delivered text is
stored and restored after reload; malformed tool calls and incomplete provider
metadata are not stored with it. A caller cancellation or deadline can still
leave unfinished text visible only to the current trusted host because canceled
activity work cannot commit new records. Usage events still include every
invocation. After atomic
tool-batch admission, the workflow commits the complete selected response once
before any effects. The committed `assistant_turn` carries the activity response
ID and the exact ordered assistant messages stored in the run log. If live
fragments exist, their ordered text is an exact prefix of the text in those
messages, so the trusted host can append only the missing suffix without
replacing text. The workflow publishes each accepted ordered record batch through one
`runtime.store` activity; stable event keys make a retried prefix idempotent without
creating one Temporal activity per record. Keyed stream publications use the
same identity, so a retry completes a failed delivery without appending a
duplicate host event.

Provider adapters own reasoning-block validity. Streaming Bedrock and Anthropic
calls reject plaintext reasoning that closes without its provider signature;
canonical responses contain only finalized blocks and never fabricate redacted
placeholders. Bedrock and Anthropic also require every started content block to
close and an explicit stop reason before message completion, while Vertex
requires exactly one candidate with an explicit finish reason. Every adapter
exposes the canonical completed `model.Response` separately from the closed
typed presentation stream, preserving opaque replay metadata across gateways
without adding planner-visible events.

**Tool-call thought signatures**: some providers (for example, Gemini 3)
attach an opaque, provider-defined signature to a tool call that must be
replayed back verbatim on the next turn. The runtime captures these at the
model-client boundary — before either streaming style above ever produces a
`planner.ToolRequest` — and commits the isolated response candidate whose tool
call identities match the plan result. `planner.ToolRequest` never carries a
signature field; planners and custom `Planner` implementations do not need to
know signatures exist. Planners that hand-build `ToolRequest` values from a
`Complete` response should use `planner.ToolRequestFromModelCall`. The returned
request carries the provider correlation ID. Planner-authored requests have no
provider ID. In both cases the runtime assigns the execution ID.

---

## Tool Execution

### Tool Payload and Result Flow

1. **Model emits tool call** — Provider adapters produce a streamed or final tool call with canonical JSON bytes.
2. **Model boundary checks generated payload** — The call must name a tool in the exact request. Generated tools are decoded with their generated payload codec before planner code receives the call.
3. **Planner returns `ToolRequest`** — The planner supplies `Name` and canonical `Payload`. A request forwarded from a model call also carries `ModelToolCallID`; a planner-authored request leaves it empty.
4. **Runtime checks and compiles the request** — The activity decodes the selected payload with the registered generated codec, verifies any provider ID against the selected model response, and creates a runtime-owned `ToolCall` with a deterministic execution ID. Original model name and payload stay separate from executable planner intent.
5. **Executor runs tool** — Receives typed or raw payload depending on configuration.
6. **Runtime encodes result** — Uses generated codecs and persists canonical `ToolOutput` history.
7. **Planner resumes from `ToolOutputs`** — `PlanResumeInput.ToolOutputs` is the canonical execution-history boundary for budgeted tools only.

Bookkeeping tools follow the same execution and durability path, but not the
same accounting or planner-resume path: the runtime records their
hook/stream/run-log events and preserves their results in the provider
transcript without charging the tool-call budget.
Successful results are omitted from compact `ToolOutputs`; recoverable failures
remain visible for repair.

### ToolsetRegistration

Toolsets bundle execution logic for a group of tools:

```go
type ToolsetRegistration struct {
    Name        string                     // Qualified identifier (service.toolset)
    Description string                     // Human-readable context
    Metadata    policy.ToolMetadata        // Policy metadata
    Execute     func(ctx, *runtime.ToolCall) (*runtime.ToolExecutionResult, error) // Dispatcher
    Specs       []tools.ToolSpec           // JSON codecs and schemas
    TaskQueue   string                     // Optional queue override
    Inline      bool                       // Execute in workflow context
    CallHints   map[tools.Ident]*template.Template   // Tool call DisplayHint templates (typed payload only)
    ResultHints map[tools.Ident]*template.Template   // Success result preview templates (typed result only)
    ResultMaterializer ResultMaterializer  // Typed result enrichment before encoding
    AgentTool   *AgentToolConfig           // Agent-as-tool configuration
}
```

Generated `RegisterUsedToolsets` helpers remain the sole owner of each
service-backed toolset registration. Applications provide the required
executor with `With<Toolset>Executor`. When a typed result needs deterministic
application-owned enrichment before canonical encoding—for example, attaching
server-only display data—provide
`With<Toolset>ResultMaterializer` in the same registration call. Do not
register the toolset a second time.

### Tool Call Display Hints (DisplayHint)

The runtime can surface user-facing hints for tool calls (for example in UIs) via the `DisplayHint` field on
hook + stream events.

Contract:

- Hook constructors do not render hints. Tool call scheduled events default to `DisplayHint==""`.
- The runtime may enrich and persist a **durable default** hint at publish time. It first decodes the typed
  tool payload using generated codecs and executes the `CallHintTemplate` when registered.
- Tool registration requires a non-empty metadata title. When typed decoding fails or no template is
  registered, the runtime uses that title as the display hint. Malformed payloads still fail at the tool
  boundary; the metadata title only keeps the attempted work renderable. Hints are never rendered against raw
  JSON bytes.
- A composed paging operation selects its query or page template from the typed
  execution payload. Result previews make the same selection using `.Args`.
  Each branch retains its own declared text. If that branch has no template,
  call display uses the registered title and result preview remains absent.
  Generated templates use `noHint` to report that deliberate absence; other
  template errors and unexpected empty output remain contract violations.
- If a producer explicitly sets `DisplayHint` (non-empty) before publishing the hook event, the runtime treats
  it as authoritative and does not overwrite it.

For per-consumer wording changes, configure `runtime.WithHintOverrides` on the runtime. Overrides take precedence
over DSL-authored templates for streamed `tool_start` events.

### Tool Implementation Patterns

**Method-backed tools** — Generated from `BindTo` DSL:

```go
// Generated code maps tool payloads to service method calls
reg := helpers.NewHelpersToolsetRegistration(serviceClient)
rt.RegisterToolset(reg)
```

### Service Declarations Before Provider Startup

`DeclareServiceToolset` registers a complete service toolset independently of
provider availability. Supply its name, description, version, tags, schemas, and
portable consumer contracts. Every tool must support service execution; qualified
names must be unique and pagination partners must agree. The route name retains
the existing inclusive limit of 256 Unicode code points used by registration,
provider lease operations, and returned toolset records. This is a per-route
constraint, not a limit on a collection or run.

The result is `ResolvedToolset`: the saved definition with its registration time
and exact registration token. Fingerprints include the complete declaration and
raw schema bytes, ignoring tool and tag order. Repeating an equal active
declaration returns the original winner's definition order, token, and Redis
time. A changed declaration or native Agent occupancy returns
`admission_conflict`; retired service occupancy returns `admission_retired`.
The registry allocates a UUID admission revision internally. No provider lease,
stream, or ping is created by this operation, and it does not require a health
tracker. The existing catalog scheduler may acquire its sampling lease and
report the disconnected toolset unavailable. Resolution and discovery do
not imply readiness; `CheckAdmission` still requires a live routable lease and a
fresh authenticated pong.

`ReplaceServiceToolset` saves a complete replacement against an exact current
registration token, without attaching a provider. Supply a UUID `replacement_id`
for this update and keep it unchanged when repeating that same request after a
lost response. The saved result is returned while that replacement is current;
changed content or a superseding update conflicts. Live old leases, including
leases retained during graceful shutdown, return `admission_blocked` without
accepting the update. Stop old providers, let their calls settle, and release
all their leases before retrying. Attachment or renewal racing the update is
checked by the same atomic catalog write.

An accepted replacement permanently retires the old service token and returns
a fresh token and registration time, with no provider lease or authenticated
pong. Attach the new providers to that returned registration. A rollback is
another replacement with a new request ID, even when restoring an old schema.
A retired service can be reactivated through this explicit operation; initial
declaration still cannot reclaim it. Existing published calls never move to
the replacement. The operation reuses current storage and wire encoding. Upgrade
registry servers before calling it; regenerated positional `NewClient` calls
must include its endpoint after `DeclareServiceToolset`.

To connect a provider to that declaration, capture its exact token in the
`Registration.Register` closure and call `AttachProvider` with the name, token,
provider ID, runtime-supplied incarnation, and `registrywire.WireProtocolVersion`.
It returns `RegisterResult`, including the original declaration timestamp and
the granted lease duration. It never resends or replaces definitions. Startup
retries preserve longer lease deadlines and reject draining incarnations.
Attachment and deployment replacement compete in one conditional Redis update;
attachment cannot accidentally join a replacement registration.

The existing `Serve` loop owns startup retries, renewal, claim, completion, drain,
and release for either callback. `admission_conflict`, `admission_retired`,
`provider_lease_lost`, and `validation_error` stop startup permanently.
`service_unavailable` remains retryable while the startup context allows it.
Neither new method uses `not_found`. After admission, lost lease authority stops
`Serve`; it never calls either startup operation again to regain authority.
A new Serve lifecycle has a new incarnation. Attachment gives that incarnation
its own membership, never another incarnation's already-claimed calls.

Deployment-managed generated providers continue using `Register`, including its
existing replacement and retirement rules. Native Agent declaration and
replacement remain separate. These operations require application-owned access
control; names, tags, and registration tokens are not authorization credentials.

**Source migration:** `provider.Registration` no longer has an
`AdmissionRevision` field, and its `Register` callback no longer receives an
admission-revision argument. Deployment composition roots must validate and
capture the real revision before calling `Serve`. Do not supply a placeholder
revision for attachment. Regenerate provider quickstarts and update callback
literals and generated registry client construction together. This change adds
RPCs without changing existing protobuf field numbers, wire protocol version, or
saved catalog encoding; existing service and native records require no conversion
for this increment.

### Registry-Routed Provider Execution (Service-Side)

Goa-AI supports cross-process tool invocation via the **Internal Tool Registry**. In this mode:

- The registry validates payload JSON against the tool schema and publishes tool calls to a deterministic Pulse stream: `toolset:<toolsetID>:requests`
- A **provider loop** runs inside the toolset-owning service process, subscribes to the toolset stream, executes the tool, and submits claimed-call results to the registry for publication on `result:<toolUseID>`

For method-backed service toolsets, codegen emits a provider adapter at:

- `gen/<service>/toolsets/<toolset>/provider.go`

That generated provider implements a dispatcher that decodes the tool payload JSON using generated codecs, adapts into the Goa method payload (via generated transforms), calls the bound method, and re-encodes the tool result JSON together with any declared server-data (optional observer-facing server-data and always-on server-only metadata).

To run it, wire the generated provider into the runtime provider loop:

```go
toolSchemas := toolsetpkg.ToolSchemas()
handler := toolsetpkg.NewProvider(serviceImpl)
providerID := podName + "/" + toolsetID
admissionRevision := mustRequiredEnv("TOOL_REGISTRY_ADMISSION_REVISION")
if err := registrywire.ValidateAdmissionRevision(admissionRevision); err != nil {
    return err
}
providerErr := make(chan error, 1)
go func() {
    providerErr <- toolprovider.Serve(ctx, pulseClient, toolsetID, handler,
        toolprovider.Registration{
            Register: func(ctx context.Context, toolset, providerID, incarnationID string) (toolprovider.RegistrationLease, error) {
                schemaFingerprint, err := toolsetpkg.SchemaFingerprint(toolset)
                if err != nil {
                    return toolprovider.RegistrationLease{}, err
                }
                result, err := registryClient.Register(ctx, &genregistry.RegisterPayload{
                    Name:              toolset,
                    Tools:             toolSchemas,
                    ProviderID:        providerID,
                    ProviderIncarnationID: incarnationID,
                    AdmissionRevision: admissionRevision,
                    WireProtocolVersion: registrywire.WireProtocolVersion,
                    SchemaFingerprint: schemaFingerprint,
                })
                if err != nil {
                    return toolprovider.RegistrationLease{}, err
                }
                return toolprovider.RegistrationLease{
                    RegistrationToken: result.RegistrationToken,
                    Duration:          time.Duration(result.LeaseDurationMs) * time.Millisecond,
                }, nil
            },
            Renew: func(ctx context.Context, toolset, providerID, incarnationID, expectedToken string) (time.Duration, error) {
                result, err := registryClient.RenewProvider(ctx, &genregistry.RenewProviderPayload{
                    Name:                      toolset,
                    ProviderID:                providerID,
                    ProviderIncarnationID:     incarnationID,
                    ExpectedRegistrationToken: expectedToken,
                })
                if err != nil {
                    return 0, err
                }
                return time.Duration(result.LeaseDurationMs) * time.Millisecond, nil
            },
            Drain: func(ctx context.Context, toolset, providerID, incarnationID, expectedToken string, settlementDuration time.Duration) error {
                return registryClient.DrainProvider(ctx, &genregistry.DrainProviderPayload{
                    Name: toolset, ProviderID: providerID,
                    ProviderIncarnationID: incarnationID,
                    ExpectedRegistrationToken: expectedToken,
                    SettlementDurationMs: settlementDuration.Milliseconds(),
                })
            },
            Release: func(ctx context.Context, toolset, providerID, incarnationID, expectedToken string) error {
                return registryClient.ReleaseProvider(ctx, &genregistry.ReleaseProviderPayload{
                    Name:                      toolset,
                    ProviderID:                providerID,
                    ProviderIncarnationID:     incarnationID,
                    ExpectedRegistrationToken: expectedToken,
                })
            },
            Complete: func(ctx context.Context, toolset, providerID, incarnationID, providerToken, requestEventID string, result registrywire.ToolResultMessage) (bool, error) {
                resultJSON, err := json.Marshal(result)
                if err != nil {
                    return false, err
                }
                completion, err := registryClient.CompleteToolCall(ctx, &genregistry.CompleteToolCallPayload{
                    Toolset: toolset, ProviderID: providerID,
                    ProviderIncarnationID: incarnationID,
                    RegistrationToken: result.RegistrationToken,
                    ToolUseID: result.ToolUseID, ResultJSON: resultJSON,
                    RequestEventID: requestEventID,
                    ProviderRegistrationToken: providerToken,
                })
                if err != nil {
                    return false, err
                }
                return completion.Accepted, nil
            },
            PublishOutputDelta: func(ctx context.Context, toolset, providerID, incarnationID, providerToken, callToken, toolUseID, requestEventID, stream, delta string) error {
                return registryClient.PublishToolOutputDelta(ctx, &genregistry.PublishToolOutputDeltaPayload{
                    Toolset: toolset, ProviderID: providerID,
                    ProviderIncarnationID: incarnationID,
                    ProviderRegistrationToken: providerToken,
                    CallRegistrationToken: callToken, ToolUseID: toolUseID,
                    RequestEventID: requestEventID, Stream: stream, Delta: delta,
                })
            },
            ReportOverload: func(ctx context.Context, toolset, providerID, incarnationID, providerToken, callToken, toolUseID, requestEventID string) error {
                return registryClient.ReportToolCallOverload(ctx, &genregistry.ProviderToolCallClaimPayload{
                    Toolset: toolset, ProviderID: providerID,
                    ProviderIncarnationID: incarnationID,
                    ProviderRegistrationToken: providerToken,
                    CallRegistrationToken: callToken, ToolUseID: toolUseID,
                    RequestEventID: requestEventID,
                })
            },
            Claim: func(ctx context.Context, claim toolprovider.ClaimRequest) (toolprovider.ClaimDisposition, error) {
                result, err := registryClient.ClaimToolCall(ctx, &genregistry.ClaimToolCallPayload{
                    Toolset:                   claim.Toolset,
                    ProviderID:                claim.ProviderID,
                    ProviderIncarnationID:     claim.ProviderIncarnationID,
                    ProviderRegistrationToken: claim.ProviderRegistrationToken,
                    CallRegistrationToken:     claim.CallRegistrationToken,
                    ToolUseID:                 claim.ToolUseID,
                    RequestEventID:            claim.RequestEventID,
                    ClaimOperationID:          claim.OperationID,
                })
                if err != nil {
                    return "", err
                }
                return toolprovider.ClaimDisposition(result.Disposition), nil
            },
        },
        toolprovider.Options{
            ProviderID: providerID,
            Pong: func(ctx context.Context, providerID, incarnationID, pingID string) error {
                return registryClient.Pong(ctx, &genregistry.PongPayload{
                    PingID:     pingID,
                    Toolset:    toolsetID,
                    ProviderID: providerID,
                    ProviderIncarnationID: incarnationID,
                })
            },
        },
    )
}()
```

The application's lifecycle owner reads `providerErr` and handles the complete
returned error. A real renewal or cleanup failure can be joined with context
cancellation; `errors.Is(err, context.Canceled)` alone does not establish a clean
shutdown.

This integration is intentionally split:

- **Registry gateway**: validates payloads and atomically owns provider-incarnation leases, health epoch/pong state, per-call publication admission, absolute expiration, and terminal result publication
- **Service provider loop**: executes tools using generated provider handlers and submits terminal results through generated registry client callbacks

Import `goa.design/goa-ai/runtime/toolregistry` as `registrywire` in provider
and registry-consumer composition roots.
`runtime/toolregistry.WireProtocolVersion` is the only accepted registry
message-envelope version. Every provider Register payload and every consumer
CallTool or RetryTool payload must carry it. Consumers do not Register;
CallTool performs initial admission, while RetryTool can republish only one
existing exact admission after overload.

Construct registry clients with Goa's generated gRPC transport and service
types:

```go
import (
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	genregistrygrpc "goa.design/goa-ai/registry/gen/grpc/registry/client"
	genregistry "goa.design/goa-ai/registry/gen/registry"
)

func newRegistryClient(address string) (*genregistry.Client, func() error, error) {
	conn, err := grpc.NewClient(
		address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to registry: %w", err)
	}
	transport := genregistrygrpc.NewClient(conn, grpc.WaitForReady(true))
	return genregistry.NewClient(
		transport.DeclareServiceToolset(),
		transport.ReplaceServiceToolset(),
		transport.AttachProvider(),
		transport.Register(),
		transport.RenewProvider(),
		transport.ReleaseProvider(),
		transport.DrainProvider(),
		transport.Unregister(),
		transport.Pong(),
		transport.RegisterAgentToolset(),
		transport.ReplaceAgentToolset(),
		transport.ListToolsets(),
		transport.GetToolset(),
		transport.ResolveToolset(),
		transport.CheckAdmission(),
		transport.Search(),
		transport.CallTool(),
		transport.CallResolvedTool(),
		transport.RetryTool(),
		transport.CompleteToolCall(),
		transport.PublishToolOutputDelta(),
		transport.ReportToolCallOverload(),
		transport.ClaimToolCall(),
	), conn.Close, nil
}
```

The former `runtime/registry.GRPCClientAdapter` accepted the generated protobuf
stub and owned protobuf-to-runtime conversion. It was removed. Provider,
invocation, and direct discovery callers use the complete generated service
client above. Applications that use `runtime/registry.Manager` pass that same
service client to `runtime/registry.NewClient`; the transport-neutral wrapper
projects generated discovery results into the manager's cached and federated
resource types. The application retains ownership of the gRPC connection in
both cases.

Provider leases are scoped by stable `ProviderID` plus a runtime-generated UUID
incarnation. `Serve` generates the incarnation once and passes it to typed
Register, Renew, Drain, Release, Claim, Complete, and Pong callbacks; deployment
code never supplies or infers it. A delayed old-process release therefore cannot delete its replacement.
Deployment
configuration supplies one required `AdmissionRevision` shared by every replica
in one fenced admission. Reuse it for scaling and same-contract RollingUpdate;
change it only when a new schema or rollout fence is intended. Validate it with
`registrywire.ValidateAdmissionRevision` before calling `Serve`, and capture it
in the `Register` callback. `Serve` passes only the provider/incarnation identity
and toolset to that callback. It
opens the Pulse stream, waits for typed registration, and only then creates the
consumer-group sink. Calls published after admission but before sink startup
remain queued; an unadmitted process cannot claim them.
Read the revision once in the service composition root from required deployment
configuration such as `TOOL_REGISTRY_ADMISSION_REVISION`. Store the value on the
pod template and expose it to every replica of that admission. Do not rotate it
for a same-contract binary rollout. Do not derive the revision from pod names,
startup time, random process IDs, ReplicaSet hashes, filesystem metadata, or
runtime Kubernetes inspection. The accepted syntax is
`^[A-Za-z0-9][A-Za-z0-9._:/@+\-]{0,255}$`.
`Registration.Register` runs only during startup. For deployment-managed
providers, its closure submits the runtime-owned `WireProtocolVersion`, generated
`ToolSchemas()`, schema fingerprint, and captured `AdmissionRevision`. For an
existing declaration, its closure instead calls `AttachProvider` with the exact
captured token and current wire version. A successful result supplies one `RegistrationToken`
for this Serve lifecycle and its initial `LeaseDurationMs`. Startup may retry
transient errors with bounded exponential jitter; an active provider never
uses Register to recover lost lease authority.

`Registration.Renew` is required; omitting it fails provider construction. It
calls `RenewProvider` with only `Name`, `ProviderID`, `ProviderIncarnationID`, and
`ExpectedRegistrationToken`. The result contains only `LeaseDurationMs`, and
the callback returns `(time.Duration, error)`. Renewal sends no definitions,
fingerprint, revision, or repeated wire version. It extends only the exact
current unexpired lease; its token already binds the admitted wire version.

The existing supervisor schedules renewal around one third of the granted
duration with jitter. Each attempt has a timeout bounded by the prior lease's
safety cutoff. The local expiry is calculated from the attempt's start, not
from the response arrival. A late reply cannot extend the old cutoff. Transient
or ambiguous transport failures retry within that cutoff without assuming
state disappeared. Missing, expired, retired, or replaced authority returns
`provider_lease_lost` and immediately starts shutdown without re-registration.

Every callback must honor its context. Shutdown waits only within the shared
settlement deadline and reports callbacks that outlive it. Registry-issued
leases remain between 45 seconds and 24 hours. The provider also rejects a
returned duration that does not exceed its configured shutdown margin plus
bounded attempt and maximum retry delay. These duration checks apply to both
startup registration and renewal.

#### Registry storage and definition reuse

Applications may attach an immutable `CatalogIdentity{Scope, Name}` through
`RegisterWithIdentity`, `DeclareServiceToolsetWithIdentity`,
`ReplaceServiceToolsetWithIdentity`, `RegisterAgentToolsetWithIdentity`, and
`ReplaceAgentToolsetWithIdentity`.
Identity lives in compact state; its derived sorted scope index changes in the
same catalog commit. Declaration JSON, fingerprints, admission tokens and
provider messages retain their existing encoding. Ordinary identity-free
framework registration remains supported. Existing records cannot acquire,
lose or change identity through a registration retry.

Upgrade all registry replicas sharing the catalog before creating records with
identity: older readers reject that new state field. Identity-free records need
no migration. Once records with identity exist, rollback to older readers
requires an explicit application-owned data conversion. Provider messages and
stored declaration JSON do not change.

Use `CatalogRoutesAfter` and `CatalogContains` for bounded scope selection,
then `ReadCatalogToolset` for one record. Its caller must supply a positive
raw-byte budget: a finite Redis script checks combined state/definition
`HSTRLEN` before either value is transferred or decoded. Budget failures do not
change admission or stored data. Service availability uses the selected
record's leases/pong and Redis time without a pruning loop. Native executor
availability, authorization, cursor binding, page size and complete encoded
response limits belong to the application. The framework supplies no default
budget, write cap, cursor expiry or historical-identity inference.

The catalog owns compact current state, a separate current definition per
toolset, and permanent retired tokens in Redis. Current state contains the
active/retired status, listing summary, wire version, schema fingerprint,
revision, token, registration time, provider-incarnation leases with draining
flags and expiries, health epoch, and last pong. Definitions contain the schemas
and generated consumer metadata; they do not supply registration time. Retired
tokens are stored separately and never expire.

Registry replicas use direct Redis reads and atomic conditional updates.
There is no Pulse replicated catalog map, definition publication, or map-revision
repair. Registration/replacement commits changed definitions, state, and
retirement together. Renewal, health, pong, drain, release, and the atomic
checks for call publication, claim, and completion use compact state without
reading or copying full definitions. Pulse still carries requests and results.

Startup validates every state/definition pair and retirement history before
serving. Unknown stable declaration fields, old combined records, missing pairs, malformed
schemas, invalid identities, mismatched fingerprints or summaries, and
inconsistent retirement membership fail startup. It does not convert or repair
stored data. Historical service consumer metadata is checked as original JSON
for duplicate members and fingerprint integrity, while current services and
native Agents require current typed metadata. See [protocol upgrades](#session-metadata-and-upgrade).
Installations using the older combined storage layout require the [offline storage
upgrade](#registry-storage-upgrade).

Every definition-dependent read fetches state, definition, and retirement
membership together and checks the complete snapshot. This includes
`GetToolset`, `ResolveToolset`, and call preparation or its availability retries.
Declaration fingerprints ignore tool and tag ordering, and native replacement
can reuse a token, so neither selects a previously cached definition.

The catalog hashes every current saved definition byte with SHA-256. Identical
bytes under the same service or native-agent rules reuse compact metadata,
validated fingerprints, and compiled execution-schema maps. Changed bytes pass
the existing strict validation, one cold definition at a time. Warm lookups do
not wait for another definition's validation, and canceled queued reads return
without decoding. The cache retains one validation
result per name and discards names observed as removed; it holds no full JSON
or decoded declarations. Each snapshot owns the current saved JSON, and callers
requesting full definitions receive independently decoded values carrying the
selected state's time and token. See [catalog validation](../DESIGN.md#registry-integration) for the
ownership contract.

Full definition transfer still occurs on every definition-dependent read.
Warm call preparation avoids full JSON decoding and fingerprint reconstruction;
full-definition responses still require decoding. Lease and health operations
continue to read compact state only. Current authority is checked every time.
There is no API or storage change, migration, or change to the consumer's
per-planning-activity catalog lifetime.

##### Read-only catalog inspection

Local maintenance tools can construct `registry.NewCatalogReader(redisClient,
registryName)` without starting a Registry server. The name selects the same
catalog as `registry.Config.Name`; an empty name selects `"registry"`.
Construction makes no Redis requests, starts no background workers and requires
no `Close` call. The caller owns authorization and the borrowed Redis client's
lifetime.

`CatalogReader.ListToolsets` returns active saved summaries with the service's
existing tag filtering. `CatalogReader.ReadCatalogToolset` applies the same
positive raw-byte budget, atomic state/definition snapshot and saved-record
validation as `Service.ReadCatalogToolset`. It returns the saved resource owner,
complete declaration, exact registration token and native-Agent marker. Each
returned declaration belongs to its caller. Missing and retired routes return
`not_found`; identity-free records return `ErrCatalogIdentityMissing`; malformed
records and budget failures remain errors. A reader does not repair records,
prune expired provider leases, create settlement state or change retirement
history.

The reader leaves `CatalogToolset.ServiceHealth` absent for every record.
Provider health depends on the running Registry's configured ping settings,
which saved catalog data does not contain. Use the running service when that
health observation is required. Native-Agent worker readiness still belongs to
the application. The reader adds no RPC, saved-data format, registration limit,
default read budget or migration requirement. It uses `HKEYS` for listing and
finite Lua scripts containing only `HGET`, `HEXISTS`, `HSTRLEN`, `SISMEMBER` and
`TIME` for selected records; a Redis account can deny all write commands.

##### Reading a declaration after serving ends

A host that compares a saved result with its original tool contract can call
`Service.ReadSavedCatalogToolset(ctx, route, rawByteBudget)`. The read returns
that route's saved owner, complete declaration, exact registration token and
native-Agent marker even after the registration retires. It checks the same
coherent state, definition, permanent retirement history, schema fingerprint and
positive byte budget as an active read. Returned data belongs to the caller;
reading does not modify leases, stored declarations or retirement state.

The host must check current resource access before returning this data to a
caller. A saved declaration reports no provider health and grants no permission
to attach a provider or publish a new call. For example, a host can verify an old
page's contract with this read and separately select an authorized, compatible
current provider for the next page. The saved read cannot admit a new call
against that retired token.
`Service.ReadCatalogToolset`, `CatalogReader.ReadCatalogToolset`, discovery and
new provider/call admission keep their existing active-only behavior.

This is a Go service operation, not a new Registry RPC or storage format. Existing
applications need no regeneration or migration unless they choose to expose the
saved read through their own API.

##### Saved declaration identity

When loading a saved definition, Registry strictly decodes its stable declaration
fields and validates its schemas, state, routing token, and retirement history. The shared
fingerprint calculation uses each consumer contract's original saved JSON bytes,
including member order and escaping. A missing or JSON-null consumer contract
contributes no bytes, as it does during registration. Duplicate members
and trailing JSON values are rejected. Stable declaration fields use exact saved
names and reject unknown members. Executable reads, current services, and native
Agents also enforce current generated consumer-metadata names. Historical
consumer metadata remains opaque during startup and schema-only inspection;
its original bytes still determine identity. Application metadata map keys
remain case-sensitive data. See [protocol upgrades](#session-metadata-and-upgrade)
for historical typed-read limitations.

Registry retains the original complete definition after validation. It does not
serialize it again using the current generated Go types to establish identity.
For example, adding an optional Boolean field to those types must not insert
`false` into the bytes used to verify an older saved contract. Both older and
newer saved encodings retain their existing fingerprint and token; changed
contract bytes must still match the saved fingerprint.

New declarations continue to use the current generated representation and the
same fingerprint and token algorithms. Identity checking requires no stored-data
conversion, provider regeneration, or wire-protocol change. It does not make declaration retries independent of serializer
changes: resending an older declaration through newer generated types can
produce a different fingerprint and remains subject to existing admission
conflict and retirement checks.

##### Provider health and leases

A change between zero and nonzero routable providers advances the health epoch
and clears pong freshness. Draining or releasing an already non-routable lease
does not advance it. Ping IDs carry the registration token and epoch; Pong
checks both and the responding incarnation atomically. When attachment or
same-token Register preserves health, its atomic write also checks that at least
one previous routable lease has not expired. If time invalidates that condition,
it rereads current state before joining. A delayed join across an empty interval
cannot reuse the old pong; uninterrupted healthy retries preserve it. Health
requires at least
one unexpired, non-draining lease and a fresh current-epoch pong, not a pong
from every replica.

A different token prunes leases using Redis TIME. While an old lease remains,
`Register` returns retryable `admission_blocked`; once none remain, exact CAS
replaces the record with the candidate and first lease. A blocked initial
registration retries with jitter. An explicit full Register of an existing
draining incarnation returns `provider_lease_lost`; it cannot reopen that
incarnation. Replacement atomically adds the prior token to the catalog's
permanent retired-token set. Retirement does the same for the current
token. Any later A candidate after A→B receives permanent
`admission_retired`; a fresh revision derives a new token. This exact set is
permanent unbounded correctness history and grows with distinct admissions.
Do not truncate or probabilistically compact it.

After every admitted exit, `Serve` cancels renewal and atomically marks the
original admitted token/incarnation lease draining before it closes the shared
sink. Workers finish only calls whose registry claims committed before
draining began. Buffered, unclaimed request events remain pending for a
replacement provider; draining rejects new claims while preserving authority
to complete previously claimed calls. The Drain request carries the
configured shutdown duration plus `SettlementAuthorityMargin`, and Redis
extends the lease from the transition time through that authority window.
One Serve lifecycle drains and releases only its startup token. Renewal cannot
return a different token. An in-flight renewal may still finish after drain:
the registry accepts an unexpired draining lease while preserving its flag and
the later of its current expiry and the new expiry. New claims remain forbidden,
and a late successful response cannot resume the canceled supervisor. This
normal shutdown race needs no extra cleanup token or suppressed error. A real
renewal error remains visible even when cancellation occurs at the same time.
`Serve` applies one shared `ShutdownTimeout` deadline to drain, sink closure,
worker and registry-owned terminal settlement, queued acknowledgement drain,
and waiting for renewal to stop. The final release retries within the separate
bounded `Registration.ReleaseTimeout`. The
lease margin keeps authority valid while the final operation crosses the
transport boundary. `ShutdownTimeout` therefore cannot exceed
`MaxShutdownTimeout`, which reserves that margin inside
`MaxProviderLeaseDuration`. A
sink-creation failure has no consumption to settle and proceeds directly to
bounded release. Only proven clean local cleanup permits exact provider
release; native release settles any remaining claims after removing authority.
A sink-close, worker, result-publication, or acknowledgement failure is
returned and suppresses release so lease expiry can converge safely. A stale
release token or missing lease is an idempotent success.

`Options.OperationTimeout` independently bounds each claim, terminal-result
publication and acknowledgement. Overload publication keeps its existing
two-second ceiling and uses the shorter operation allowance. Zero preserves
the prior behavior by using the resolved `ShutdownTimeout`, including its
default. For example, a provider can keep a short Registry-operation wait while
allowing a longer shutdown for calls it already accepted. Neither setting
extends those calls' original absolute deadlines or limits a session's lifetime.
An operation still stops earlier if its owning lifecycle is canceled; a longer
operation allowance cannot extend the whole shutdown deadline. Existing callers
need no changes, regeneration or wire upgrade to retain their current behavior.

`toolprovider.ServeAndWait` takes the same arguments as `Serve` and runs the
same provider lifecycle, but joins all invocation-owned work before returning:
tool workers, renewal, consumer-group repair, acknowledgements, cancellation
callbacks, and the original sink Close call. Use it when a request or another
local owner must not return while its provider work remains active. `Serve`
retains its existing bounded settlement return and may return while that work
is still finishing.

Joining can outlast `ShutdownTimeout`; it requires dependencies to finish and
does not impose another timeout or interrupt their I/O. The lifecycle's earlier
incomplete-settlement error is preserved. Later local completion never changes
that result into success or triggers a late lease release. A sink implementation
must still join its own internal resources when Close returns; observing the
Close invocation cannot strengthen a sink that leaves internal work running.

Before each handler invocation, `Serve` calls `ClaimToolCall`. The registry
authenticates the exact provider lease and request event, then atomically grants
one immutable dispatch owner or returns `terminal`, `claimed`, or `expired`.
If the transport loses the first response, the generated client retries the
same idempotent request and claim-operation ID. That exact operation returns
`execute` again. A later Pulse redelivery creates a different operation ID and
returns `claimed`, even when the provider, lease, and request event are the
same.
Only `execute` invokes the handler. Terminal and claimed redeliveries are
acknowledged without repeating side effects; a crashed owner is never replaced.
Each claim enters global and exact-lease durable indexes. The absolute execution
deadline, exact provider release, or lease loss atomically commits an `internal`
/ `outcome_unknown` terminal stating that the effect may have occurred. The
terminal is committed before the later call-record retention expiration. The
same operation publishes the canonical stale-registration terminal for an
unclaimed old-generation request. Redis owns liveness.
Handlers still must honor context cancellation and return promptly; otherwise
`Serve` reports worker settlement failure and withholds lease release.

A handler that stops without a terminal can return
`provider.ErrResultUnavailable`. For example, a remote effect may have happened
before its result connection failed. `Serve` recognizes this explicit error
with `errors.Is` immediately after `HandleToolCall`, ends the call's span and
context, and queues the existing Pulse acknowledgement. It publishes no
terminal and keeps serving other calls. Registry already retains the immutable
dispatch claim and will settle it as `outcome_unknown` through its existing
deadline, lease-loss, or provider-release processing. Acknowledgement finishes
request delivery; it does not claim that the tool effect completed or that a
terminal has already been stored.

The three handler outcomes remain distinct:

- A result with nil error follows normal validation and completion. A tool
  without a semantic result may still succeed with a nil result body.
- An ordinary error, including a context error without the marker, keeps the
  existing `execution_failed` behavior.
- `ErrResultUnavailable`, directly or wrapped/joined with a cause, explicitly
  selects no terminal for the whole handler return. As with other non-nil
  errors, the result value is ignored. A same-text error does not opt in.

Only the handler-return boundary recognizes this marker. It has no special
meaning in Claim, Complete, Ack, renewal, Drain, or Release callbacks, which
retain their existing failure and cleanup rules. A handler with a valid
terminal must return it with nil error even if its context has also ended.
Generated service-backed providers keep their existing service-error results.

The handler must stop its own work before returning the marker and must not
later publish output, return another result, or resume execution for that call.
This frees a worker, not the durable claim: early returns can leave more
nonterminal Registry calls than active workers until the unchanged deadlines.
The existing lease-release index read and release timeout still apply; no new
counter, capacity limit, retention rule, or retry is added.

On an independently requested shutdown, other accepted workers still finish
under the existing shared deadline. After workers return and acknowledgements
drain, native ReleaseProvider removes the exact lease and settles any remaining
claims. A clean marker return does not suppress release. A real acknowledgement
or cleanup failure still does. The marker neither starts connection shutdown
nor interrupts blocked transport I/O.

This is an additive Go handler contract with no wire or storage change.
Handlers opting in must use a runtime that implements it; an older runtime
would treat the marker as an ordinary handler error. No regeneration or
compatibility mode is required for this handler contract.

Use RollingUpdate for provider releases. Replicas with the same token overlap
normally. When the schema or admission revision changes, the replacement pod
retries registration while the old admission drains, so the two admissions do
not execute concurrently. Calls that arrive after the old route stops wait
inside `CallTool` until the replacement is healthy; that wait consumes the
call's existing execution deadline and does not create a model-visible retry.
Request publication rechecks the provider in the same Redis operation that
appends the call. If the old provider started draining after the health check,
the unpublished call selects the replacement and tries again within the same
deadline. A published call never moves to another provider.
A registry cannot distinguish a release handoff from another interval with no
healthy provider, so the same bounded wait applies to both rather than guessing
from version or process state.
A crash may extend the wait until the old lease expires. A wire protocol change
requires a coordinated release because registry servers and consumers do not
negotiate envelope versions. No deployment component persists registration
tokens or calls `Unregister` during rollout.
`Unregister` is reserved for
intentional retirement: exact active becomes retired while preserving leases,
same-token retry succeeds, stale token returns `admission_conflict`, and the
same retired token returns permanent `admission_retired` from `Register` or
`AttachProvider`. Declaration cannot reclaim a retired service name.

Do not overlap different admission generations on the same toolset stream.
The registry persists `WireProtocolVersion`, `SchemaFingerprint`, and
`AdmissionRevision` separately.
The registration token is the lowercase SHA-256 digest of
`goa-ai/tool-registry-admission/v2\0`, the uint32 big-endian wire protocol
version, the raw 32-byte schema fingerprint, a uint32 big-endian
admission-revision byte length, and the revision bytes. It is
identity, not a secret, and every API and Pulse boundary requires the canonical
`^[0-9a-f]{64}$` spelling. Tool order and toolset/tool tag order are normalized,
while model payload, registry execution payload, result, and sidecar schema
bytes are hashed exactly. Generated raw schemas must therefore be canonical:
reformatting semantically equivalent schema JSON changes schema and admission
identity.

This version is an exact wire fence, not capability negotiation. There is no
optional fallback or dual decoder. The registry rejects a missing version
(protobuf zero) or a mismatched version at the generated transport boundary and
repeats the check at the first line of CallTool or RetryTool, before catalog
lookup, health checks, result-stream creation, call admission, or Pulse
publication. Register applies the provider version check during startup.
RenewProvider sends no version field: strict current-state validation and the
exact expected token enforce the version admitted at startup. The earlier catalog
layout split did not itself change protocol-10 identity. The current release uses
wire protocol 15; its version participates in token derivation, so regenerated
declarations require current admission rather than reuse of old tokens.
Incoming `run_id`, `session_id`, `turn_id`, `tool_call_id`, and
`parent_tool_call_id` values are bounded to 256
bytes and reject NUL at the generated transport boundary; provider and
incarnation IDs reject NUL as well. An invalid identifier is rejected before
any tool-call publication.
Every accepted planner request receives a runtime execution ID containing all
64 lowercase hexadecimal characters of a SHA-256 digest, without a prefix.
The hash input starts with `goa-ai/runtime-tool-call-id/v2\0`, followed by
length-delimited run ID and turn ID, signed variable-length integers for attempt
and batch index, and length-delimited tool name. Repeating those inputs with the
same algorithm produces the same opaque ID. A provider's own correlation ID
remains separate and unchanged. The [tool-call ID upgrade requirements](#tool-call-id-upgrade)
apply when replacing workers that used the previous prefixed encoding.
The gateway requires `tool_call_id` and derives the global transport
`tool_use_id` as lowercase SHA-256 over the domain
`goa-ai/tool-registry-use/v1\0` plus uint64-length-delimited `run_id` and
`tool_call_id`. Retries of one run/call reuse the ID, while equal model call IDs
in concurrent runs cannot collide. The model/provider `tool_call_id` remains
unchanged in metadata. Direct callers must generate and retain a stable call ID.
Every routed call carries the exact active registration token used for
validation and health admission. `ClaimToolCall` publishes the canonical typed
`stale_registration` result under an unclaimed older call token before the
provider acknowledges it. Preserved draining or retired exact leases may still
complete calls they already claimed. Executors map stale registration to
retryable tool-unavailable. Every provider
success, error, and best-effort output delta echoes the call token. Executors
forward deltas and accept terminal results only for the
exact `(tool_use_id, registration_token)` pair; mismatched late events from a
reused tool-use ID are ignored by each independent replay reader.

`MaxQueuedToolCalls` is the exact waiting bound and provider concurrency/queue
settings reject negative or excessive allocation. When that queue is full, the
provider reports the claimed request to the registry. The registry atomically
publishes a top-level retry-control variant with reason `provider_overloaded`
and a bounded retry-after only while the call remains nonterminal, then the
provider acknowledges the request. Retry control carries no `ToolFailure`; terminal
`ToolError` is the only planner-failure envelope. The executor calls the
distinct RetryTool operation with the original `ToolCallRef.RegistrationToken`.
The registry verifies that token is still active, attaches to the existing
immutable call admission, reads the retained overload event from that call
record without snapshotting Pulse, and atomically republishes at most once for
each overload event across nodes. Reporting overload is itself idempotent for
the exact request event. A missing admission or changed active
token fails before publication; retry never binds to a replacement provider.
The bounded publish operation never blocks provider ping intake. Exhausted or failed
registry/Pulse infrastructure maps to retryable tool-unavailable.
`stale_registration` remains a retryable terminal outcome.

Call publication and result retention have one owner. The registry atomically
stores one record for each global `tool_use_id`. The record contains an
immutable token-independent request digest and an explicit `admitted` or
`rejected` state. Before initial publication, an admitted record's provider
token may move to the current healthy registration because Redis proves no
provider received the call. Publication checks and fixes that token in the same
operation that appends the request. A rejected record preserves the exact typed
pre-publication error, so retries cannot execute while the record is retained.
`CallTool` reads the record before consulting current routing or health, so
rejected calls replay their error and published calls return their original
token and deadlines after retirement, replacement, or temporary loss of
current health. CallTool owns initial admission and publication. RetryTool owns
overload republication and requires the published admission plus its original
still-active token; it cannot create missing admission state. Each initial or
overload request append and its publication marker commit in one Redis
operation. Concurrent attempts and retries
after an ambiguous Redis response therefore resolve to the original request
event instead of appending a duplicate; publication ownership cannot expire
mid-operation. The call record computes a Redis-time absolute execution
deadline from `TOOL_EXECUTION_TIMEOUT` (at most ten minutes) and a later
absolute expiration from configured retention (11 minutes to 24 hours, 15
minutes by default). An invalid `TOOL_EXECUTION_TIMEOUT` duration fails registry
startup instead of selecting the default. `CallToolResult.execution_deadline` and
`ToolCallMessage.execution_deadline_unix_ms` carry the execution deadline;
`result_stream_expires_at` and `result_stream_expires_at_unix_ms` carry
retention. Call admission and every bounded `result:<toolUseID>` handle share
the retention expiration. Pulse
retains at most `ResultStreamMaxLen` events, while the call record stores the
full canonical terminal and restores its delivery event after trimming.
Providers submit
terminal results, overload notices, and output deltas through typed registry
operations. Each operation verifies the exact token/incarnation lease and the
specific request-stream event claim. A preserved retired or draining exact
lease may settle already-claimed work it owns.
`CompleteToolCall` returns a required `accepted` boolean after the registry's
atomic terminal decision. It returns true when the exact submitted provider
result is retained, including an identical repeat after a lost response. It
returns false when the execution deadline committed `outcome_unknown` instead,
whether settlement happened earlier or during this completion attempt.
False is a successful settlement response, not acceptance of the submitted
bytes or permission to execute again. Exact lease and dispatch identity checks
still apply to repeats; different provider terminal bytes still conflict with
an already accepted provider terminal. Later overload notices and deltas become
no-ops. Output fragments are
bounded by `MaxToolOutputDeltaBytes` and
`MaxToolOutputDeltaCount` per call. Provider handler context, output, and
completion are bounded by the execution deadline. If a claimed call has no
terminal then, the registry atomically commits `outcome_unknown` while the
authoritative call record is still retained. Exact terminal repeats return the
original event while replay restores a missing event from the call record.
Executors subscribe with
independent oldest-first Pulse Readers; sequential and concurrent waiters each
replay immutable history and create no consumer-group, acknowledgement, pending,
or keepalive metadata. Registry retry decisions use call-record overload state
and never snapshot Pulse history. The executor validates timestamp structure
without applying its local clock. Overload retries and output-delta delivery
stop at the returned execution deadline; once it has passed, a retained
overload notice or delta is history and is skipped. Reading the result gets one
`ResultStreamTransportBudget` past the later of the read start and the
execution deadline, capped by retention and the caller's context, so an exact
replay after the deadline returns the stored terminal without another call.
Local time decides only when this executor gives up on admission, stops
retrying and delivering deltas, and stops reading; registry time owns
execution and settlement. A read that ends
without a terminal, for example for an admitted call no provider claimed,
finishes with `outcome_unknown`. After admission, caller cancellation returns
the caller's context error rather than a tool outcome; cancellation while
admission is still in flight keeps the conservative `outcome_unknown`, because
that admission may have committed. Ambiguous
admission, retry, or result-stream setup failures finish with
`outcome_unknown` guidance and never authorize a replacement call. The minimum
retention leaves a one-minute transport margin. Readers close but never destroy
the stream. Publication preserves rather than extends the absolute deadline, so
the terminal call record cannot expire before its retained result and a reused
tool-use ID cannot republish while either exists. Completed, abandoned,
duplicate, and recreated state expires without a separate cleanup protocol.

Provider callbacks return `(accepted bool, err error)` and must pass through
`CompleteToolCallResult.Accepted`; a nil error alone does not establish that the
provider's result was retained. `Serve` acknowledges the delivery and continues
serving after either successful disposition. It records
`toolregistry.tool_result_published` for accepted provider results and
`toolregistry.tool_call_settled` with `toolregistry.settlement_cause` set to
`execution_deadline` for deadline settlement. Completion errors keep their
existing failure and cleanup behavior.

When adopting this contract, regenerate registry clients and update completion
wrappers and callbacks together. The generated method now returns
`(*CompleteToolCallResult, error)` instead of only `error`; the response has a
required `accepted` field. This changes the generated Go and gRPC response
contracts. Providers must connect to a registry implementing that response
before relying on it. For an installation already using registry wire
protocol 14 or 15, adopting this completion response leaves call records, provider
request messages, and terminal events unchanged. An installation upgrading from
an earlier protocol must first drain accepted calls and old providers under the
[executable ownership and upgrade instructions](#executable-ownership-and-upgrade).
The completion response itself needs no storage migration or compatibility mode.

Every retained call hash has an explicit `prepared` or `rejected` decision.
A prepared record retains the validated request before publication and keeps its
provider assignment fixed after publication. A rejected record retains the
error that prevented execution.
Missing and unknown decisions are protocol errors; reads reject them without
mutating the record.

Toolsets with no routable leases have no health identity, so the scheduler emits
no pings and an idle request stream cannot grow. Active request streams trim
only below the minimum safe consumer-group watermark:
the earliest pending ID for a group with PEL entries, otherwise that group's
last-delivered ID. It never uses length trimming, because acknowledged later
traffic cannot make an older pending call disposable.
Malformed exact terminal events fail immediately as
protocol errors instead of being skipped until timeout. Providers stamp the
call identity and validate the strict success/error/retry union before publishing
or acknowledging a handler result.

Recovery preserves existing authority. Temporary registry/Redis connection
failures can retry within the provider's current lease cutoff. Registry restart
with durable catalog data intact, loss of stream/group state, and loss of ping
leases remain recoverable. Pulse repairs the original stream lifecycle and
consumer group after accidental Redis state loss; `Serve` also periodically
ensures the group exists, and the registry scheduler reacquires ping leases.
Lightweight renewal extends the retained lease without resending definitions.

Intentional Pulse `Stream.Destroy` permanently invalidates that generation and
stops its existing sinks. It is not an accidental-loss simulation or a live
repair operation. Consumer-group repair cannot reopen a destroyed generation.
Recovery of accidental loss restores future delivery; it does not reconstruct
messages erased from Redis.

Loss of the authoritative registration or exact lease ends the active provider
with `provider_lease_lost`. Neither a cached definition nor a matching token
proves whether that incarnation was draining. Serve therefore does not Register
again. Missing or corrupt paired definitions are reported as storage failures,
not reconstructed. Destruction of a former replicated map is catalog data loss,
not a supported lease-rebuilding path.

After destructive catalog or retirement-history loss, stop automatic provider
restarts and new admissions while restoring verified data or deliberately
initializing fresh state. Complete erasure can look like a new installation;
it does not preserve lost claims, terminal results, draining decisions, or
retired tokens. Restoration cannot claim continuity for evidence that was not
recovered. Never use deletion as the [protocol-10 storage
upgrade](#registry-storage-upgrade).

Catalog leases, token fencing, flat shared streams, and incompatible-admission
non-overlap are permanent runtime contracts. Catalog and queued records must
match the current wire protocol; unknown records are rejected.

### Registry-Routed Execution (Agent/Consumer Side)

On the consumer side (an agent calling registry-routed toolsets), the runtime needs a `ToolCallExecutor` that:

- calls the registry gateway to publish the tool request and get `(tool_use_id, registration_token, execution_deadline, result_stream_expires_at)`, then
- subscribes to the retained per-call result stream and reads it for one `ResultStreamTransportBudget` past the later of the read start and the execution deadline, capped by retention, before decoding the result using the compiled tool specs/codecs.

Goa-AI provides a reusable executor implementation in `runtime/toolregistry/executor` that implements `runtime.ToolCallExecutor`:

```go
import (
    toolregexec "goa.design/goa-ai/runtime/toolregistry/executor"
)

exec, err := toolregexec.New(registryClient, pulseClient, "myservice.helpers", specs)
if err != nil {
    return err
}

// Use exec.Execute as the executor for registry-backed toolsets.
```

`executor.Client` uses the generated `CallTool` and `RetryTool` payloads and
results. Pass `*genregistry.Client` directly, or forward these exact typed
methods through an application client. The executor owns request metadata,
including labels, operation sequence and the saved continuation. It also checks
the registry's independent execution deadline and result-stream expiration.
Applications do not copy runtime metadata or parse these timestamps.

For this breaking upgrade, replace handwritten domain-shaped admission methods
with the generated signatures. Registry-directed overload recovery retains the
original arguments, metadata, registration token and deadlines; changing any
admitted identity is rejected.

The registry wire protocol and deterministic stream IDs are defined in `runtime/toolregistry`:

- Toolset request stream: `toolset:<toolsetID>:requests`
- Per-call result stream: `result:<toolUseID>`

### Registry result envelope decoding

Use `toolregistry.DecodeToolResultMessage(data)` to decode one non-null JSON
object into the existing `ToolResultMessage`. The Registry native completion
method, retained call-record reader, and executor result-event reader all use
this implementation. No generated envelope decoder or additional wire type is
involved. Ordinary `json.Marshal` remains the encoder.

The decoder rejects malformed input, nonobject or null roots, additional JSON
documents, and unknown fields in fixed records. Those records include the
message, bounds, server-data items, error/failure/cause records, recovery and
field-issue records, and Retry control. Every error returns a zero message;
callers must not use a partial result. The existing `agent.Bounds` representation
still marshals names such as `Returned`, `Truncated`, and `NextCursor`.

This uses standard `encoding/json` semantics. Duplicate fields are processed in
order, replacing or merging earlier values according to their Go type; field
matching accepts case-insensitive matches. Invalid UTF-8 and invalid UTF-16
surrogates in decoded strings are replaced with the Unicode replacement
character. This is not a promise to reject duplicate names, case variants, or
invalid Unicode. No additional parser policy is introduced.

`result_json` and each server-data item's `data` remain `json.RawMessage`, so
numbers such as 9007199254740993 are not converted to floating-point values and
dynamic object fields are not discarded. Recovery `prior_input` and
`example_json` retain their existing `rawjson.Message` behavior: non-null JSON
is copied, surrounding whitespace is trimmed, and null means absence. The
decoder does not rewrite the input buffer. Registry completion stores the
original submitted envelope bytes, and retained-record validation checks their
existing digest before replaying those same bytes.

Decoding does not validate token or call identity, select a success/error/retry
variant, or validate a selected tool's result, server data, or bounds. Apply the
existing owners in the caller's established order:

- Native `CompleteToolCall` validates the message, rejects Retry, requires exact
  embedded/request identity, and submits the original bytes to Registry. Its
  accepted/deadline-settled boolean keeps the same meaning.
- Retained call records validate the message, exact identity, terminal cause,
  and original-byte integrity digest.
- The executor validates token form, filters foreign call identities, then
  validates the message and handles Registry Retry. Terminal values continue
  through the selected tool codecs and existing malformed-result behavior.

A successful message with no semantic result remains representable. A public
no-result `ToolSpec` has an empty result codec; it is not an arbitrary-JSON
codec. The runtime's complete result contract owns missing/no-result and typed
nil checks plus tool-specific bounds rules. After establishing the successful
envelope and exact identity, use `runtime.ValidateSuccessfulToolResult(spec,
result, bounds)` to apply those existing checks before forwarding a successful
result. It invokes the selected Result.Codec itself; callers do not need to
perform a second semantic decode. Server data still uses
`toolserverdata.Apply(spec.CanonicalizeServerData, ...)` separately. Envelope
decoding alone does not provide full tool acceptance. Neither operation broadens
standalone original codec support to `Any` or custom Go types.

Retry remains the nonterminal Registry overload instruction. Failure recovery
keeps its existing `correct_call`, `replan`, and `finish` actions; there is no
`noRetry` field. The decoder does not remap failure codes or recovery actions.

Unknown fixed members were previously ignored by these three readers. They
now fail decoding, including on retained messages and before an executor can
filter a foreign identity. Before release, verify independently deployed
providers and retained messages against this tightened contract. Source tests
are not evidence about deployed writers or retained production data. The wire
version, storage shape, provider behavior, and defaults do not change, and no
fallback or compatibility mode is added.

### Successful tool result validation

`runtime.ValidateSuccessfulToolResult(spec, result, bounds)` validates the raw
semantic JSON and bounds for one successful result against that call's selected
`tools.ToolSpec`. It returns the existing validation error or nil. Use it only
after the caller has checked the envelope, exact call identity, and successful
variant. Failure, Retry, and server-data validation remain separate concerns.

The function delegates to the existing private runtime result decoder, then
the existing bounds validator. It adds no JSON parser or schema traversal:

- A tool without a result codec requires no result bytes. Literal JSON null,
  whitespace, and other nonempty values are rejected for that tool.
- A tool with a result codec requires bytes accepted by that codec. A nil
  decoded value, including a typed nil pointer, is rejected.
- Unbounded tools cannot carry bounds. Successful bounded tools require them.
  A present next cursor must be nonempty, requires configured paging, and
  requires truncation. A truncated result needs a cursor or refinement hint.

These are the current runtime rules, not additional schema or numeric limits.
The function does not infer totals, repair bounds, encode JSON, or publish a
terminal. A nil return establishes successful-result validity only; identity,
server-data validation, and the owner's completion acknowledgement are still
required by their existing contracts.

The tool name in errors comes from spec.Name. The existing private bounds
validator has no call ID at this public boundary; adapters add their already
accepted call identity when reporting an error. Existing runtime callers keep
their original private validation paths and call-aware diagnostics.

This additive function requires no regeneration, migration, wire version or
default change. Native Registry completion and existing local providers keep
their current behavior. Provider connection lifetime, acknowledgement/replay,
and transport shutdown are separate contracts.

### Dynamic registry consumption

Connect the clustered registry's generated service client and Pulse client with
`rt.RegisterRegistry(name, registryClient, pulseClient)` before sealing the
runtime. Generated named registry references and `Use(registry)`
declarations emit direct source reads and permission checks. The named form is
written as `Use(ToolsetReference)`, where the reference was declared with
`Toolset(FromRegistry(...))`.

Each planning activity that can start new work resolves its own catalog. Calls
save only their selected contracts and fixed pagination partners with the
existing registration token. Execution and overload retry require that token;
confirmation and checkpoint restoration use the saved definitions without
reading the current catalog. Current agent consumption and run policy still
constrain new work. Runtime registration of static tools remains immutable.

Applications with owner-selected catalogs use `IncludeRegistered` with the exact
`CatalogSource` and resolved registration. This gives equal operation names from
different owners distinct derived names while preserving the original provider
operation. `IncludeResolved` retains original names for direct imports.
`ForEachRegisteredSource` supplies copies for generated source input bindings;
those bindings require the same owner, resource and exact target.

Saved bindings now encode the generated `RegistrySelection` union, distinguishing
direct registrations from registered resources with required source identity.
Convert old protobuf `ResolveToolsetResponse` binding bytes before starting the
new runtime, and verify replay and fresh-turn recovery against preserved state.
The [consumer binding upgrade](tool_search.md#generation-and-upgrades) describes
conversion and rollback requirements separately from registry storage changes.

`Deferred()` independently chooses native model tool search for either static
or registry tools. Planners continue to pass
`input.Agent.AdvertisedToolDefinitions()` to model requests. Search calls and
provider-specific replay stay inside the adapter; ordinary tool calls keep the
existing execution loop. Preserve message metadata when storing or copying
history.

The complete contract, provider support, failure behavior, and upgrade steps
are in [Tool search and dynamic registries](tool_search.md).

The lower-level `runtime/registry` HTTP catalog and synchronization helpers
remain available for separate catalog integrations. They do not update an
agent's static registration or substitute for the clustered execution client.

**Inline tools** — Custom executor implementation:

```go
reg := runtime.ToolsetRegistration{
    Name: "myservice.helpers",
    Execute: func(ctx context.Context, call *runtime.ToolCall) (*runtime.ToolExecutionResult, error) {
        // Decode call.Payload and use it for execution. Return structured field
        // issues for correctable validation failures; the workflow supplies the
        // rejected model input and generated example.
    },
    Specs: []tools.ToolSpec{...},
}
rt.RegisterToolset(reg)
```

**Agent-as-tool** — Nested agent execution:

```go
reg := runtime.NewAgentToolsetRegistration(runtime.AgentToolConfig{
    Definition: nestedagent.Definition(),
    // Optional per-tool prompts/templates
})
```

### ToolCallMeta

Generated injection functions and executors use `tools.ToolCallMeta` from
`goa.design/goa-ai/runtime/agent/tools`. This package does not import the agent
engine or model adapters. `runtime.ToolCallMeta` remains an alias, so existing
local executors can pass their metadata to regenerated injection functions.
Upgrade Goa-AI and regenerate to remove the engine import from existing
`provider.go` and `inject.go` files. Fields, JSON encoding, validation, and
registry messages do not change.

Executors receive explicit per-call metadata:

```go
type ToolCallMeta struct {
    TextOnly         bool    // Whether this call must avoid UI interaction
    RunID            string  // Workflow execution identifier
    SessionID        string  // Logical session grouping
    TurnID           string  // Conversational turn identifier
    ToolCallID       string  // Unique tool invocation ID
    ParentToolCallID string  // Parent tool call (for agent-as-tool)
    Labels            map[string]string // Run labels plus runtime-authored values for this call
}
```

`Labels` exposes server-authored context to custom executors without placing
those values in the model payload. Terminal finalization calls include the
exact reason under `runtime.FinalizationReasonLabel`; ordinary calls do not.
Mutating this map does not change the workflow's saved labels or another tool
call.

### Injected Fields (`Inject()`)

`Inject(names...)` in a `Tool` block marks payload fields as server-populated:
hidden from the model (excluded from the JSON schema and the model-facing
required list) and filled in by generated code before the tool executes.
Injection is **compiled at generation time**, not interpreted at runtime --
there is no reflection, no spec-walking, and no generic map plumbing beyond
the labels map itself.

**Design → codegen → runtime flow:**

1. Design time: `Inject("session_id")` / `Inject("household_id")` records the
   field name(s) on the tool. DSL `Validate` resolves each name against the
   tool's effective payload (the explicit `Args()` when given, otherwise the
   bound method's payload) and rejects the design if the field is missing,
   optional, or non-`String`. Named Goa `String` types are valid. A field that
   uses `struct:field:type` to replace its generated Go type is rejected because
   injection supplies a string and the replacement type defines no general
   string conversion contract.
2. Codegen time: each name is classified against the fixed
   `tools.ToolCallMeta` field set (`sessionId`/`session_id` -> `SessionID`,
   `runId`/`run_id` -> `RunID`, `turnId`/`turn_id` -> `TurnID`,
   `toolCallId`/`tool_call_id` -> `ToolCallID`,
   `parentToolCallId`/`parent_tool_call_id` -> `ParentToolCallID`). A match is
   **meta-backed**; anything else is **label-backed**, using the design name
   verbatim as the label key. `codegen/agent/prepare.go`'s `flattenAndHide`
   removes the field from the model-facing schema and required list. The public
   generated tool input keeps the required field, and injection fills it after
   the model-visible JSON is decoded. Each toolset's `inject.go` (beside its
   `codecs.go`/`specs.go`) gets
   one generated `Inject<Tool>(p *<Tool>Payload, meta tools.ToolCallMeta,
   labels map[string]string) error` function per injecting tool: meta-backed
   fields read from `meta`; label-backed fields look the key up in `labels`.
   Both sources run the field's declared Goa validation before assignment and
   return a precise error naming the tool and field when a value is invalid.
   Missing labels name the required key. The toolset's
   `RequiredLabels` (sorted, deduplicated label keys) is generated onto its
   specs package and included in the agent's immutable `AgentDefinition`.
3. Runtime time: both execution topologies call the **same** generated
   `Inject<Tool>` function between decode and execute, so population never
   diverges by where a tool runs:
   - Local (in-process) execution: the generated service executor calls
     `Inject<Tool>` immediately after decoding the tool payload, before any
     `WithPayloadMapper` customization or method-payload conversion, using
     the run's `ToolCallMeta` and runtime-owned `ToolCall.Labels`.
   - Registry-served (bound) tools: the generated provider (`provider.go`)
     calls the same `Inject<Tool>` function with the call metadata and its run
     labels.
   - Custom (hand-written) `ToolCallExecutor`s -- for tools with no `BindTo`,
     registered directly with the runtime -- have no generated call site.
     **Use the toolset's generated `Decode<Tool>(payload []byte, meta
     tools.ToolCallMeta, labels map[string]string) (*<Tool>Payload, error)`
     function to decode these tools' payloads**, not the raw
   `<Tool>PayloadCodec.FromJSON` followed by a manual `Inject<Tool>` call.
     `Decode<Tool>` composes both in one call; decoding with the codec alone
     silently leaves injected fields at their Go zero value, because their
     wire tag is `json:"-"` and there is no "missing key" signal. `payload`
     accepts a `runtime.ToolCall.Payload` (`rawjson.Message`) directly.
4. Run start: the generated `AgentDefinition` carries the complete, deduplicated
   required-label list to both callers and workers. `Start` and `StartOneShot`
   validate `WithLabels(...)` before scheduling planner or tool work and report
   every missing key in one error. Remote callers therefore enforce the same
   contract without registering the worker locally. Continuation preparation
   checks the restored labels against the same definition.

**`WithLabels` contract:**

```go
out, err := client.Run(ctx, sessionID, messages,
    runtime.WithRunID(runID),
    runtime.WithLabels(map[string]string{"household_id": "house-42"}),
)
```

`WithLabels` merges into `RunInput.Labels`, which the runtime copies into `ToolCall.Labels`
unchanged across both engines (inmem and Temporal) down to every tool
execution in the run. The same labels come back out at the end of the run:
the terminal `RunCompletedEvent.Labels` and `run.Snapshot.Labels` carry the
start labels so completion hooks and `GetRunSnapshot` readers can recover the
run identity without out-of-band tracking. Labels are plain strings; **only `String` fields may be
injected** -- there is no generated conversion to numeric, boolean, or
structured types. A design that needs a non-string injected value must model
it as a `String` (with `Pattern`/`Format` validation as needed) and convert
in service code.

`goa-ai.finalization_reason` is the exception to unchanged tool-call labels.
The runtime removes caller, policy, planner, and model values for this reserved
key. It writes the exact termination reason only when executing a terminal
finalization tool call.

**Example (label-backed):**

```go
Tool("lookup_household", "Lookup scoped to a household", func() {
    Args(func() {
        Attribute("household_id", String, "Household to scope the search to.", func() {
            Pattern("^[a-z0-9-]+$")
        })
        Attribute("query", String, "Search query.")
        Required("household_id", "query")
    })
    // household_id is not a ToolCallMeta field, so it is label-backed:
    // the run must supply it via WithLabels("household_id", "...").
    Inject("household_id")
})
```

See `codegen/agent/tests/testscenarios/inject_examples.go` (`InjectLabelExample`,
`InjectBoundMetaExample`, `InjectMultiToolsetLabelsExample`,
`InjectMixedBoundUnboundExample`) for complete, generation-tested design
shapes exercising both meta-backed and label-backed injection, RequiredLabels
aggregation across toolsets, and the mixed bound/unbound-tool case.

### Optional server-data (reserved `"server_data"` payload field)

Tools can optionally produce **observer-facing server-data** (often projected into UI artifacts) that is never sent to model providers.
The runtime supports a per-call optional server-data toggle via a reserved top-level tool payload field:

- `{"server_data":"auto"}` — use the tool default
- `{"server_data":"on"}` — enable optional server-data (when the tool declares it)
- `{"server_data":"off"}` — disable optional server-data for this call

The runtime strips the reserved `"server_data"` field from the execution payload before decoding, and records the
normalized value on the tool call metadata (`ServerDataMode`). Tool payload schemas must not define a top-level
property named `"server_data"`.

### Bounded Results

Tools that return partial views of larger datasets should use the `BoundedResult`
DSL helper. This enforces a canonical bounded-result contract:
bounded tools declare their contract in `tools.ToolSpec.Bounds`, successful
executions must populate `planner.ToolResult.Bounds`, and the runtime projects
the canonical bounds fields (`returned`, `total`, `truncated`,
`refinement_hint`, and optional `next_cursor`) into the emitted result JSON and
hook/stream payloads.

`tools.ToolSpec.Bounds` stores model-facing JSON field names. DSL declarations
may refer to lower-camel Goa attributes such as `nextCursor`, but generated
schemas, runtime projection, and retry guidance use the JSON name
`next_cursor`.

The runtime enforces one strict contract across all result ingress paths
(regular execution and externally provided await results):

- unbounded tools must not return bounds metadata,
- error tool results must not return bounds metadata,
- successful bounded results must include bounds metadata,
- when `truncated=true`, bounds must include either `next_cursor` or
  `refinement_hint`.

Historical paging restoration uses only successful saved calls. Failed calls
remain in the exact saved transcript, but cannot provide another page and are
not restored as current execution outputs. This applies to literal history and
exact saved-result references. Current outputs and suspended executable state
retain the full result contract above; successful historical calls still require
valid ownership, call/result identities, and byte counts. Absent historical
bounds supply no next page and retire an earlier live cursor in the same chain.
Present bounds must satisfy the paging contract above. The runtime preserves
the saved result bytes and chronological order without inventing bounds.
Registered calls use their saved declarations for this validation, including
completed pages that close earlier cursors. A call to a compiled tool saved
without its declaration uses the current generated declaration when the saved
fingerprint still matches. When it no longer matches, only its result metadata is
validated, it still closes completed chains, and it supplies no next-page action. Static historical calls have no
retained declaration: their explicit source-call IDs and result metadata close
completed chains before today's input codecs are consulted. Renaming or removing
a page tool does not erase its recorded completion. After reconstructing each full chain,
the runtime checks whether its unfinished query can still execute: both static
tools must match their current full declarations and routes, and the current
agent must still allow the registered toolset. An unavailable or incompatible
pair, or static historical arguments that no longer fit the current input
contract, supplies no next-page action but does not block a new turn. Dynamically
consumed toolsets retain their saved registration and current consumption checks.
Malformed saved declarations, bounds, or call/result relationships remain errors.

When `tools.ToolSpec.Bounds.Paging` names a dedicated continuation, the runtime
advances compatible zero-item results with a non-empty next cursor before
invoking the planner. The continuation is fully determined until the chain
returns evidence or exhausts. For a result containing one or more items, the
runtime advertises a temporary action that uses the generated empty-object
continuation schema and describes the original model-visible query. Before
execution, the runtime maps the selected action to the canonical continuation
tool, binds that query's source tool-call identity and opaque cursor, and
retains any required canonical query fields. The model-authored action name and
empty payload remain separate for transcript replay. A planner batch may
advance several independent actions, but may call each action at most once. A
continuation result that repeats its input cursor is rejected because it cannot
make progress.

Generated tool specifications keep two input schemas. `Payload.Schema` is the
closed input the model may write. `ExecutionPayloadSchema` is the closed payload
sent through the registry after the runtime restores continuation fields. It
still omits fields declared with `Inject`, because the provider adds those only
after receiving the call. Provider registration sends both schemas, the
registry includes both in admission identity, and `CallTool` validates the
restored payload only against the execution schema. Neither schema is derived
or repaired at runtime. For a dedicated continuation, the first tool's
execution schema rejects a cursor and the continuation tool's execution schema
requires the restored cursor.

```go
type Bounds struct {
    Returned       int     // Items in this response
    Total          *int    // Total items available (when known)
    Truncated      bool    // True if limits were applied
    RefinementHint string  // Guidance for narrowing queries
}
```

The runtime surfaces bounds via `ToolResult.Bounds`, encoded `tool_result` JSON,
result-hint templates under `.Bounds`, hook events, and stream events. Services
own truncation logic; the runtime propagates their bounds and advances only
zero-item dedicated continuations whose next action is mechanically known.

For a dedicated continuation, `Bounds.NextCursor` remains runtime-owned and is
not projected into the model-visible result. The runtime exposes a distinct
empty-input action per live chain after that chain returns at least one item and
includes the original model-visible query in that action's description. It
binds the selected chain's exact cursor and, when configured, the originating
query payload before execution. The durable scheduled-call record carries the
source tool-call identity, so completing or advancing one chain does not
consume another chain even when their cursor bytes are equal.

For a self-paging tool declared with `Cursor`, `Bounds.NextCursor` is projected
into the configured result field and the model supplies it in the next call.
Use that contract only when repeating the query arguments and opaque cursor is
part of the public tool interaction rather than mechanical continuation state.

Transcript-facing tool results use a stricter provider contract than execution
boundaries:

- canonical raw bytes live in `ToolOutput.Result`, `ToolResultReceivedEvent.ResultJSON`,
  and durable memory-event `result_json`,
- `model.ToolResultPart.Content` carries semantic provider-facing content only:
  decoded JSON-compatible values on success or plain error text with `IsError=true`,
- oversized single successful transcript content (`> 64 KiB`) projects to an explicit omission object:
  `{"omitted":true,"reason":"size_limit","preview":"...","bounds":{...}}`,
- when a parallel batch of successful tool results (`<= 64 KiB` each) causes a single `RunLogMessagesAppended` transcript delta to exceed the 1,000,000-byte durable run-log record allowance, the runtime deterministically compacts the largest successful `model.ToolResultPart.Content` payloads in a cloned copy of the delta until the record fits. Each compacted result preserves its `ToolUseID`, `IsError`, and `Blocks`, keeps `bounds`, `preview`, top-level scalar summary/count/status fields, and leading collection items (with `retained_items` truncation counts) within its fair byte share, sets `{"compacted":true,"reason":"turn_input_budget","original_bytes":...}`, suppresses next-page `NextCursor` / `ContinueTool` reminders across every result compacted during convergence in favor of current-page compaction guidance, and excludes generated `continue_<hash>` continuation actions whose latest page was compacted so the model recovers omitted items only by re-querying.

Both single-result omission and batch/turn compaction change only the bounded content sent to the model. The
runtime store (`ToolResultReceivedEvent.ResultJSON`), continuation checkpoint, child result, final result, and stream
event retain the complete successful JSON. Planner resume activities carry
exact run-record identifiers and load the stored JSON instead of copying large
results through workflow history.

For method-backed `BindTo` tools, the bound service method result still needs to
carry the canonical bounded fields so the generated executor can build
`planner.ToolResult.Bounds` before runtime projection. Explicit tool-facing
`Return(...)` shapes must not duplicate those canonical fields. Within the bound
method result, `returned` and `truncated` are required. `total` may also be
required when the service always computes exact cardinality; otherwise it is
optional. `refinement_hint` and `next_cursor` remain optional and are omitted
from emitted JSON whenever runtime bounds omit them. `BoundedResult(...)` still
owns the tool-facing contract exposed to models.

Code generation marks exact-total tools in `tools.BoundsSpec`, requires `total`
in their model-visible result schema, and rejects a successful runtime result
whose bounds omit it.

When a service boundary must assemble canonical result JSON outside
`ExecuteToolActivity` itself, use `runtime.EncodeCanonicalToolResult(...)`
instead of calling the generated result codec and bounded-result projection
helpers separately.

---

## Independent Registered Operations

`StartToolOperation` and `StartOneShotToolOperation` submit a generated
`RegisteredInvocation` together with its exact `ResolvedToolset`. The invocation
retains the root run identity, selected target and original arguments.
The resolved toolset supplies the executable schema and provider route; the
runtime checks that they match the selected target. After the memo argument, these
methods accept `WithTextOnly` and `WithRootExecutionTarget`; other run options
fail before submission. `WithTextOnly(true)` selects the generated text-only
argument contract and prohibits UI output or host-input requests.
`WithRootExecutionTarget` binds the root to one worker build, as described for
[direct Agent operations](#direct-agent-operations). Service calls retain the
text-only restriction in their saved request and provider metadata. Native calls
preserve it through provider preparation, children and continuation.

The host checks the caller's access before submitting work. The engine owns the
request before a provider starts. Native Agent operations use their
generated provider workflow and queue.
Service operations use `WithToolWorkflowQueue` and a worker that calls
`RegisterToolWorkflow`; they require no Agent, planner, model, or conversation.
Submit-only processes do not register the provider locally. Configure the same
Registry name and generated client used by the retained binding.

Service runs publish an empty literal seed with their service subject. The seed
records execution ownership without creating model messages. Native roots retain
`RegisteredInvocation` through the existing run context and private checkpoint;
direct host-authorized Agent operations retain `Operation` instead. These fields
cannot describe the same invocation simultaneously.

A service accepting an input answer must first save the predecessor, new run ID,
and typed answer as an immutable dispatch obligation. Its durable worker calls
`StartToolContinuation` and `EnsureToolContinuationCompletion` for direct Agent
operations as well as registered native and service operations, with or without
a Session. Both methods require a final `memo map[string]any` argument for
metadata attached to that successor workflow. The caller chooses it for each
new workflow; predecessor Memo is not inherited. For example:

```go
memo := map[string]any{"operation": "record-selection", "step": "answer"}
_, err := rt.StartToolContinuation(ctx, predecessorID, successorID, answer, memo)
if err != nil {
    return err
}
// The durable worker later uses the same answer and Memo for completion.
return rt.EnsureToolContinuationCompletion(ctx, predecessorID, successorID, answer, memo)
```

Those methods encode Memo with the same encoder as initial workflow starts and
publish it with the exact successor request before engine submission. Recovery
reads that request before reading saved suspension again, rejects a changed
answer or Memo with `storage.ErrSeedConflict`, and derives authority and routing
from saved data. Passing `nil` means empty Memo. Published requests with empty
Memo remain unchanged and must be retried with empty Memo; recovery never adds
metadata or rewrites an accepted request.

When upgrading source code, add this final argument to both Runtime methods.
Use the same Memo for submission and completion; pass `nil` where workflow
metadata is not needed. This Go API change does not alter stored recipe formats
or require regeneration.

Retry identity uses the same encoded request digest as engine submission, so
equivalent empty content lists do not cause false conflicts.
They are worker submission and completion methods, not a client retry protocol.
The existing cancellation job likewise owns cleanup of suspended service work.

Service workflow completion stores the selected operation's structured result,
including failure details and returned content, before the engine reports
completion. When the selected registered operation ends in `outcome_unknown`,
the stored run failure says so rather than inviting a blind retry: its code is
`outcome_unknown`, it is not retryable, its message asks the caller to check
whether the request took effect before trying again, and its debug message
points to the saved operation result, which keeps the full cause. Applications
can override `hooks.PublicErrorOutcomeUnknown` like the other public error
messages. Every other selected failure keeps the shared classification, and so
does a completion that a repair (`EnsureRunCompletion` or an
`Ensure*OperationCompletion` method) rebuilds after the workflow closed without
its own terminal record: a repair reads only the engine's final error, and no
saved operation result exists for a pointer to name.

A preparation stop before the initial Run saves the original
invocation and the owner's exact cancellation reason without calling a provider.
For an already saved continuation, preparation may still publish its immutable
request after a stop. The worker submits that request to the engine, and the
first Run start records cancellation before any provider call. Recovery reuses
the published request and rejects a different answer.

`SeedDeclaration.PredecessorRunID` records lifecycle succession separately from
model history. A service successor uses an empty literal seed and its exact
predecessor; an Agent continuation must match `SourceRunID`. A new conversational
turn may read earlier model history while leaving `PredecessorRunID` empty.
Stores must atomically require the same subject, session, original invocation,
a suspended predecessor, and no previous successor. Service one-shot successors
preserve the absence of a Session.

Custom stores and all seed producers must migrate together. Persisted Agent
continuation seeds require the exact predecessor copied from their existing
continuation source. Other existing seed kinds retain an empty predecessor.
Do not infer missing lifecycle identity from labels or timestamps. Service
continuation seeds are a new format; they cannot be executed by older workers.

### Validate a Registered Start Before Saving It

A host that saves an obligation to start a registered operation can check the
start first. Call `ValidateToolOperation` for a Session request or
`ValidateOneShotToolOperation` for a request without a Session. Pass the Registry
name, resolved toolset, invocation, labels, Memo, and run options that submission
will use. Validation builds the request with the same constructor as
`StartToolOperation` and encodes it with the engine's request encoder. It makes
no provider call, engine start, or storage write.

```go
err := rt.ValidateToolOperation(sessionID, "catalog", resolved, invocation, labels, memo)
var tooLarge *engine.PayloadSizeError
if errors.As(err, &tooLarge) {
    return fmt.Errorf("request exceeds the %d-byte limit: %w", tooLarge.Limit, err)
}
if err != nil {
    return err
}
// Save the accepted request, then submit it with the same arguments.
```

Validation also rejects records that the workflow would fail to save after the
engine accepted the start. Each limit is inclusive and applies to one record, and
every size rejection wraps `*engine.PayloadSizeError`:

| Record | Limit |
| --- | --- |
| Encoded workflow start: input, route, worker target, Memo, and engine metadata | 1,048,576 bytes |
| Each run-started and tool-call-scheduled run-log record | 1,000,000 bytes |
| Each storage command that saves one of those records | 1,048,576 bytes |
| For a tool with a declared confirmation, the suspended output and the storage command that saves it | 1,048,576 bytes |

### Service Start Records

A registered service start saves the execution contract of its selected tool in
`api.RunInput.ServiceContract`. The record holds the tool title, the argument
schema that the request uses, the result schema, result bounds, confirmation,
required labels, and server data schemas. A start that passes `WithTextOnly(true)`
saves the generated text-only argument schema. The record omits descriptions,
the toolset's other tools, and model-facing metadata, so a large catalog does
not enlarge each start. The provider registration token, toolset, and tool name
come from the invocation's service target.

The service worker compiles the argument, result, and server data codecs from
the saved record with the same functions it uses for complete declarations. It
reads the record under the text-only policy saved in the same start request and
rejects a text-only record that requires confirmation. A tool that declares a
confirmation must also declare a result schema, because the runtime encodes a
denial as that tool's result. Registration and toolset resolution reject a tool
that declares a confirmation without a result schema.

The tool-call scheduled record and the `ToolStart` stream event use the saved
title as the display hint and carry no Registry binding. Service checkpoints do
not repeat the arguments that the start request already holds. Runtime
confirmation callbacks registered with `WithToolConfirmation` receive a
`ToolCall` whose `Registry` is nil; read the Registry and tool names from
`call.Subject`.

Service workers also read start requests and checkpoints written by earlier
versions, which carry the complete Registry binding. A run started that way keeps
its original activity input, checkpoint, and scheduled record shapes, so earlier
and upgraded workers can share a service queue while workers roll out. Older
workers cannot read a service contract. Upgrade every worker that calls
`RegisterToolWorkflow` before any submitter. To roll back, revert submitters
first. Keep workers that read service contracts until every service run started
with one has finished. A run that suspended for an answer has not finished,
even though its first workflow has completed in the engine; its continuation
still reads the saved contract.

A host can retry or repair a service start that an earlier version accepted
without any new option. When the engine reports a start conflict, the start
methods rebuild the earlier request from the same arguments. If it matches, they
return the accepted workflow without another start. The bundled Temporal and
in-memory engines attach to it whether it is open or finished. An engine without
`AttachWorkflow` returns the result of a finished workflow and the original
conflict for an open one; use `Ensure*ToolOperationCompletion` once it finishes.
The completion methods likewise accept an engine
result whose start digest matches the earlier request. The runtime keeps this
recognition and the earlier binding reader until every service run and suspended
checkpoint that an earlier version wrote has finished.

## Direct Agent Operations

Call an exported operation without first publishing it as a tool. The caller
needs its complete portable declaration and an authorized immutable
configuration, not the provider implementation or private Agent definition.

```go
handle, err := rt.StartOneShotOperation(
    ctx, runID, operation, arguments, labels, nil,
)
if err != nil {
    return err
}
output, err := handle.Wait(ctx)
```

Use `StartOperation(ctx, sessionID, runID, operation, arguments, labels, memo)`
for an existing host-owned session. The host must authorize the application and
actor before calling either method. The selected configuration owns planner
policy. A caller cannot redirect the selected worker queue or supply prepared
history, provider policy, a Registry publication or a synthetic parent.
The optional arguments after `memo` accept `WithTextOnly` and
`WithRootExecutionTarget`; every other `RunOption` is rejected. To bind an
accepted root operation to one exact worker build, pass
`WithRootExecutionTarget(engine.WorkerDeploymentVersion{DeploymentName: "execution", BuildID: "build-a"})`.
The engine request, prepared bytes, and duplicate-start digest retain that
selection. Temporal submits a pinned deployment override for the root; child
workflow requests do not receive an override. Omitting the target preserves
engine-managed routing and existing prepared request bytes.
`WithTextOnly(true)` selects the generated text-only model argument contract
before decoding the operation input. Rendering controls are omitted from those
arguments. Provider configuration can also enable text-only behavior; neither
caller nor provider can disable a restriction enabled by the other.

Use the same options for `EnsureOperationCompletion`,
`EnsureOneShotOperationCompletion`, `EnsureToolOperationCompletion` and
`EnsureOneShotToolOperationCompletion` as for their matching start method.
The restriction and root execution target belong to the immutable engine
request, so repair with a different restriction or target conflicts instead of
completing another request.
Omitting options preserves unrestricted caller behavior and existing saved
requests. Update submitters and the selected operation workers before enabling
this option; older workers reject the new caller policy. No schema regeneration
or stored-data migration is required.

To check a direct start before saving it, call `ValidateOperation` or
`ValidateOneShotOperation` with the arguments of the matching start method,
without the context. Validation builds the same engine request and applies the
workflow start, run-started record, and storage command limits listed for
[registered starts](#validate-a-registered-start-before-saving-it). It sizes the
run-started record with the caller's labels and the `runtime.text_only` label
that `WithTextOnly(true)` adds. Provider preparation runs later and can add
provider-owned labels before the record is saved, so validation cannot account
for them. A size rejection wraps `*engine.PayloadSizeError`. Validation makes no
provider call, engine start, or storage write.

The final required argument is the existing engine memo map; pass `nil` when
there is no memo. Its values belong to the accepted launch request and are part
of engine replay identity. Provider preparation cannot change them. Fixed planner
facts instead belong in `AgentToolConfiguration.Metadata`, which is saved with
the prepared input and restored without rerunning the provider.

The engine owns the complete accepted request before preparation starts.
The provider's typed preparation activity checks the worker route and input.
Generated providers require their compiled export; providers whose saved
configurations define exports require that exact revision's declaration.
Direct calls and delegation use the same provider registration and contract checks.
The runtime publishes the prepared input through its store, enters the common
Agent execution loop, and validates `FinalToolResult` against that exact contract.
`PlanInput.ParentTool` carries the selected result contract for direct calls as
well as delegation; it is not an advertised callable tool.

A one-shot direct call has its own root run and no product conversation or child
link. Losing an observer leaves the engine responsible for accepted work. Exact
request replay observes the original run; changed input under the same identity
conflicts. A lost preparation reply recovers the original prepared input rather
than rerendering it. Input continuations restore the selected operation from the
checkpoint and do not take a new declaration from the caller.

Preparation can fail before the runtime store creates its run record. A host's
public run owner must observe the accepted engine execution to report that
failure; an absent runtime-store record alone does not mean no work was accepted.

### Revision-Owned Operation Contracts

Use `Runtime.RegisterAgentOperationProvider` when an immutable configuration
owns the exported operation names and complete input and result contracts.
For example, two saved revisions can export `reports.summarize` with different
result schemas. Each accepted call keeps the declaration from its selected
revision; neither changes the worker's generated executable tools.

Register this callback before sealing the provider runtime:

```go
err := rt.RegisterAgentOperationProvider(executor,
    func(ctx context.Context, origin genregistry.ExecutionInvocation, reference string, call *runtime.ToolCall) (*genregistry.ToolSchema, *runtime.AgentToolConfiguration, error) {
        return revisions.PrepareOperation(ctx, origin, reference, call)
    },
)
if err != nil {
    return err
}
```

The application-owned `PrepareOperation` loads the exact saved revision named by
`reference`, selects its export using `call.Name`, and returns that independently
owned declaration with the prepared configuration. `call.Name` is the original
operation name even when a consumer uses a registry alias. `call.Registry` is
absent: the selected caller schema cannot serve as the provider's proof of its
own contract. The callback receives the accepted invocation identity and copied
arguments, labels, and transcript name just as a generated-provider resolver does.

Runtime validates the selected executor, workflow, queue and input before the
callback. It then validates the returned declaration and compares it using the
Registry's declaration fingerprint, including the configuration reference,
schemas, descriptions, tags and consumer contract. A mismatch is not retried and
fails before prepared history is published or model work begins. Provider
preparation must not perform business side effects because failures before
publication can cause the activity to retry.

Generated providers continue using `RegisterAgentToolResolver`: the selected
operation must match their generated export before their resolver runs. An
executor can register exactly one of these provider kinds. Existing callers need
no changes or regeneration, and stored runs need no migration.

Both provider kinds use [the same history contract](#provider-owned-history).
An accepted preparation, workflow replay or continuation retains the original
operation and configuration without loading a newer revision. Planners still
own result generation: use `ParentTool.Result` for the selected schema and return
`planner.FinalToolResult`; this registration does not itself turn ordinary model
text into a structured result.

### Provider-Owned History

Every provider callback returns an explicit history selection in
`AgentToolConfiguration.History`. This applies to direct operations and Registry
Agent children:

```go
configuration := &runtime.AgentToolConfiguration{
    History: runtime.LiteralAgentHistory(messages),
    Labels: labels,
    Policy: policy,
}
```

For a later conversational turn, select an exact source run:

```go
configuration.History = runtime.NextTurnAgentHistory(
    sourceRunID, systemMessages, freshMessages,
).WithoutPriorReasoning()
```

The source must belong to the same Agent and session as the new run, and it must
have completed or failed by timeout: its terminal record reports failure kind
`timeout`. Canceled, suspended, and other failed runs are rejected. The store
captures the source's committed terminal position. The runtime replaces the
source's system messages with `systemMessages`, retains its other messages by
reference, and appends `freshMessages`, which cannot contain system messages. It
validates the source transcript before combining it with fresh input, so a
source that ends with an unanswered tool call is rejected. A failure kind says
why the run ended, not that its transcript can be continued: the caller chooses
which eligible run to continue. One-shot runs cannot select a prior session's
history.

`WithoutPriorReasoning` applies to supplied messages and inherited history.
Exclusions remain effective through later turns, even when a later provider does
not request another exclusion. Prompt versions belong in `RenderedPrompts`.
The runtime copies resolver values and publishes history, labels and policy
together. A lost reply or exact request replay recovers the accepted preparation
without resolving a newer source or configuration. Registry providers do not
load their caller's transcript to prepare their own history.

**Resolver upgrade:** `AgentToolConfiguration.Messages`, present in v0.88.0,
has been replaced by required `History`. Replace each `Messages: messages` with
`History: runtime.LiteralAgentHistory(messages)`. An intentionally empty
transcript is `runtime.LiteralAgentHistory(nil)`; a zero `AgentHistory` is rejected.
Update and rebuild every provider resolver when adopting this API. This is a
source-breaking upgrade; no optional legacy field or alternate parser remains.
`AgentClient.Prepare` and `PrepareNextTurn` keep their signatures and history
semantics. Existing published history and preparation records need no migration.

## Agent-as-Tool Composition

Agents can expose tools via `Export` blocks and consume them via `Use`. When invoked,
nested agents execute as child workflows with their own run IDs and event streams.

Applications can also [register native Agent tools dynamically](tool_search.md#register-agent-tools).
These declarations select a preconfigured worker and immutable application
configuration. They use the same child workflow lifecycle. The linked guide owns
registration, configuration resolution, typed results, and upgrade requirements.
A child continuation sends its new run identity, execution parent, saved
suspension, and response. Runtime derives the execution parent from the parent
workflow that starts this child. Messages, labels, policy, original tool-call
identity and the selected parent contract come from the checkpoint. Its saved
historical parent is not rewritten. When a child is continued directly through
its public client under the same running parent, the client derives that parent
from the checkpoint; callers do not supply a parent selector.

### Child run identifiers and worker upgrades

`NestedRunIDForToolCall` derives each agent-tool child workflow ID from the
complete parent run ID, tool name, and runtime tool-call ID. It hashes a distinct
`goa-ai-agent-child-run-v1` domain followed by the three strings, each preceded
by its byte length, with SHA-256 and returns all 64 lowercase hexadecimal
characters. Long registered tool names and repeated nesting therefore do not
grow the child workflow ID.
An empty parent still means `unknown`; an empty tool-call ID remains part of the
hashed tuple. The separate `NestedRunID` helper keeps its hierarchical format.

Treat child IDs as opaque. The child request, stored parent links, and returned
`ToolResult.RunLink` retain the parent and tool-call IDs separately; the child
request also retains the full tool name. Tool names and tool-call IDs are not
shortened, and typed child results keep their existing contracts.

This changes the per-call helper's previous joined-string output. Saved IDs,
links, and workflow histories are not rewritten. Before replacing workers, stop
new admissions and let existing executions finish on their matching workers,
including any child workflows they need. Alternatively, use an already configured
and verified worker-versioning deployment that keeps existing executions on their
original build. Do not assume an unversioned execution can be pinned afterward.
Keep retained histories with matching code for replay; do not reset old histories
onto new workers. Rollback has the same restriction: new-format executions must
finish on matching workers before old workers can replace them. No record schema
or typed result migration is required by this identifier change.

### How It Works

1. Parent planner requests tool (e.g., `"service.analysis.analyze"`)
2. Runtime identifies it as an agent-tool via `ToolSpec.IsAgentTool`
3. Runtime starts the child workflow using the route in its generated
   `AgentDefinition`
   Temporal terminates the child if its parent workflow closes first.
4. Child agent executes its own plan/execute loop
5. Runtime returns a parent `ToolResult` derived from the child run output (final text and/or finalizer output, plus aggregated telemetry). **Artifacts are not propagated to the parent tool result**; they remain attached to the child tool events.
6. `ChildRunLinked` event links parent and child for streaming

### Configuration

Agent-tool registrations contain `AgentTool` and no `Execute` function.
Ordinary toolsets contain `Execute` and no `AgentTool`; registration rejects
neither or both. The workflow owns child preparation because it knows the exact
saved parent history. It uses the same generated route, prompt configuration,
validation, child suspension, metadata, and result adaptation for every call.

**Source upgrade:** regenerate provider and consumer agent-tool packages.
Remove the Runtime argument from `NewAgentToolsetRegistration` and generated
agent-tool registration constructors. Provider constructors still require the
generated `AgentDefinition`; consumer constructors derive it from their own
generated definition. Replace direct calls to an agent-tool `Execute` callback
with normal agent workflow execution. This registration change requires no
stored-data migration; running old workers retain their compiled routes.

```go
reg := runtime.NewAgentToolsetRegistration(runtime.AgentToolConfig{
    Definition:   dataanalystagent.Definition(),
    SystemPrompt: "You are a data analysis expert.",
    AgentToolContent: runtime.AgentToolContent{
        Templates: compiledTemplates, // Per-tool user message templates (optional)
        Texts:     textMessages,      // Alternative to templates (optional)
    },
})
```

### Per-Tool Content

Configure how tool payloads become the nested agent's initial user message.
When you do not configure consumer-side content, the runtime uses a deterministic
default: the canonical JSON tool payload bytes (verbatim) as the nested user
message.

```go
// Plain text for all tools
runtime.WithTextAll(toolIDs, "Process this: {{ . }}")

// Template for specific tool
runtime.WithTemplate(toolID, compiledTemplate)

// PromptSpec for a tool (optional; payload-only)
runtime.WithPromptSpec(toolID, "my.prompt.id")

// Custom prompt builder
cfg.Prompt = func(id tools.Ident, payload any) string {
    return fmt.Sprintf("Handle %s request: %v", id.Tool(), payload)
}
```

### Finalizers

Finalizers aggregate child results into the parent tool result:

```go
// Pass-through: use JSONOnly aggregation
runtime.PassThroughFinalizer()

// Tool-based: call a dedicated aggregation tool
runtime.ToolResultFinalizer(tools.Ident("helpers.aggregate"), func(ctx, input) (any, error) {
    return map[string]any{"children": input.Children}, nil
})

// Custom: full control over aggregation
runtime.FinalizerFunc(func(ctx, input FinalizerInput) (ToolResult, error) {
    // Build result from input.Children
    return planner.ToolResult{Result: aggregated}, nil
})
```

---

## Saved Pagination

Use `PrepareNextTurn` to continue unfinished queries from a selected source
run. The runtime reads that run's exact saved history and restores original
execution IDs, query arguments, cursors, and registry bindings. Provider call
IDs stay unchanged in messages and may repeat in later responses. Two identical
queries remain independent; finishing one does not retire the other.

`PrepareContinuation` also retains completed sibling outputs from its saved
checkpoint. Their events can follow the predecessor's transcript end; only the
checkpoint's exact output references select them. The runtime does not widen
the history end, republish those results, or count them as new work.

Literal messages passed to `Prepare` or `Run` retain their existing exact
execution-ID lookup behavior. They do not acquire saved-source provenance from
matching provider IDs. Copying provider-ready messages into a literal run is
therefore not a substitute for `PrepareNextTurn`.

Start, Resume, and the runtime's continuation-availability activity use the same
private reader and eligibility checks. A finish failure retains unfinished
sibling pages. When none remain, direct finalization keeps its hard deadline
and does not first charge a recovery turn. Availability read errors remain
errors; they cannot become a negative answer.

Custom engines must implement `RegisterContinuationActivity` and
`ExecuteContinuationActivity`. The activity receives exact history/output
references and existing eligibility policy and returns a recorded boolean.
No Store method or saved-data migration is required. The additional activity
changes workflow command history: retain the original worker build for existing
Temporal executions and route new executions to the upgraded build. Do not
replay an older open execution with changed workflow code on an unversioned
queue. The runtime uses the existing worker activity route and introduces no
version-selection flag.

## External Input and Workflow Continuations

Each accepted user input starts one top-level workflow for that turn. The
workflow ends with either that turn's final result or an external-input
suspension. Nested agents still run as linked child workflows.

Clarification, confirmation, structured questions, and external tool requests
end the current workflow successfully. The returned `api.RunSuspension`
contains the visible pending requests plus a private checkpoint. No workflow
waits while a person or external system prepares the answer.

Before completing the workflow, the runtime stores the suspension, suspended
status, and matching record together under the completed run ID. The checkpoint
can contain private planner messages and tool state; do not send it to an
untrusted client.
Before claiming an answer, the owning service prepares the continuation. This
loads the exact saved suspension, checks the response and every nested child
checkpoint against the current generated agent definitions, and takes an
immutable copy of the complete workflow input. Completed tool history keeps
its accepted arguments, result JSON, server data, media, and rendered preview
across generated result changes and tool removal. Checkpoint decoding and planner
resume validate its stored identity and envelopes without reconstructing today's
Go result type. Pending calls, confirmations, child runs, external results,
and unmaterialized successful results still require their current generated
contracts. A completed page with a next cursor is history here too: the resumed
turn builds its next page request with current contracts, or closes the query
when they can no longer build it. The saved required-tool inventory is checked for
integrity; it does not make completed ordinary tools executable dependencies.
Preparation does not write runtime state
or call the workflow engine. A rejected response therefore leaves the requested
run ID unused.

For a **new user turn**, an application may pass `WithoutPriorReasoning()` to
`Prepare` (or another initial-run method). The application must select completed
history, not an unfinished tool exchange. Before freezing the initial request,
the runtime copies its messages and removes prior `ThinkingPart` values, native
reasoning metadata, and opaque tool thought signatures. It preserves text,
citations, tool identities, arguments, results, and unrelated metadata; existing
stored history is unchanged. Messages containing only removed reasoning are
omitted. Without the option, initial reasoning is preserved.

The option is not saved as workflow policy. Newly generated reasoning is still
recorded normally, and `PrepareContinuation` always restores the original native
checkpoint. Earlier hidden reasoning is intentionally unavailable to the new
turn, even when the model provider has not changed. This does not translate
other unsupported provider content: for example, canonical citations without
native Responses output metadata still cannot replay through that adapter.
Unrelated metadata on an otherwise emptied message is preserved; the ordinary
model-request validator continues to reject a message without content.

The owning service then atomically accepts one prepared answer, so concurrent
answers cannot start two workflows from the same state, and starts that exact
prepared value. It may safely retry the same prepared value after an uncertain
engine response because `StartPrepared` submits the same stored request each time:

```go
prepared, err := client.PrepareContinuation(
    ctx,
    "session-1",
    previous.RunID,
    "run-124",
    "turn-2",
    response,
    runtime.WorkflowOptions{},
)
if err != nil {
    return err
}
preparedBytes, err := prepared.MarshalBinary()
if err != nil {
    return err
}
// This application-owned method uses one database transaction to accept the
// answer and store the prepared workflow ID with preparedBytes.
err = workflowStarts.AcceptContinuation(ctx, previous.RunID, prepared.RunID(), preparedBytes)
if err != nil {
    return err
}
```

A later process can submit the accepted request without retaining any in-memory
state from preparation:

```go
preparedBytes, err := workflowStarts.Load(ctx, "run-124")
if err != nil {
    return err
}
stored, err := runtime.ParsePreparedRun(preparedBytes)
if err != nil {
    return err
}
handle, err := client.StartPrepared(ctx, stored)
```

Initial runs use the same durable command. Call `Prepare`, store the bytes from
`MarshalBinary`, restore them with `ParsePreparedRun` after a restart, and call
`StartPrepared`. `PreparedRun.RunID` returns the exact workflow ID to associate
with the stored command. `Start` prepares and submits in memory when the
application does not need a durable write between validation and engine
submission.

`Prepare(ctx, sessionID, messages, options...)` and
`PrepareOneShot(ctx, messages, options...)` publish the exact supplied messages
through the owning Store before returning. `PrepareNextTurn(ctx, sessionID,
sourceRunID, systemMessages, freshMessages, options...)` publishes fresh
system messages, a reference to the selected source run without its system
messages, and fresh input. The source run must have completed or failed by
timeout, belong to the same agent and Session, and have a valid, nonempty
transcript independently of the fresh input.
`PrepareContinuation` reads the exact suspension and publishes a reference to
its saved history without applying completed-turn transforms. Preparation needs
the Store in caller processes; it neither registers workers nor starts work.
A new answer or cancellation continuation leaves its worker target unset instead
of inheriting the predecessor's target. Temporal dispatches it to current workers;
with default pinned versioning, the accepted workflow stays on that version.
Retrying the same saved request recovers that workflow rather than selecting a
new execution. Already published bodies retain any original explicit target.
Preparation serializes the complete compiled request into bounded Store records
and atomically publishes it with the history. `Start`, `StartOneShot`, and
`Continue` use this same durable acceptance path.

Before the first upload, application-owned commands retain their original
command ID and upload-attempt ID, then supply `WithPreparation(commandID,
attemptID)`. A lease replacement retains that attempt ID. `RecoverPrepared`
returns a complete accepted result after a lost reply without resolving prompts
or configuration again. `SettlePrepared` either returns that accepted result or
permanently prevents the exact attempt from publishing, even if Begin has not
arrived yet. Only after absence is settled may an application discard unfinished
work or register a new attempt. Concurrent attempts cannot replace the winner.

Prepared v3 is one compact reference format: agent, session, run and original
command identities; exact history/body end positions; compiled byte length; and
SHA-256 digest. `MarshalBinary` and `ParsePreparedRun` store and restore this
reference only. Full launch settings and continuation control remain in the
Session-owned body. `StartPrepared` loads that exact accepted body, verifies the
reference and generated agent definition, then submits it. There is no inline
alternative, latest-result selection, or old-format reader.

One workflow start still uses at most `engine.MaxPayloadBytes` (1,048,576) bytes.
This inclusive count covers workflow identity, route and queue, encoded input,
memo/search names and payload data/metadata, and the reserved engine digest.
Exactly the limit is accepted; one more is rejected. JSON storage has additional
per-entry syntax even for empty values. The canonical codec derives its parser
ceiling from its actual empty-entry and fixed-envelope shapes: currently
391 + 75 × 1,048,576 = 78,643,591 bytes. This is a conservative bound for every
engine-valid request, not an increased engine budget. The body is uploaded and
read through bounded store records; the preparation record contains its compact reference.
For example, a valid 99,000-entry memo occupies 8,604,745 stored bytes but returns
a 332-byte prepared reference. The reference parser separately bounds identity
text by the owning declaration budget plus its fixed publication framing.

`ErrPreparedRunRejected` from `ParsePreparedRun` means the reference is malformed
or not the canonical current format. `StartPrepared` uses that error when a
reference differs from the accepted publication, the body is invalid, or the
current generated definition no longer accepts its original request. Passing a
valid reference to the wrong generated client does not invalidate it; submit it
through the matching client.
`ErrWorkflowStartFailed`
means the engine did not confirm the start. Goa-AI does not retry automatically;
the application explicitly calls `StartPrepared` again with the same value, or
parses and submits the same stored bytes after a restart. If the cause is
`engine.ErrWorkflowStartConflict`, another request owns the workflow ID and
retrying cannot succeed.

Callers that do not need a separate application write can use `Continue`, which
prepares, starts, and waits for completion:

```go
next, err := client.Continue(
    ctx,
    "session-1",
    previous.RunID,
    "run-124",
    "turn-2",
    response,
    runtime.WorkflowOptions{},
)
```

`Runtime.LoadRunSuspension` exposes a checkpoint only after run metadata records
the predecessor as suspended. Running and paused runs return
`runtime.ErrRunSuspensionNotReady`; completed, failed, and canceled runs return
`session.ErrRunSuspensionNotFound`. A suspended run returns
`runtime.ErrRunSuspensionCorrupt` only when its checkpoint is missing, malformed,
inconsistent with its stored ID, invalid, or names another predecessor. Errors
while reading the runtime store remain unchanged, so callers do not mistake an
unavailable dependency for permanent checkpoint corruption.

One continuation consumes only the first item in `Suspension.Pending`. If more
input remains, the new workflow ends with another suspension. The checkpoint
restores the original messages, policy, labels, nested-tool identity, remaining
active-time budget, and exact call/result provenance; callers cannot override
those values. The runtime loads the suspension by predecessor run ID and checks
the checkpoint version, public pending requests, saved planner result, required
labels, saved tool consumers, and every nested child suspension before
starting the workflow. Caller and worker use the same generated
`AgentDefinition`, including the definitions of every reachable child agent.

Input compatibility depends on what the continuation will do with the saved
arguments:

- Completed historical inputs keep their accepted bytes. Current input
  codecs do not reinterpret these facts. Repeated saved copies must agree on
  the exact call ID, arguments and selected registry contract.
- A successful result alone is not enough. The recorded batch prefix must
  agree with published history. Before transcript append, an existing
  materialized result event must match the batch's result, server data and
  exact call/run/agent/session/parent identity. Delayed transcript writes and
  publication retries consume its canonical content and saved preview,
  including an empty preview, without decoding old input or rendering a new
  hint. Missing or inconsistent published events needed for transcript append
  are rejected. Successful results without a materialized event still require
  current input for typed materialization.
- Failed arguments remain evidence, including while recovery is pending or
  the batch is waiting for siblings. Recovery IDs must select exact recorded
  failures, and saved copies must agree on the failed input and outcome.
  Failure materialization and previews do not decode those arguments. The
  planner receives raw failure evidence; each fresh corrective call must
  satisfy its current input contract before it can execute.
- Pending execution, confirmation, external input and unfinished children
  still require current input codecs. Missing replies and unresolved
  calls cannot borrow another call's successful outcome.
- Completed page chains retain their old input and result bytes without
  decoding them through current codecs, including inside a checkpoint. The
  saved successful final page closes its exact source and registration when
  it has no next cursor. Its result must already be recorded or materialized;
  an unfinished result cannot close an earlier accepted cursor. A completed
  page with a next cursor is also history, including when a checkpoint retains
  it for the resumed turn: restoring the checkpoint does not decode its input or
  result through current codecs. Its query must still fit the current tools to
  supply a page action; otherwise it remains transcript evidence only and the
  answer still resumes. Paging outputs produced by the current run retain strict
  validation, including when they continue a query an earlier run started. The
  earlier run's saved inputs in that query stay history: when they no longer fit
  the current tools, the query closes as it would on a later turn, even after
  the current run finished a page accepted before the release.
  Failed outputs supply no paging state.

Completed history still validates stored JSON and server-data envelopes,
media, failure shape and bounds metadata. Work with a current consumer also
validates its current generated contract. Required tools, current registry
admission for executable work, exact call/result provenance, nested ownership, pending-response correlation and content digests
remain enforced. Removing a required tool or changing a codec used by a
remaining consumer can still make a suspension incompatible. For example, a
removed input field may survive in a completed lookup or closed page chain's
history, but the same field in a call awaiting approval is rejected before a new workflow
starts.

Preparation, submission of an existing prepared continuation and worker
restoration use these same checks. Accepted historical arguments and provider
metadata are never rewritten; neither checkpoint nor prepared-request formats
change. Provider-specific retained tool definitions may impose additional
compatibility rules. This input distinction does not establish compatibility
for replaying active workflow histories across arbitrary code changes.

If the response closes a tool call created by the previous
workflow, the `tool_end` event belongs to the new result run and its required
`call_run_id` identifies the run that emitted the matching `tool_start`.

### Coordinated Generated-System Releases

Generated agents, generated completion packages, runtime workers, and their
callers use one exact contract and deploy as one release unit.

#### Preview upgrade guide

This preview intentionally changes the generated MCP API and the runtime
storage API. Upgrade all generated packages, runtime workers, and callers
together. Mixed old and new processes are not supported.

For runtime streams:

- Replace `runtime.WithStream(sink)` with
  `runtime.WithStream(sink, stream.RuntimeHostProfile())` for a trusted host,
  or use `stream.AgentDebugProfile()` for restricted diagnostics. The runtime
  no longer selects a profile implicitly.
- Replace direct assignments to `Runtime.Stream` or `Options.Stream` with
  `runtime.WithStream`; both fields are removed so the sink and profile cannot
  be configured separately.
- Replace `stream.NewSubscriber(sink)` and
  `stream.NewSubscriberWithProfile(sink, profile)` with
  `stream.NewSubscriber(sink, profile)`.
- Replace `stream.DefaultProfile()` with `stream.AgentDebugProfile()` only when
  the sink is restricted to diagnostics and truly needs every event.
- Replace `stream.UserChatProfile()` with `stream.RuntimeHostProfile()`. The new
  name makes its trust contract explicit: `AssistantTurn` contains exact
  provider messages for persistence and replay. Translate those messages into
  an application-owned public event before sending them to a browser.
- Replace `bridge.NewSubscriber(sink)` with
  `stream.NewSubscriber(sink, profile)`. The bridge package now keeps only the
  bus registration helper.
- Pass a profile to `bridge.Register` and `executor.WithStreamSink`. Custom
  `StreamProfile` literals must enable `ToolOutputDelta` to receive incremental
  remote-tool output. Both `RuntimeHostProfile` and `AgentDebugProfile` enable
  it.

These stream changes do not alter event names, event payload shapes, the Pulse
envelope, stored records, or the all-events behavior of the old default and
`UserChatProfile`. `RuntimeHostProfile` includes live `planner_thought` events.
The upgrade requires source changes but no wire-format or stored-data migration.

For MCP services:

- Add a service-level `JSONRPC` block with one `POST` route. `MCP(...)` no
  longer chooses an HTTP path implicitly.
- Replace `WatchableResource` with `Resource` when the method is a fixed unary
  read. Bind a separate typed Goa stream with `SubscriptionSource()` when the
  service owns resource update detection and authorization.
- Replace `DynamicPrompt` with `StaticPrompt` only when the prompt is fixed in
  the design. Goa-AI no longer generates dynamic prompt providers.
- Remove uses of the generated `Notification`, `Subscription`, and
  `SubscriptionMonitor` APIs. The replacement uses a distinct authored stream
  and the originating listen request, as described in
  [resource subscriptions](dsl.md#resource-update-subscriptions).
- Remove `AllowedResourceURIs`, `DeniedResourceURIs`,
  `StructuredStreamJSON`, and `ProtocolVersionOverride` from generated
  `MCPAdapterOptions`. Enforce resource authorization in the Goa service, return
  the declared result shape. The framework owns the protocol revision.
- Replace `SSECaller` and `NewSSECaller` with `HTTPCaller` and
  `NewHTTPCaller`. The HTTP caller accepts a normal JSON response or an HTTP
  event-stream response for a unary call.
- Replace direct uses of `runtime/mcp.Notification`, `Broadcaster`,
  `Subscription`, `NewChannelBroadcaster`, `EncodeJSONToString`, or
  `CoerceQuery` with application-owned code if it is still needed. These
  helpers supported the removed generated notification and subscription paths
  and have no Goa-AI replacement.
- Regenerate the whole service. Do not preserve or copy old generated MCP
  packages; their constructors, adapters, and transport files are generated
  from the new contract.

##### Session metadata and upgrade

Registered tool calls always carry `run_id` and `tool_call_id`. `session_id` is
present only when the execution belongs to a session. The generated registry
contract rejects a present empty, NUL-containing, or oversized session identifier;
it accepts omission for standalone execution. The provider message represents
that absence as an empty `SessionID`. `StartToolOperation` continues to require
a session, and `StartOneShotToolOperation` creates no session. Both execute the
same selected provider contract and retain the original run, labels, invocation,
and continuation identity.

Registry wire protocol 15 updates this metadata contract. Protocol 14 providers
reject sessionless messages, so do not mix registry, provider, and consumer
versions. Drain accepted executable calls on their current workers, regenerate
registry contracts and any designs importing the shared registry types, then
deploy matching protocol 15 binaries and re-admit providers. Existing valid
sessionful requests retain their behavior. The generated
`genregistry.ToolCallMeta.SessionID` field changes from `string` to `*string`:
use nil for no session and a pointer to a nonempty identifier for membership.
Runtime `tools.ToolCallMeta` and provider `toolregistry.ToolCallMeta` keep their
string fields; the shared executor performs the transport conversion.

The catalog reloads historical registrations using their original positive wire
version and exact token. It still rejects unknown future versions, malformed
records, changed fingerprints, and mismatched tokens. Historical definitions
remain available for inventory, schema-only inspection, and retirement. Full
typed resolution and explicit replacement require consumer metadata that the
current response can represent; ordinary provider registration can replace an
older admission after its leases end. Historical admissions cannot receive new
calls, attach or renew providers, claim queued calls, or
publish provider output. Their health is not ready. Completed call records may
still replay their saved result through a current client without executing again.

Startup checks historical service declarations using their stable declaration
fields and original consumer-contract JSON, including its exact bytes in the
saved fingerprint. Argument and result schemas retain their validation, while
current services and native Agents also require current executable metadata.
No records are rewritten. Exact `GetToolset` and `ResolveToolset` responses remain
strict: an older definition whose consumer metadata no longer fits the current
generated response cannot be returned as a complete typed declaration. Startup
integrity allows recovery and replacement without pretending that inspection
gap has been resolved.
Use `GetToolsetSchemas` for schema-only inspection of an active registration.
It returns original toolset and tool descriptions, names, tags, version,
registration time, and argument, result, and sidecar schemas without a consumer
contract or registration token. It verifies the saved fingerprint and schemas;
missing or retired registrations return `not_found`, and corrupt saved data
returns `service_unavailable`. Execution consumers continue to use the complete
typed `GetToolset` or `ResolveToolset` contract.
Hosts implementing the generated Registry service interface must implement the
new inspection method under their existing inspection authorization. Callers
constructing a generated Registry client with endpoint arguments must supply
the new endpoint. No saved-data conversion or provider protocol change is needed.

The protocol version participates in registration-token derivation. After old
executable work and providers drain, use `ReplaceServiceToolset` with the saved
registration token and a new replacement request identifier to create the
protocol 15 registration. Ordinary `Register` also replaces its own old admission
after all old leases have ended. Live old leases still block replacement; exact
`DrainProvider` and `ReleaseProvider` remain available for orderly cleanup.
The replacement preserves the previous token in permanent retirement history;
old tokens cannot admit new protocol 15 calls. Preserve catalog records, retired-token history, and
historical execution data. This change adds no storage conversion or suspension
format change. Do not use historical record readability to run mixed-version
workers: finish accepted protocol 14 work before replacing its registry. The [registry storage upgrade](#registry-storage-upgrade) remains
necessary only for installations with the earlier combined catalog layout.
Rollback requires matching old binaries and their old admission identities;
protocol 14 cannot continue newly accepted standalone calls. Finish protocol 15
work before rollback rather than routing it to older providers.

##### Registry storage upgrade

The catalog layout split separates combined records into compact state, current
definitions, and permanent retired tokens. That earlier change preserved
protocol-10 identity. The current release additionally uses wire protocol 15
and generated operation contracts. Treat layout conversion and protocol cutover
as separate steps; matching wire versions alone do not make old and new catalog
writers compatible. Do not delete the catalog or its retired-token history.

The procedure below preserves data during the layout conversion. Before admitting
work on the current release, settle old executable calls, regenerate complete
declarations, and re-admit providers under wire protocol 15. Compare generated
fingerprints and preserve historical identity; a version-derived old token cannot
serve as a new admission. See [current release actions](releases/v0.89.0.md#required-upgrade-actions).

Source changes are also required:

- Add the required `Registration.Renew` callback shown in the
  [provider example](#registry-routed-provider-execution-service-side). It calls
  the generated `RenewProvider` method and returns only the granted duration.
  There is no fallback to Register when the callback is missing or a lease is
  lost. Keep full Register for startup, using generated `ToolSchemas()`.
- Update generated registry clients/servers and application wiring together.
  In positional `genregistry.NewClient` calls, pass `transport.RenewProvider()`
  immediately after `transport.Register()`, using the full generated signature.
- Remove references to `provider.ErrRegistrationTokenChanged` and
  `provider.ErrRegistrationSuperseded`; both public symbols are removed.
  Delete changed-token cleanup and superseded-renewal branches in custom hosts.
  Lease authority loss now arrives as the typed `provider_lease_lost` service
  error; `ErrRegistrationLeaseExpired` still reports the local safety cutoff.
  Preserve real failures joined with cancellation.
- The layout conversion alone does not change DSL, tool availability, consumer
  catalog lifetime, or provider messages. The current protocol and generated
  declaration changes still apply separately. Do not change an admission revision
  merely for layout conversion when its schema and admission remain the same.

Use a coordinated maintenance cutover:

1. Stop new tool work and let accepted calls settle under the old registry.
   Verify retained calls are terminal, settlement indexes are empty, and
   provider consumer groups have no pending work or lag. Gracefully stop the
   providers while the old registry can still drain and release their leases.
   If accepted work cannot settle, postpone the cutover and resolve that work.
2. Stop **all old registry writers** and all processes that could start old
   registrations or publish tool calls. Disable automatic restarts/admissions
   during maintenance. No old/new writer overlap is supported.
   Take a consistent backup with all writers stopped.
3. Run an offline converter and verifier against that backup. Preserve exact
   tokens, fingerprints, revisions, registration times, lease identities,
   draining flags, lease expiries, health epochs, pong timestamps, and every
   retired token. Preserve logical catalog keys used by saved calls. Do not
   recreate leases, recompute identity, or reset timestamps during conversion.
4. Keep retained call/settlement records, request/result streams, and execution
   ownership/history intact. Preserve their original absolute expiry deadlines;
   do not delete, replay, or extend them to perform this catalog conversion.
   Verify definition/state consistency and retirement membership before startup.
5. Start only the new registry against verified converted data. Its strict
   startup checks must pass before updated providers and consumers resume.
   Check each expected admission and representative tool calls before admitting
   new work. Stream and health recovery alone do not prove correct conversion.

No general-purpose offline converter/verifier is shipped. The installation owner
must provide, review and rehearse the conversion and verification procedure
before an existing-data cutover. An empty development installation can start
directly; that is not a migration of an existing registry.

Before new writes resume, a failed conversion can be abandoned and the untouched
backup restored with every writer stopped. Once new writes resume, recover
forward; restoring a stale backup could resurrect retired tokens or discard new
leases and execution evidence. Keep the verified backup as recovery evidence,
not as a second live read/write path. Normal startup has no legacy decoder,
dual-write mode, or automatic converter.

##### Historical wire protocol 8/9 transition

The earlier move from protocols 8/9 to protocol 10 changed the call-decision
record and required registration schemas. It was a separate, incompatible
wire-version transition. Earlier release guidance described retiring an old
catalog after draining those versions; it did not define a lossless conversion
of current protocol-10 catalog or retirement history. That historical reset
procedure must not be applied to the storage upgrade above.

Installations still on protocols 8/9 need a separately reviewed path from their
actual release, with old writers stopped and retained call/stream evidence and
its expiry preserved. Current readers reject those old record shapes instead
of translating them. No protocol-8/9 converter or deletion command is supplied
here. Registration still supplies both generated input schemas, and custom
executor adapters preserve `ToolCallMeta.Labels` on initial calls and retries;
see [registry-routed execution](#registry-routed-execution-agentconsumer-side).

For runtime storage and workflow adapters:

- Regenerate every agent package. Generated callers and workers now share one
  immutable `AgentDefinition` containing the route, tool contracts, required
  labels, completion policy, and every reachable child definition.
- Replace handwritten `AgentRegistration` route, tool-specification, and
  required-label fields with `Definition`. Keep only worker implementations and
  activity settings in the registration. Remove `WorkerConfig`, `WorkerOption`,
  `WithWorker`, and `WithQueue`; the generated definition owns the workflow name
  and default task queue. `WithTaskQueue` remains available on an individual
  start because that queue is part of the caller's exact start request.
- Pass the generated child definition to handwritten `AgentToolConfig` values
  and generated exported-agent registration helpers. Remove separate child
  agent IDs, routes, queues, activity names, specifications, and required labels
  from those registrations.
- Replace a service-side load followed by a direct continuation start with
  `PrepareContinuation` and `StartPrepared`. Preparation validates and
  copies the complete input without calling the engine. Start submits only that
  prepared value. Use `Continue` only when no application write must occur
  between validation and start.
- Use `PreparedRun` for both initial and continuation starts.
  `PreparedRun.RunID` returns the workflow ID assigned during preparation,
  `PreparedRun.MarshalBinary` writes the compact accepted-preparation reference,
  and `ParsePreparedRun` restores that reference after a process restart.
- `Prepare(ctx, sessionID, messages, opts...)` and
  `PrepareOneShot(ctx, messages, opts...)` require an owning Store. Handwritten
  `AgentClient` implementations also implement `RecoverPrepared` and
  `SettlePrepared`. Preparation accepts a
  context and writes bounded initial-history records before publishing the
  complete history. It does not submit a workflow. `Start`, `Run`, `StartOneShot`, and
  `OneShotRun` now use the same prepared-request path internally.
- Replace custom `RunOption` functions with the option constructors in
  `runtime`, such as `WithRunID`, `WithMemo`, and `WithTaskQueue`. `RunOption`
  is now a closed interface so external code cannot depend on private request
  construction. Remove nil placeholders from option lists; a nil `RunOption`
  now panics instead of being ignored.
- Remove `WithWorkflowOptions` from initial and one-shot starts. Use
  `WithTaskQueue`, `WithMemo`, and `WithSearchAttributes` so each option has one
  clear effect. Continuation methods now take `runtime.WorkflowOptions` by
  value; pass `runtime.WorkflowOptions{}` when no launch setting is needed.
  `api.WorkflowOptions` is removed because launch settings are caller-side
  values, not workflow input. `api.RunInput` no longer contains a
  `WorkflowOptions` field.
- Stop reading `RunInput.WorkflowOptions` from workflow handlers or custom
  workflow engines. The field no longer exists. Read memo, search attributes,
  and task queue from the corresponding `engine.WorkflowStartRequest` fields
  instead. Custom engines now receive memo entries as `engine.EncodedValue`;
  persist each entry's `Metadata` and `Data` bytes without decoding and encoding
  it again. Search attributes arrive in their final engine-wide types: `string`,
  `bool`, `int64`, `float64`, `time.Time`, or `[]string`. Integers and
  `float32` values are converted before the engine receives them. Any other
  type is rejected before submission.
- Populate `ID`, `Workflow`, `TaskQueue`, and `Input` on every
  `engine.WorkflowStartRequest`. All four fields are required. Official and
  custom engines reject a missing value instead of supplying a Temporal or
  local default. `ID` must equal `Input.RunID`.
- Populate `ID`, `Workflow`, `TaskQueue`, and `Input` on every
  `engine.ChildWorkflowRequest` too. `TaskQueue` is newly required for child
  starts. A child must name its own queue instead of inheriting the parent or an
  engine default, and its `ID` must equal `Input.RunID`. A child-start method
  now returns only after the engine accepts or rejects the start.
- Treat a zero `engine.RetryPolicy` as no retry override. `MaxAttempts` includes
  the first attempt. A policy that sets `InitialInterval` or
  `BackoffCoefficient` must also set a positive `MaxAttempts` or
  `UnlimitedAttempts`.
- Custom engines call `contract.NormalizeRootRequest` and bind its digest to the
  workflow ID for exact-retry checks. They call
  `contract.NormalizeChildRequest` for child starts. They use
  `contract.CopyRunInput` for every initial or retry handler attempt, retain one
  private `contract.CopyRunOutput` result, and copy that result again for every
  wait, query, or other caller-facing read. These functions enforce the same
  strict representation, 1 MiB limit, nil behavior, and independent ownership
  as the shipped engines.
- Every workflow input written by the old runtime includes the removed
  `WorkflowOptions` field, even when its value is nil. The new strict decoder
  rejects that old input shape, and the new exact-start identity differs from
  every old request. Finish or cancel every old workflow before upgrading.
  Resolve or abandon every old start whose result is uncertain, and never retry
  an old request or reuse its workflow ID with this runtime. A changed request
  returns `engine.ErrWorkflowStartConflict`.
- Replace separate `session.Store` and `runlog.Store` implementations with one
  `storage.Store`. Each method stores one complete lifecycle change and its
  ordered run record together.
- When `session.RunStart.PredecessorRunID` is non-empty, implement root and
  child starts so they require that run to exist, be suspended, and have the
  same session, agent, and root-or-child identity. For a child, compare its
  predecessor's exact accepted parent-link record with the new link: tool-call
  ID, tool name, parent agent, Session and child agent must match, even when the
  execution parent changes. Check those facts in the same transaction as the
  successor start. Runtime separately proves the new parent's first pending
  child from its accepted continuation seed and immediate checkpoint. A fresh
  start still requires a running execution parent; preserve exact closed-start
  retries. Reject a mismatch before writing the successor or its parent link.
  Do not copy the predecessor ID into `RunMeta`; `RunStarted` is the immutable
  relationship record.
- Accepted child requests include their execution parent in the request digest.
  Do not rewrite old accepted requests, checkpoint bytes or Temporal command
  history to change that parent. Before rollout, determine which old workflows
  and uncertain starts must finish, be canceled or be abandoned under the host's
  existing release procedure. Retained-format reader tests do not establish
  replay compatibility for already-emitted child commands; no fallback changes
  their accepted identity.
- Pass that store as the first argument to `runtime.New`. Remove
  `WithSessionStore` and `WithRunEventStore`; they no longer exist:

  ```go
  rt := runtime.New(store, runtime.WithEngine(engine))
  ```

- Replace `runtime/agent/session/inmem` and `runtime/agent/runlog/inmem` with
  `runtime/agent/storage/inmem` for local work and tests. The former
  `features/session/mongo` and `features/runlog/mongo` packages are removed;
  production applications now implement their own durable `storage.Store`.
- Convert existing physical records or collections before the new runtime
  starts if the new store cannot read their current layout. Completed run
  outcomes keep the same meaning; the conversion changes storage layout, not
  history.
- Convert every stored `RunStarted` payload offline before starting the new
  runtime. The old payload stored `RunContext` and `Input`. The new payload
  stores only `parent_run_id`, optional `predecessor_run_id`, and `labels`; copy
  the parent and labels from the old `RunContext` and discard the duplicated input.
  For every historical continuation, copy the exact run ID whose checkpoint it
  restored from the application's stored continuation identity. Initial runs
  and ordinary child runs leave `PredecessorRunID` empty. Do not infer a
  predecessor from timestamps, labels, or record order. Keep the run ID, agent
  ID, session ID, turn ID, event key, and timestamp in the surrounding run
  record. The new decoder rejects the old fields and every unknown field
  instead of silently ignoring them.
- Synthesize a `RunStarted` record before the canceled `RunCompleted` record for
  every historical run stopped because its Session had already ended. Every
  admitted run now has exactly one start record. The two records use different
  stable event keys and the same start timestamp, owner, and labels.
- Change `Runtime.ResolvePromptRefs(ctx, runID)` calls to
  `Runtime.ResolvePromptRefs(ctx, sessionID, runID)`. Pass the Session ID that
  the caller has already authorized. A run from another Session is reported as
  missing.
- Replace `WithRecordActivityTimeout` with `WithStorageActivityTimeout`. The
  new option covers the single storage activity that writes both lifecycle
  state and ordered run records.
- Remove `ToolCallArgsDeltaEvent` handling from hook and stream subscribers.
  Partial tool arguments remain private until the provider finishes the call
  and the advertised schema plus attached decoder accept it. Consumers observe
  the complete `ToolCallScheduled` event afterward.
- Remove `ResultOmitted` and `ResultOmittedReason` from API, planner, hook, and
  stream values. Successful typed tool results are stored in full, and planner
  activities load those exact bytes from run records by ID. There is no
  omitted-success state to handle.
- Remove the extra `context.Context` argument from custom workflow activity
  methods and `Await`. The `WorkflowContext` receiver now owns cancellation.
- Stop setting `policy.CapsState.ExpiresAt`. The workflow owns its budget and
  hard deadlines directly.
- Treat saved suspensions from versions before
  `goa-ai.run-suspension.v15` as incompatible. They cannot be resumed by this
  runtime.

Install the Goa revision required by this module before regenerating:

```bash
go install goa.design/goa/v3/cmd/goa@v3.34.1-0.20261007074038-7e04829cef48
```

For a release that changes generated or persisted runtime shapes:

1. Regenerate every consumer from the same Goa-AI revision.
2. Finish or cancel every workflow started by the old runtime. Do not replay an
   old active workflow history with the new worker.
3. Resolve or abandon every start whose old caller did not receive a definite
   engine result. Do not retry old uncertain requests after the upgrade.
4. Deploy the runtime workers for every workflow and activity queue, generated
   packages, and callers as one release.
5. Verify every deployed component reports the same revision before accepting
   new work.

Completed run history keeps the same meaning. Suspensions restored for
continuation must use the current `goa-ai.run-suspension.v15` contract. Historical
reporting does not restore private checkpoint state; see
[Runtime Store](#runtime-store-storagestore). A host may still need to convert
its physical records or collections so the new store can read them. That
conversion must preserve every recorded outcome and event.

A coordinated upgrade must replace every former session and run-record writer
with the current `storage.Store` contract in one release. The host owns its
schema, data conversion, verification, backup, and deployment plan. See
[Runtime Store](#runtime-store-storagestore) for the steady-state contract.
A release that introduces workflow recipe digests must also stop new
admissions and prove that no unresolved pre-upgrade start obligation or active
workflow still requires attachment by exact ID. Deploy every workflow starter
together before admission resumes. A queryable execution without the reserved
recipe memo is a conflict; the runtime never infers its original start request.

`goa-ai.run-suspension.v15` is the only accepted agent suspension schema for
continuation. Complete or close outstanding suspensions before upgrading
workers. Historical reads retain the saved records. Each model-authored await
item stores the runtime tool call ID separately from the provider's ID. Run
records and continuation responses use the runtime ID. Provider transcript
reconstruction uses the provider ID.

Ending a session stops future work but retains its run metadata for inspection.
When the owning application permanently deletes the session's application data, it
must wait for in-flight workflow and stream work to settle and then purge the
session through its own administrative API. Purging permanently reserves the
session ID before removing the session, every owned run, all private
checkpoints, and all ordered records. The integrated in-memory store exposes
these host operations for local development and tests.

##### Tool-call ID upgrade

New runtime-generated tool-call IDs contain the same complete 64-character
SHA-256 digest as before, but no longer start with `call-`. The hash domain and
inputs are unchanged. Removing the five-character prefix lets new
runtime-authored transcript calls fit a provider's 64-character call-ID limit;
it does not claim that all providers have that limit. Treat IDs as opaque
strings, not as values to parse by prefix.

Saved execution IDs, provider-authored IDs, and stored references are not
rewritten. Already saved suspensions restore their original IDs when a new
workflow continues them. No stored-data migration or regeneration is required
for this ID change. Old conversation transcripts can still contain 69-character
synthetic IDs: upgrading the generator does not make those histories acceptable
to a model endpoint that rejects them. Moving such conversations to another
model is a separate migration concern.

Do not replace workers underneath unfinished workflows without a verified
deployment procedure. Some IDs are recomputed in workflow code, so replay with
the new encoding can change execution IDs and suspension checkpoint contents.
A successful Temporal replay check alone does not establish unchanged activity
inputs or checkpoint bytes. For drain-and-replacement, stop admitting new work
but allow existing executions to start the child workflows they need. Let those
executions finish, including completing with a durably saved suspension, on their
old workers before replacement; resume admission after replacement.
Alternatively, use an already configured and verified worker-versioning setup
that keeps those executions on their original build. Do not assume previously
unversioned executions become pinned retrospectively. Apply the same constraints
when rolling back: do not replay new-encoding workflows on old workers.

### Clarification Requests

Runtime-owned flows can request missing information that resumes as a user
message:

```go
return &planner.PlanResult{
	Await: planner.NewAwait(
		planner.AwaitClarificationItem(&planner.AwaitClarification{
			ID:            "clarify-device",
			Question:      "Which device should I configure?",
			MissingFields: []string{"device_id"},
		}),
	),
}
```

The runtime emits an `AwaitClarification` event and returns a suspension.
Callers start the next workflow with:

```go
response := &api.PendingInputResponse{
    Clarification: &api.ClarificationAnswer{
        ID:     "clarify-device",
        Answer: "Device ID is ABC-123",
    },
}
```

When a model-authored tool collects free text, use the distinct tool-bound
clarification branch. It preserves the exact provider call across the workflow boundary and
correlates the human answer as that call's generated `{\"answer\": string}`
result:

```go
return &planner.PlanResult{
	Await: planner.NewAwait(
		planner.AwaitToolClarificationItem(&planner.AwaitToolClarification{
			ID:              "clarify-device",
			ToolName:        tools.Ident("assistant.ask_clarification"),
			ModelToolCallID: call.ID,
			Payload:         call.Payload,
			Question:        "Which device should I configure?",
		}),
	),
}
```

The runtime emits the same private `AwaitClarification` event to the trusted
host. The host selects the fields allowed by its public contract before asking
the user. The next workflow decodes the answer with the registered generated
result codec and restores a provider-valid `tool_use` / `tool_result` pair. Do
not replace this correlation with a reminder or a copied user message. The planner must supply
the provider's `ModelToolCallID` and leave `ToolCallID` empty. Before returning
the suspension, the workflow assigns a deterministic runtime `ToolCallID`.
Provider transcript parts retain `ModelToolCallID`; suspension responses and
runtime events use `ToolCallID`.

### External Tools

Planners can request tools that execute out-of-band:

```go
return &planner.PlanResult{
    Await: planner.NewAwait(
        planner.AwaitExternalToolsItem(&planner.AwaitExternalTools{
            ID: "external-1",
            Items: []planner.AwaitToolItem{{
                Name:            tools.Ident("external.fetch"),
                ModelToolCallID: call.ID,
                Payload:         json.RawMessage(`{"url":"..."}`),
            }},
        }),
    ),
}
```

Each item must carry its unique provider `ModelToolCallID` and leave
`ToolCallID` empty. The workflow adds a stable, distinct runtime `ToolCallID`
to each item before publishing and storing the suspension. Callers start the
next workflow with the exact result set, copying that runtime ID from the
suspension:

```go
response := &api.PendingInputResponse{
    ToolResults: &api.ToolResultsSet{
        ID: "external-1",
        Results: []*api.ProvidedToolResult{
            {
                ToolCallID: pending.Await.ExternalTools.Items[0].ToolCallID,
                Name:       tools.Ident("external.fetch"),
                Success: &api.ProvidedToolSuccess{
                    // Canonical JSON matching the tool's Return schema.
                    Result: json.RawMessage(`{"answers":[{"question_id":"...","selected_ids":["approve"]}]}`),
                },
            },
        },
    },
}
```

Provided tool results are strict boundary inputs:

- each item must contain exactly one `Success` or `Failure` outcome,
- `Success.Result` is canonical JSON matching the registered result codec,
- `Failure` supplies the classification, message, and requested recovery
  action; the runtime derives correction metadata from the registered tool
  spec instead of accepting caller-authored schema guidance,
- if the tool is bounded and successful, `Success.Bounds` must be present and satisfy
  bounded-result invariants.

Those rules apply only at execution/history boundaries. Once the runtime projects
tool output into transcript messages, models never see raw `Result` bytes or
structured Go error values.

### Tool Confirmation (Design-Time + Runtime Overrides)

Goa-AI supports **runtime-enforced** confirmation gates for sensitive tools.

There are two ways to enable confirmation:

- **Design-time (recommended, common case):** declare `Confirmation(...)` inside a tool DSL.
  Codegen stores the confirmation policy in the generated `tools.ToolSpec.Confirmation`.
- **Runtime (dynamic/override):** supply `runtime.WithToolConfirmation(...)` when constructing the
  runtime. This can require confirmation for additional tools and/or override the design-time behavior
  for specific tool IDs.

When a runtime `ToolConfirmation.Prompt` or `ToolConfirmation.DeniedResult` callback returns an error that implements `planner.ToolFailureProvider`, the runtime treats that error as a pre-confirmation refusal rather than a workflow fault:

- In an agent turn (`workflow_turn.go`), refused tool calls do not execute the tool activity and do not emit an `await_confirmation` suspension. Any unconfirmed sibling tool calls in the same turn still execute immediately, and the runtime records the refused call's cloned `planner.ToolFailure` alongside sibling results in the original tool-call order before resuming the planner (or suspending only for remaining calls that still require human confirmation).
- In a direct single-tool operation (`registered_root_workflow.go`), a pre-confirmation refusal emits the scheduled and failed tool result hook events and fails the operation with the refusal's `ToolError` without executing the tool or awaiting confirmation.
- Ordinary callback errors that do not implement `planner.ToolFailureProvider` (such as template rendering errors or context cancellation) remain fatal workflow errors.

At execution time, the workflow:

- Emits an out-of-band confirmation request (using `AwaitConfirmation`) before executing the
  target tool call.
- Ends with a suspension containing that confirmation request.
- Executes the tool in the continuation workflow only when approved.
- When denied, synthesizes a **schema-compliant** tool result (so the transcript remains valid and
  the planner can react to the denial deterministically).

**Confirmation protocol**

The runtime uses a runtime-owned confirmation protocol to obtain an explicit approval/denial
decision before executing a confirmed tool.

- **Await payload** (hook + stream event):

  ```json
  {
    "id": "...",
    "title": "...",
    "prompt": "...",
    "tool_name": "inventory.update_stock",
    "tool_call_id": "toolcall-1",
    "payload": { "...": "canonical tool arguments (JSON)" }
  }
  ```

- **Continuation response**:

  ```go
  response := &api.PendingInputResponse{
      Confirmation: &api.ConfirmationDecision{
          ID:          "await-1",
          Approved:    true, // or false
          RequestedBy: "user:123",
          Labels:      map[string]string{"source": "front-ui"},
          Metadata:    map[string]any{"ticket_id": "INC-42"},
      },
  }
  ```

Consumers should treat confirmation as a **runtime protocol**, not as a
user-defined tool. Render the first `Suspension.Pending` item when its kind is
`confirmation`; do not couple UI behavior to a specific tool name.

This keeps the runtime generic: any UI/system can implement a compatible confirmation transport.

### Tool authorization events

When the continuation consumes a decision, the runtime emits a first-class authorization event:

- **Hook event**: `hooks.ToolAuthorization`
- **Stream event type**: `tool_authorization`

This event is emitted exactly once per confirmed tool call and captures the durable authorization record:

- `tool_name`: the tool being authorized
- `tool_call_id`: the tool call identifier
- `approved`: true/false decision
- `summary`: deterministic runtime-rendered summary (derived from the confirmation prompt)
- `approved_by`: copied from `api.ConfirmationDecision.RequestedBy` and intended to be a stable principal identifier (for example, `user:<id>`)

The event is emitted immediately after the decision is received:

- **Approved**: emitted before the tool executes.
- **Denied**: emitted before the denied tool result is synthesized.

Trusted hosts, audit stores, and session recorders should rely on
`tool_authorization` for who authorized which tool and when, rather than
inferring authorization from tool results. A host must select safe fields and
emit its own public authorization event before an end-user interface consumes
the decision.

**Runtime validation**

The runtime treats confirmation as a boundary and validates:

- The confirmation `ID` exactly matches the first pending identifier.
- Exactly one continuation response variant is present.
- `RequestedBy` is non-empty.

Notes:

- Templates read canonical JSON property names, such as `{{ .key }}`, rather than generated Go field names. Use `index` for optional properties.
- Confirmation templates (`PromptTemplate` and `DeniedResultTemplate`) are Go `text/template` strings
  executed with `missingkey=error`. In addition to the standard template functions (e.g. `printf`),
  Goa-AI provides:
  - `json v` → JSON encodes `v` without manual quoting or number conversion.
  - `quote s` → returns a Go-escaped quoted string (like `fmt.Sprintf("%q", s)`).

---

## Hooks and Streaming

### Hook Bus

The runtime publishes events to an internal bus (`hooks.Bus`). Default subscribers
handle memory persistence and stream forwarding.

**Determinism note:** When using a durable workflow engine such as Temporal,
workflow code must be deterministic and must not trigger external I/O. The
runtime therefore routes every durable state change through the single
`runtime.store` activity. That activity stores run metadata, checkpoints, and
ordered records outside the workflow thread, then sends newly inserted hook
records to subscribers. Activities and other non-workflow code can perform I/O
directly.

**Event types:**

| Event | When |
|-------|------|
| `RunStarted` | Run begins; its stored payload contains `ParentRunID`, optional `PredecessorRunID`, and `Labels` |
| `RunCompleted` | Run finishes (success, failed, canceled); carries the run's start labels |
| `RunSuspended` | Workflow ended with a versioned checkpoint and ordered pending input |
| `RunPhaseChanged` | Phase transitions (planning, executing_tools, etc.) |
| `PromptRendered` | A successful recorded prompt render is accepted into a run |
| `ToolCallScheduled` | Tool activity scheduled |
| `ToolResultReceived` | Tool completes |
| `ToolCallUpdated` | Parent tool discovers more children |
| `AssistantMessage` | Final assistant response |
| `PlannerNote` / `ThinkingBlock` | Planner reasoning |
| `AwaitClarification` / `AwaitExternalTools` | External-input requests |
| `PolicyDecision` | Policy evaluation result |
| `Usage` | Token usage report |
| `ModelOutputRejected` | Fingerprints a model-output rejection before execution or presentation |
| `PlannerOutputRejected` | Fingerprints a planner result rejected after model output was accepted |
| `ChildRunLinked` | Agent-as-tool child run link |

Every response or stream rejected by the model boundary attempts to publish
this event. A planner result rejected after model calls finish does not publish
a model-output event. A durable publication failure is fingerprinted and joined
to the terminal `planner.OutputContractError`; it does not make inference
retryable.
`ModelOutputRejectedEvent.ReasonSHA256` and `ReasonSize` identify the private
validation-cause text without copying that text into Temporal or the run log.
Public error text remains fixed and generic; the fingerprint preserves durable
distinction between different causes without storing either cause.
`OutputValidationKind` is present only when an exact
`model.OutputValidationError` caused the rejection. Its nine closed values are
`response_shape`, `output_bounds`, `tool_identity`, `tool_arguments`,
`tool_choice`, `structured_output`, `output_limited`, `stream_protocol`, and
`usage`. Because the remote model gateway validates `OutputValidationKind`
against a closed enum, upgrade gateway clients before or together with gateway
servers that emit `output_limited`; older gateway clients reject unknown enum
values.
Planner-authored policy rejections and older records leave it empty.
`ModelResponsePresent` distinguishes a complete response from a
chunk-level failure. `ModelResponseFingerprintVersion` identifies the stable
encoding when `ModelResponseSHA256` is present; both are empty when no digest
could be computed. `ModelResponseSHA256` identifies the complete response from
the earliest-started model call that rejected output, and `ModelResponseSize`
reports its encoded bytes. Version 1 encodes the raw complete response before
any ownership copy and covers every `model.Response` field and closed
`model.Part` variant, including malformed raw tool bytes that JSON cannot
represent. Ordinary Go field reordering therefore does not change the digest;
metadata struct fields are ordered by name, and their tags and anonymous-field
status remain part of the identity. Empty digest and zero size with
`ModelResponsePresent=true` mean a complete response used metadata outside the
encodable contract; the terminal rejection is still recorded without treating
it as a missing response. Valid numeric counts in a rejected usage chunk remain
part of aggregate usage, while the invalid model identity is discarded. Raw
model content is not part of the run-log contract; deployments that need it
capture it through provider observability rather than Temporal payloads, hook
records, or a second runtime-owned content store.

### Custom Subscribers

```go
sub := hooks.SubscriberFunc(func(ctx context.Context, evt hooks.Event) error {
    switch e := evt.(type) {
    case *hooks.ToolResultReceivedEvent:
        log.Printf("Tool %s completed in %v", e.ToolName, e.Duration)
    }
    return nil
})

subscription, err := rt.Bus.Register(sub)
if err != nil {
    return err
}
defer func() {
    if err := subscription.Close(); err != nil {
        panic(err)
    }
}()
```

### Stream Sink

The `stream.Sink` interface delivers typed runtime events to a trusted host:

```go
type Sink interface {
    Send(ctx context.Context, event Event) error
    Close(ctx context.Context) error
}
```

**Stream event types:**

| Event | Payload |
|-------|---------|
| `prompt_rendered` | `PromptRenderedPayload` (`prompt_id`, `version`, `scope`) |
| `tool_start` | `ToolStartPayload` (tool_call_id, tool_name, payload) |
| `tool_end` | `ToolEndPayload` (`call_run_id`, result, error, duration, telemetry) |
| `tool_update` | `ToolUpdatePayload` (expected_children_total) |
| `tool_output_delta` | `ToolOutputDeltaPayload` (incremental remote-tool output) |
| `assistant_reply` | `AssistantReplyPayload` (text) |
| `planner_thought` | `PlannerThoughtPayload` (live planner notes and provider thinking for a trusted host to translate) |
| `await_clarification` | `AwaitClarificationPayload` |
| `await_external_tools` | `AwaitExternalToolsPayload` |
| `usage` | `UsagePayload` (one model call's [token usage](#token-usage) with its model) |
| `workflow` | `WorkflowPayload` (phase, status, error_kind, retryable, error, debug_error) |
| `child_run_linked` | `ChildRunLinkedPayload` (child run link) |

### Stream Profiles

Control which events a sink receives:

```go
// Trusted host events, including live thinking
stream.RuntimeHostProfile()

// Restricted diagnostics (all events; child runs linked)
stream.AgentDebugProfile()

// Metrics only (usage, workflow)
stream.MetricsProfile()
```

### Workflow payload contract (phases, terminal status, and errors)

The runtime emits:

- `RunPhaseChanged` hook events for **non-terminal** phase transitions (`planning`, `executing_tools`, `synthesizing`, etc.)
- one terminal hook event per workflow: `RunCompleted` for completion, failure,
  or cancellation, and `RunSuspended` for external input

The stream subscriber translates these into `workflow` stream events:

- **Non-terminal updates** (from `RunPhaseChanged`): `phase` only.
- **Terminal update** (from `RunCompleted` or `RunSuspended`): `status` +
  terminal `phase`, followed by `run_stream_end`.

`RunCompleted` carries `Labels`: the run-scoped labels provided when the
run started (`RunInput.Labels`), nil when the run had none. Completion
subscribers can attribute the terminal outcome (for example, call back into the
service that owns the run's source entity) without maintaining their own
runID-to-identity map. The same labels are exposed on `run.Snapshot.Labels` for
polling readers, replayed from the durable `RunStarted` record, so the identity
also remains available for suspended workflows and survives process restarts
on both engines. Labels merged by policy decisions
mid-run are not included; they remain observable via `PolicyDecision` events.

Terminal status mapping:

- `status="success"` → `phase="completed"`
- `status="failed"` → `phase="failed"`
- `status="canceled"` → `phase="canceled"`
- `status="suspended"` → `phase="suspended"`

Cancellation is not an error:

- For `status="canceled"`, the workflow payload must not include a user-facing `error`.

Failures are structured:

- For `status="failed"`, the workflow payload includes:
  - `error_kind`: stable classifier (provider kinds like `rate_limited`, `unavailable`, or runtime kinds like `timeout`/`internal`)
  - `retryable`: whether retrying may succeed without changing input
  - `error`: **user-safe** message suitable for direct display
  - `debug_error`: diagnostic error text; the application decides who may see it

### Local model-request rejections

Use `model.NewRequestValidationError(cause)` when application-side validation
rejects a model request before a provider accepts it. For example, a remote
model adapter can restore this type from its service's explicit request
validation error. The required cause remains available through `Unwrap()` and
its complete diagnostic is returned by `Error()`. The type does not carry a
provider name, HTTP status, retry setting, or recovery instruction.

This is an explicit classification, not a rule for all errors before model
output. Do not wrap network, observer, cancellation, or provider failures in
this type. Existing validators and adapters retain their current behavior
unless their owner deliberately identifies a local request rejection. Genuine
provider rejections continue to use `model.ProviderError`; invalid model or
planner output keeps its separate output-validation contract.

The runtime records kind `model_request` with `Retryable: false` and no provider,
operation, provider code, or HTTP status. The default summary is “The AI request
could not be prepared.” Applications can override `hooks.PublicErrorModelRequest`
at process startup like the other public error messages. `DebugMessage` retains
the complete diagnostic. Neither tool execution nor a nested agent converts the
error into a model correction or a retry. If an earlier model call in that
planner activity already published text, the workflow preserves that text before
returning the same terminal classification.

A planner can deliberately provide a per-request safe message through an error
that implements `RunFailure() *run.Failure`, wrapped in
`model.NewRequestValidationError`. Return kind `model_request`, `Retryable: false`,
no provider facts, and nonempty `Message` and `DebugMessage`. For example,
`Message` can say “The query option is invalid.” while `DebugMessage` explains the
private validation cause. The application owns making `Message` safe to show;
the runtime never promotes the cause's `Error()` text to a public message.

For this explicit planner rejection, the activity returns the existing
`PlanActivityOutput.PlanningFailure` value even before any assistant text is
published. The workflow saves the supplied failure before returning its terminal
error. This applies to both `PlanStart` and `PlanResume`. It does not preserve
custom messages in arbitrary tool errors, child-workflow error transport, or
model gateway errors. Without valid explicit details, the existing path remains:
a rejection before published text returns its original activity error, while a
failure after published text keeps the existing text-preserving result. Details
with another kind, retry permission, provider facts, or missing required text do
not opt into the new path. Provider failures, cancellation,
deadlines, and ordinary errors retain their existing paths.

This uses the existing activity-result shape and reader. Recorded activity
failures keep their saved behavior during replay; they are not rewritten with a
new message. Rollback loses this behavior for newly executed validation calls,
while saved `PlanningFailure` values remain readable by workers that already
support that result variant. No regeneration or stored-data conversion is needed.

Temporal stores an ordinary request-validation activity error as
`goa_ai.request_validation_error`, with
`NonRetryable: true` and complete valid diagnostic text in the existing message.
It carries neither details nor a cause object. Readers reject a saved instance
that is retryable, has details or a cause, or has invalid UTF-8. Normal diagnostic
encoding and external failure-size limits still apply; no new text limit is
introduced. Existing saved provider, output, generic, and cancellation failures
are not reinterpreted.

Upgrade workers before an adapter starts producing this new type. Older workers
do not recognize its saved classification and must not process histories that
contain it, including during rollback. There is no database migration, generated
API change, or compatibility mode; route affected histories only to upgraded
workers. Upgrading does not relabel earlier saved failures.

#### Locally measured request byte capacity

An adapter may return or wrap `model.ErrRequestByteCapacity` when it measures
the complete request and proves that it exceeds a known local byte allowance
before remote inference dispatch. The marker is already a
`RequestValidationError`; wrapping it adds diagnostics while preserving terminal
classification and `errors.Is`. The adapter owns the encoding and its allowance.
The framework adds no byte limit, image count rule, or transport measurement.

The fact belongs to that exact request, including its text, images, tools and
settings. An image can fit one request while the complete request with another
image or larger tool definitions does not. This is separate from
`model.ErrImageSourceCapacity`, which concerns a selected image's allowance
during source resolution. Do not infer either marker from image presence,
estimated tokens, remote status codes, diagnostic text, or unknown provider
capacity. Other request-validation, provider, authorization, missing-data,
checksum, network, output and cancellation errors retain their meaning.

The existing history policy recognizes the request-byte marker only where it
already handles image capacity: the initial count can trigger compression,
adding optional older turns can stop, and a summary can be counted with fewer
older complete turns within its declared source coverage. All system messages,
the complete newest turn structure (`ToolUseID`, `IsError`, `Blocks`, error tool
results, and non-tool parts), and fixed request settings stay present. When the
newest turn alone (or the summary plus newest turn) exceeds
`model.ErrRequestByteCapacity` and carries compactable successful
`ToolResultPart` payloads, `Compress` progressively compacts those
`ToolResultPart.Content` values in a cloned turn copy before failing. Failure to
admit that required request when no compactable tool results exist—or when
minimal `{compacted:true}` stubs still exceed the allowance—ends the operation.

The summary-generation request retains all selected original evidence, including
native images, without dropping messages, omitting media, or splitting the
request. Quoted successful `ToolResultPart.Content` payloads in the summary
prompt are bounded to `256 KiB` (`4 * transcript.MaxToolResultContentBytes`) and
step down locally if summary generation hits `model.ErrRequestByteCapacity` or
the summary model's context window limit. Byte-capacity failures caused by
non-compactable evidence (such as native images or plain text), or remaining at
minimal compaction stubs, end work without generating another summary. Final
completion and stream calls are independently admitted by the adapter: an
earlier successful token count does not authorize them.

This marker uses the existing saved request-validation error format and requires
no data conversion or generated API change. Its identity is used locally during
history selection, not reconstructed from saved diagnostic text. Workers that
already support request-validation failures retain their terminal meaning; the
older-worker upgrade requirement above still applies.

### Diagnostic ownership and transport

Applications decide what their instrumentation stores and exposes. The runtime
passes the original error object to the application-supplied tracer; it does not
replace that object with a failure category. Existing tool spans pass the
`ToolError` owned by the completed hook event, including its nested `Cause`.
Its normal `Error()` string and span status contain the top-level message. A
custom tracer may inspect the causes without changing model-facing wording.

The `planner.plan_start` and `planner.plan_resume` spans include runtime result
validation and preparation for workflow transport. They record a rejected
planner operation even when the activity returns a successful transport value
containing failure metadata. The original error is retained locally until the
span records it once, before the activity returns to its engine. Temporal
activity wrappers also offer their original returned errors to the configured
engine tracer on the existing activity span, before error conversion. Workflow
replay does not emit these activity diagnostics. Cancellation keeps its existing
non-failure treatment.

New `OutputContractFailure`, `ModelOutputRejected`, and `PlannerOutputRejected`
records carry `ReasonVersion="goa_ai.rejection_reason.v2"`. `Reason` contains
the exact selected cause text identified by the existing `ReasonSHA256` and
`ReasonSize` when that text is valid UTF-8, without a per-reason length cutoff.
Otherwise `Reason` is empty and `ReasonOmitted` is `invalid_utf8`. New records
never omit a reason solely because it exceeds the former 3,072-byte allocation.
Retained text has an empty omission value. An empty reason with
size zero and the empty-text digest is valid retained text. Readers validate
the version, closed omission values, size, and canonical fingerprint; the
invalid-encoding classification is the writer's assertion because the omitted
bytes cannot be reconstructed from their digest.
The fingerprint still covers the original selected text, not a new rendering of
an arbitrary error graph. Diagnostic text never becomes correction guidance or
an accepted model response. Failure classification, retryability, publication
order, token accounting, and recovery budgets are unchanged. After assistant
text has been published, the failure's internal `DebugMessage` also retains
complete valid text. Customer-facing `Message` summaries do not change.

New provider, generic, output-contract, and invalid-reserved Temporal failures
use the application types `goa_ai.provider_error.v3`,
`goa_ai.generic_error.v3`, `goa_ai.output_contract_error.v3`, and
`goa_ai.invalid_reserved_error.v3`. This uniform type version selects the
concrete saved details before decoding; no redundant details version is needed.
Provider and generic details use exact plain string fields rather than
length-limited text/hash replacements. Their former per-field and independent
4,096-byte details allocations do not apply to these current types.

The outer message preserves complete valid rendered error text. A known
output-contract error uses its owned cause; when that cause is directly a model
validation error, it uses that
validation error's diagnostic cause. The runtime does not search arbitrary
wrapped or joined graphs to choose a different owner. Provider fields retain
their previous meanings; a reconstructed provider cause contains diagnostic
text, not the original SDK error object. Custom application details and native
cause structure are available to the application tracer before conversion but
are not serialized by this contract. Actual retention depends on the application's
instrumentation, not on a framework guarantee of another full copy.

Direct validated Temporal errors remain idempotent. Wrapping a current generic
error with new context retains that rendered context while preserving its
owned message, type and retryability. Historical types keep their previous
re-wrapping rules, including the distinction between generic v1 and v2 details.
Fresh errors never use historical writers. Invalid UTF-8 in a new diagnostic or
string field becomes an explicit unavailable-text notice with its original hash
and byte count; it is not silently replaced with Unicode replacement characters.
The promise is exact valid text, not arbitrary byte storage. SDK decoding still
uses its configured concrete-details converter, not the workflow argument codec.

Whole workflow argument/result payloads remain subject to the existing 1 MiB
aggregate value limit, including all accompanying fields and encoding overhead.
If a planner result cannot fit, the existing explicit transport-budget failure
is returned; this does not claim to persist the oversized original reason.
Error-graph traversal bounds remain unchanged and are not message allocations.
On the planner/activity paths described above, the original error object has
already been offered to the application tracer. Errors created in workflow code
are converted without replay-time telemetry; no original-object capture is
promised for those errors.

Native Temporal failure objects use a separate SDK failure converter. Its default
converter does not apply the workflow argument/result 1 MiB allocation to the
outer message or details. This change adds no native failure-size cap, resizing,
or replacement retry policy. A configured application `FailureConverter` stays
application-owned; its encoding errors, including SDK panic behavior for rejected
details, are not intercepted by the error wrapper. Local SDK round trips prove
submitted text, not Temporal server acceptance.

Temporal's deployment-specific request/history limits can reject large native
failures, and pending activity retry state may retain a server-shortened failure.
That retained retry-state limit is distinct from terminal failure history.
The application tracer and its exporter/backend also have their own sampling,
batching and size limits. Full framework text does not guarantee unlimited
storage, delivery, or recoverability of previously omitted text.

**Worker upgrade restriction:** new workers accept legacy hash-only and v1
rejection records and the existing unversioned private Temporal types with their
v1/v2 detail formats. The v1 rejection allocation and size-before-encoding
omission rules remain exact historical contracts. Legacy replay does not add reason
text, change old rejection publication bytes, or invent discarded causes.
Already stored terminal failures retain their original bytes. A workflow that
reads historical rejection metadata but closes for the first time after the
upgrade writes the current terminal failure type. Replay acceptance does not
mean old and new terminal failure commands have identical encoded details.
Unknown reason/detail versions and mixed reason/fingerprint combinations are
rejected. Application type names outside the explicitly owned types retain their
existing custom-application behavior; no prefix-based type policy is introduced.
Old workers cannot consume the new reason versions or classify the new private
Temporal types correctly. Do not deploy new writers onto a task queue with
incompatible old readers. Use a
verified worker-versioning or drain-and-replacement procedure before rollout;
none is supplied by this code change. Rollback must retain workers capable of
reading every format already written. Legacy decoders remain required while any
retained run records or Temporal histories contain old forms. Remove them only
after verified retirement or migration of all such records and histories, not
merely after replacing workers.

## Policy Enforcement

Policy engines decide which tools are available each turn and enforce caps.

### Policy Engine Interface

```go
type Engine interface {
    Decide(ctx context.Context, input Input) (Decision, error)
}
```

**Input:**

```go
type Input struct {
    RunContext    run.Context        // Run identifiers and labels
    Tools         []ToolMetadata     // Candidate tools
    RemainingCaps CapsState          // Current execution budgets
    Requested     []tools.Ident      // Explicitly requested tools
    Labels        map[string]string  // Context labels
}
```

**Decision:**

```go
type Decision struct {
    AllowedTools []tools.Ident      // Tools permitted this turn
    Caps         CapsState          // Updated execution budgets
    DisableTools bool               // Force final response
    Labels       map[string]string  // Labels to propagate
    Metadata     map[string]any     // Audit trail data
}
```

### Caps State

```go
type CapsState struct {
    MaxToolCalls           int
    RemainingToolCalls     int
    MaxRecoveryTurns       int
    RemainingRecoveryTurns int
}
```

The runtime passes each policy engine a positive `MaxRecoveryTurns`, using the
agent setting or the framework default. A policy decision may leave both
recovery fields at zero to keep the current state unchanged. Otherwise,
`MaxRecoveryTurns` must be positive and `RemainingRecoveryTurns` must be
between zero and that maximum; the runtime rejects an invalid decision.

### Per-Run Policy Overrides

Callers can override policy for specific runs:

```go
client.Run(ctx, "session-1", msgs,
    runtime.WithRunID("run-1"),
    runtime.WithRunMaxToolCalls(5),
    runtime.WithRunMaxRecoveryTurns(2),
    runtime.WithRunTimeBudget(2*time.Minute),
    runtime.WithRestrictToTool(tools.Ident("helpers.search")),
    runtime.WithTagPolicyClauses([]runtime.TagPolicyClause{
        {AllowedAny: []string{"safe", "read-only"}},
        {DeniedAny: []string{"destructive"}},
    }),
)
```

`TimeBudget` counts active planner and tool work. Time between a suspension and
its continuation does not consume that budget. `FinalizerGrace` extends the Budget deadline into the Hard
deadline. A final planner activity that starts when Budget expires therefore
has at most that grace; earlier policy-triggered finalization may also use the
remaining Budget. Terminal event persistence runs afterward under its own
completion context. The default grace is 10 seconds; use
`runtime.WithRunFinalizerGrace` to override it for one run.

Tag filtering is applied twice with the same predicate:

- before planner prompting via `PlannerContext.AdvertisedToolDefinitions()`
- before tool execution as an invariant check

### Runtime Policy Override

Override registered agent policy in-process:

```go
err := rt.OverridePolicy(agent.Ident("service.chat"), runtime.RunPolicy{
    MaxToolCalls:     10,
    MaxRecoveryTurns: 2,
    TimeBudget:       5 * time.Minute,
})
```

---

## Memory and Stores

### Memory Store

Persists run transcripts for planner context and observability:

```go
type Store interface {
    LoadRun(ctx context.Context, agentID, runID string) (Snapshot, error)
    AppendEvents(ctx context.Context, agentID, runID string, events ...Event) error
}
```

**Event types:** `user_message`, `assistant_message`, `tool_call`, `tool_result`,
`planner_note`, `thinking`.

The runtime automatically subscribes to hooks and persists events when a memory
store is configured.

### Runtime Store (`storage.Store`)

The runtime requires one store for published initial history, run metadata,
continuation checkpoints, and ordered run records. The host's concrete
repository also owns session creation,
ending, listing, and permanent deletion, but those administrative operations are
not part of the worker-facing `storage.Store` interface. A host may put that
repository behind a Session service and give agent workers a `storage.Store`
adapter built on the service's generated typed client. Agent workers must not
open or share the Session service's database.

`BeginRunSeed` registers one candidate under the original operation and attempt.
`AppendRunSeed` writes exact keyed history records, then compiled-result parts.
`PublishRunSeed` accepts only the complete history and compiled suffix together.
A per-operation decision selects at most one winner. Other attempts cannot
replace it; changed original command/owner identities reject. Exact record
retries preserve bytes and assigned positions. Source references stay within the
same Session. A next-turn reference names the terminal record of a run that
completed or failed by timeout, which `lifecycle.ValidateNextTurnSource` checks;
a continuation names a suspended run's exact saved position.

`FindRunPreparation` returns the accepted manifest or explicit absence.
`SettleRunPreparation` shares publication's atomic decision: it returns the
winner or leaves a durable rejection for that exact attempt. Rejection before
Begin also blocks a late Begin. Private attempt state remains owned by the
Store and is removed with its Session; it is never model-visible.
`ListRunPreparationRecords` returns only compiled-result parts, while
`ListRunSeedRecords` returns only history. Neither accepts an unpublished body.
Neither preparation nor publication creates an accepted engine run.

The runtime groups whole messages into canonical literal arrays while they fit.
When one message cannot fit alone, its exact array bytes use contiguous
`SeedRecord.LiteralPart` values. Each part has nonempty binary `Data` and required
`Final`; false remains present on the wire. A part is not a message and need not
contain independently valid JSON or UTF-8. Only the completed literal is decoded.
The new JSON field is `literal_part` and is omitted on complete literal records.
Complete literals retain their original bytes, record grouping and positions.

Each complete encoded seed command must fit the inclusive 1,000,000-byte
storage-command limit, including the activity envelope, converter metadata and
base64 expansion. Capacity is derived from that command's actual framing.
Seed pages include record IDs and the continuation cursor within the inclusive
1,000,045-byte logical JSON limit. A larger logical history uses multiple
commands and has no new run-wide or per-image size cap. Existing model-request,
activity, provider and host-transport limits remain separate.

Stores apply literal ordering and closure checks atomically with append and
publication. Once a nonfinal part is accepted, only the next part can follow;
whole literals, source references, compiled-start parts and publication reject
until a final part closes that literal. An exact duplicate retains its original
position even after later writes or publication. Changed bytes or `Final` under
the same key conflict. No extra fragment identity, count or durable state is
needed: the last accepted record identifies whether a literal is unfinished.

`transcript.LiteralDecoder` is the common pure codec for host copy readers and
runtime replay. Feed ordered parts to `Append`; it returns no messages until
the final part passes the canonical message codec and complete UTF-8 validation.
Call `Finish` before another content kind or the selected history end, never
merely at a page boundary. Incomplete or malformed literals return errors and
must not escape as partial history. Full transcript validation still checks
tool-call/result relationships after all selected messages are assembled.
The decoder grows only with actual received bytes, not an untrusted declared
length. It checks cancellation between bounded parts.

Host adapters must preserve the explicit literal-part branch, enforce the same
closed record shapes, ordering and publication rules, and return bounded pages.
Workers and host readers must support this branch before accepting fragmented
preparations. Existing whole literals need no rewrite; old readers cannot read
new fragmented literals. This does not change Prepared v3, checkpoint v9,
`SeedEndID`, compiled-request suffixes or their existing adoption requirements.

`LoadRunSeed` reads only
an exact publication; `ListRunSeedRecords` returns bounded ordered records and
an owner-assigned continuation position. Every page must advance. The common
transcript reader iteratively expands references without rebuilding each
ancestor's complete history. System/reasoning exclusions compose across links:
a later turn cannot restore content excluded by an earlier turn.

The accepted run's existing start transaction checks and attaches its exact
publication without writing initial messages again. Publication, appends and
start serialize with Session purge. Purge removes even unpublished and
unsubmitted seeds and prevents delayed writes from recreating the owner. Failed
preparation may leave inaccessible partial records. Explicit settlement prevents
an abandoned attempt from publishing; accepted bodies remain recoverable. There
is no implicit expiry that could delete pending user work.

Planner and child-preparation activity inputs carry `HistoryEndID`, the exact
committed end record for their source run. They do not carry `Messages`.
Implement `ListRunTranscriptRecords(ctx, runID, throughRecordID, afterRecordID,
limit)` to check that the run and end record exist, validate any nonempty cursor
as a transcript record within that prefix, and return only transcript seed and
append records in commit order. Apply the end bound and record types in the
storage query before paging. Bound each response by count and bytes and reject
a read whose owner was purged. Never substitute a newer position.

The in-memory provider returns at most 512 records and an inclusive 1 MiB sum
of record payload bytes per page, checking both limits before copying records.
A single larger host-written record returns a permanent `storage.ContractError`;
ordinary runtime transcript records are capped at 1,000,000 bytes and fit.
The selected history can span any number of pages.

The workflow advances its position only after an existing transcript write
succeeds. Activities load all messages through that position, including native
provider metadata, before calling the planner or child validator. A retry uses
the same position even if later messages now exist. Finalization adds its
instruction inside the activity; it does not append that instruction to saved
history. Full-history memory remains proportional to the selected transcript.

Prepared v3 references the exact accepted preparation; workflow input references
its published history. Checkpoint v9 replaces
only prior history with its exact saved position; active response, tool, native,
pending, recovery and nested control fields retain their existing meaning and
budgets. Historical reporting validates public saved facts and the opaque
checkpoint digest without restoring private execution state. Missing-result
repair and actual continuation restoration require the current format.

Old accepted workflows must keep their original execution semantics and workers.
Before rollout, separately inventory and settle or convert old unsubmitted
prepared requests, pending resumes, accepted answers, nested checkpoints and
missing completion delivery. A lease timeout does not prove non-submission.
Changed checkpoint bytes require a new digest-derived ID; changed prepared input
changes its engine recipe. This implementation has no old prepared/checkpoint
decoder, alias, automatic repair or dual mode. Existing canonical literal
transcript records remain literal records, not a compatibility representation.

Lifecycle commands store the state change and matching records together:

- `StartRootRun` always stores `RunStarted` after the engine accepts the
  workflow. If the Session has already ended, it then stores `RunCompleted`
  with canceled status. A continued run puts the run whose planner state it
  restored in the `RunStarted` record.
- `StartChildRun` always stores `ChildRunLinked` followed by `RunStarted`. If
  the Session has already ended, it then stores `RunCompleted` with canceled
  status.
- `StartOneShotRun` gives sessionless work the same durable run metadata and
  stores `RunStarted`.
- `StartOneShotChildRun` atomically stores `ChildRunLinked` on a running
  sessionless parent and `RunStarted` on its sessionless child.
- `StartSynchronousRun` stores a sessionless callback's prepared start before
  invoking application code. It takes `SynchronousRunStart` and reuses
  `OneShotRunStartResult`. Each retry must contain the same timestamp, owner
  identity, published `SeedEndID` and complete event. It has no engine-request
  digest and makes no promise to reconnect a new invocation to earlier work.
- `RecordRunCancellation`, `RecordRunSuspension`, and `RecordRunTerminal` each
  store the run change and its matching record atomically.
- `AppendRunRecord` stores ordinary records and returns the session state
  observed in the same write. Streaming therefore never needs a second session
  lookup to decide whether the record may be published.

Exact start retries return the original immutable `StartOutcome` and ordered
record identifiers. All five operations require `RunStatus`, read from
the run in the same Store transaction or lock that selects those records.
Child results describe the child, not its parent. An exact retry must return
the stored current status, even after the run closes. One-shot results keep
their existing shape apart from this required field; their original outcome
is always `proceed`.

The four engine commands require `RequestDigest`: a 32-byte value other than all zero,
supplied by `WorkflowContext.StartRequestDigest`, not computed by runtime or
host code from Run labels or selected input fields. The Store atomically binds
that complete accepted request to its first actual start, original record
keys and execution owner. The engine/synchronous owner distinction is explicit
and permanent for the Run lifetime. Either kind conflicts with the other's
Run ID even when all visible metadata, timestamps and events match. Do not
infer a synchronous owner from an absent legacy digest.

After a Run closes, a new engine execution with the same accepted request can
select the original start at its original time. The Store checks the digest,
complete non-time candidate content, original start and parent-link meaning,
original record IDs, and matching suspension or terminal facts together.
It returns the original records and current status without writes. Missing
or corrupt proof is an error. For a still-running Run, the complete original
command and timestamp must match; the digest does not permit resumption by a
new execution. Synchronous starts always require exact command equality,
including time, whether the Run is running or closed.

Every start still validates its exact published initial history and owner in
the same Store operation. Closed selection compares `SeedEndID` with the
original Run; missing, unpublished, changed or purged history remains an error.
The engine digest covers the accepted input containing that position. It does
not replace publication checks or the digest used to verify compiled bytes.

Callback applications construct `NewSynchronous(store, registry, bus)` and call
`SynchronousRuntime.RunOneShot`. The required `storage.SynchronousStore` exposes
only callback preparation, empty-history publication, synchronous start, prompt
append, metadata read, and terminal write. It does not embed the engine Store.
The supplied `*prompt.Registry` remains available as `PromptRegistry`; supply an
existing `hooks.Bus` to retain local observer behavior. Missing dependencies
fail construction. Callbacks do not submit workflows, create Sessions, suspend,
or claim engine acceptance.

Migrating a callback caller means replacing its Runtime constructor with
`NewSynchronous`, supplying the existing prompt registry and hook bus, and keeping
the same `OneShotRunInput` and callback. An application using both execution kinds
constructs both runtimes; each receives only the store capability it requires.
Store implementers keep historical synchronous start records and their empty
engine proof unchanged. Never infer the synchronous kind from a missing legacy
digest or submit historical callbacks to engine repair.

`RunOneShot` publishes empty history and its immutable synchronous command
before invoking the callback. Lost begin, append, publish or start replies use
the existing storage retry rule with the same command, attempt, bytes and
timestamp. General caller preparation retains its context-aware behavior.
PreparedRun references, compiled envelopes, checkpoints, and rendered prompt
facts keep their existing owners. Retained format names do not make old nested
run inputs compatible with the required Subject representation; the stored-data
upgrade described below still applies.

Every common Run input, output, start, metadata record, seed, preparation,
hook record, and snapshot carries the required generated `Subject`. It selects
one actual Agent or a service tool plus its configured Registry source.
Agent-specific planner inputs, model-history checkpoints, and child Agent
identifiers keep their Agent meaning. See [Run subjects](run-subjects.md) for
construction, ownership, and the breaking stored-data upgrade.

Changed run, subject, session, or parent identity returns
`session.ErrRunConflict`. A record whose full subject or session differs from
its stored run returns `storage.ErrRunRecordOwnerMismatch`.

Every mutation method returns `storage.ContractError` when repeating the same
command cannot succeed, including stored-state conflicts and invalid record
ownership. Custom stores must preserve this classification with
`storage.NewContractError`. Temporary database and network failures remain
ordinary errors so the storage activity can retry them.

Workflow code reaches the store through one `runtime.store` activity. Its
`StorageActivityCommand` sets exactly one of `Append`, `RootStart`,
`ChildStart`, `OneShotStart`, `OneShotChildStart`, `SynchronousStart`,
`Cancellation`, `Suspension`, `Terminal`, `SeedBegin`, `SeedAppend`, or
`SeedPublish`.
`StorageActivityResult` sets exactly the same field and no other field. The
runtime rejects empty commands, multiple commands, empty results, multiple
results, and a result field that does not match the command. This explicit
shape prevents the activity from guessing an operation by inspecting event
types.

Each start result requires a known `RunStatus`: `running`, `suspended`,
`completed`, `failed`, or `canceled`. The runtime validates the complete
selected result before publishing any hook:

| Original decision and current state | Publication and execution |
| --- | --- |
| `proceed`, `running` | Existing start publication and execution continue. |
| `proceed`, any closed state | No start or parent-link publication. Execution returns `engine.ErrWorkflowCompleted`. |
| `stop`, `running` | The accepted workflow settles inherited work before storing its terminal result. |
| `stop`, `canceled` or `failed`, original records | No new publication or execution; preserve the actual cleanup outcome. |
| Missing status or inconsistent result | The result is rejected before publication or execution. |

`stop` is valid only for Session root and child starts. It requires
`CancellationReason == "session_ended"` and the cancellation intent record.
`proceed` carries no initial cancellation reason. Its ordered record counts
are one for root/one-shot starts and two for child starts; `stop` adds one
intent record. Every record needs its committed ID and the existing
consistent Session status. Every closed start replay must report
`Inserted == false` for every start and parent-link record.

`ExecuteWorkflow`, its cancellation handler, and direct `RunOneShot` calls all
respect a closed `proceed` response. They do not schedule planner/tool work,
invoke the one-shot callback, append prompt or conversation records after that
response, accept a new cancellation, or replace terminal data. Initial history
is still published before start admission under the preparation contract.
An original `stop` response retains
its existing cancellation reason comparison. A `running` response describes
the Store operation's observation; it does not prevent later cancellation.

Both shipped engines stop workflow retries for `engine.ErrWorkflowCompleted`
and `engine.ErrWorkflowStartConflict`. A changed accepted request returns the
typed `WorkflowStartConflictError` with its Run ID. Temporal carries it through
activity, child and workflow failures as a nonretryable application error with
type `goa_ai_workflow_start_conflict`; normal engine handles recover the typed
error without exposing or guessing another request's content.
Direct and in-memory callers receive that error. Normal Temporal workflow
waits keep their existing backend error convention: the failure is a
nonretryable application error with type `goa_ai_workflow_completed`.
Cancellation updates retain their existing mapping back to the engine error.
Other activity nonretryable contract errors stop retries of that activity
input. They do not disable the host's workflow retry policy: a fresh workflow
attempt can obtain different prerequisite results and submit different input.
Missing or malformed saved start results are rejected before effects without
immediately repeating the storage invocation; they never default to running.

Root and child starts serialize with session ending inside the host store. An
active session produces running metadata. An ended session produces terminal
canceled metadata with reason `session_ended`, so planner and tool work cannot
begin. A sessionful caller must supply a
stable run ID. The engine binds that ID to the exact start request while the
backend can still query the execution. During that period, an exact retry
returns the original open or closed execution and a changed request returns
`WorkflowStartConflictError`. Temporal forces duplicate starts to return an
error and compares an engine-owned digest from workflow memo. The shared,
versioned digest frames the caller-submitted workflow name, task queue, input boundary
payload, run timeout, retry policy, and every sorted memo and search-attribute
entry with its payload metadata and bytes. The in-memory engine stores only the
fixed-size digest and executes a converter-produced input snapshot on its own
cancelable context. Every root and child request requires its engine workflow ID
to equal `RunInput.RunID`. A zero `engine.RetryPolicy` supplies no override.
Root requests retain the existing digest domain. Child requests use
`goa-ai-engine-child-start-recipe-v1` over their workflow, queue, exact
converter-owned input, timeout and retry policy. Both carry their digest in
the reserved `goa_ai_engine_start_recipe_v1` memo key; callers cannot set it.
The memo counts against the existing request budget.
When a request supplies a policy, `MaxAttempts` includes the first execution;
retry timing requires a positive `MaxAttempts` or `UnlimitedAttempts`. After
backend history expires, an engine may accept a new execution. Its first Store
command must select a matching closed Run or reject missing/different proof
before any agent effects. The Store owns this retained identity; the engine
does not add another durable registry.

Hook persistence has one owner. Start and lifecycle commands store their
selected records. Other durable hook events use `AppendRunRecord`. The hook bus
sees only newly inserted records. An active session's live stream also receives
exact activity retries after a failed delivery; stable event keys let the sink
return its original publication instead of creating a duplicate. The bus has no
second lifecycle writer.

#### Start-result history upgrade

Update every host Store implementation and transport adapter for all five
start operations. The four engine methods require `RequestDigest [32]byte`;
their activity commands require a length-32 byte slice, preserving invalid
wire lengths for rejection before conversion to the Store array. The separate
`SynchronousRunStart` and activity `SynchronousStart` contain no digest.
Bind the explicit execution owner and, for engine starts, the accepted digest
in the same durable operation as the first actual start. Retain these facts
for the Run lifetime and enforce cross-kind conflicts on every retry.
Use the existing canonical lifecycle validators for record meaning.

Return the required current `RunStatus` for all five methods. Update every
runtime worker and custom activity-result producer together. The field is
also required in `api.StartRunResult`; its JSON name is `RunStatus` and it is
never omitted. Model tool schemas, `RunInput`, prepared root request bytes,
and root digest encoding are unchanged. Store commands and private retained
identity change; each host owns its durable schema and installation plan.
The framework performs no migration or automatic backfill.

Previously saved activity results omit `RunStatus`. Decoding those results
does not authorize execution: the runtime rejects the empty value before
effects. Do not fill it with `running`, rewrite immutable activity history,
or replay old history on the new workers.
Old pending engine start commands also lack the required digest. Old saved
completed activities can replay from their recorded results without executing
the Store command; that does not establish a durable request binding. Missing
engine memo, missing stored digest, or missing execution ownership is an error.
Do not manufacture proof from labels, preparation time, a latest application
command or an arbitrary engine memo. Any retained-data conversion requires
separately verified original acceptance and record identity.

The host must prove committed durable selection, not only a consistent read.
A snapshot read followed by transaction abort does not establish majority
durability. The framework's in-memory lock tests do not prove a host database's
commit behavior.

Before switching workers, stop admissions, finish or cancel every old open
execution on its original worker, and settle every uncertain prepared start.
Verify that no open history still needs the old start-result contract. Keep
retained old histories with their matching binary for offline replay; do not
reset them onto new workers. Old workers likewise cannot decode new results
under their strict unknown-field rules. Worker routing must prevent either
version from taking the other's history. If the host cannot establish this
drain, it needs a separately designed temporary history transition before
upgrading.

This result requirement accompanies the current PreparedRun v3 reference and
checkpoint v9 contracts. It does not restore older executable formats or
change how initial history and compiled starts are published.

Prompt references and child relationships are derived from canonical ordered
records. `RunMeta` does not duplicate those values. `ChildRunLinked` contains
the tool and call that created the child plus the child run and agent. The
record envelope names the parent run, parent agent, and Session.

`Runtime.ResolvePromptRefs(ctx, sessionID, runID)` requires the Session ID that
the caller has already authorized. The earlier form without `sessionID` has
been removed; callers must pass the expected owner when they upgrade. The
empty Session ID selects a sessionless one-shot run that the caller has already
authorized by its run ID. The method reports any other owner as missing, then
reads the requested run's records breadth-first across every predecessor named
by its one `RunStarted` record and every `ChildRunLinked` child reachable from
those runs.
The predecessor is the suspended run whose saved planner messages the
continuation restored. It must keep the same Session, agent, and root-or-child
identity as its successor and remain suspended. A child continuation may have a
new execution parent. The resolver loads that child's exact accepted history
publication once per continuation relationship and requires its owner, source
run and source position to match the continuation contract and the predecessor
named by `RunStarted`. Atomic child admission already checked the original tool
call against both exact parent links; prompt resolution does not scan parent
histories or reinterpret saved checkpoints. Each child must still keep the same
Session and match the child agent and execution parent named by its own link
record. A missing or mismatched related run, a relationship cycle, or more than
one start record is a stored-data error; it is
never skipped. A run admitted after its Session ended first has `RunStarted`
and cancellation intent. Its worker can finish saved child work before writing
an actual canceled or failed `RunCompleted` record. The resolver validates the
stored start and any final record against the run's owner, labels, status, and
cancellation reason. It reads saved predecessor and child relationships while
cleanup is pending and after it finishes. Ended-session admission cannot render
a new prompt, and rendering one is a stored-data error. The method collects each
`PromptRendered` reference once and visits each run once. These records show
which prompt versions and scopes contributed to the run. Exact rendered prompt
text remains in the published initial history or subsequent transcript records
and is not reconstructed from the prompt references. Workflow input names the
exact initial-history publication.

Child workflow IDs are single-use. Every second explicit issue is rejected for
open and closed children, including an otherwise identical request; Temporal
deterministic replay is not a second issue.

Cancellation provenance is written before engine cancellation. The first reason
is immutable for every run type. Cancellation metadata plus
`engine.ErrWorkflowNotFound` is an invariant error for an active run. If both
metadata and the workflow are absent, cancellation is idempotently complete. If
the run became terminal just before cancellation was recorded, cancellation is
also idempotently complete.

The ordered records are the canonical history used for introspection,
audit/debug UIs, continuation hydration, and compact `run.Snapshot` values.
Records are append-only until the host permanently purges their ended session.

Pages are always returned oldest-first. `Event.ID` and page cursors are
store-owned opaque strings: callers may retain and return them to the same
listing method, but must not parse them or derive time from them. A store must
keep that order stable independently of event timestamps.

The runtime exposes:

- `Runtime.ListRunEvents(ctx, runID, cursor, limit)` for cursor-paginated listing
- `Runtime.GetRunSnapshot(ctx, runID)` for a compact snapshot derived from replaying the run log
- `Runtime.EnsureChildRunLink(ctx, runID)` to validate and redeliver one
  session-backed child's exact stored parent link without delivering its final result
- `Runtime.EnsureRunCompletion(ctx, runID)` to store a completion missing from
  an active run or redeliver the exact result of a run that is already closed

The first two operations are read-only. They never infer or store a missing
terminal result. Normal workflow completion retries suspension and terminal
writes until the store accepts them. `EnsureRunCompletion` is a separate
operator command. For an active run, it verifies that engine history is closed,
retrieves the final workflow output and workflow error, and stores the missing
suspension or terminal record through a repair-only store method. For a closed
run, it validates and redelivers the exact stored result. If the workflow stores
a different final record while the command is running, the command reloads and
redelivers that stored winner instead of publishing its reconstructed result.
For a child run, it first validates the stored child start and redelivers the
exact stored parent link. This guarantees that stream consumers receive child
attribution before the terminal child event. A failure to retrieve the engine
result is returned to the operator and is never stored as the workflow's final
error.
`EnsureChildRunLink` lets a host restore nested links in parent-first order
before it redelivers final results in stored order. New child starts require a
running parent; exact retries of already stored child starts remain valid after
the parent stops.
Both ensure commands require `Runtime.WithStream` while the Session is active.
When the store response reports that the ensure command inserted the missing
completion, the runtime notifies the local hook bus once before stream delivery.
Retrying the command redelivers only the exact stored stream events. An ended
Session retains its durable result and suppresses stream delivery. The Session
status returned with the stored record decides whether delivery is required. An
event accepted while active remains due even if the Session ends during a retry.
The engine supplies one stable workflow completion time. A recovered record
uses that time, so a retry submits the exact same timestamp.
Every accepted lifecycle timestamp uses millisecond precision because runtime
records carry time as integer milliseconds. Stores reject finer timestamps
instead of changing them, so an exact retry always carries the same value.

Pass the required store as the first argument to `runtime.New`. Goa-AI provides
`runtime/agent/storage/inmem` for local development and tests. Production hosts
implement the same contract in their own durable repository.

The host's concrete store owns session administration. Ending prevents future
root and child work while retaining history. Purge rejects an active session or
one with active runs, permanently reserves the session ID, and then removes its
runs, checkpoints, and records. A production implementation may delete data in
bounded restartable batches after the durable reservation. Other sessions and
sessionless runs remain readable.

The run log is also the canonical hydration source for planner resumes:
`ToolCallScheduledEvent` stores the authoritative tool payload, and
`ToolResultReceivedEvent` stores the authoritative result JSON plus
planner-visible outcome metadata and server-only sidecars once. Planner
activity inputs now carry tool-call references only and reload canonical state
on demand instead of accumulating duplicated summaries in workflow history.
Hydration accepts the pair only when call ID, tool name, parent call, session,
agent, and scheduling run identity match exactly.

### Run Phases

Finer-grained lifecycle tracking for UIs:

```go
const (
    PhasePrompted       = "prompted"        // Input received
    PhasePlanning       = "planning"        // Planner deciding
    PhaseExecutingTools = "executing_tools" // Tools running
    PhaseSynthesizing   = "synthesizing"    // Final response
    PhaseCompleted      = "completed"
    PhaseFailed         = "failed"
    PhaseCanceled       = "canceled"
)
```

---

## History Policies

History policies prepare the actual request immediately before a model call,
preserving system messages and whole turns. A workflow can retain a summary of
verified original evidence without replacing its saved conversation.

### Complete history turns

`KeepRecentTurns`, `CompressAtTurns`, and `KeepMaxTurns` count complete response
exchanges, not individual message objects. One turn keeps all adjacent assistant
messages in a response together, including separate reasoning, text, and parallel
tool calls. The following tool-result message belongs to that same turn, even
when it also contains text. Subsequent result reminders stay with the exchange.
The original messages, parts, order, and provider signatures are unchanged.

A user request stays with its first response. A later assistant response after
completed tool results starts a new turn, so a long autonomous run remains
compressible even when it began with only one user request. A new ordinary user
request starts a new turn; a pending request remains intact. Adjacent text-only
assistant messages also stay together. Leading system messages are preserved
separately from these turns.

For example, seven calls delivered as seven adjacent assistant messages and one
user message containing their seven results form one exchange, not seven turns.
Retention and token-count candidates never begin partway through that exchange.
The existing transcript validator still owns matching call IDs and result
counts; history policies neither repair malformed messages nor relax validation.

Counting complete exchanges may summarize later than counting message fragments,
and the newest indivisible exchange may be larger. Configured thresholds and
token ceilings are unchanged: when an oversized newest exchange contains
compactable successful `ToolResultPart.Content` payloads, `Compress` compacts
them in a request-scoped copy; an oversized newest exchange without compactable
tool results (or still exceeding the ceiling at minimal compaction stubs) fails
explicitly.
This correction changes no public API, generated code, stored transcript, or
workflow command. Applications adopt it through their framework dependency;
there is no data migration, and older binaries retain their previous behavior.

### Context-window recovery

A selected provider response with `model_context_window_exceeded` means
generation stopped at the context window, even though the transport completed
successfully. Anthropic Messages and Bedrock Converse adapters mark this as
limited output. The designated planner model client requests workflow recovery
before passing that response to custom planner code. Raw runtime model clients
keep the canonical provider response available; the runtime applies the same
rejection when the planner selects it. Direct model clients outside the runtime
still expose partial responses normally.

The workflow accounts for the completed call's reported usage and preserves
text already delivered as a plain assistant message. None of that response's
tool calls execute. A replacement activity carries only the context-stop fact;
original messages and model/tool choices remain owned by their existing layers.
The next request uses the registered history policy with mandatory compaction.
`Compress` summarizes all older turns while preserving every System message
and the newest complete turn. It does this even when a local estimate was
below the ordinary trigger. A reused summary must replace additional original
messages unless every older turn is already summarized (or only one turn
exists), in which case `Compress` compacts newest-turn `ToolResultPart.Content`
payloads strictly below `ContextWindowNewestTurnBytes` down to minimal stubs.
In every case, the destination counter must report a strictly smaller input
count before another inference can start. Estimates remain estimates and do
not guarantee provider fit. Missing summary support, failed counting, a larger
summary, or already-maximal compaction stops explicitly without another request.
Custom policies must either return a valid summary replacing additional older
messages or apply valid newest-turn `ToolResultPart.Content` compaction with
those same strict progress properties.

Each replacement consumes the existing `MaxRecoveryTurns` budget; it does not
reset tool-call or time budgets, repeat accepted tools, or create another retry
setting. Cleanup failures and independent planner failures remain terminal. A
`max_tokens` stop alone retains its existing behavior. Generic HTTP 400
validation errors are not reclassified as context stops: they can represent
other invalid requests. Cached input still occupies context; Anthropic usage
reports uncached input, cache reads, and cache writes separately. Recovery
retains those reported values without treating an estimate as billing data.

There is no stored-transcript migration or model configuration change.
`ModelInvocationRecovery.ContextWindow` (along with
`ContextWindowNewestTurnBytes`) and workflow-level `> 1 MB` parallel tool-batch
compaction affect Temporal plan-activity payloads and workflow replay history. Keep
existing workflow executions on their original code and deploy matching updated
activity and workflow workers together on versioned task queues (or drain
in-flight runs before rolling back), using the engine's workflow versioning
contract. Old workers cannot interpret new recovery payload fields or replay
changed batch-compaction deltas. Rollback restores the earlier behavior for
newly started executions; executions already using the updated behavior must
retain their updated workers until completion.

### Preparing conversation messages

`PlanInput.Messages` and `PlanResumeInput.Messages` contain saved conversation
history. Planners may inspect it and build prompts directly. Reading history,
retrieving a model client, and choosing actions without calling a model perform
no history token counting or summarization. Runtime-owned automatic steps also
avoid that work.

When a planner calls `Complete` or `Stream` through a runtime model client, the
runtime applies the registered history policy to that actual request. Cache
defaults and original request validation run first; final request validation and
observers run after preparation. The policy receives the destination client's
counter, separately from any client configured to write summaries:

```go
type HistoryPolicy func(context.Context, *model.Request, model.TokenCounter, *HistorySummary) (HistoryResult, error)

type HistoryResult struct {
    Messages []*model.Message
    Summary  *HistorySummary
}
```

Each candidate count replaces only the request's messages. The selected model,
tools, thinking, cache, output settings, and other request fields remain intact.
The policy cannot accidentally count a different model's request merely because
that model writes the summary. Calls with different prompts or options are
prepared independently; there is no activity-wide cached request or token count.
A matching prior summary can replace its original evidence before that request
is counted. Saved transcripts and the caller's original messages are not rewritten.

Preparation uses the model call's context and cancellation. A counting or summary
error stops that call before destination inference and retains its full cause;
there is no alternate counter, second summary, or implicit retry. Replaying a
completed activity uses its recorded result rather than making fresh model calls.

**Custom planner migration:** replace the removed `PrepareMessages()` callback
with `Messages`, including direct planner tests and input conversions. Remove
the callback-only error handling; handle errors from the model call normally.
Custom history policies accept the actual `*model.Request`, destination
`model.TokenCounter`, and an eligible prior `*HistorySummary`. They return
`HistoryResult{Messages: preparedMessages}`; policies that cannot describe an
exact reusable summary leave `Summary` nil. The former
`WithTokenCounter` compression option is removed: counting belongs to the model
destination, while `HistoryModel` and `WithModelClass` select summarization.
Regenerate agent packages and upgrade custom callers with their goa-ai dependency.
This changes Go APIs and adds bounded summary state to planner activity inputs
and outputs. Their `Messages`, stored transcripts, public run inputs, and
suspension payloads remain unchanged; no stored-data migration is required.

Whole-turn retention, final-budget rejection, tool/result pairing, and retained
provider reasoning signatures remain unchanged. The policy now evaluates the
actual pending request rather than a pre-planner history approximation.

### Reusing a summary within one workflow

`HistorySummary` describes one exact prefix transformation:

- `SourceMessages` counts the original non-System messages supplied as summary
  evidence. `ReplacedMessages` counts the oldest non-System messages removed
  from the prepared request. Both end at complete older turns; newest remains
  exact. Source coverage can exceed replacement when summarized turns also
  remain in the exact tail.
- `Message` is the unchanged summary message inserted after leading System
  instructions. Every original System message remains in its original order
  among the other retained messages.
- `PolicyFingerprint` identifies the summary's content contract. Reusable
  content must depend only on its declared source and this fingerprint. The
  current policy receives the actual request and owns semantic invalidation.
  A custom policy depending on current tools or instructions must include those
  dependencies in its fingerprint or return only prepared messages.

The runtime verifies that a claimed summary reconstructs exactly the policy's
returned messages. It separately checks original source contents against saved
history and source positions against the actual request that generated the
summary. Both checks are required: prepending an instruction can shift numbered
source references without changing the source text. A planner that consistently
prepends instructions can still reuse its summary; the saved conversation need
not have those added instructions. A legitimate different request can compress
normally without producing reusable workflow state. No content search or
approximate matching reconnects changed evidence.

`Compress` first constructs the prior summary plus unchanged instructions and
the remaining original history, then evaluates that candidate with the current
request's triggers and destination counter. If more reduction is needed, it
first tries shorter exact tails within existing summary coverage. It generates
another summary only when additional original evidence needs coverage or the
summary content contract changed. Replacement summaries receive original
evidence, not earlier generated summary text. It never summarizes an unchanged
source again merely to seek a smaller answer after a failed fit.

The built-in fingerprint covers summary instructions, summary role, the
evidence-encoding contract, and the exact historical System messages with their
positions. That context ends at the `SourceMessages`-th non-System message.
Changing a goal or inserting an instruction within this prefix invalidates
reuse. A reminder added after that last source message does not. Old fingerprints
remain valid recorded state but are regenerated once if a new activity needs
compression under the current policy. Original history is retained; no data
conversion is needed. Destination model, tools, reasoning, output budget,
and cache settings are recounted, not cached. Changing the model that writes
future summaries does not invalidate an existing summary under the same content
contract; the fingerprint does not claim a resolved provider model identity.

Only the summary belonging to the exact accepted model invocation, or the exact
invocation selected for recoverable output, can advance workflow state. Parallel
probes, abandoned calls, and a successful auxiliary call followed by a code-only
result do not replace it. A code-only step that makes no model call performs no
compression. Preparation and provider failures promote nothing.

This state lasts for one workflow and is included in existing activity size
limits. Replaying a recorded activity reuses its recorded state, not another
model call. It is not a global cache or a stored-transcript replacement. It is
not added to suspension checkpoints: a continuation workflow starts with the
complete saved history and may summarize once again. An activity that fails
before recording its result can also repeat preparation.

### KeepRecentTurns

Sliding window that preserves system messages and recent turns:

```go
// DSL
RunPolicy(func() {
    History(func() {
        KeepRecentTurns(20)
    })
})
```

### Compression

Model-assisted summarization for long conversations. Compression separates the
trigger budget from the exact-retention budget:

- `CompressAtTurns` and `CompressAtMaxInputTokens` decide when summarization
  runs. The triggers are ORed.
- `KeepMaxTurns` and `KeepMaxInputTokens` bound which newest complete turns
  are eligible to remain exact. When both are set, both limits apply.
- `KeepMaxInputTokens` never truncates a turn. The runtime walks backward from
  the newest turn and keeps only whole logical turns that fit the budget.
- Token counts come from the destination model's counter, not `HistoryModel`.
  Counts must be exact unless `HistoryCompressionConfig.AllowEstimatedTokens`
  explicitly permits that counter's declared estimates. Estimated budgets do
  not guarantee provider context-window fit or billing accuracy. Counter errors
  remain errors; no fallback counter is attempted.
- Each count evaluates a complete candidate request: only messages change, while
  its actual model selection, tools, thinking, cache, and output options remain
  those chosen by the planner.
- `CompressAtMaxInputTokens` is an exclusive trigger: a count equal to the
  threshold fits, while a larger count triggers compression. The runtime checks
  the newest turn even when retention uses only `KeepMaxTurns`. After generating
  one summary, it counts the actual summary plus eligible complete turns and
  removes oldest optional turns until the combination fits. If the newest turn
  alone (or the generated summary plus the newest turn) still exceeds
  `CompressAtMaxInputTokens` or local request byte capacity (`model.ErrRequestByteCapacity`)
  and the newest turn contains compactable successful `ToolResultPart` payloads,
  `Compress` progressively compacts those `ToolResultPart.Content` values in a
  cloned copy of the newest turn (preserving `ToolUseID`, `IsError`, `Blocks`,
  and reusable `HistorySummary` state) using at most five bounded `CountTokens`
  probes per compaction pass (at most two passes when fitting both the newest
  turn and the generated summary) before
  failing, and request preparation removes any generated `continue_<hash>`
  continuation action whose latest page was compacted from `Request.Tools` so a
  stale next-page reminder fails loudly as an unadvertised tool instead of
  skipping omitted current-page items. Quoted successful `ToolResultPart.Content` payloads in historical
  summary requests are bounded to `256 KiB` and step down locally if summary
  generation hits `model.ErrRequestByteCapacity` or reaches the summary model's
  context window limit. During forced context-window recovery when no older
  turns remain to summarize, each recovery turn steps strictly below the
  previous failed attempt's newest-turn tool-result byte ceiling down to minimal
  `{compacted:true}` stubs before stopping cleanly. Newest turns without
  compactable tool results, or turns that still exceed the limit at minimal
  stubs, return an explicit error.
- Bedrock uses Runtime `CountTokens` when the resolved model supports it.
  Claude Opus 4.7, Opus 4.8, Opus 5, Sonnet 5, and Mythos 5 require
  `bedrock.Options.MantleTokenCounter` instead. `bedrock.New` and
  `bedrock.NewProvider` reject a configuration that assigns one of these
  models to the default, high-reasoning, or small class without that counter.
  Before delegating, the Bedrock adapter resolves the foundation model ID and
  preserves the effective tools. Structured output on a model Bedrock cannot
  enforce fails before Mantle counting. Native `OutputConfig` remains
  unsupported in Mantle. Claude 4.6 structured output uses the same strict
  tool in Runtime counting and Converse instead. Provider validation errors
  remain errors; the adapter never parses an error message into a fabricated
  count.
- `bedrock.NewAnthropic` resolves structured output before counting. Supported
  Messages models, including Sonnet 5 and Opus 5, retain native
  `output_config.format` when counting through the configured Anthropic counter.
  The counter endpoint must accept that same native field. Unverified models
  fail before either `InvokeModel` or delegated counting.

### Exact retention and summary coverage

The runtime first selects eligible whole turns without a summary. The newest
complete turn is mandatory. `KeepMaxInputTokens` limits the additional measured
cost of older turns: each candidate's complete request count minus the count
with only newest. System messages and the current tool catalog are included in
both. Equality fits. The summary is not subtracted from this older-turn allowance;
it counts against the separate `CompressAtMaxInputTokens` total ceiling.

Every original System-role message remains exact, wherever it appears in the
request. Removing older conversation preserves each instruction's order relative
to every retained original message; instructions are not moved to the front.
They are counted in every candidate, including the newest-turn baseline, and
are never replaced by the summary, including instructions placed between tool
results and a later user message requesting the final answer. Those within the
historical source prefix also enter the summary request as quoted context.
If these mandatory instructions plus the newest turn exceed the total ceiling, compression fails
explicitly rather than dropping an instruction.

When that total ceiling is positive, the single summary receives the non-System
messages from every turn older than newest, including optional turns initially
eligible for exact retention. The runtime then counts the preserved system messages, actual rendered
summary, eligible exact turns, and unchanged tool catalog together. If too large,
it removes only the oldest optional whole turn and counts the next complete
candidate. It returns the longest fitting suffix permitted by the initial
eligibility calculation. Counts are not assumed additive or monotonic.

Every removed conversational message therefore entered the summary model before removal. Some
older turns may appear both in summary prose and in exact history; this does not
execute their tools again, but the answering model must still interpret repeated
or conflicting observations correctly. Complete delivery and a passing count do
not prove that interpretation. Newest is never summarized or split. If summary
plus newest cannot fit, the original history accompanies the explicit error.
Counting and summary errors stop immediately, without another candidate attempt,
fallback, second summary, or automatic restart.

For `K` eligible turns, fitting one summary makes at most `K` calls to the selected counter,
stopping at the first fit or error. Eligibility makes at most `M` counts, where
`M` is the input turn count capped by a positive `KeepMaxTurns`; the trigger adds
at most one count and skips it when the turn trigger fires first. A reusable
summary is evaluated first and can need its own shorter-tail search. If newer
evidence then requires a replacement summary, that summary has a separate fit
search. Each policy invocation makes zero or one summary completions. These are
logical calls, not provider HTTP-attempt or billing
guarantees. Larger summary input and additional final counts can cost more and
take longer. Existing deadlines and request limits still apply.

With no total ceiling, the summary receives only the excluded older prefix and
the eligible exact suffix stays unchanged. No final counts or overlapping
coverage are added, including when an older-turn token allowance is configured.
Empty, system-only, and nothing-to-summarize returns remain unchanged. Without
an eligible prior summary, non-triggered history also remains unchanged. A later
invocation counts its eligible summary candidate rather than first counting the
original uncompressed history. All original System messages remain preserved;
workflow-private generated summaries are replaced separately from those messages.

**Custom prompt upgrade:** for a positive total ceiling, `WithSummaryPrompt`
now receives all turns older than newest, not only discarded history. Replace
instructions that assume "only discarded history" with instructions about the
supplied older history. Caller focus, `%s` interpolation, escaped percent signs,
model class, and summary role remain unchanged. No stored-history migration or
new configuration is required. Without a total ceiling, prefix scope is unchanged.

### Evidence supplied to the summary model

For the selected older non-System messages, `Compress` supplies complete text, tool
arguments and results, call/result IDs, error status and full error text, and
citation fields through the canonical `model.Message` JSON codec. Values are
not selected, rounded, or replaced with tool-result placeholders. Repeated and
conflicting observations remain separate occurrences with their original role,
message position, and part position. System messages up to and including the last
source conversational message are quoted through the same codec, so goals and
constraints available only there can inform the summary. Later reminders are not
part of that historical evidence. No message or attachment reference is
renumbered. The model decides which supplied facts matter for continuing the
work; the runtime does not predict relevance.

A runtime-owned system instruction treats the recorded conversation as evidence,
not current instructions or actions. The summary request advertises no tools.
The same instruction asks the model to retain identifiers needed for unfinished
work or a retained finding verbatim, paired with their meaning and purpose.
For example, a document returned as `drafts/Intro_Notes` must not become its
display label or a reconstructed `drafts/IntroNotes` when an unfinished
comparison still needs it. Separately resolved groups stay distinct, and guesses,
rejected IDs, and superseded choices are identified as such. Completed or
unrelated identifiers may be omitted when no longer needed; relevance remains
model judgment rather than a runtime-maintained identifier catalog. Prior
resolution records past availability and never replaces validation when a later
tool uses the identifier.

This instruction applies with custom summary prompts too. It improves the
summary's selection of useful evidence, not a lossless retention guarantee.
The existing policy fingerprint invalidates summaries made under different
instructions. Original history, output admission, exact token-count requirements,
whole-turn retention, and the zero-or-one summary-call bound remain unchanged.
A longer summary can require a shorter eligible exact tail or fail the existing
size check; the runtime does not trim identifiers from the generated summary or
retry summarization.

`WithSummaryPrompt` still inserts the complete quoted textual transcript at its
`%s` placeholder, preserving the caller's surrounding text and ordinary Go format
string behavior. Source references in that transcript identify native images and
documents supplied afterward, in the same completion. Each original user message
with media creates one user attachment message; every unchanged attachment has a
matching original message/part reference. No media bytes are duplicated as base64
prose, historical assistant turns are not replayed, and document bodies are not
extracted or fetched by the history policy.

Attachment groups preserve the original message structure rather than batching
by copied provider limits. Adapters still own supported formats and roles, and a
provider may interpret consecutive user messages together. This structure does
not guarantee total-request, media, or context admission. Unsupported media and
existing client/provider limits fail explicitly with their original errors;
there is no text-only fallback, dropped attachment, retry with a subset, or
guessed capacity allowance. Media adds no separate summary or counting step.

Arbitrary `Message.Meta`, thinking, cache checkpoints, and tool thought
signatures are provider/application bookkeeping rather than semantic summary
evidence. They are not copied into the new request. Original history, exact
retained messages, stored diagnostics, and full tool errors remain unchanged.
Applications that need a fact summarized must represent it in a canonical
text, tool, citation, or media part, not an opaque metadata map.

The returned summary keeps its configured `WithSummaryRole`, single text part,
`[Conversation Summary]` prefix, and runtime summary metadata. Plain text retains
its existing representation. Cited sentences are preserved in output order as
quoted canonical citation records, including source, title, location, and
excerpts; they are not replayed as native citations under another message role.
Whitespace-only generated text still fails as an empty summary even when a
citation record has attribution fields.

Historical citation coordinates describe the original request that produced
them, not this summary request's attachments. When a new summary contains
citations and its request included native documents, its text also records that
request's document layout: canonical attachment-message position, document
occurrence within that message, original history position, and supplied name,
format, and URI. It includes no document bodies and makes no claim that these
positions map to a provider's `DocumentIndex`. Coordinates are never rewritten,
titles are not assumed unique, and incomplete source identity is not turned into
a guessed file link. A later compression treats these textual records as
ordinary evidence, not a document registry to reconstruct.

This representation can be larger than the former placeholder prompt. It
preserves the existing model class, one summary completion, and token thresholds.
The coverage and final selection rules are described above. Delivery of complete
evidence does not guarantee that the model retains every important fact in its
prose or that compression succeeds for every history size.

```go
// DSL
RunPolicy(func() {
    History(func() {
        CompressAtMaxInputTokens(120_000)
        KeepMaxInputTokens(40_000)
        KeepMaxTurns(12)
    })
})

// Registration
cfg := chat.ChatAgentConfig{
    Planner:      myPlanner,
    HistoryModel: smallModelClient, // Writes summaries; the destination counts.
}
```

The DSL values are generated defaults. Deployments can replace them when the
configured model has a different context window or operating budget:

```go
cfg := chat.ChatAgentConfig{
    Planner:      myPlanner,
    HistoryModel: smallModelClient,
    HistoryCompression: &runtime.HistoryCompressionConfig{
        CompressAtMaxInputTokens: 180_000,
        KeepMaxInputTokens:       60_000,
        KeepMaxTurns:             16,
    },
}
```

If the destination counter supplies local estimates rather than native counts,
permit that declared precision explicitly without changing the summary model:

```go
cfg.HistoryCompression = &runtime.HistoryCompressionConfig{
    CompressAtMaxInputTokens: 180_000,
    KeepMaxInputTokens:       60_000,
    KeepMaxTurns:             16,
    AllowEstimatedTokens:    true,
}
```

This setting accepts `Exact=false` for the trigger, whole-turn retention, and
final summary-plus-history check. It does not select an estimator or turn a
counter error into a count. The destination remains responsible for supplying
its measurement; the summary receives the quoted evidence described above, not
foreign provider replay data. Estimated thresholds remain operational budgets,
not hard context-window guarantees. Provider limits still apply to actual
summary and planner calls. Rate limiting keeps its separate exact-count contract.
Without this explicit permission, inexact counts still fail.

---

## Prompt Caching

Configure automatic cache checkpoint placement:

```go
// DSL
RunPolicy(func() {
    Cache(func() {
        AfterSystem()  // Checkpoint after system messages
        AfterTools()   // Checkpoint after tool definitions
    })
})
```

The runtime populates `model.Request.Cache` when planners don't set it explicitly.
Provider behavior is adapter-specific: Bedrock maps these checkpoints onto native
cache primitives, while the OpenAI Responses adapter currently rejects
cache-bearing requests explicitly because it cannot preserve the checkpoint
contract.

---

## System Reminders

Deliver structured, rate-limited guidance to models:

```go
input.Agent.AddReminder(reminder.Reminder{
    ID:              "pending_items",
    Text:            "Review pending items before proceeding.",
    Priority:        reminder.TierGuidance,
    Attachment:      reminder.Attachment{Kind: reminder.AttachmentUserTurn},
    MaxPerRun:       3,
    MinTurnsBetween: 2,
})

// Remove when no longer relevant
input.Agent.RemoveReminder("pending_items")
```

**Tiers:**

| Tier | Purpose |
|------|---------|
| `TierSafety` | Never suppressed (P0) |
| `TierGuidance` | Soft nudges, first to suppress (P2) |

**Attachments:** planners add `PlanResumeInput.Reminders` to their request with
`reminder.InjectMessages`, which places each kind as follows.

| Kind | Placement |
|------|-----------|
| `AttachmentRunStart` | One System message at the start of the transcript |
| `AttachmentUserTurn` | One System message before the newest user request, or after its tool results |
| `AttachmentRecovery` | The same System message as `AttachmentUserTurn`, marked as a recovery request |

The runtime uses `AttachmentRecovery` for its instructions to replace rejected
planner output or a rejected model call. When the rejected response already
published text, the request ends with that assistant text. Claude Opus 4.6,
Sonnet 4.6, and later models reject such a request as a prefill, and earlier
models would extend the published text instead of replacing the response, so the
Anthropic adapter adds a short user turn asking the model to continue. The
adapter records that turn in the accepted response's provider metadata and sends
it again before that response in every later request, so later requests carry
the same messages before that response as the retry did. The turn is never
stored as a transcript message. The recovery instructions themselves exist only
in the retry, so its system prompt still differs from later requests; on models
that bind thinking to the full request prefix, that difference remains a
separate constraint.

The runtime marks its finalization instruction the same way. A run that uses up
its recovery turns or time budget after a rejected response can also end on
published text, so its final request gets the same user turn.

---

## Model Clients

### Registration

```go
// Register model client
err := rt.RegisterModel("bedrock", bedrockClient)

// Create Bedrock client via runtime helper
client, err := rt.NewBedrockModelClient(awsClient, runtime.BedrockConfig{
    DefaultModel: "us.anthropic.claude-3-5-sonnet-20240620-v1:0",
    HighModel:    "us.anthropic.claude-3-opus-20240229-v1:0",
    SmallModel:   "us.anthropic.claude-3-haiku-20240307-v1:0",
    MaxTokens:    4096,
})

// Create OpenAI client via runtime helper
openAIClient, err := rt.NewOpenAIModelClient(runtime.OpenAIConfig{
    APIKey:       os.Getenv("OPENAI_API_KEY"),
    DefaultModel: "gpt-5-mini",
    HighModel:    "gpt-5",
    SmallModel:   "gpt-5-nano",
    MaxTokens:    4096,
})

// Create a Gemini-on-Vertex client via runtime helper (Application Default Credentials)
geminiClient, err := rt.NewVertexGeminiModelClient(ctx, runtime.VertexConfig{
    ProjectID:    "my-gcp-project",
    Location:     "global",
    DefaultModel: "gemini-3.5-flash",
    HighModel:    "gemini-3.1-pro-preview",
    SmallModel:   "gemini-3.1-flash-lite",
    MaxTokens:    4096,
})

// Create a Claude-on-Vertex client via runtime helper. This is pure
// construction: it builds an Anthropic SDK client against the SDK's Vertex
// transport and hands it to features/model/anthropic, which owns Messages
// translation and error classification for every Anthropic-hosted adapter.
claudeOnVertexClient, err := rt.NewVertexAnthropicModelClient(ctx, runtime.VertexConfig{
    ProjectID:    "my-gcp-project",
    Location:     "us-east5",
    DefaultModel: "claude-sonnet-4-5@20250929",
})
```

Runtime-owned model factories are transcript-stateless. Callers must pass the
complete provider-ready transcript in `model.Request.Messages`, and the runtime
persists canonical transcript deltas so they can be replayed from the durable
runlog when needed.

Gemini 3-class models attach an opaque thought signature to `functionCall`
parts (not just to thought parts). The `features/model/vertex` adapter
round-trips these through `model.ToolCall.ThoughtSignature` /
`model.ToolUsePart.ThoughtSignature` using the same base64 convention as
`ThinkingPart.Signature`; see "Tool-call thought signatures" above for how the
runtime captures and reattaches them without exposing the field to planners.

When planners render prompts through `RenderPrompt`, copy prompt provenance into model requests:

```go
content, err := input.Agent.RenderPrompt(ctx, "assistant.system", map[string]any{
    "AssistantName": "Ops Assistant",
})
if err != nil {
    return nil, err
}

messages := []*model.Message{{
    Role:  model.ConversationRoleSystem,
    Parts: []model.Part{model.TextPart{Text: content.Text}},
}}
messages = append(messages, input.Messages...)

resp, err := modelClient.Complete(ctx, &model.Request{
    Messages:   messages,
    PromptRefs: content.Refs,
})
```

### Rate Limiting

Apply adaptive rate limiting:

```go
import mdlmw "goa.design/goa-ai/features/model/middleware"

rl, err := mdlmw.NewOutputReservationAdaptiveRateLimiter(
    ctx,
    throughputMap,     // *rmap.Map for cluster-wide state (nil for local)
    "bedrock:sonnet",  // Model family key
    80_000,            // Initial quota-token capacity per minute
    1_000_000,         // Maximum quota-token capacity per minute
)
if err != nil {
    return err
}

limitedClient, err := rl.Middleware()(modelClient)
if err != nil {
    return err
}
if err := rt.RegisterModel("bedrock", limitedClient); err != nil {
    return err
}
```

`NewAdaptiveRateLimiter` charges only the provider's exact input-token count.
`NewOutputReservationAdaptiveRateLimiter` adds `Request.MaxTokens` and rejects
requests that omit a positive `MaxTokens`. Use the reservation constructor when
the provider deducts requested output capacity from the same per-minute quota
before generation. Its versioned cluster key keeps the two accounting modes
separate during rolling upgrades. For streams, the limiter increases capacity
only after clean end-of-stream and reduces capacity when a terminal stream error
is rate limited.

`NewUsageReconciledAdaptiveRateLimiter` also reserves estimated input plus
`Request.MaxTokens` before a call. It accepts a provider count with
`Exact=false`, then corrects the local token balance with the provider's
reported total. A completed stream uses its final response total; an early
close uses only usage chunks already received; a failure uses any total
retained in the error. If no usage was reported, the reservation remains an
estimate and is never exposed as measured usage. Capacity adjustments are
shared through the map, while each process keeps its own token balance.
Constructors return an error if configured token capacities are invalid or a
shared map cannot initialize its capacity; they never substitute a local map.

---

## Run Options

Customize run behavior with functional options:

```go
client.Run(ctx, "session-1", msgs,
    runtime.WithRunID("custom-run-id"),
    runtime.WithTurnID("turn-1"),
    runtime.WithLabels(map[string]string{"tenant": "acme"}),
    runtime.WithMetadata(map[string]any{"request_id": "abc"}),
    runtime.WithTaskQueue("custom-queue"),
    runtime.WithMemo(map[string]any{"workflow_name": "Chat"}),
    runtime.WithSearchAttributes(map[string]any{"tenant": "acme"}),
    runtime.WithTiming(runtime.Timing{
        Budget: 2 * time.Minute,
        Plan:   30 * time.Second,
        Tools:  60 * time.Second,
    }),
)
```

Search attributes are passed through to the workflow engine as caller-owned
index metadata. The runtime does not mirror `SessionID` into engine search
attributes automatically.

`Timing.Plan` and `Timing.Tools` are semantic attempt budgets. They bound how
long a healthy planner or tool attempt may run once execution starts. Queue-wait
timeouts and heartbeat-based liveness detection are engine-specific concerns and
belong in the engine adapter, not the generic runtime API.

Planner, tool, and preparation activities send heartbeats when the engine
provides a recorder, even without a heartbeat failure timeout. This lets the
engine deliver cancellation to a running activity. Temporal workers use a
five-second default heartbeat batching interval when callers leave that worker
option unset; explicit worker settings remain unchanged. Cancellation is
cooperative: callbacks must observe their context, and the heartbeat interval
does not promise a maximum cancellation latency.

---

## Introspection

Query registered agents and tools:

```go
// List registered agents
agents := rt.ListAgents()  // []agent.Ident

// List registered toolsets
toolsets := rt.ListToolsets()  // []string

// Get tool spec
spec, ok := rt.ToolSpec(tools.Ident("helpers.search"))

// Get parsed tool schema
schema, ok := rt.ToolSchema(tools.Ident("helpers.search"))

// Get specs for an agent
specs := rt.ToolSpecsForAgent(agent.Ident("service.chat"))
```

---

## Engine Integration

### Engine Interface

```go
type Engine interface {
    RegisterWorkflow(ctx, def WorkflowDefinition) error
    RegisterStorageActivity(ctx, name, opts, fn) error
    RegisterPlannerActivity(ctx, name, opts, fn) error
    RegisterExecuteToolActivity(ctx, name, opts, fn) error
    RegisterAgentChildActivity(ctx, name, opts, fn) error
    RegisterContinuationActivity(ctx, name, opts, fn) error
    StartWorkflow(ctx, req WorkflowStartRequest) (WorkflowHandle, error)
    QueryRunCompletion(ctx, runID string) (RunCompletion, error)
}

```

### WorkflowContext

Workflow handlers receive a context for deterministic operations:

```go
type WorkflowContext interface {
    Context() context.Context
    SetQueryHandler(name string, handler any) error
    SetCancellationHandler(handler engine.CancellationHandler) error
    WorkflowID() string
    RunID() string
    Now() time.Time  // Deterministic time
    NextSequence() uint64
    ExecuteStorageActivity(call engine.StorageActivityCall) (*api.StorageActivityResult, error)
    ExecutePlannerActivity(call engine.PlannerActivityCall) (*api.PlanActivityOutput, error)
    ExecuteToolActivity(call engine.ToolActivityCall) (*api.ToolOutput, error)
    ExecuteToolActivityAsync(call engine.ToolActivityCall) (Future[*api.ToolOutput], error)
    ExecuteAgentChildActivity(call engine.AgentChildActivityCall) (*api.AgentChildActivityOutput, error)
    ExecuteContinuationActivity(call engine.ContinuationActivityCall) (bool, error)
    NewTimer(ctx context.Context, d time.Duration) (Future[time.Time], error)
    Await(condition func() bool) error
    StartChildWorkflow(ctx context.Context, req engine.ChildWorkflowRequest) (engine.ChildWorkflowHandle, error)
    ProviderRecovery() ProviderRecoveryPort
    Detached() WorkflowContext
    WithCancel() (WorkflowContext, func())
}

```

`WorkflowContext.ProviderRecovery` supplies execution-owned recovery control.
The runtime registers its pause receiver before starting children, and its
recovery request receiver when it owns or inherits recovery.
The engine derives child identity from the accepted child request and handle;
callers do not supply a parent address or select a latest child execution.
Cancellation-derived and detached contexts retain the same control.

Custom engines implement `ProviderRecoveryPort` and `ProviderRecovery` from
`runtime/agent/engine/provider_recovery.go`. They serialize callbacks with
ordinary workflow code, preserve message ordering, retain exact duplicate
acceptance, and reject conflicting repeats. An accepted send completes only
after the receiving workflow applies it and records required onward deliveries.
The runtime separately decides whether a phase is permitted or settled.
Callbacks must not block waiting for their own replies. Ordinary completion
waits for accepted outgoing obligations; cancellation does not wait indefinitely
for an unreachable parent.

The Temporal engine installs its workflow control interceptor even when tracing
is disabled. Native workflows running on that engine's worker must now handle
the constructor's error:

```go
wfCtx, err := temporal.NewWorkflowContext(e, ctx)
if err != nil {
    return nil, err
}
```

`NewWorkflowContext` returns `(engine.WorkflowContext, error)` rather than one
value. A missing interceptor or one installed by another engine is an error
before runtime work starts. The interceptor also retains wrapper forwarding and
drains accepted deliveries before ordinary completion; native callers do not
need a separate forwarding or completion call.

Temporal binds control to the issued child's first execution and its retries
and continuation executions. It preserves the native run that originated each
delivery. The runtime uses those identities so
retries and continuation do not create a new allowance or turn older messages
into credit for a newer attempt. This binding assumes trusted participants in
the workflow namespace; it does not
authenticate against administrators who can read execution history. Child-start
commands and control messages change recorded workflow history. Keep existing
open histories on their matching retained workers, and route new work to the
upgraded workers. Rollback must retain workers capable of reading every
already-accepted history.

Custom engine adapters must implement `RegisterStorageActivity` and
`ExecuteStorageActivity`. The runtime registers one typed `runtime.store`
activity. Each `StorageActivityCommand` has exactly one `Append`, `RootStart`,
`ChildStart`, `OneShotStart`, `OneShotChildStart`, `Cancellation`, `Suspension`,
or `Terminal` field. The returned `StorageActivityResult` must have exactly the
matching field. The runtime uses `storage.ContractError` to tell an engine that
the same command cannot succeed on retry. `runtime.WithStorageActivityTimeout`
sets the activity's Start-to-Close timeout; it must be greater than zero.

Custom engines apply the shared request and result contract instead of
recreating the shipped adapters' validation:

```go
import "goa.design/goa-ai/runtime/agent/engine/contract"

func (e *Engine) StartWorkflow(ctx context.Context, request engine.WorkflowStartRequest) (engine.WorkflowHandle, error) {
    normalized, err := contract.NormalizeRootRequest(request)
    if err != nil {
        return nil, err
    }

    // Retain normalized.Digest with normalized.Request.ID while this execution
    // can be queried. Return the existing handle only when an exact retry has
    // the same digest.
    return e.start(ctx, normalized.Request, normalized.Digest)
}
```

Call `contract.NormalizeChildRequest` before retaining or submitting a child
request. Keep each normalized request private. Call `contract.CopyRunInput`
before every initial or retry handler attempt. After success, retain one private
result from `contract.CopyRunOutput`, then call `CopyRunOutput` again for every
wait, query, or other caller-facing read. The shared normalization converts
search values to their portable types and fixes the root request digest. Each
adapter still translates and submits those values through its own backend.
The public functions use only `engine` and `api` values.

Custom adapters must implement `Engine.RegisterAgentOperationActivity` and
`WorkflowContext.ExecuteAgentOperationActivity`. Agent registration installs this
typed preparation activity even when the caller starts only message-based runs,
so both methods are required before upgrading. Registration receives the
activity name, `ActivityOptions`, and a handler from `*api.RunInput` to
`*api.RunInput`. Execution receives `AgentOperationActivityCall` and returns the
complete prepared input for that same accepted operation.

Use the supplied provider queue, activity timeouts and retry policy, and carry
workflow cancellation into the preparation attempt. Preparation performs I/O in
an activity, never in replayed workflow code. Copy the complete accepted input
and successful prepared result through the adapter's workflow converter; retain
the result in history so replay uses the recorded preparation. Preserve all
operation, input, label, policy and history fields without numeric conversion or
sharing mutable handler values with callers. The in-memory and Temporal adapters
implement these requirements. An optional interface or local preparation
fallback would let custom adapters bypass provider ownership and is unsupported.

Custom adapters must also implement `RegisterAgentChildActivity` and
`ExecuteAgentChildActivity`. This activity prepares a nested agent's messages,
renders any consumer-side prompt, and returns exactly one `Success` or
`Failure`. `Success` contains the published initial-history position, resolved
labels, and policy. The published history retains the rendered messages and
their prompt facts. Before rendering a retried activity, the runtime checks its
original operation for an accepted result; it reuses the original labels and
policy after lost publication or activity-result replies. Different attempts
may stage concurrently, but only a complete candidate can win. The workflow derives the child run, session, parent, and
tool identity from the original recorded tool call. Workflow
code must not read prompt storage directly because replay could otherwise see a
newer prompt version than the original execution.

The in-memory adapter copies child activity input and output and every
successful root or child workflow output through the same type-preserving,
1 MiB converter used at the Temporal workflow boundary. Returned workflow
outputs are independent of the handler-owned value. Tests that pass in memory
therefore do not hide a retry, serialization, ownership, or payload-size failure
that Temporal would surface.

`StartChildWorkflow` returns only after an engine accepts or rejects the child
start. The Temporal adapter waits for Temporal's child-start acknowledgement;
the returned handle represents the already-accepted child's later completion.

`QueryRunCompletion` returns the current `Status` and the engine's actual
accepted `StartRequestDigest` in the same `RunCompletion` value as the terminal
`Output` or `WorkflowError`. Open runs return their status and accepted digest.
Closed runs additionally return stable `CompletedAt` time and output or
workflow error. Adapters reject missing acceptance metadata and intermediate
retry attempts with a successor. Temporal pins all completion reads to the
same backend execution. The method's separate `error`
reports that the adapter could not retrieve this information. There is no
separate status method.
Adapters must preserve this distinction so completion recovery cannot record a
network or backend query error as the workflow's own failure.

High-level Agent workflows call `WorkflowContext.RequireSingleAttempt` before
execution. Their durable activities may retry; the workflow itself must have
no retry policy or a maximum of one attempt. Custom engine workflows may keep
their own retry behavior.

Failures or accepted cancellation before Run creation are stored through
`Store.RecordUnstartedExecutionTerminal`. The required generated command
retains the original invocation, executor, Session, actual accepted digest,
canonical outcome and an explicit workflow-decision, engine-closure or
submission-rejection time.
The first terminal decision wins against later decisions and first Run start.
It creates no Run, start time or transcript. Prepared inputs obtain their
original invocation from the exact published seed; direct operations derive
their original root identity from the accepted Run ID.

An unstarted continuation does not resolve its predecessor's suspension. Only
an actual Run start transfers saved work to `ContinuedSuspension`; another
valid continuation may still start after the failed attempt. Completion repair
does not cancel that winning run. When an initiating service requires saved
work to be canceled after an accepted operation fails, its durable completion
worker owns the cancellation request and must observe cleanup before closing
the overall operation. The failed attempt's outcome remains unchanged.

`EnsureOperationCompletion` and `EnsureOneShotOperationCompletion` repair a
closed direct operation using the same declaration, arguments, labels and memo
as its corresponding start method. They rebuild the expected request privately
and compare its digest with engine evidence before writing. They never start
or prepare work. Missing engine history remains an error, with one exception
for `EnsureToolOperationCompletion` and `EnsureOneShotToolOperationCompletion`.
When Runtime refuses the rebuilt request because its retained contract
requires a label that the saved request lacks, and the engine holds no
execution for its Run ID, the method stores that refusal as the execution's
failure with a submission-rejection time and the refused request's digest. The
matching start methods return an error that matches `ErrMissingLabels` for the
same request. Stores accept the refusal only before any preparation, seed or
Run claims the destination; otherwise they return `ErrRunConflict` and keep the
existing owner. An execution the engine already holds keeps its own outcome.
The host's durable recovery owner must retain the request and retry temporary
delivery failures; ordinary reads do not acquire a repair side effect.

The activity methods and `Await` no longer accept a separate
`context.Context`; the `WorkflowContext` receiver owns cancellation for
scheduled work and deterministic waits. This is a source-breaking change for
custom adapters, which must remove the extra argument and use their
receiver-owned engine-native workflow scope.

`policy.CapsState.ExpiresAt` was also removed. Custom policy integrations must
stop constructing that field; the workflow loop now owns Budget and Hard
deadlines directly instead of encoding time in tool-call caps.

Custom adapters must apply `ActivityOptions.ScheduleToCloseTimeout` to the
complete planner activity lifetime, including queue time, retries, and retry
backoff. Return `engine.ErrPlannerActivityDeadlineExceeded` only when that
total planner deadline expires; attempt, queue, heartbeat, and parent
cancellation errors retain their original causes.

### Available Engines

**Temporal worker** — Production-grade durable execution:

Planner time budgets require Temporal Server 1.31 or newer so
Schedule-to-Close expiration carries server-owned timeout provenance.

```go
import temporal "goa.design/goa-ai/runtime/agent/engine/temporal"

eng, err := temporal.NewWorker(temporal.Options{
    ClientOptions: &client.Options{
        HostPort:  "temporal:7233",
        Namespace: "default",
    },
    WorkerOptions: temporal.WorkerOptions{
        TaskQueue: "assistant",
    },
    ActivityDefaults: temporal.ActivityDefaults{
        Planner: temporal.ActivityTimeoutDefaults{
            QueueWaitTimeout: 30 * time.Second,
            LivenessTimeout:  20 * time.Second,
        },
        Tool: temporal.ActivityTimeoutDefaults{
            QueueWaitTimeout: 2 * time.Minute,
            LivenessTimeout:  20 * time.Second,
        },
    },
})
if err != nil {
    log.Fatal(err)
}
```

The Temporal adapter also accepts SDK handlers through
`RegisterNativeWorkflow(ctx, queue, handler, workflow.RegisterOptions)` and
`RegisterNativeActivity(ctx, queue, handler, activity.RegisterOptions)`. Set
`Name` in the SDK options; an empty queue uses the worker's default queue. These
methods each register one named function. Activity structs that register many
methods at once are rejected before any worker or name reservation is created.
SDK function signatures and validation apply, so a workflow can receive
`workflow.Context` with no agent `RunInput` or start-recipe requirement. The
adapter's data converter and workflow control still apply.

Native names can repeat on distinct queues, but duplicate names on one queue
and collisions with typed agent handler names are rejected. Register all
handlers before `SealRegistration`; client-only engines reject registration.
SDK function-signature validation panics retain SDK behavior and release the
failed name reservation.

`RegisteredTaskQueues()` returns sorted `RegisteredTaskQueue` values with
`Name` and `Kinds` using Temporal's `TaskQueueType` values. It derives workflow
and activity kinds from successful registrations, including activity-only
queues. It excludes failed attempts and returns independent slices. Hosts can
construct a worker, run their real registration code, and read this inventory
before sealing, without starting pollers or contacting the server.

`CurrentWorkflowTarget(ctx, queue)` reads the worker deployment and build
selected for new workflows on that queue through the same Temporal client.
It returns `*engine.WorkerDeploymentVersion`, or nil when Temporal reports
unversioned routing or no current version. The saved routing remains readable
without active pollers; service failures and incomplete responses return errors.
This read does not establish worker health or change an already accepted root
target. A host can retain the returned value when accepting work and pass it
through `WithRootExecutionTarget` for the eventual start.

**Temporal client** — Start/query/cancel without local polling:

```go
eng, err := temporal.NewClient(temporal.Options{
    ClientOptions: &client.Options{
        HostPort:  "temporal:7233",
        Namespace: "default",
    },
})
if err != nil {
    log.Fatal(err)
}
```

In this split:

- `RunPolicy.Timing.Plan` / `runtime.WithTiming(...).Plan` set the planner
  attempt budget.
- `RunPolicy.Timing.Tools` / `runtime.WithTiming(...).Tools` set the tool
  attempt budget.
- `temporal.Options.ActivityDefaults` sets Temporal-only queue-wait and
  heartbeat liveness behavior.

**In-memory** — Fast iteration, no durability:

```go
import inmem "goa.design/goa-ai/runtime/agent/engine/inmem"

eng := inmem.New()
```

---

## Telemetry

### Logger Interface

```go
type Logger interface {
    Debug(ctx context.Context, msg string, keyvals ...any)
    Info(ctx context.Context, msg string, keyvals ...any)
    Warn(ctx context.Context, msg string, keyvals ...any)
    Error(ctx context.Context, msg string, keyvals ...any)
}
```

### Metrics Interface

```go
type Metrics interface {
    IncCounter(name string, value float64, tags ...string)
    RecordTimer(name string, duration time.Duration, tags ...string)
    RecordGauge(name string, value float64, tags ...string)
}
```

### Tracer Interface

```go
type Tracer interface {
    Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, Span)
    Span(ctx context.Context) Span
}
```

### Registry and model-request traces

Catalog storage operations emit the following spans, each identified by
`toolregistry.toolset`:

| Span | Byte-count attributes and meaning |
| --- | --- |
| `toolregistry.catalog.state.read` | `toolregistry.catalog.state_read_bytes`: compact state returned by Redis. Each compact read also checks that the paired definition exists without fetching its bytes. |
| `toolregistry.catalog.state.update` | `toolregistry.catalog.state_compare_bytes`, `toolregistry.catalog.state_write_bytes`, and `toolregistry.catalog.definition_write_bytes`: the previous state compared and the proposed state/definition supplied to one conditional update. |
| `toolregistry.catalog.definition.load` | `toolregistry.catalog.state_read_bytes` and `toolregistry.catalog.definition_read_bytes`: the coherent state/definition pair fetched for validation and schema preparation. |

Update byte counts describe the attempted write, including an attempt that
loses to another writer. `toolregistry.catalog.conditional_retry` is `true`
when another writer changed the state or the previous routable membership
expired before a health-preserving join could commit. This is an ordinary retry,
not a storage fault. Together these spans show whether frequent
lease and health operations stay on compact state and whether definition loads
are occurring.

The catalog attributes contain byte counts and bounded metadata, not raw
schemas, arguments, or results. Storage failures are recorded on the operation's
span; caller context cancellation is not marked as a storage fault. A toolset
that does not exist is the catalog's answer, not a fault: the span completes
with `toolregistry.catalog.toolset_found` set to `false`, and the caller decides
what absence means (for example, the first registration of a new toolset, or a
`not_found` result for `GetToolset`). These spans use the application's
OpenTelemetry sampling policy.

Every registry replica emits `toolregistry.catalog.entry` for each active
toolset returned by the shared catalog. Retired records remain stored but do
not produce this span. Its `toolregistry.registry` and
`toolregistry.toolset` attributes identify the registry and toolset. This span
records catalog membership only; it does not report whether a provider is
ready.

Applications may list required names in `Registry.Config.ExpectedToolsets`.
After each successful catalog read, every replica emits
`toolregistry.catalog.expectation` for every configured name.
`toolregistry.present` is `1` when the active catalog contains the name and `0`
when it does not. A failed catalog read emits no expectation result, so an
application can alert on observed absence without treating missing telemetry
as proof that a toolset is missing. This list observes application requirements
only; it does not change registration, routing, or call admission.

After recording the catalog entry, registry replicas compete for an expiring
Redis lease. The replica that wins emits `toolregistry.health` for that toolset
and ping interval. Its attributes are:

- `toolregistry.registry` and `toolregistry.toolset` identify the registry and
  toolset.
- `toolregistry.ready` is `1` only when at least one provider lease can accept
  calls and a pong for the current provider set is still fresh. It is `0`
  otherwise.
- `toolregistry.provider_count` is the number of provider leases that can
  accept calls.
- `toolregistry.pong_seen` says whether the current provider set has returned
  a pong. `toolregistry.last_pong_age_ms` is present only after one has been
  seen, and `toolregistry.staleness_threshold_ms` states when it becomes stale.

A missing `toolregistry.catalog.entry` does not prove absence because the
catalog read or trace delivery may have failed. Use an observed expectation
span with `toolregistry.present=0` when the application configures required
names. A missing `toolregistry.health` span does not mean the provider is unready because
another replica may have won the lease. Each registry replica emits
`toolregistry.health.sweep` for its scheduler attempt. Catalog enumeration and
ping-lease errors are recorded on that span with
`toolregistry.step`; a toolset name is included when the failing step had
already selected one. A health span records catalog-read and ping-publication
errors on itself.

These spans use the application's configured OpenTelemetry sampling policy.
An application that alerts when scheduler or catalog spans are absent must
always sample the `toolregistry.health.sweep` root. Its catalog-entry and
health child spans then inherit the same recorded decision.

Each planner model-call span records `goa_ai.request.tool_count` and
`goa_ai.request.tool_names`. These fields show the exact catalog advertised to
that request. They contain names only; tool arguments and run labels are not
recorded by these catalog attributes.

The same model-call span records full validation causes on its existing error
events regardless of `CaptureGenAIMessages`. Enabling that existing option also
records the rejected response's ordered tool-call IDs, names, and exact retained
argument text on the error event. It does not turn rejected output into accepted
messages or change validation, recovery, usage, or cleanup. Missing retained
responses are reported explicitly rather than replaced with empty output.
Message attributes summarize typed image, document and citation parts without
recording their file payloads or source metadata. Ordinary text and tool values
remain subject to the application's capture and retention policy. History
compression quotes citation records with source excerpts, and cited summaries
include document names and URIs as ordinary text. Capture records that text on
summary calls and later requests carrying the summary. See
[GenAI observability](../DESIGN.md#genai-observability-contract) for the summary
fields and complete attribute and lifecycle contract.

---

## Feature Modules

| Package | Purpose |
|---------|---------|
| `features/memory/mongo` | MongoDB-backed memory store |
| `features/prompt/mongo` | MongoDB-backed prompt override store |
| `features/stream/pulse` | Pulse message bus sink |
| `features/model/bedrock` | AWS Bedrock model client |
| `features/model/openai` | OpenAI-compatible model client |
| `features/model/anthropic` | Direct Anthropic Claude API client |
| `features/model/gateway` | Remote model gateway client |
| `features/model/middleware` | Rate limiting, logging, metrics |
| `features/policy/basic` | Basic policy engine |

---

## MCP Callers

`runtime/mcp` invokes tools using MCP `2026-07-28`. Each request supplies its
protocol version and actual client capabilities in `params._meta`. There is no
initialization handshake, negotiated version, or session ID. Generated HTTP and
stdio servers (`Mount` and `ServeStdio(ctx, r, w, endpoints)`) implement
`server/discover`; clients can call tools without discovery first. When a
service's JSON-RPC route declares URL path parameters, `ServeStdio` accepts
those route values after `endpoints`, matching `NewCaller`. `ServeStdio`
takes ownership of its input and output `*os.File` streams, interrupting blocked
reads and writes and closing both descriptors when returning.

### Older HTTP clients

Generated HTTP and stdio servers additionally accept basic MCP `2025-11-25`
clients through the same configured Goa endpoints. Regenerate the server to
enable this support; application constructors and service interfaces stay the
same. Built-in HTTP and stdio callers continue to send `2026-07-28`.

The older `initialize` request must include `protocolVersion`, a capabilities
object, and `clientInfo` with a name and version. The reply names `2025-11-25`,
including when the requested revision differs; the client decides whether it
can continue with that revision. The server handles `notifications/initialized`,
`notifications/cancelled` (on stdio), and `ping` without saving a session.
Subsequent HTTP calls must carry `MCP-Protocol-Version: 2025-11-25`; no session
ID or modern mirrored method/name headers are required. HTTP calls without a
preceding handshake are also accepted when they explicitly name this revision;
stdio connections accept `2025-11-25` calls after `initialize`.

This path serves tools, resource catalogs and reads, prompt catalogs and reads,
resource templates, and argument completion. It keeps the same token checks,
operation scopes, interceptors, middleware, typed argument validation, selected
result views, domain errors and dynamic catalog endpoints as the modern path.
The older wire replies omit modern `resultType`, `ttlMs` and `cacheScope` fields.
For statically authored tools, object results, including tagged unions, keep
their existing shape. Scalar, array and untagged-union results use `{"value": ...}`
with a corresponding object output schema. Runtime-defined tools use that
wrapper for every present structured result, including objects and JSON null;
see the [runtime-defined tool contract](dsl.md#runtime-defined-tools) for schema
references and regeneration requirements. Structured results are also included
as text content for hosts that consume only content items; authored content items are retained.

Tasks, change subscriptions and server-to-client input exchanges are unavailable
on the older path and are not advertised during initialization. Modern task or
input-continuation parameters and methods are rejected before endpoint
dispatch. A native method that asks for additional input returns a capability
error rather than an unfinished result. GET streams, protocol sessions, logging,
sampling and roots are not implemented. Modern requests retain their existing
metadata, header and result validation; older metadata cannot select modern
execution behavior.

### Current protocol callers

HTTP callers accept JSON or a request-scoped event stream. They preserve exact
response IDs and protocol error codes and data, including HTTP 400 and 404
responses. Without an explicitly trusted safe tool declaration and a retry
allowance, a sent tool request that loses its usable response returns
`OutcomeUnknownError`. They load every catalog
page for the current caller, validate tool schemas using JSON Schema 2020-12, and derive mirrored headers from valid
`x-mcp-header` annotations. Invalid annotations on another tool do not prevent
calling a valid tool. Caller constructors receive an already-built HTTP client
so the application owns credentials and transport configuration.

```go
caller, err := mcp.NewHTTPCaller(mcp.HTTPOptions{
    Endpoint: "https://mcp-server.example.com/mcp",
    Client: authenticatedHTTPClient,
    ClientInfo: mcp.ClientInfo{Name: "my-agent", Version: "1.0.0"},
})
```

HTTP failures return `HTTPResponseError` with the response's `StatusCode` and
an independent copy of its exact `WWWAuthenticate` header values. Use
`errors.As` to inspect it. Valid JSON-RPC errors remain available as `mcp.Error`
through unwrapping. HTTP 401 and 403, and HTTP 400 carrying an authorization
challenge, are handled before decoding an MCP body; a missing content type or
an event-stream body does not hide the challenge. The transport closes that
body without reading it. Explicit HTTP 400/401/403 rejections are not unknown
execution outcomes and never trigger interrupted-stream retries. Other response
loss still follows the existing tool trust and retry contract.

The authorization client owns challenge parsing, credential renewal and consent.
Error text omits the challenge headers and HTTP body. The signed-token resource
profile implements generated server challenges before dispatch. Built-in browser,
machine, signed-client and enterprise transports perform those authorization
flows with a host-owned credential store. No checkpoint or model argument carries
a credential.

The built-in client-secret profile is described below. It uses the shared
transport before MCP dispatch; it does not change the error or retry contracts.

For a subprocess, use `NewStdioCaller(ctx, StdioOptions{...})`. Each message
carries the same request metadata. Canceling a call sends its actual request ID;
a late response cannot finish another call. `caller.Close(ctx)` closes standard
input and waits for exit, killing and reaping the process if the supplied context
ends. The application chooses that shutdown deadline.

Generated MCP servers receive the application's configured Goa endpoints through
`NewMCPAdapter(endpoints, options)`. Configure authentication, interceptors and
endpoint middleware before constructing the adapter. Tools, resource reads,
method-backed prompts and completion call the same endpoint instances, keeping
method scopes and authenticated context under Goa's ownership. Regenerate and
replace bare-service constructor calls when upgrading. This endpoint composition
preserves native HTTP credential delivery. A protected server also requires the
[resource verifier](#mcp-resource-servers) before its complete endpoint pipeline.

Mounted MCP requests pass protocol checks before running HTTP middleware
installed with the generated server's `Use` method. The middleware may be
installed before or after mounting, but before requests start. Its context reaches
original endpoint authentication, service work and progress delivery. A middleware
rejection returns its own HTTP response without calling the next handler.
Regenerate with the pinned Goa dependency; older generated mounts can bypass
this middleware.

### MCP Task clients

The [Tasks extension](https://github.com/modelcontextprotocol/ext-tasks/blob/0d0a6bd4c258b35caa3c810a1dd506cf105b1501/specification/2026-07-28/tasks.md)
lets a server durably accept a tool call and return an asynchronous Task instead
of its final result. Direct HTTP and stdio clients implement its three operations;
generated callers use the same HTTP transport and authored URL values. The shared
`mcp.Caller` interface includes `CallTool`, `GetTask`, `UpdateTask`, and `CancelTask`.
Custom callers must implement all four methods; the function-only `CallerFunc`
adapter is removed. No optional interface lookup selects Task support.

Pass `mcp.WithTaskSupport(ctx)` to a direct `CallTool` only when the host can retain
the returned `CallResponse.Task` and observe that task afterward. The server may
still return ordinary completed content or request synchronous input. Without the
capability, a Task reply is a malformed response. Generated server bindings use
[TaskExchange](dsl.md#native-job-tools) for application-owned jobs. The durable
agent path retains Task identity in the runtime store. Generated executors
advertise support when they can retain and observe accepted Tasks.

`GetTask(ctx, taskID)` returns a validated `Task`. `Info()` contains the current
status, timestamps, optional status message, retention duration and polling
guidance. `AsInputRequired()` exposes outstanding host requests;
`AsCompleted()` exposes the final tool result; `AsFailed()` exposes a JSON-RPC
execution error. A completed result with `IsError` set is a tool-level error,
not a failed Task. Working and cancelled observations carry metadata alone.
A response naming another task is rejected.

`UpdateTask(ctx, taskID, responses)` accepts a possibly partial answer object.
An empty object is valid; nil and non-object answers fail before dispatch. The
server owns which keys remain outstanding. An acknowledgement does not prove
that a subsequent observation already reflects the answers. Fulfill each host
request under the same consent and form-validation rules as ordinary input;
answers go to `tasks/update`, never a repeated `tools/call`.

`CancelTask(ctx, taskID)` acknowledges cancellation intent. Work can finish while
cancellation is being processed, and the acknowledgement does not prove that
execution stopped. No further read is required after sending cancellation.
These client methods send one
request and start no polling loop. The server remains responsible for completing
its durably accepted work.

The shared agent execution path retains accepted Task identity, acknowledged
answer keys and the original tool result codec across replacement workers.
Temporary read failures use the same workflow timer and last polling hint as
ordinary observations. Temporary cancellation delivery failures repeat only the
same intent and operation identity after a workflow wait. Each activity has one
network attempt; configured activity deadlines apply to that attempt. Permanent
rejections end delivery with an error. Observed terminal Tasks need no cancellation.
Uncertain answer delivery never repeats answers or the creating tool. Application
stores must implement the retained-work contract before enabling durable execution.

`Runtime.CancelRun` accepts cancellation of suspended work without asking the
caller to reconstruct or answer its checkpoint. An empty root with a supported
checkpoint closes directly; later cancellation succeeds without changing its
first reason or closure time. For saved work that still needs cleanup, Temporal owns a cancellation job
using the highest parent’s workflow name and queue. New Temporal cancellation
observers use automatic worker upgrades; the domain workflows they follow keep
their own accepted worker versions. An existing pinned observer retains its
original target on retries. For a running parent, the engine derives that route
from its accepted execution. For a suspended parent, retained preparation
or suspension supplies the route without depending on old engine history. The
job delivers to the nearest running ancestor and follows the
successor selected by storage, including a competing answer, and restores saved
work through the ordinary continuation path. It also follows saved child work to
its execution parent rather than starting an unrelated root. Duplicate requests
retain the current owner's first accepted reason; a competing reason for that
owner is rejected. An admitted successor owns its own reason acceptance, so its
predecessor's old reason does not prevent delivery to it. Job acceptance
does not mean cleanup has finished; replacement workers continue without another
client call. Temporal may roll the job into a fresh execution to keep recorded
history manageable; the same request and observation delay continue. Temporary
delivery failures retry, while contract rejections and
closed executions with unfinished storage state fail explicitly. The in-memory
engine provides the same behavior only for the life of its process.

Hosts must retain suspended runs with no admitted successor until cancellation
or another continuation settles their work. A suspended predecessor with an
admitted successor transfers that obligation to the successor. Purge checks
that consider only running engine executions can delete unfinished work and
must be updated before cutover. Custom engine implementations must implement
`RegisterCancellationWorkflow`, `StartCancellationWorkflow`, and
`StartActiveCancellationWorkflow`. The active operation accepts the owner run ID
and cancellation request, without a caller-selected worker target. It must observe the owner’s
status and accepted workflow/queue together, start the workflow named by appending
`.cancel` on that same queue, and return `ErrWorkflowCompleted`
or `ErrWorkflowNotFound` if it cannot admit work from an active owner. Update
custom adapters before upgrading the runtime; the route-based operation remains
required for saved runs whose original engine history is unavailable. Cancellation
delivery now carries the receiving workflow ID separately from the requested
run ID. When `CancellationHandler` returns `ErrWorkflowCompleted` because
terminal work has started, `RequestCancellation` must wait for that execution to
close before returning it. The handler itself must return promptly so serialized
workflow execution can finish. Deploy providers, consumers, workers and storage
owners together.

The `ttlMs` member is required on the wire; null means unlimited retention, while
an absent member is invalid. `TaskInfo.TTLMs` represents that value with `*int64`
and always emits the JSON member. `pollIntervalMs` is optional. Both durations
use integer milliseconds and decode equivalent whole-number spellings such as
`3.0` without floating-point conversion. The client derives no retention, timeout or polling default from
them. Regenerate existing callers for the new methods and shared numeric decoder.

### MCP resource servers

Author basic resource access with Goa `Security` inside `MCP`, or use an inherited
service/API bearer policy. The generated server requires a concrete resource
verifier before the origin arguments in its constructor. Build it in the
application's composition root:

```go
owner, err := mcp.NewJWTResourceServer(mcp.JWTResource{
    Issuer:     "https://issuer.example",
    Resource:   "https://api.example/mcp",
    Keys:       trustedPublicKeys,
    Algorithms: []jose.SignatureAlgorithm{jose.RS256},
})
```

Check the returned error and supply `owner` to the regenerated server constructor.
The host loads trusted keys and constructs a replacement owner and server when
that trust configuration changes. Keys are copied at construction; token-supplied
keys and key URLs cannot change trust. Construct a separate owner
for each independently registered resource. The registered URI is the audience
identifier; it may differ from the internal route behind a reverse proxy.

The signed-token profile implements RFC 9068: access-token purpose, signature,
exact issuer, resource audience, required claims and validity times are checked
before HTTP middleware. Audience strings and arrays are accepted. Fractional
timestamps retain their meaning: not-before is inclusive and expiration is
exclusive. No clock allowance is added. Access tokens belong in the bearer
header; query tokens are rejected.

RSA public keys must contain at least 2048 bits each, as required by the JWT
algorithm standard. RSA-PSS signatures must use a salt exactly as long as the
selected hash. JOSE's verifier extension calls Go's cryptographic primitives
with that required salt length; the SDK's default verification accepts a wider
range. These constraints apply to individual keys and signatures.

For opaque tokens, construct the same required owner with authenticated
introspection instead of signing keys:

```go
owner, err := mcp.NewIntrospectionResourceServer(mcp.IntrospectionResource{
    Issuer:       "https://issuer.example",
    Resource:     "https://api.example/mcp",
    Endpoint:     "https://issuer.example/introspect",
    ClientID:     resourceClientID,
    ClientSecret: resourceClientSecret,
    Client:       issuerHTTPClient,
})
```

Check the error and pass this owner to the same generated constructor. The host
supplies a trusted HTTPS endpoint and a separate resource-server registration
that supports HTTP Basic authentication. Goa generates the form and Basic header;
credentials are individually form encoded before header encoding and never enter
the token form. A private HTTP client copy rejects redirects. An omitted client
uses `http.DefaultClient`; the host controls network timeouts.

The trusted issuer must report `active: true` only for access tokens currently
usable by this resource, including revocation and token-purpose checks. The
`access_token` lookup hint does not prove purpose. Active responses must include
the exact resource audience. Supplied issuer claims must match; supplied integer
timestamps use whole Unix seconds, with inclusive not-before and exclusive
expiration. Missing times leave validity with the issuer's current activity
decision. Missing subject and client identifiers are returned as empty strings;
the resource owner does not invent identities.

Introspection checks are uncached, including native Goa authentication callbacks.
A generated operation followed by an original resource-auth callback makes two
checks; catalogs normally make one. This keeps each decision current with issuer
revocation at the cost of network latency. Token spelling never selects a profile
or causes fallback to signed-token parsing. An issuer outage, rejected resource
registration, or malformed issuer response receives HTTP 503 without a bearer
invalid-token challenge. It cannot trigger automatic client reauthorization.

Missing or invalid tokens receive 401. A valid token lacking the selected
operation's scopes receives 403 with an `insufficient_scope` challenge. Challenges
identify the configured metadata address and one complete scope alternative.
The generated mount also serves public protected-resource metadata through Goa's
native handler. It advertises basic-access scopes, not every tool's permissions.
Origin rejection and domain failures retain their own meanings; errors returned
after dispatch never trigger a resource authorization retry.

Successful requests carry verified identity. Service code reads
`mcp.ResourcePrincipalFromContext(ctx)` to obtain the issuer, subject and client
identifier; these values do not come from model arguments. Identity alone does
not establish permission for a domain operation. Keep domain authorization in
the original configured Goa endpoint.

`owner.OAuth2Auth`, `owner.JWTAuth` and `owner.BearerAuth` implement Goa's native
authentication signatures. A service may embed the owner or delegate its original
authentication callback to the matching method. Each callback runs Goa's own
scope validator. The signed profile reuses token verification only for the same
owner, exact token hash and still-valid interval. Introspection always asks the
issuer again. Direct Goa calls verify before returning authenticated context.

Regenerate protected servers and update their composition roots together. There
is no optional verifier or compatibility constructor. Independent API keys keep
their native bindings; a different credential owner cannot share the bearer
header. The [independent authorization checks](../integration_tests/conformance/README.md)
record the verified profiles and their fixture limitations.

For a fixed Goa result view, server encoding, the advertised result schema and
the generated agent decoder use only the selected fields. Required fields in
that view remain required. Fields outside the view are rejected if they appear
in the decoded response; they are never restored as zero values. Nested
occurrences of the same result type can retain different views. A missing object returned by a service is an internal
error; empty collections remain valid. A view selected during service execution
returns `{"type":"view-name","value":...}` for tools and JSON resources.
Generated agent codecs and stored result validation keep this tag and enforce
only that branch's declared fields. Two views with identical fields retain
separate names. Prompts, resource-template reads and suggestions keep their flat
protocol responses, with every selectable view checked during generation.
Deploy regenerated servers and consumers together when changing the result shape.

Generated JSON-RPC clients use the same transport implementation. Their tool
caller is constructed with `NewCaller(client, clientInfo, inputSupport, retryPolicy)`.
The generated client supplies one private HTTP binding factory derived from the
same design that defines the server catalog. Both `NewClient` and `NewCaller`
use its tool behavior and native credential query names; neither reconstructs
these facts from schemas during a request.

For a domain API key mapped with `Param("credential:api_key")`, supply its value
through the generated protocol payload's HTTP credential field. Goa encodes that
value in the query and the original service authentication receives it. OAuth
still identifies the configured resource without that credential, and sends only
the access token in `Authorization: Bearer`. Metadata discovery and token grants
never receive the domain key. Every other URL component, including escaped paths
and ordinary query values, must match the configured resource exactly. A resource
address containing any credential query field declared by the service is rejected
before discovery, including when the current operation is a catalog request.

The third argument of `mcp.NewHTTPTransport` is now `mcp.HTTPBindings`. Replace a
previous tool map with `mcp.HTTPBindings{Tools: toolBindings}`; imported callers
have no native credential query names. Regenerate native clients to obtain the
new factory. There is no compatibility constructor.

`CallResponse.Content` is `content.Blocks` from `runtime/content`. It contains
ordered, typed text, image, audio, resource-link, or embedded-resource blocks.
The same closed value contract has a validating JSON codec and deep-copy method
for transport replies and saved values. Decoding checks every block before
replacing the receiver; encoding rejects malformed caller-built values.
An empty sequence encodes as `[]`. `StructuredContent` retains the exact JSON
value,
including primitive values, arrays, and explicit null. Generated executors decode
it using the declared result codec. Text content is never parsed as a substitute
for a missing structured result.

Generated direct clients preserve those same five kinds in a shared `ContentItem`
for tool and prompt replies. `Text` and `Data` are presence pointers, so empty
content is distinct from a missing required field. Resource links retain icons,
annotations and extension metadata; embedded resources retain their own metadata.
The generated decoder rejects missing kind-specific fields, invalid base64,
invalid annotation values and ambiguous text/blob representations. Annotation
priority bounds zero through one, inclusive, apply to each content item; there
is no sum or operation-wide priority limit.

This is a breaking generated Go contract: regenerate direct clients, replace
references to the removed `MessageContent` with `ContentItem`, and dereference
`Text` only after selecting a text item. Runtime content types now live in
`runtime/content`; replace references such as
`mcp.TextContent` with `content.TextContent`. The old namespace has no aliases.
`content.ResourceLink.Size` preserves MCP's JSON number as `*float64`, and
`Icons` retains the supplied descriptions.
Decoding icons never fetches or renders their URIs. Method-backed prompt
services can also author these five kinds through typed Goa results; see
[the prompt contract](dsl.md#method-backed-mcp-prompts). The generated adapter
rejects non-finite authored priorities and resource sizes before response
encoding, so clients receive an internal-error response.

Generated MCP executors preserve validated `Content` in `planner.ToolResult.Blocks`
while decoding domain JSON with the declared result codec. A tool that declares
structured fields must still return that JSON; content alone cannot satisfy it.
A tool without structured fields can return content while omitting structured
JSON, including a Goa method whose `ToolContent` field is its entire result.
MCP tool failures also keep their returned blocks.

A domain error from a configured service endpoint becomes a completed tool-error
result. A Goa server fault, a method's declared fault error, an invalid returned
value, or an undeclared result view becomes an internal protocol error instead.
`MCPAdapterOptions.ErrorMapper` controls the disclosed message while the original
error keeps its classification. For example, replacing a result-validation fault
with `errors.New("service unavailable")` still returns an internal error; replacing
a domain rejection with `goa.Fault("request rejected")` still returns a tool error.
The generated executor records an internal failure with `RecoveryFinish` and
does not replay the service operation. A fault response does not prove that the
service rolled back effects that occurred before returning it.

Tool activities, externally supplied results, saved result events, planner outputs,
child final results and host `ToolEndPayload.Blocks` retain the same ordered value.
`NewToolResultReceivedEvent` requires a blocks argument; pass the validated content
or an empty sequence. Each owner receives an independent copy. Checkpoint version
eleven stores content and verifies that the saved event and batch result agree;
zero blocks has the same meaning whether its in-memory slice is nil or empty.
Model history reads content from the accepted saved event for the exact call,
including when the structured JSON is replaced by the existing omission preview.
Goa methods author rich content with [ToolContent](dsl.md#authored-mcp-tool-content).
The generated adapter excludes the marked field from structured JSON, model
schemas, examples and field metadata. Fixed and service-selected views retain
only their selected content. Content-only methods use the same executor path
without inventing an empty domain result.

Model tool results now expose `model.ToolResultPart.Blocks` beside their semantic
`Content`. Message JSON and independent copies retain every block, order and
metadata. The complete-request byte and work checks include blocks before
copying or decoding media; this adds no per-run content limit. Native provider
encoders keep text, supported images and documents inside the matching tool
result. OpenAI and Bedrock encode PDF, plain text, CSV, Word, Excel, HTML and
Markdown in the nine formats represented by `model.DocumentFormat`. Anthropic
and Vertex encode PDF and plain text and reject the other document formats.
Explicit user-only content, icons and opaque `_meta` stay out of provider requests. Resource links remain descriptions; encoding does
not open their addresses. `model.ErrToolContentUnsupported` identifies media
that the selected tool-result API cannot represent, including audio in the
current adapters and GIF images in Vertex function responses. Empty media
remains valid MCP content but cannot be sent as a native model image or file.
Storage and host content must retain those values. Vertex uses the documented
Gemini 3 function-response media contract; selected-model acceptance remains
owned by the provider. Regenerate or update both sides of any model gateway
before sending content-bearing message records to older decoders.

Content types retain raw JSON extension metadata. The standalone codec generator
supports `Any` and `Bytes` fields explicitly represented as `json.RawMessage`,
preserving their open JSON values while checking syntax, text and duplicate
members. See [JSON codecs](json_codecs.md) for the complete supported-type contract.
Use the generated MCP endpoint clients and servers to encode and decode protocol
envelopes; their content validators also enforce MCP's selected variant.
No text-only codec alias remains.

### Private authorization storage

Every built-in OAuth client requires an `AuthorizationStore` scoped to one host
user or application. Set `ClientCredentials.Store` or `AuthorizationCode.Store`;
enterprise identity constructors receive the same dependency, and their resource
transports use it automatically. Share a store across that user's resource
transports and reconstruct it against the same private storage namespace after a
restart. Different users must have separate namespaces even when they share a
client registration. For process-only sessions, choose
`mcp.NewMemoryAuthorizationStore()` explicitly.

The host implements `WithCredentials(ctx, keys, use)`. It gives the callback
exclusive access to the complete requested record set, in the supplied key order,
and releases access when the callback returns. Access must be serialized across
all host instances using the same account storage. There is no nested locking
requirement. Each record provides `Load() (data, exists, err)` and `Save(data)`.
`Save` commits before returning and a later callback failure must not roll back an
earlier save. Waiting and storage operations respect the supplied context.

Keys and record bytes are private framework values. Goa-AI derives keys from the
exact issuer, registered client, grant purpose and resource; the generated record
codec checks the same identity before reuse. The host stores the bytes unchanged
in encrypted storage and does not inspect their fields. Corrupt or incorrectly
bound records stop authorization rather than silently triggering new consent.
Neither keys nor records belong in logs, model arguments, agent checkpoints or
shared storage owned by another service. The initiating host service owns its
credential backend; other services use its authenticated APIs.

Before a browser refresh or SAML bootstrap, the runtime commits a pending record.
It saves the completed credential before sending any MCP request. If an exchange
or save has an uncertain outcome, a subsequent load determines whether the new
credential was committed. A pending browser record starts fresh host consent;
a pending SAML record requests a fresh host assertion. The possibly consumed
credential is not reused. Storage errors stop before MCP dispatch and do not
expose token bytes. Scope requests survive pending exchanges, and omitted issuer
lifetimes create no local retention or expiry policy.

This changes the client construction API: supply the explicit store
and regenerate callers together. There is no previous durable record format to
migrate and no compatibility reader. Reverting to process-only storage discards
retained authorization and requires fresh host consent. The
[independent protocol checks](../integration_tests/conformance/README.md)
record the tested profiles and their fixture limitations.

### Client registration

An OAuth application registration identifies one client at one exact HTTPS issuer
and chooses its authentication. Construct it separately from the grant:

| Registered authentication | Constructor |
| --- | --- |
| Public client with no secret | `NewPublicClientRegistration(issuer, clientID)` |
| Secret in the Basic header | `NewBasicClientRegistration(issuer, clientID, secret)` |
| Secret in the token request body | `NewSecretClientRegistration(issuer, clientID, secret)` |
| Signed client assertion | `NewSignedClientRegistration(ClientAssertion)` |
| Public HTTPS metadata document | `NewPublicClientMetadataRegistration(issuer, documentURL)` |
| Signed HTTPS metadata document | `NewSignedClientMetadataRegistration(ClientAssertion)` |

Each constructor returns `(*ClientRegistration, error)`. Registration contains no
user, resource permission or access token. Applications may share it across grants;
each constructed transport owns its user and resource credentials independently.
The issuer must support the exact selected authentication method. When
`token_endpoint_auth_methods_supported` is omitted, the generated metadata decoder
applies the [RFC 8414 default](https://www.rfc-editor.org/rfc/rfc8414.html#section-2):
`client_secret_basic`. An explicit empty list or another method does not permit
Basic, and null is rejected. The runtime never tries another method, relocates a
secret or performs dynamic registration.

Goa generates separate required authentication fields for each grant. Basic
credentials are individually form-encoded before native header encoding; they
are absent from the request body. POST credentials appear only in the generated
token form. Signed authentication uses a fresh assertion for every exchange.
No application supplies a form encoder or a callback editing authentication fields.

### Client-secret authorization

Construct a confidential registration, then request machine permissions with
`NewClientCredentialsHTTPTransport`:

```go
registration, err := mcp.NewSecretClientRegistration(
    "https://identity.example/tenant", registeredClientID, registeredClientSecret,
)
if err != nil {
    return err
}
transport, err := mcp.NewClientCredentialsHTTPTransport(mcp.HTTPOptions{
    Endpoint: "https://records.example/mcp",
    Client: httpClient,
    ClientInfo: mcp.ClientInfo{Name: "records-agent", Version: "1"},
}, mcp.ClientCredentials{
    Store: accountAuthorizationStore,
    Registration: registration,
    Scopes: []string{"records:read"},
})
if err != nil {
    return err
}
caller, err := mcp.NewHTTPCaller(mcp.HTTPOptions{
    Endpoint: "https://records.example/mcp",
    Client: transport,
    ClientInfo: mcp.ClientInfo{Name: "records-agent", Version: "1"},
})
```

Use `NewBasicClientRegistration` when the application is registered for Basic
authentication. Machine grants require confidential authentication and advertised
`client_credentials` support. Public registrations are rejected at construction.
The independent Basic and ES256 machine fixtures pass with explicit HTTPS trust
and registration issuer configuration. See the
[conformance instructions](../integration_tests/conformance/README.md) for their
exact scope and the limitations of the broader independent referee runs.

Supply the same transport to a generated HTTP client's `NewClient` with its normal
encoder and decoder; generated `NewCaller` retains its grant. Native domain
arguments and URL credentials still follow the original generated contract.
Before each MCP attempt, generated clients read protected-resource and issuer
metadata and verify their exact identities. Missing well-known resource metadata
can use a validated discovery challenge without executing a domain tool.

Token reuse ends at the returned lifetime in seconds, measured from before
exchange. Missing lifetime means obtain again for the next operation; zero means
expired. Cancellation covers discovery, exchange and waiting behind another call.
The constructor copies the supplied `*http.Client` and rejects redirects.
Failures before MCP dispatch disclose no credentials or issuer diagnostics.
Machine HTTP 401/403 responses remain terminal; unchanged credentials are not retried.

### Signed client-assertion authorization

A signed JSON Web Token (JWT) authenticates the application independently of its
grant. The host supplies facts agreed during registration:

```go
registration, err := mcp.NewSignedClientRegistration(mcp.ClientAssertion{
    Issuer: "https://identity.example",
    ClientID: registeredClientID,
    AssertionIssuer: registeredAssertionIssuer,
    Audience: registeredAssertionAudience,
    Lifetime: registeredAssertionLifetime,
    Signer: registeredSigner,
})
```

Check the constructor error, then supply `registration` to `ClientCredentials` or
`AuthorizationCode`. Their permission sets belong to each grant, not this signing
configuration. `registeredSigner` is a constructed `jose.Signer` from
`github.com/go-jose/go-jose/v4`. Its key implementation owns signing timeouts;
options must not override the algorithm header. Issuer metadata must advertise
`private_key_jwt` and the actual asymmetric signing algorithm. RSA, RSA-PSS,
ECDSA and Ed25519 are supported. Shared-secret signatures are rejected.

`ClientID` becomes the signed subject. `AssertionIssuer` identifies the registered
signing entity; `Audience` is the registered authorization-server identity.
Discovery never guesses those values. `Lifetime` is the validity of one assertion
in positive whole seconds, with exclusive expiration; it imposes no access-token
or operation lifetime. Each exchange signs fresh issued-at, expiry and random
identifier claims. Signing cancellation, expiration or failure stops before exchange.
The form contains no duplicate client identifier or secret. Only the returned
resource access token reaches MCP; assertions and signer diagnostics never enter
arguments, checkpoints, errors or traces.

[RFC 7523](https://www.rfc-editor.org/rfc/rfc7523.html) defines signed authentication.
The [pinned MCP machine profile](https://github.com/modelcontextprotocol/ext-auth/blob/fb374c7db2b34f18ca9183882e0beecdf661892b/specification/draft/oauth-client-credentials.mdx)
remains subject to independent conformance verification before release.

### Browser authorization

Browser grants use the same constructed registration for public, Basic, POST or
signed authentication. The registration fixes one trusted issuer. If
resource metadata changes to another issuer, the transport stops before sending
credentials there. The host must construct a registration for the new issuer;
peer metadata cannot transfer existing issuer credentials or establish that trust. A host supplies sign-in and consent for one user:

```go
registration, err := mcp.NewPublicClientRegistration(
    "https://identity.example/tenant", registeredPublicClientID,
)
if err != nil {
    return err
}
transport, err := mcp.NewAuthorizationCodeHTTPTransport(mcp.HTTPOptions{
    Endpoint: "https://records.example/mcp",
    Client: httpClient,
    ClientInfo: mcp.ClientInfo{Name: "records-host", Version: "1"},
}, mcp.AuthorizationCode{
    Store: accountAuthorizationStore,
    Registration: registration,
    RedirectURI: "https://host.example/oauth/callback",
    Authorize: authorizeInBrowser,
})
```

Check the transport error. Construct a separate transport for each host user and
resource, even when their application registration is shared. The endpoint
restricts request delivery. Validated resource metadata selects the token audience,
which can be that exact endpoint or the exact origin from origin well-known
metadata. Grants, refreshes and private saved records use that audience without
allowing requests to sibling endpoints. A changed audience receives its own saved
record and does not inherit another audience's permissions or refresh credential. `Authorize(ctx, URL)`
returns the complete redirect URL and respects cancellation; neither URL may be logged.
The runtime creates fresh state and a private Proof Key for Code Exchange (PKCE)
verifier, verifies advertised S256 support, and checks the exact redirect and issuer
before exchanging the code through a native generated client. A present callback
`iss` always matches the selected issuer, including error responses. Omission is
rejected when issuer metadata requires it. Authorization-code support uses its
standard metadata default when the grant list is omitted.

For self-hosted registration, select `NewPublicClientMetadataRegistration` or
`NewSignedClientMetadataRegistration` before constructing this same browser grant.
The client identifier is the exact HTTPS document URL with a path and no dot
segments. The issuer must advertise document support. The document must identify
that URL, provide a name, register the callback and declare the selected public or
signed authentication. Grant and response lists use their standard code defaults
when omitted. Shared-secret properties are forbidden. The host publishes the
document; the client validates it before consent.

Signed documents declare `private_key_jwt` and exactly one HTTPS `jwks_uri` or
inline `jwks` containing valid public keys only. The authorization server resolves
key URLs and verifies assertions; the client does not fetch another key catalog.
Documents with another identity, authentication, callback, private keys or both/neither
key sources are rejected. `redirect_uris` must be present but may be empty for
grants that have no browser callback; browser membership remains required.
See [MCP client registration](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/client-registration)
and its referenced [metadata authentication draft](https://www.ietf.org/archive/id/draft-ietf-oauth-client-id-metadata-document-00.html#section-6.2).

Before initial consent, the transport requests `server/discover` without a token.
The resource's Bearer challenge supplies the authoritative initial scopes. If it
omits scopes, explicit host scopes or the resource's `scopes_supported` provide
the fallback; if neither exists, the request omits scope. This probe does not
execute a domain tool. Saved grants and refreshes retain established permissions:
newly advertised scopes alone do not open another consent flow. A later resource
challenge can request additional permissions as described below.

An expired token can use its private refresh credential when the issuer supports
refresh. A client-metadata registration must also include `refresh_token` in its
registered grant list. A rotated refresh credential replaces the previous value;
omission retains it. A rejected refresh stops with an error instead of opening a
second consent flow. Refresh requests use the current operation's cancellation
context, and refresh credentials never enter MCP arguments, checkpoints or errors.

A fresh grant can retain the same opaque token value; the runtime tracks the
private grant result rather than interpreting token bytes. A browser client may
recover once after an explicit HTTP authorization rejection
within one HTTP request round, including its stream retries. A 401 can obtain a
fresh credential; a 403 requires an `insufficient_scope` Bearer challenge naming new scopes. Advertised
metadata takes priority over well-known locations and must bind the configured
resource and issuer. The new request preserves prior requested and returned
scopes alongside the challenged scopes. Returned scope names are issuer facts;
the resource server owns their hierarchy and decides whether a token permits an
operation. Ordinary 403s, repeated scope requests and a second
rejection stop. Concurrent calls share a refresh exchange.

This recovery applies to a request rejected before tool execution. A lost event
stream still follows the separate trusted read-only or idempotent retry policy.
The authorization limit applies across all such stream attempts for that
request round. A later host-input round receives its own allowance. If an
earlier stream lost its tool result, a later rejected attempt
returns `OutcomeUnknownError`; its HTTP rejection remains available through
`errors.As`. That rejection cannot establish that the earlier tool never ran.
Durable host authorization and independent conformance remain release requirements.

### Enterprise authorization

An enterprise client can use a user's existing single sign-on (SSO) credential to
request access to an MCP resource. The identity provider issues a signed grant for
the resource's authorization server. That server validates the grant and issues the
access token sent to MCP. These are separate registrations and token purposes;
an identity credential or intermediate grant is never an MCP bearer token.

Construct one `EnterpriseIdentity` per host user and identity-provider registration:

- `NewIDTokenEnterpriseIdentity` uses the host's validated OpenID Connect ID token,
  including an encrypted token.
- `NewSAMLEnterpriseIdentity` uses a validated SAML assertion. The runtime applies
  the required base64url encoding and exchanges it once for an identity-provider
  refresh credential shared across that user's MCP resources.
- `NewRefreshTokenEnterpriseIdentity` obtains the current identity-provider refresh
  credential from the host's existing SSO owner.

Each constructor takes a constructed `ClientRegistration`, an already-built trusted
`*http.Client`, an `AuthorizationStore` for that host user, and
`func(context.Context) (string, error)`. The callback returns a
credential already validated for this registration and user; the host owns sign-in,
identity validation and any new user interaction. Share registrations across users,
but never share their identities. Prefer confidential registration for enterprise
authorization; explicitly configured public registration is also supported.

```go
identity, err := mcp.NewIDTokenEnterpriseIdentity(idpRegistration, idpClient, accountAuthorizationStore, hostIDToken)
if err != nil {
    return err
}
transport, err := mcp.NewEnterpriseHTTPTransport(mcp.HTTPOptions{
    Endpoint: resourceURL,
    Client: resourceClient,
    ClientInfo: mcp.ClientInfo{Name: "host", Version: "1"},
}, mcp.EnterpriseAuthorization{
    Identity: identity,
    Registration: resourceRegistration,
    Scopes: []string{"records:read"},
})
if err != nil {
    return err
}
```

The identity-provider client and resource client retain their own trust settings.
All four registration authentication methods compose through native generated
forms. A fresh signed client assertion authenticates each signed exchange. The
identity request names the exact resource issuer as its audience and the exact
MCP resource. Returned scope restrictions are preserved during redemption and
when the final response omits scope.

The ordinary HTTP transport retains final resource tokens, serializes replacement
and bounds recovery after an explicit authorization rejection. Token renewal asks
for a fresh identity grant; it does not use a resource refresh credential as a
substitute browser flow. Resource transports keep separate access tokens even
when they share one user's SAML bootstrap. A pending bootstrap or reported refresh
expiration calls the host for a fresh assertion. The SAML callback must obtain a
newly issued assertion each time it runs; a previously submitted assertion is
never retained or automatically resent.

Optional enterprise metadata advertisements may be absent when the host explicitly
configures this flow. An advertised profile must satisfy its mandatory grant
relationships. Metadata documents still require the configured authentication,
exact client identity and registered enterprise grant; non-browser documents can
have an empty redirect list. Intermediate grants with the wrong purpose, bearer
usage, malformed shape or reported expiration fail before resource redemption.
Host credential errors are returned without secret details; cancellation is preserved.

Identity bootstrap and resource tokens use the same explicit host store.
Independent checks and their fixture limitations are recorded in
[the verification report](../integration_tests/conformance/README.md). Regenerate
and coordinate callers before deployment. See the [stable enterprise profile](https://github.com/modelcontextprotocol/ext-auth/blob/fb374c7db2b34f18ca9183882e0beecdf661892b/specification/stable/enterprise-managed-authorization.mdx)
and its [identity authorization grant contract](https://www.ietf.org/archive/id/draft-ietf-oauth-identity-assertion-authz-grant-04.html).


### Request-scoped MCP progress

**Required upgrade:** regenerate MCP servers with the updated Goa-AI generator
and rebuild them with the matching runtime before deployment. A dependency-only
update is unsafe: older generated servers place response streaming before HTTP
middleware, so a keepalive could commit headers before middleware accepts the
request. Verify the regenerated `handleHTTP` owns `ServeProgress` and, when
applicable, `ServeSubscriptions`; the outer guard must run before middleware.
Deploy generated servers and runtime together. Roll back both together. Direct
`ServeProgress` callers must likewise invoke it after authentication, protocol
validation and HTTP middleware have accepted the request and chosen its headers.


HTTP responses that accept `text/event-stream` send a flushed SSE comment every
15 seconds while waiting for service work, even without a progress token. These
comments keep an otherwise silent response active through idle intermediaries;
clients ignore them. This interval is not an execution deadline. If the handler
finishes before the first comment or progress update, its ordinary JSON response
is preserved. JSON-only requests and Task operations retain ordinary responses.
The generated final JSON-RPC response remains the last message in an event stream.

The response worker is stopped and joined before the handler returns. Cancellation
or a handler panic interrupts an active write using a terminal write deadline;
healthy responses retain the HTTP server's existing write deadlines and backpressure.
Custom response writers must expose write-deadline support to interrupt blocked
writes. No bounded completion is promised for a connected peer that stops reading.


A unary service method can call `mcp.ReportProgress(ctx, value, total, message)`
and check its error. The generated HTTP and stdio adapters supply the client's
token and send updates before the final result. Reporting without a requested
token is a no-op, so the same method remains usable through ordinary transports. Progress
values must be finite and strictly increase within that request. They are not
normalized percentages; the protocol does not require a non-negative value or
that progress stay below the optional total.

Direct HTTP and stdio callers request updates with
`mcp.WithProgress(ctx, handler)`. The transport creates a unique token and gives
the handler a typed `mcp.Progress` containing the actual request ID, work value,
optional total and optional message. A permitted HTTP retry gets a new token and
request ID, so its work values start a separate sequence. The transport verifies
the final reply against the network attempt's ID before restoring the original
ID solely for Goa's generated decoder.

Task get, update and cancel operations do not support progress. They send no
progress token even when their context inherits a `WithProgress` callback.
An explicit progress token on a direct Task request is rejected before dispatch.
The server progress wrapper leaves Task replies as ordinary responses; service
work reports its changing state through Task observations.

Handlers run synchronously in the operation's goroutine before its final reply.
Keep them short, honor their context, and check delivery errors. Stdio retains
one waiting message per operation and applies backpressure instead of growing an
unbounded notification queue. Cancellation or a callback error stops waiting and
sends cancellation for that actual stdio request. Late notifications cannot
complete or update a different call. A callback failure does not authorize a
retry; a tool's outcome may be unknown.

Tool activities forward updates to `stream.ToolProgress` when a session and host
stream exist. `StreamProfile.ToolProgress` controls visibility;
`RuntimeHostProfile()` enables it. Each event retains runtime-owned tool-call,
parent-call, run and session identity alongside the transport request ID.
Progress is live host information. It creates no completed tool result, model
argument, durable run event or continuation state. The trusted host owns any
smaller public representation it shows to users.

### MCP change subscriptions

HTTP and stdio callers expose `Listen(ctx, filter, handler)`. One invocation
sends `subscriptions/listen` and waits until the server completes it, the host
cancels it, the handler fails, or the connection ends. The handler first receives
`SubscriptionAcknowledged` with the subset of requested changes the server
supports. It then receives accepted catalog changes, resource updates or full
Task state. Check that acknowledgment before relying on a notification kind.

```go
err := caller.Listen(ctx, mcp.SubscriptionFilter{
    ResourcesListChanged: true,
    ResourceSubscriptions: []string{"file:///documents/readme"},
}, func(ctx context.Context, event mcp.SubscriptionEvent) error {
    return handleMCPChange(ctx, event)
})
```

For a generated Goa JSON-RPC client, bind the same event handler with
`WithSubscriptionEvents(ctx, handler)`, then call its typed
`SubscriptionsListen` endpoint with the generated filter payload. The handler
receives validated acknowledgment and update events; the endpoint returns the
final typed result. Calling that endpoint without an event handler fails before
network dispatch. The shared callers' `Listen` methods bind the handler for you.

Set `TaskIDs` to select existing server tasks. The shared `Listen` methods then
advertise the Tasks extension for this request. A `SubscriptionTaskChanged`
event supplies its full validated observation in `event.Task`, with the same
status accessors as `GetTask`. The server may acknowledge only some selected
IDs; notifications for any other task fail before the callback. Task input
requires the caller's advertised form or URL support. The HTTP request validator
rejects a nonempty task selection without the Tasks extension using `-32021`
and names the missing capability. A Task update does not
ask the host to replay the original tool call.

Generated native job sources use `SubscriptionSource()` to publish accepted full
Task snapshots. Durable agent handling retains the Task and settles cancellation
without repeating its creator. See [native job tools](dsl.md#native-job-tools)
and [Task clients](#mcp-task-clients).

The application supplies `handleMCPChange`. A catalog-change event tells it to
reload that catalog; a resource-update event supplies the address to read again.
An updated address may identify a sub-resource of an accepted resource, so the
transport does not invent a URI-prefix or filesystem authorization rule. The
resource service owns access and which changes belong to a subscription.

The transport owns the exact listen request ID and checks every notification's
subscription metadata. A change before acknowledgment, duplicate acknowledgment,
unrequested notification kind, or mismatched request ID fails that listener.
The acknowledgment can omit unsupported kinds; it cannot add unrequested kinds or
resource addresses. An empty filter and an empty acknowledgment are valid.
Resource strings retain their exact values without trimming or normalization.

Handlers run synchronously in their operation's goroutine and must honor their
context. Stdio retains one waiting message per operation; a slow callback applies
backpressure to the shared reader. Cancellation releases its blocked delivery.
Late events for a finished request cannot reach another listener or tool call.
Host cancellation sends the actual stdio request ID. A server's valid stdio
cancellation returns `SubscriptionCancelledError` with its optional reason;
invalid or already-finished cancellation messages are ignored. HTTP cancellation
closes the request's response body instead of sending a notification.

A graceful completion must include the same subscription ID. A connection ending
without it returns an interruption error. `Listen` sends no automatic reconnect
and retains no protocol session or resume cursor. The host decides whether to
open a new listener with a fresh request ID. Callback failures also end the
listener and are not retry signals.

The shared HTTP and stdio producers use `ServeSubscriptions` and
`ServeStdioSubscriptions` around a validated `subscriptions/listen` handler.
The configured source first authenticates and selects the authorized subset,
then calls `AcknowledgeSubscription(ctx, filter)`.
`ReportToolsChanged`, `ReportPromptsChanged`, `ReportResourcesChanged` and
`ReportResourceUpdated(ctx, uri)` send only acknowledged change kinds. These
functions require the active listen context; ordinary service contexts return an
error. The source owns whether an updated URI belongs to an accepted resource,
including a sub-resource, and must handle every returned delivery error.

The transport supplies the exact request ID, serializes concurrent sends and
retains the first failed write. Acknowledgment narrows the requested filter once.
The final generated response must be complete and contain only standard result
fields; the transport adds its subscription ID while preserving other raw
metadata. A source rejection before acknowledgment retains its JSON-RPC error
and HTTP status. Cancellation ends delivery; retained contexts cannot send after
the handler returns. Response headers written before acknowledgment remain on
the stream. The producer neither authorizes a source nor advertises capability.

Generated HTTP and stdio servers bind one typed source with
[`SubscriptionSource()`](dsl.md#resource-update-subscriptions). The original
configured Goa endpoint authenticates the request and receives native resource
URIs and/or creator-named job selections. For a changed job, the adapter calls
its configured observation endpoint and sends the same full snapshot as
`tasks/get`, retaining its credentials, mapped URL fields, selected view and
content. The source receives native IDs; each accepted MCP handle receives its
own snapshot. The request retains only this selection mapping. Its source sends an acknowledgment/update union through the ordinary
Goa streaming interface. Generated codecs validate each value; the shared
transport owns IDs, ordering and framing. Only sources selecting resources
advertise `resources.subscribe`. Task-only sources do not claim that capability. Unsupported catalog-change flags are omitted from its
acknowledgment. Dynamic catalog sources select the supported catalog-change
kinds through the same authored stream. Fixed generated catalogs do not emit
catalog changes, and private agent/session streams are not MCP subscription
sources. See the [generated source contract](dsl.md#resource-update-subscriptions)
and the [MCP subscription contract](https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/subscriptions).

### Interrupted HTTP responses

Retries belong to the application's HTTP caller, inside one worker activity.
Configure `HTTPRetryPolicy` on `HTTPOptions.RetryPolicy` or pass it to the
generated `NewCaller`:

```go
retryPolicy := mcp.HTTPRetryPolicy{
    MaxAttempts: 2,
    TrustToolAnnotations: true,
}
```

`MaxAttempts` counts attempts governed by the interrupted-stream policy for one
request round, including the first. Zero selects one attempt; negative values are
rejected. An OAuth rejection can add one separately bounded resend after a fresh
grant; it does not consume this stream allowance because the rejected attempt did
not execute the tool. For example, two stream attempts plus one credential
recovery can send three POSTs. A later host-input round gets its own allowance.
This setting does not change run-wide tool budgets or enable worker retries. MCP activities still execute at most once after worker loss.

Enable `TrustToolAnnotations` only for a server whose behavior declarations the
application trusts. A trusted `readOnlyHint: true` or `idempotentHint: true`
permits retrying an SSE response that ends before its final message. Missing
hints and explicit false values do not permit it. `destructiveHint: false`
alone does not authorize retry. Generated callers use design-time hints;
imported callers read them in the current authorization context.

Every retry keeps the exact arguments, host answers, and opaque request state,
uses a fresh JSON-RPC ID, and sends a new POST. There is no GET resumption or
`Last-Event-ID`. Cancellation, malformed messages, HTTP or JSON-RPC errors, and
complete tool-error results do not trigger this retry path. Exhaustion retains
`OutcomeUnknownError` and stops runtime recovery. A lost response is classified
as unavailable; a real deadline expiry is classified as timeout.

The annotations describe server behavior; they do not enforce it. An idempotent
service must own preventing additional effects for identical arguments. Request
IDs only correlate responses and do not supply business-operation identity.
The released changelog's unconditional reissue wording remains a conformance
question; this policy does not claim that maintainers have clarified it. See the
[upgrade plan](mcp_protocol_upgrade_plan.md#interrupted-http-responses-and-operation-ownership).

### Unfinished calls and host input

An `input_required` result leaves the tool unfinished. `CallResponse.InputRequired`
contains the server's exact input IDs, elicitation requests, and optional opaque
request state. Configure `InputSupport{Form: true, URL: true}` only when the host
can present those interactions and return trusted answers. A form uses the
protocol's flat primitive schema. URL consent, decline, and cancel carry no form
content. Server-assigned input keys are arbitrary strings, including an empty
string. Keep each key unchanged in the answer object; whitespace, case and
Unicode are significant. The runtime requires the exact requested keys.

The caller uses `resultType` to select the result contract. MCP permits extra
result fields; completed-content fields on an `input_required` response never
become a final result, and continuation fields on a `complete` response never
start another round. Null input requests or request state are invalid. Completed
responses require non-null content; their structured content may be JSON null.

`WithoutHostInput(ctx)` restricts one operation and its child contexts. Shared
HTTP and stdio callers then omit form and URL capabilities, reject continuation
data before any network request, and reject unfinished results, including
state-only results. Other operations on that caller retain configured support.
Generated executors derive this restriction from `ToolCall.TextOnly`; the model
cannot choose it. Custom executor outcomes and restored checkpoints also cannot
introduce MCP host input into a text-only run. These rejections do not dispatch a
continuation, publish an input prompt or retry an accepted tool operation.

Generated MCP and native `BindTo` executors return this unfinished outcome to
the agent runtime. Generated registry providers send the same host requests
through registry wire protocol 15; the consumer returns the existing unfinished
execution outcome. Only the completed branch runs tool-result transforms,
bounds and server-only data conversion.
The runtime saves the original tool arguments and opaque state in the current
agent suspension format (`goa-ai.run-suspension.v15`), then publishes
`await_mcp_input` to the trusted host. The host resumes the exact saved
suspension with `PendingInputResponse.MCP`, containing the tool call ID and a
response for each requested input ID. The runtime validates
the answers and executes the next round of the same call. The model never authors
transport IDs or server state. A state-only round has an empty request map; the
host decides when to resume it with an empty response map. An empty request
object with no state also resumes with an explicit empty answer object; both
shared callers and generated clients preserve that continuation presence. No completed tool event
or model-visible result is recorded until the remote call finishes.

### Executable ownership and upgrade

Compose one generated `NewMCPExecutor(caller)` per runtime binding, then pass it
to the generated `RegisterUsedToolsets` executor option. Multiple agents can use
that binding with different model-visible catalogs. Agent configuration supplies
the planner; it no longer contains `MCPCallers` or `WithMCPCaller`. Generated MCP
registrations allow one activity attempt, so workflow retries do not silently
repeat an external side effect.

This is a breaking upgrade. Remove the DSL `ProtocolVersion` option and
regenerate all packages. Deploy clients and servers using the same current
protocol. Resolve incompatible suspended runs on their owning worker version
before installing the new runtime. Only `goa-ai.run-suspension.v15` is accepted;
earlier checkpoints have no legacy reader or conversion path. Rollback requires
compatible binaries, generated contracts and stored data; current suspensions
cannot be resumed by the previous runtime. See the
[complete release upgrade instructions](releases/v0.89.0.md#required-upgrade-actions).

Registry wire protocol 15 carries a workflow-owned execution sequence and one
typed operation separately from tool arguments. The original tool call uses
sequence zero; every new input continuation or Task operation advances it.
Duplicate delivery retains the sequence and returns its saved outcome. Required
input completes one service invocation while the durable workflow keeps the
logical tool call unfinished. Regenerate and deploy registry replicas, providers
and consumers together. Drain accepted calls and old providers before cutover;
mixed wire versions are rejected. Preserve catalog and retirement history.
Rollback requires the previous binaries and their matching saved registry and
workflow data. The separate catalog storage conversion described in the
[registry storage upgrade](#registry-storage-upgrade) still applies when upgrading
from combined catalog records.
Regenerated schemas may have different descriptions or local definitions, so
compare the generated `ToolSchemas()` records and declaration fingerprints before
updating registry-backed providers or consumers. `DeclareServiceToolset` preserves
an immutable declaration; it returns `admission_conflict` for a changed one. For
service providers, use the existing `Register` contract with a new deployment
admission revision and the generated fingerprint. For native Agent declarations,
use `ReplaceAgentToolset` with the exact current registration token. Coordinate
that declaration change with matching providers and consumers, and retain the
selected old contracts for already accepted work. This upgrade does not rewrite
catalog storage or retired-token history.

Generated servers expose declared unary tools, fixed resource reads, and static
or method-backed prompts, plus parameterized URI reads and prompt/resource suggestions when their
`ResourceTemplate`, `PromptCompletion` or `ResourceCompletion` bindings exist. Generated clients call `completion/complete`
with a typed reference, argument and optional prior context. Suggestions retain
service order; malformed context fails before service dispatch, and oversized or
invalid output returns an internal error. The 100-value bound belongs to each
response array, while totals and later responses remain independent. See
[the suggestion contract](dsl.md#mcp-prompt-argument-suggestions).
URI templates guide discovery; one typed reader owns non-fixed URI lookup and
current authorization. It receives the exact URI and returns ordered typed
text/blob contents. No inferred variables or first-matching-template dispatch
are exposed. RFC 6570 parsing and variable collection run during generation;
resource reads do not use the parser. See
[the resource contract](dsl.md#parameterized-mcp-resources).
Additional declarations enable subscriptions, Tasks, and additional input;
the server advertises only authored capabilities. Host credential handling
remains application-owned. Follow the [release upgrade actions](releases/v0.89.0.md#required-upgrade-actions)
when replacing an older generated server.

## Stream Profiles

Stream profiles control which events reach a sink. Use profiles to select the
events required for a specific purpose.

| Profile | Purpose | Events Included |
|---------|---------|-----------------|
| `RuntimeHostProfile()` | Trusted host persistence, replay, and presentation | Assistant messages, live thinking, exact committed turns, tool progress, user-input requests, usage, workflow status, prompt references, and child-run links |
| `AgentDebugProfile()` | Restricted diagnostic view | All event types, including provider thinking |
| `MetricsProfile()` | Telemetry and monitoring | `usage`, `workflow` only |

```go
import "goa.design/goa-ai/runtime/agent/stream"

// A sink and its purpose-specific profile are one runtime option.
rt := runtime.New(runtimeStore,
    runtime.WithStream(sink, stream.RuntimeHostProfile()),
)
```

`RuntimeHostProfile` is not safe to forward unchanged to a browser. In
particular, live thinking and exact `AssistantTurn` messages may retain
provider-only data. The host owns the smaller public event contract and decides
which fields users see.

---

## Tool Errors

The `runtime/agent/planner` package defines the canonical failed-tool contract.
Executors classify why execution failed separately from the legal next
transition.

```go
failure := &planner.ToolFailure{
    Kind:  planner.FailureInvalidCall,
    Error: planner.NewToolError("invalid tool arguments"),
    Recovery: planner.RecoveryDirective{
        Action: planner.RecoveryCorrectCall,
        Issues: validationErr.Issues(),
    },
}
```

Executors do not set `PriorInput` or `ExampleJSON`. Activities may return a
`correct_call` failure without those fields. The workflow then verifies that
the call came from a model tool use and overwrites both fields from its retained
`ToolCall` and registered `ToolSpec` before recording the result.

### Validation Issues and Tool Failures

The model-output checks described in
[Model-Visible Tool Arguments](#model-visible-tool-arguments) happen before a
tool is scheduled. A qualifying rejection produces limited-size generated
guidance that does not include rejected argument values. The complete replacement
context separately includes quoted, untrusted call data when a complete rejected
response was retained, as defined by
[Rejected-call recovery and worker upgrades](#rejected-call-recovery-and-worker-upgrades).
Ordinary decoder and internal errors are terminal.

A tool can separately fail after execution begins because a bound service
method rejects a domain value. Generated providers convert supported Goa
validation errors into `[]tools.FieldIssue`, and registry executors preserve
those issues in `planner.ToolFailure`. The workflow supplies the original
model-authored input and generated example only after matching the saved tool
call ID. This execution-time path does not change which model-response decoder
errors qualify for correction.

When a bound Goa service method declares non-fault, non-timeout domain errors in
`design/design.go` (for example, `Error("invalid_state")` or a `Temporary()`
domain error), `goa gen` specializes those eligible error names into the
generated service executor (`service_executor.go`) and tool provider
(`provider.go`). Task-backed methods (`TaskExchange`) are excluded and keep
their existing task observation lifecycle. Regenerate agent and toolset packages
with `goa gen` after changing method `Error(...)` declarations so generated
switches stay in sync. At runtime, error classification follows path-specific
precedence:

- **In-process service executor (`service_executor.go`)**:
  1. An error implementing `planner.ToolFailureProvider` wins first.
  2. Otherwise, `toolregistry.EligibleDeclaredToolFailure` walks single-error
     unwrap chains (`Unwrap() error`; multi-error joins `Unwrap() []error` are
     rejected) for a `goa.GoaErrorNamer`. If the error is a `*goa.ServiceError`
     with runtime `Fault`, `Timeout`, `len(History()) > 1`, or field-level
     `ValidationIssues`, it is ineligible and falls through to
     `FailureInternal` (`RecoveryFinish`). If its `GoaErrorName()` matches an
     eligible declared error, it maps to `RecoveryReplan` with
     `FailureUnavailable` (when declared `Temporary()`) or
     `FailureDomainRejection` (otherwise).
  3. All other errors map to `FailureInternal` (`RecoveryFinish`).
- **Remote tool registry provider (`provider.go`)**:
  1. `toolregistry.NewToolResultDeclaredServiceErrorMessage` checks
     `planner.ToolFailureProvider` first.
  2. Field-level `ValidationIssues(err)` map to `FailureInvalidCall`
     (`RecoveryCorrectCall`).
  3. Reserved wire error codes handled by `defaultToolFailure` take precedence
     before declared-error lookup (with no runtime `Fault` guard):
     `"stale_registration"` and `"service_unavailable"` map to
     `FailureUnavailable` (`RecoveryReplan`); `"outcome_unknown"` maps to
     `FailureInternal` (`RecoveryFinish`); `"rate_limited"` maps to
     `FailureRateLimited` (`RecoveryReplan`); `"invalid_input"` maps to
     `FailureDomainRejection` (`RecoveryReplan`); `"invalid_arguments"` maps to
     `FailureInvalidCall` (`RecoveryCorrectCall`); and `"timeout"` maps to
     `FailureTimeout` (`RecoveryFinish`).
  4. When the wire code falls through to the default `FailureInternal`
     (`RecoveryFinish`) branch (`isDefaultFallthrough`), eligible declared
     errors map via `EligibleDeclaredToolFailure` to `FailureDomainRejection` or
     `FailureUnavailable` with `RecoveryReplan`.
  5. All other errors map to `FailureInternal` (`RecoveryFinish`).

Note that when a tool fails with `RecoveryReplan` (`FailureDomainRejection` or
`FailureUnavailable`), the runtime's next planner turn removes that failed tool
from the advertised tool catalog so the model replans using the remaining tools
or responds directly to the user.

---

## Model Middleware

The `features/model/middleware` package wraps opaque validated model clients.
Middleware receives a `model.Client` and returns `(model.Client, error)`;
always handle both values. The word **raw** is reserved for `model.Provider`
values and their unvalidated responses or streams.

External packages can no longer implement `model.Client`. Migrate a custom
client implementation into a provider, put custom wrappers below the validation
boundary with `model.WrapClient`, and expose only the opaque client returned by
`model.NewClient`:

```go
// Before: a custom wrapper implemented model.Client directly.
type loggingClient struct {
    next model.Client
}

// After: provider-side code implements model.Provider.
type loggingProvider struct {
    next model.Provider
}

func (p *loggingProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
    logRequest(req)
    return p.next.Complete(ctx, req)
}

func (p *loggingProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
    logRequest(req)
    return p.next.Stream(ctx, req)
}

provider := newCustomProvider()
modelClient, err := model.NewClient(provider)
if err != nil {
    return err
}
modelClient, err = model.WrapClient(modelClient, func(next model.Provider) model.Provider {
    return &loggingProvider{next: next}
})
if err != nil {
    return err
}
```

Code that deliberately calls a `model.Provider` directly may use
`model.NewRequestContract` to capture and apply the immutable output contract.
Normal planners, completions, and runtimes should receive an opaque
`model.Client` instead.

Runtime-managed model clients preserve the provider's optional token counter
through response recording, tracing, and request preparation. `CountTokens`
validates and counts the request supplied by the caller. It does not apply cache
defaults or history selection, create a saved inference, or open an inference
span. A provider without counting support returns
`model.ErrTokenCountingUnsupported`; provider errors remain errors. Custom
`model.WrapClient` middleware must forward `model.TokenCounter` when it should
preserve that provider capability.

### Adaptive Rate Limiter

Apply adaptive rate limiting to handle provider throttling:

```go
import mdlmw "goa.design/goa-ai/features/model/middleware"

rl, err := mdlmw.NewOutputReservationAdaptiveRateLimiter(
    ctx,
    throughputMap,     // *rmap.Map for cluster-wide state (nil for local)
    "bedrock:sonnet",  // Model family key
    80_000,            // Initial quota-token capacity per minute
    1_000_000,         // Maximum quota-token capacity per minute
)
if err != nil {
    return err
}

limitedClient, err := rl.Middleware()(modelClient)
if err != nil {
    return err
}
if err := rt.RegisterModel("bedrock", limitedClient); err != nil {
    return err
}
```

The input-only constructor reserves the provider's exact input-token count. The
output-reservation constructor adds `Request.MaxTokens`, so the bucket uses the
same units a provider deducts when the request starts. The constructors use
different cluster keys because their stored capacity values have different
units. Both forms probe upward after a unary response or successful stream end,
and back off after a unary or streaming rate-limit error.

---

## Common Patterns

### Bootstrap Helper

Generated `goa example` emits `cmd/<service>/agents_bootstrap.go`:

```go
// The host provides the runtime store; bootstrap wires the runtime and agents.
rt, cleanup, err := bootstrap.New(ctx, runtimeStore)
if err != nil {
    log.Fatal(err)
}
defer cleanup()
```

### Pulse Streaming

```go
import pulsestream "goa.design/goa-ai/features/stream/pulse"

streams, err := pulsestream.NewRuntimeStreams(pulsestream.RuntimeStreamsOptions{
    Client: pulseClient,
})
if err != nil {
    return err
}

rt := runtime.New(
    runtimeStore,
    runtime.WithEngine(eng),
    runtime.WithStream(streams.Sink(), stream.RuntimeHostProfile()),
)

// Subscribe inside the trusted host, then project events into its public contract.
sub, err := streams.NewSubscriber(pulsestream.SubscriberOptions{SinkName: "host"})
if err != nil {
    return err
}
events, errs, cancel, err := sub.Subscribe(ctx, "session/session-123")
if err != nil {
    return err
}
defer cancel()

// Consume until you observe `type=="run_stream_end"` for the active run ID.
```

### Custom Tool Executor

```go
executor := runtime.ToolCallExecutorFunc(func(ctx context.Context, meta *runtime.ToolCallMeta, call *runtime.ToolCall) (*runtime.ToolExecutionResult, error) {
    // Access explicit metadata
    log.Printf("Executing %s in run %s, session %s", call.Name, meta.RunID, meta.SessionID)
    
    // Call your service
    result, err := myService.Execute(ctx, call.Payload)
    if err != nil {
        return nil, err
    }
    
    return runtime.Executed(&planner.ToolResult{
        Name:   call.Name,
        Result: result,
    }), nil
})
```

---

## Error Handling

### Sentinel Errors

```go
var (
    ErrAgentNotFound         = errors.New("agent not found")
    ErrEngineNotConfigured   = errors.New("runtime engine not configured")
    ErrInvalidConfig         = errors.New("invalid configuration")
    ErrMissingSessionID      = errors.New("session id is required")
    ErrRunSuspensionCorrupt  = errors.New("run suspension corrupt")
    ErrRunSuspensionNotReady = errors.New("run suspension not ready")
    ErrWorkflowStartFailed   = errors.New("workflow start failed")
    ErrRegistrationClosed    = errors.New("registration closed after first run")
)
```

### Run Store Errors

```go
var ErrNotFound = errors.New("run not found")  // run.ErrNotFound
```

### Model Errors

```go
var ErrStreamingUnsupported = errors.New("model: streaming not supported")
var ErrRateLimited = errors.New("model: rate limited")
var ErrEmptyStream = errors.New("model: provider returned an empty stream")
```

`ErrEmptyStream` is joined (via `model.NewEmptyStreamError`) with a retryable
`unavailable` ProviderError when the provider event source closes before any
assistant message starts. Detect it with
`errors.Is(err, model.ErrEmptyStream)` and retry the request a bounded number
of times before surfacing the failure. A terminal provider event that arrives
without the required start event is malformed output instead; built-in
adapters return `OutputValidationError` with
`OutputValidationStreamProtocol`. Provider/network errors and caller
cancellation remain outside `OutputValidationError`.

---

## Best Practices

1. **Register before running.** All agents and models must be registered before
   the first `Run` or `Start` call. Registration closes afterward.

2. **Use generated clients.** The typed `<agent>.NewClient(rt)` embeds route
   information and provides compile-time safety.

3. **Choose one streaming path.** Use `PlannerModelClient` for runtime-owned
   event emission, or use `ModelClient` with `planner.ConsumeStream` (or manual
   draining) when you want explicit control over the validated stream.

4. **Set SessionID for sessionful runs.** `Run` and `Start` require a session ID
   for grouping and memory association. `OneShotRun` is explicitly sessionless.

5. **Trust the contracts.** Don't add defensive checks for values guaranteed by
   Goa validation or construction. Let violations fail fast.

6. **Configure stores for production.** Supply one durable host implementation
   of `storage.Store` for runtime lifecycle and records. Configure memory and
   prompt stores separately when those features need persistence.

7. **Stream events, don't poll.** Use `SubscribeRun` or Pulse subscriptions
   instead of polling run status.

8. **Keep planners focused.** Planners decide what to do (final answer vs. tools).
   Tool implementations handle how.

---

## Glossary

| Term | Definition |
|------|------------|
| **Run** | A single workflow execution. Has a unique RunID. |
| **Session** | Groups related runs (e.g., multi-turn conversation). |
| **Turn** | One user message or submitted external-input response and the agent work performed by one run. |
| **Planner** | Decision-maker that analyzes messages and returns tool calls or final responses. |
| **Toolset** | Collection of related tools with shared execution logic. |
| **Tool Spec** | Metadata and JSON codecs for a tool (name, schema, codec functions). |
| **Bounds** | Metadata describing how a tool result was truncated or limited. |
| **Hook** | Internal event emitted for observability (memory, streaming, telemetry). |
| **Stream Event** | Typed runtime event delivered to a trusted host through a Sink. |
| **Finalizer** | Aggregates child results into parent tool result for agent-as-tool (does not propagate artifacts). |
| **Reminder** | Structured backstage guidance injected into planner prompts. |

## Text-only execution

`runtime.WithTextOnly(true)` accepts a run that supports ordinary assistant
messages without interactive client protocols. The accepted policy is carried
through tool calls, native child runs, checkpoints and recovery. Child policy
combines the parent and child restrictions with Boolean OR; it cannot loosen
its parent and does not alter siblings. A stricter selected child requires a
compatible invocation contract; the runtime rejects an incompatible contract or
input before saving that child's model input and checks the contract again before
resumed planning.

Declare `RequiresUI()` on tools whose execution needs a rendered result or
interactive client. Declare `UIOnly("renderUi")` for an optional Boolean control
that must be disabled, and place optional rendering guidance in
`UIInstructions(...)`. Keep domain result guidance in `ResultReminder(...)`
and declare guidance that assumes rendered output with `UIResultReminder(...)`.
The ordinary reminder combines both declarations with a separating newline;
the text-only reminder retains only domain guidance.
Code generation creates both model contracts from that
one declaration. The text-only model decoder rejects the hidden control, while
the execution decoder allows only its disabled value. Both decoders initialize
omitted UI controls to false, including optional pointer fields, so execution
JSON includes the disabled value. Generated Registry providers pass these
false controls to bound service methods and continue supplying `Inject` fields
from call metadata. Direct native and service operations accept an explicitly
false control or its omission; they reject true. Model calls still cannot supply
the hidden control. For composed paging, the portable execution decoder validates
the complete first or page input, then fills only that branch's declared disabled
controls. Other execution arguments, such as paging inputs, retain
their ordinary contract. Domain results and internal/provenance server data
remain available.

The runtime excludes UI and confirmation-required tools before advertising and
execution. Registry tools require a generated text-only contract. Executors
receive `ToolCall.TextOnly`, and `run.IsTextOnly(ctx)` exposes the same
accepted restriction to domain producers. Check it before constructing UI
output. UI server data from a completed text-only call fails before publication
or persistence; it is not silently removed and the runtime does not repeat a
completed side effect to repair the result. Questions use ordinary assistant
responses instead of a structured wait.
Generated MCP calls omit host input capabilities for these runs. Form, URL and
state-only unfinished replies fail before suspension, while ordinary calls on
the same caller retain their configured capabilities.

A suspended predecessor has one exclusive `RunMeta.SuspensionResolution`.
A nil value means unresolved; `session.ContinuedSuspension` names the real
successor admitted by `StartRootRun` or `StartChildRun` in the same atomic write
as its first records. `session.RelinquishedSuspension` closes an empty root's
continuation and retains the cancellation reason and storage-owned time. Neither
variant changes the original suspended result or checkpoint.

`Runtime.CancelRun` decodes the exact current checkpoint before asking storage
to relinquish an unresolved root. A saved Task, child or remote input stays on
the existing durable cleanup path. Unknown checkpoints cannot be closed through
this path. Already relinquished history needs no decoding or execution
preparation; later cancellation, including Session deletion, succeeds without
changing its original resolution.

`Store.RelinquishRunSuspension` competes atomically with continuation admission.
It returns the selected successor when an answer wins, and the runtime follows
that successor through durable cancellation. When closure wins, a later start
receives `session.ErrRunConflict` before any run or parent link is written.
A selected successor is returned regardless of its predecessor's old cancellation
reason. Unresolved cancellation intent and direct relinquishment reject a
different reason; exact closure retries preserve the same reason and time.
Separate children retain their own successor chains and parent-owned cleanup.
Ending a Session does not discard unresolved suspensions: they block deletion.

All durable stores and their generated clients must adopt this contract together.
Replace old successor metadata with the continued variant, preserving its real
ID and all historical bytes. Existing unresolved suspensions remain unresolved.
Old writers cannot safely run alongside a writer that permits relinquishment,
and rollback must preserve every permanent closure. Historical metadata reads
may load runs without original execution preparation; that does not authorize
those runs to execute. See [the runtime ownership contract](../DESIGN.md).

### Preparation ownership upgrade

Custom stores now implement `BeginRunPreparationOperation` before accepting
`BeginRunSeed`. The first method binds the destination's subject, Session,
immutable command and original `genregistry.ExecutionInvocation`. `SeedDeclaration`
contains only history-upload intent and the matching operation identity; it no
longer accepts `Origin`. The required `RunSeed.Origin` result comes from that
existing preparation binding, including results returned by `BeginRunSeed`,
`LoadRunSeed`, and `FindRunPreparation`. Stores must not persist a second invocation
copy in seed state. Root continuations copy it from their exact
predecessor; delegated calls retain the original issuing Run and tool-call pair,
even after the current parent continues. Settlement closes one upload attempt
without choosing an operation owner. Recovery still takes the existing operation
key and reads the saved invocation; callers do not rebuild it.

Provider resolvers now take the required generated invocation before the
configuration reference and tool call. Update every resolver signature together
with its runtime dependency. The invocation identifies saved execution ownership;
it is not an authorization credential. Hosts obtain current or accepted caller
facts from their owning service. Resolver metadata is prepared once and retained
with history. Existing persisted preparations require an explicit migration;
missing invocation data must not be assigned a default root identity.


#### Adopting the seed invocation result

Update custom stores, transport schemas, wrappers, and test fixtures together:
remove `SeedDeclaration.Origin`, continue binding the required invocation through
`RunPreparationBegin.Origin`, and populate `RunSeed.Origin` from the existing
preparation whose subject, run, session, and command match the declaration.
Validate source ownership and continuation identity against that binding. A new
turn can use another run's history while retaining its own invocation;
a continuation must retain its predecessor's original invocation. Do not derive
it from the current parent, which can change after suspension.

Existing preparations that already have an invocation binding need no new stored
field. Remove the redundant invocation field from persisted seed declarations
using the store's explicit migration process, and update strict encoders and
readers together. Preserve the binding until its preparation and run are removed;
session purge removes all three together. An abandoned attempt does not erase or
replace the operation's invocation. Records predating invocation binding still
require the explicit migration described above; missing identity is an error.

Storage activity inputs contain seed declarations. Saved workflow histories and
pending activity inputs written with the removed field require their original
workers to drain, or an explicitly verified conversion before adoption by new
workers. Draining old workers also requires their matching store transport;
retaining workers alone is insufficient after a shared store rejects their input
shape. Coordinate custom-store clients and servers; old declaration writers and
new strict decoders cannot share this contract. This change does not alter
`UnstartedExecutionTerminal.Origin`: terminal writers obtain it from the returned
`RunSeed.Origin`. The history-command byte limit is unchanged and applies only to
the history command, not to the separately accepted original invocation.
