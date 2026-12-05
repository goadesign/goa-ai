// Package runtime records model client spans and stream lifecycle telemetry.
//
// Contract:
//   - Each complete or stream request owns exactly one client span.
//   - Unary responses have already passed the inner model-invocation boundary;
//     tracing observes them without claiming or repeating validation.
//   - Stream spans aggregate token usage across chunks and end at most once.
//   - A non-nil error marks the span failed only when telemetry classifies it as
//     a real operation failure instead of a context-driven termination.
package runtime

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/telemetry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type (
	tracedProvider struct {
		inner  model.Provider
		tracer telemetry.Tracer
		logger telemetry.Logger

		modelID         string
		genAI           telemetry.GenAIContext
		captureMessages bool
	}

	tracedCall struct {
		provider   *tracedProvider
		span       telemetry.Span
		ctx        context.Context
		startedAt  time.Time
		finishOnce sync.Once
	}

	tracedStream struct {
		span telemetry.Span
		ctx  context.Context

		mu       sync.Mutex
		usage    model.TokenUsage
		response *model.Response

		startedAt          time.Time
		firstChunkRecorded bool
		sawUsageDelta      bool
		captureMessages    bool
		statusOnce         sync.Once
	}

	// rejectedToolCall records retained argument text without parsing or
	// normalizing it. These records describe a rejected response, not executable
	// tool calls or the provider's original wire representation.
	rejectedToolCall struct {
		// ID identifies this call in the retained response.
		ID string `json:"id"`
		// Name is the retained tool name.
		Name string `json:"name"`
		// ArgumentsJSON preserves the retained ToolCall.Payload bytes as text.
		ArgumentsJSON string `json:"arguments_json"`
	}
)

// Span attributes that record the thinking choice sent with one model call.
// They are present only when the request carries ThinkingOptions.
const (
	// attrThinkingEffort holds the model.ThinkingEffort sent to the provider.
	attrThinkingEffort = "goa_ai.request.thinking.effort"
	// attrThinkingSummaries reports whether readable reasoning was requested.
	attrThinkingSummaries = "goa_ai.request.thinking.summaries"
	// attrThinkingSource names who made the choice: thinkingSourceRequest or
	// thinkingSourceRunPolicy.
	attrThinkingSource = "goa_ai.request.thinking.source"

	// thinkingSourceRequest marks a choice written on the request by its caller.
	thinkingSourceRequest = "request"
	// thinkingSourceRunPolicy marks a choice the runtime copied from the
	// agent's RunPolicy, whether declared in the design or set at registration.
	thinkingSourceRunPolicy = "run_policy"
)

func newTracedClient(inner model.Client, tracer telemetry.Tracer, logger telemetry.Logger, modelID string, genAI telemetry.GenAIContext, captureMessages bool) model.Client {
	if tracer == nil {
		tracer = telemetry.NewNoopTracer()
	}
	if logger == nil {
		logger = telemetry.NewNoopLogger()
	}
	return mustWrapModelClient(inner, func(provider model.Provider) model.Provider {
		return &tracedProvider{
			inner:  provider,
			tracer: tracer,
			logger: logger,

			modelID:         modelID,
			genAI:           genAI,
			captureMessages: captureMessages,
		}
	})
}

// PrepareClientCall starts the client span before provider execution. The
// returned observer closes it after canonical output validation.
//
//nolint:unparam // The observer interface permits setup failures used by journaling middleware.
func (c *tracedProvider) PrepareClientCall(
	ctx context.Context,
	req *model.Request,
) (context.Context, model.ClientCallObserver, error) {
	startedAt := time.Now()
	ctx = telemetry.WithGenAIContext(ctx, c.genAI)
	ctx, span := c.tracer.Start(
		ctx,
		modelSpanName(req),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(modelSpanAttrs(ctx, req)...),
	)
	c.recordInputMessages(span, req.Messages)
	return ctx, &tracedCall{
		provider:  c,
		span:      span,
		ctx:       ctx,
		startedAt: startedAt,
	}, nil
}

// Complete forwards the translated raw response beneath final validation.
func (c *tracedProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	return c.inner.Complete(ctx, req)
}

// Stream forwards the translated raw stream beneath final validation.
func (c *tracedProvider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	return c.inner.Stream(ctx, req)
}

// CountTokens forwards the request to the provider's optional counter without
// starting an inference span. Providers without a counter return
// the same unsupported error as an unwrapped model client.
func (c *tracedProvider) CountTokens(ctx context.Context, req *model.Request) (model.TokenCount, error) {
	counter, ok := c.inner.(model.TokenCounter)
	if !ok {
		return model.TokenCount{}, model.ErrTokenCountingUnsupported
	}
	return counter.CountTokens(ctx, req)
}

// ObserveClientComplete records one final validated unary result.
func (c *tracedCall) ObserveClientComplete(resp *model.Response, err error) error {
	if err != nil {
		if usage := model.UsageFromError(err); usage != nil {
			c.span.SetAttributes(modelUsageAttrs(*usage)...)
		}
		c.span.SetAttributes(outputValidationAttrs(err)...)
		if !telemetry.ShouldRecordSpanError(c.ctx, err) {
			c.span.SetStatus(codes.Unset, "")
			return nil
		}
		recordModelError(c.span, err, c.provider.captureMessages)
		c.span.SetStatus(codes.Error, "model complete failed")
		c.provider.logger.Error(
			c.ctx,
			"model complete failed",
			"model_id", c.provider.modelID,
			"err", err,
		)
		return nil
	}
	if (resp.Usage != model.TokenUsage{}) {
		c.span.SetAttributes(modelUsageAttrs(resp.Usage)...)
	}
	if resp.StopReason != "" {
		c.span.SetAttributes(telemetry.AttrGenAIResponseFinishReasons.StringSlice([]string{resp.StopReason}))
	}
	c.provider.recordOutputMessages(c.span, responseOutputMessages(resp), resp.StopReason)
	c.span.SetStatus(codes.Ok, "ok")
	return nil
}

// ObserveClientStream returns tracing behavior for a canonically validated
// stream. The model client attaches it to the exact stream.
func (c *tracedCall) ObserveClientStream(err error) (model.StreamObserver, error) {
	if err != nil {
		c.span.SetAttributes(outputValidationAttrs(err)...)
		if !telemetry.ShouldRecordSpanError(c.ctx, err) {
			c.span.SetStatus(codes.Unset, "")
			return nil, nil
		}
		recordModelError(c.span, err, c.provider.captureMessages)
		c.span.SetStatus(codes.Error, "model stream failed")
		c.provider.logger.Error(
			c.ctx,
			"model stream failed",
			"model_id", c.provider.modelID,
			"err", err,
		)
		return nil, nil
	}
	return &tracedStream{
		span:            c.span,
		ctx:             c.ctx,
		startedAt:       c.startedAt,
		captureMessages: c.provider.captureMessages,
	}, nil
}

// Finish ends the span after unary observation, failed stream setup, or the
// exact validated stream's close callback.
func (c *tracedCall) Finish(error) error {
	c.finishOnce.Do(func() {
		c.span.End()
	})
	return nil
}

// Abort records a later observer's preparation failure and ends the span.
func (c *tracedCall) Abort(err error) error {
	if err != nil {
		if !telemetry.ShouldRecordSpanError(c.ctx, err) {
			c.span.SetStatus(codes.Unset, "")
		} else {
			recordModelError(c.span, err, c.provider.captureMessages)
			c.span.SetStatus(codes.Error, "model observer setup failed")
		}
	}
	return c.Finish(err)
}

// ObserveStreamRecv records timing, usage, and span outcome from one exact
// validated stream result.
func (s *tracedStream) ObserveStreamRecv(observation model.StreamObservation) error {
	err := observation.Err
	if err != nil {
		// Only literal EOF completes a model stream. A wrapped EOF reports the
		// provider failure that added the wrapper.
		//nolint:errorlint // Exact equality is required by the model stream contract.
		if err == io.EOF {
			s.mu.Lock()
			if !s.sawUsageDelta {
				s.usage = observation.Response.Usage
			}
			s.response = observation.Response
			s.mu.Unlock()
			s.end(codes.Ok, "eof")
			return nil
		}
		if usage := model.UsageFromError(err); usage != nil {
			s.mu.Lock()
			s.usage = *usage
			s.mu.Unlock()
		}
		if !telemetry.ShouldRecordSpanError(s.ctx, err) {
			s.end(codes.Unset, "")
			return nil
		}
		s.span.SetAttributes(outputValidationAttrs(err)...)
		recordModelError(s.span, err, s.captureMessages)
		s.end(codes.Error, "stream recv failed")
		return nil
	}
	if usage, ok := observation.Chunk.(model.UsageChunk); ok {
		s.mu.Lock()
		s.sawUsageDelta = true
		if s.usage.Model == "" {
			s.usage.Model = usage.Usage.Model
		}
		if s.usage.ModelClass == "" {
			s.usage.ModelClass = usage.Usage.ModelClass
		}
		s.usage.InputTokens += usage.Usage.InputTokens
		s.usage.OutputTokens += usage.Usage.OutputTokens
		s.usage.TotalTokens += usage.Usage.TotalTokens
		s.usage.CacheReadTokens += usage.Usage.CacheReadTokens
		s.usage.CacheWriteTokens += usage.Usage.CacheWriteTokens
		s.usage.ReasoningTokens += usage.Usage.ReasoningTokens
		s.usage.UnclassifiedTokens += usage.Usage.UnclassifiedTokens
		s.mu.Unlock()
	}
	if isFirstGenAIOutputChunk(observation.Chunk.Kind()) {
		s.recordFirstChunk()
	}
	if stop, ok := observation.Chunk.(model.StopChunk); ok && stop.Reason != "" {
		s.span.SetAttributes(telemetry.AttrGenAIResponseFinishReasons.StringSlice([]string{stop.Reason}))
	}
	return nil
}

// ObserveStreamClose records the result after the exact validated stream has
// released its provider resources.
func (s *tracedStream) ObserveStreamClose(err error) error {
	if err != nil {
		if !telemetry.ShouldRecordSpanError(s.ctx, err) {
			s.end(codes.Unset, "")
			return nil
		}
		// Close observes cleanup independently from the terminal receive. Keep
		// its full error without emitting retained arguments a second time.
		recordModelError(s.span, err, false)
		s.end(codes.Error, "stream close failed")
		return nil
	}
	s.end(codes.Ok, "closed")
	return nil
}

func (s *tracedStream) end(code codes.Code, desc string) {
	s.statusOnce.Do(func() {
		s.mu.Lock()
		usage := s.usage
		s.mu.Unlock()

		if (usage != model.TokenUsage{}) {
			s.span.SetAttributes(modelUsageAttrs(usage)...)
		}
		if response := s.response; s.captureMessages && response != nil {
			s.applyOutputMessages(response.Content, response.StopReason)
		}
		s.span.SetStatus(code, desc)
	})
}

func modelSpanAttrs(ctx context.Context, req *model.Request) []attribute.KeyValue {
	attrs := telemetry.GenAIOperationAttrs(ctx, telemetry.GenAIOperationChat)
	toolNames := make([]string, len(req.Tools))
	for i, tool := range req.Tools {
		toolNames[i] = tool.Name
	}
	attrs = append(
		attrs,
		telemetry.AttrGenAIRequestModel.String(requestedModelName(req)),
		attribute.Int("goa_ai.request.tool_count", len(toolNames)),
		attribute.StringSlice("goa_ai.request.tool_names", toolNames),
	)
	if req.MaxTokens > 0 {
		attrs = append(attrs, telemetry.AttrGenAIRequestMaxTokens.Int(req.MaxTokens))
	}
	if req.Thinking != nil {
		// A request without a thinking choice carries none of these attributes:
		// the provider then applied its own default.
		source := thinkingSourceRequest
		if ctx.Value(thinkingFromPolicyKey{}) != nil {
			source = thinkingSourceRunPolicy
		}
		attrs = append(
			attrs,
			attribute.String(attrThinkingEffort, string(req.Thinking.Effort)),
			attribute.Bool(attrThinkingSummaries, req.Thinking.Summaries),
			attribute.String(attrThinkingSource, source),
		)
	}
	if len(req.PromptRefs) > 0 {
		ids := make([]string, len(req.PromptRefs))
		versions := make([]string, len(req.PromptRefs))
		refs := make([]string, len(req.PromptRefs))
		for i, ref := range req.PromptRefs {
			ids[i] = ref.ID.String()
			versions[i] = ref.Version
			refs[i] = ref.ID.String() + "@" + ref.Version
		}
		attrs = append(
			attrs,
			telemetry.AttrGenAIPromptIDs.StringSlice(ids),
			telemetry.AttrGenAIPromptVersions.StringSlice(versions),
			telemetry.AttrGoaAIPromptRefs.StringSlice(refs),
		)
	}
	return attrs
}

func modelSpanName(req *model.Request) string {
	return telemetry.GenAIOperationChat + " " + requestedModelName(req)
}

func modelUsageAttrs(usage model.TokenUsage) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if usage.Model != "" {
		attrs = append(attrs, telemetry.AttrGenAIResponseModel.String(usage.Model))
	}
	input := usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
	if input != 0 || usage.OutputTokens != 0 || usage.ReasoningTokens != 0 {
		// TokenUsage keeps cached input out of InputTokens; the span attribute
		// counts all input, so the three input counts are added back together.
		attrs = append(attrs, telemetry.GenAIUsageAttrs(
			input,
			usage.OutputTokens,
			usage.CacheReadTokens,
			usage.CacheWriteTokens,
			usage.ReasoningTokens,
		)...)
	}
	return attrs
}

// outputValidationAttrs identifies exact validation rejections on the model
// span. Detailed causes and opted-in arguments belong to its error event.
func outputValidationAttrs(err error) []attribute.KeyValue {
	outputErr, ok := exactModelOutputValidation(err)
	if !ok {
		return nil
	}
	return []attribute.KeyValue{
		attribute.String("gen_ai.response.validation.kind", string(outputErr.Kind())),
	}
}

// recordModelError enriches the existing error event without replacing the
// original error. Validation causes are always recorded; only retained argument
// bodies require the application's existing message-capture opt-in.
func recordModelError(span telemetry.Span, err error, captureMessages bool) {
	outputErr, ok := exactModelOutputValidation(err)
	if !ok {
		span.RecordError(err)
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.response.validation.cause", outputErr.Unwrap().Error()),
	}
	if captureMessages {
		captured, captureErr := rejectedToolCallAttrs(outputErr)
		if captureErr != nil {
			span.AddEvent("gen_ai.messages_serialize_failed",
				"gen_ai.message.direction", "rejected",
				"exception.message", captureErr.Error())
		} else {
			attrs = append(attrs, captured...)
		}
	}
	span.RecordError(err, trace.WithAttributes(attrs...))
}

// rejectedToolCallAttrs serializes all calls in the owned rejected response in
// order. A missing response is distinct from a retained response with no calls.
// Argument strings can contain malformed JSON; they are never decoded here.
func rejectedToolCallAttrs(outputErr *model.OutputValidationError) ([]attribute.KeyValue, error) {
	response, err := outputErr.RejectedResponse()
	if err != nil {
		return nil, err
	}
	attrs := make([]attribute.KeyValue, 1, 2)
	attrs[0] = attribute.Bool("gen_ai.response.rejected.response_retained", response != nil)
	if response == nil {
		return attrs, nil
	}
	calls := response.ToolCalls()
	records := make([]rejectedToolCall, len(calls))
	for i, call := range calls {
		records[i] = rejectedToolCall{
			ID:            call.ID,
			Name:          string(call.Name),
			ArgumentsJSON: string(call.Payload),
		}
	}
	body, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	return append(attrs, attribute.String("gen_ai.response.rejected.tool_calls", string(body))), nil
}

func requestedModelName(req *model.Request) string {
	if req.Model != "" {
		return req.Model
	}
	if req.ModelClass != "" {
		return string(req.ModelClass)
	}
	panic("runtime: model request must set Model or ModelClass for GenAI tracing")
}

func (s *tracedStream) recordFirstChunk() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.firstChunkRecorded {
		return
	}
	s.firstChunkRecorded = true
	s.span.SetAttributes(telemetry.AttrGenAIResponseTTFT.Float64(time.Since(s.startedAt).Seconds()))
}

func isFirstGenAIOutputChunk(chunkType string) bool {
	switch chunkType {
	case model.ChunkTypeText,
		model.ChunkTypeThinking,
		model.ChunkTypeToolCall,
		model.ChunkTypeToolCallDelta,
		model.ChunkTypeCompletion,
		model.ChunkTypeCompletionDelta:
		return true
	default:
		return false
	}
}

// recordInputMessages stamps the chat-turn span with the provider-ready input
// transcript when sensitive GenAI message capture is enabled.
func (c *tracedProvider) recordInputMessages(span telemetry.Span, messages []*model.Message) {
	if !c.captureMessages {
		return
	}
	attr, ok, err := telemetry.GenAIInputMessagesAttr(messages)
	setGenAIMessagesAttr(span, attr, ok, err, "input")
}

// recordOutputMessages stamps the chat-turn span with the complete non-streaming
// assistant response when sensitive GenAI message capture is enabled.
func (c *tracedProvider) recordOutputMessages(span telemetry.Span, messages []model.Message, stopReason string) {
	if !c.captureMessages {
		return
	}
	attr, ok, err := telemetry.GenAIOutputMessagesAttr(messages, stopReason)
	setGenAIMessagesAttr(span, attr, ok, err, "output")
}

// applyOutputMessages stamps the chat-turn span with the validated complete
// provider response.
func (s *tracedStream) applyOutputMessages(messages []model.Message, stopReason string) {
	attr, ok, err := telemetry.GenAIOutputMessagesAttr(messages, stopReason)
	setGenAIMessagesAttr(s.span, attr, ok, err, "output")
}

func setGenAIMessagesAttr(span telemetry.Span, attr attribute.KeyValue, ok bool, err error, direction string) {
	if err != nil {
		span.AddEvent("gen_ai.messages_serialize_failed",
			"gen_ai.message.direction", direction,
			"exception.message", err.Error())
		return
	}
	if ok {
		span.SetAttributes(attr)
	}
}

// responseOutputMessages returns the canonical ordered provider response used
// by chat-turn spans.
func responseOutputMessages(resp *model.Response) []model.Message {
	return resp.Content
}
