// Package openai preserves the provider-neutral model.Client contract at the
// package boundary.
//
// Contract checklist:
//   - Unary calls preserve assistant text, tool calls, tool-call IDs, usage, and
//     stop reasons.
//   - Streaming emits provider-neutral text, tool-call delta/final, usage, and
//     stop chunks.
//   - Requests are stateless at the adapter boundary: callers must provide the
//     full provider-ready transcript in-order, and missing history fails fast at
//     the owned runtime boundary instead of being heuristically rehydrated.
//     Every request explicitly asks for encrypted reasoning content alongside
//     store:false, even when reasoning is left to the provider default. Returned
//     reasoning metadata is preserved for the caller's next transcript.
//   - Transcript encoding round-trips assistant tool_use and user tool_result
//     messages when the assistant turn is representable by OpenAI's
//     single-message shape; unrepresentable assistant interleaving fails fast,
//     and tool-result errors remain explicit.
//   - Provider-visible tool names stay reversible through deterministic
//     sanitization, while goa-ai keeps using canonical dotted tool identifiers.
//   - Model-class routing stays inside the adapter; planners continue selecting
//     logical model families instead of raw provider IDs.
//   - Direct OpenAI uses strict projected schemas. NewBedrock preserves full
//     tool schemas with strict:false; canonical output validation still rejects
//     invalid arguments without repairing them.
//   - Structured output uses the shared strict schema compiler and validates
//     returned JSON against the original schema; it cannot be combined with
//     tools. Bedrock accepts unary structured output on supporting models and
//     rejects streaming structured output with model.ErrStructuredOutputUnsupported
//     before inference. Direct OpenAI supports both methods.
//   - Cache-bearing requests and explicit cache checkpoints fail fast; the
//     adapter does not silently drop unsupported cache semantics.
//   - Absent Request.Thinking and ThinkingEffortDefault without Summaries omit
//     reasoning controls so the provider applies its own default. Explicit
//     efforts (none, minimal, low, medium, high, xhigh, max) map to the
//     matching reasoning.effort, and Summaries adds reasoning.summary:"auto".
//     Unsupported model settings remain provider errors. Request temperature
//     is rejected when reasoning is requested (minimal..max or Summaries), and
//     a configured default temperature is omitted then.
//   - Direct OpenAI counting remains unsupported. Bedrock estimates the fully
//     prepared SDK request's byte size locally, including encrypted reasoning,
//     with Exact=false. This is not a native count or a guaranteed upper bound;
//     callers decide whether estimates satisfy their admission policy.
package openai
