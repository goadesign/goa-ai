package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"goa.design/goa-ai/features/model/internal/outputvalidation"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

// anthropicStreamer adapts an Anthropic Messages streaming stream to the
// model.Streamer interface.
type anthropicStreamer struct {
	ctx    context.Context
	cancel context.CancelFunc
	stream *ssestream.Stream[sdk.MessageStreamEventUnion]

	chunks chan model.Chunk
	done   chan struct{}

	errMu    sync.Mutex
	errSet   bool
	finalErr error

	closeOnce sync.Once
	closeErr  error

	responseMu sync.RWMutex
	response   *model.Response

	encoded    *encodedRequest
	modelClass model.ModelClass
	output     *model.StructuredOutput
	contract   *model.RequestContract
}

func newAnthropicStreamer(
	ctx context.Context,
	stream *ssestream.Stream[sdk.MessageStreamEventUnion],
	encoded *encodedRequest,
	modelClass model.ModelClass,
	output *model.StructuredOutput,
	contract *model.RequestContract,
) model.Streamer {
	cctx, cancel := context.WithCancel(ctx)
	as := &anthropicStreamer{
		ctx:        cctx,
		cancel:     cancel,
		stream:     stream,
		chunks:     make(chan model.Chunk, 32),
		done:       make(chan struct{}),
		encoded:    encoded,
		modelClass: modelClass,
		output:     output,
		contract:   contract,
	}
	go as.run()
	return as
}

func (s *anthropicStreamer) Recv() (model.Chunk, error) {
	select {
	case chunk, ok := <-s.chunks:
		if ok {
			return chunk, nil
		}
		if err := s.err(); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			s.setErr(err)
			return nil, err
		}
		return nil, io.EOF
	case <-s.ctx.Done():
		err := s.ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		s.setErr(err)
		return nil, err
	}
}

func (s *anthropicStreamer) Close() error {
	s.cancel()
	closeErr := s.closeProviderStream()
	<-s.done
	return closeErr
}

func (s *anthropicStreamer) Response() *model.Response {
	s.responseMu.RLock()
	defer s.responseMu.RUnlock()
	return s.response
}

func (s *anthropicStreamer) run() {
	defer close(s.chunks)
	defer close(s.done)
	defer func() {
		if err := s.closeProviderStream(); err != nil {
			s.setErr(err)
		}
	}()

	processor := newAnthropicChunkProcessor(
		s.emitAttributedChunk,
		s.encoded.provToCanon,
		s.encoded.noArgumentTools,
		s.output,
	)
	processor.searchEnabled = s.encoded.search.enabled
	var response sdk.Message
	var rejected error

	for {
		select {
		case <-s.ctx.Done():
			s.setErr(s.ctx.Err())
			return
		default:
		}
		if !s.stream.Next() {
			providerErr := s.stream.Err()
			contextErr := s.ctx.Err()
			switch {
			// Only literal EOF completes a model stream. A wrapped EOF reports
			// the provider failure that added the wrapper.
			//nolint:errorlint // Exact equality is required by the model stream contract.
			case providerErr != nil && providerErr != io.EOF:
				s.setErr(wrapAnthropicError("stream_recv", providerErr))
			case contextErr != nil:
				s.setErr(contextErr)
			case !processor.complete:
				s.setErr(model.NewStreamEndedEarlyError(
					anthropicProviderName,
					"stream_recv",
					processor.started,
				))
			case rejected != nil:
				s.setErr(s.outputError(processor, rejected))
			default:
				translated, err := translateSearchResponse(&response, s.encoded)
				if err != nil {
					s.setErr(s.outputError(processor, err))
					return
				}
				translated.Usage = processor.attributedUsage(s.encoded.model, s.modelClass)
				complete := processor.inputUsageReported && processor.outputUsageReported
				translated.UsageReported = complete
				translated.UsageIncomplete = processor.usageSeen && !complete
				s.responseMu.Lock()
				s.response = translated
				s.responseMu.Unlock()
			}
			return
		}
		event := s.stream.Current()
		if err := processor.retainSDKSnapshot(event); err != nil {
			s.setErr(s.outputError(processor, err))
			return
		}
		if err := response.Accumulate(event); err != nil {
			s.setErr(s.outputError(processor, outputvalidation.New(
				anthropicAccumulatorFailureKind(&response, event),
				fmt.Errorf("anthropic: accumulate streamed response: %w", err),
			)))
			return
		}
		if rejected != nil && !anthropicTerminalEvidence(event) {
			continue
		}
		if err := processor.Handle(event); err != nil {
			if _, ok := model.UnadvertisedToolName(err); ok && rejected == nil {
				rejected = err
				processor.discardSemanticOutput()
				continue
			}
			s.setErr(s.outputError(processor, err))
			return
		}
	}
}

// anthropicAccumulatorFailureKind mirrors the Anthropic SDK branches that can
// reject one decoded event. A delta or stop before any content block breaks
// stream continuity; failures after a block exists mean the event cannot
// populate the SDK response shape. A new SDK failure branch must be classified
// explicitly.
func anthropicAccumulatorFailureKind(response *sdk.Message, event sdk.MessageStreamEventUnion) model.OutputValidationKind {
	switch event.AsAny().(type) {
	case sdk.ContentBlockStartEvent:
		return model.OutputValidationResponseShape
	case sdk.ContentBlockDeltaEvent:
		if len(response.Content) == 0 {
			return model.OutputValidationStreamProtocol
		}
		return model.OutputValidationResponseShape
	case sdk.ContentBlockStopEvent:
		if len(response.Content) == 0 {
			return model.OutputValidationStreamProtocol
		}
		return model.OutputValidationResponseShape
	case sdk.MessageStopEvent:
		return model.OutputValidationResponseShape
	default:
		panic(fmt.Sprintf("anthropic: unexpected accumulator failure for event %T", event.AsAny()))
	}
}

// emitAttributedChunk attaches the invocation's resolved model identity to
// token deltas before callers compare them with the complete response.
func (s *anthropicStreamer) emitAttributedChunk(chunk model.Chunk) error {
	if usage, ok := chunk.(model.UsageChunk); ok {
		usage.Usage.Model = s.encoded.model
		usage.Usage.ModelClass = s.modelClass
		chunk = usage
	}
	return s.emitChunk(chunk)
}

// closeProviderStream closes the Anthropic SSE stream once and returns the
// cached cleanup result to the pump and every caller of Close.
func (s *anthropicStreamer) closeProviderStream() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.stream.Close()
	})
	return s.closeErr
}

// outputError preserves provider and caller flow-control errors while marking
// malformed Anthropic stream data as output validation.
func (s *anthropicStreamer) outputError(processor *anthropicChunkProcessor, err error) error {
	if err == nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := model.AsProviderError(err); ok {
		return err
	}
	var validationErr *model.OutputValidationError
	if errors.As(err, &validationErr) {
		return err
	}
	var usage *model.TokenUsage
	if processor.usageSeen {
		attributed := processor.attributedUsage(s.encoded.model, s.modelClass)
		usage = &attributed
	}
	rejected := s.contract.RejectProviderOutput(
		outputvalidation.RequiredKind(err),
		usage,
		err,
	)
	if (!processor.inputUsageReported || !processor.outputUsageReported) && rejected.Usage() != nil {
		return model.RetainIncompleteUsage(rejected, *rejected.Usage())
	}
	return rejected
}

func (s *anthropicStreamer) emitChunk(chunk model.Chunk) error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case s.chunks <- chunk:
		return nil
	}
}

func (s *anthropicStreamer) setErr(err error) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.errSet {
		return
	}
	s.errSet = true
	s.finalErr = err
}

func (s *anthropicStreamer) err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.finalErr
}

// anthropicChunkProcessor converts Anthropic streaming events into model.Chunks.
type anthropicChunkProcessor struct {
	emit func(model.Chunk) error

	toolBlocks      map[int]*toolBuffer
	thinkingBlocks  map[int]*thinkingBuffer
	thinkingIndexes map[int]int
	nextThinking    int
	completion      *completionBuffer
	completionSeen  bool
	openBlocks      map[int]struct{}
	searchBlocks    map[int]struct{}
	searchEnabled   bool

	toolNameMap     map[string]string
	noArgumentTools map[string]struct{}
	output          *model.StructuredOutput

	stopReason string
	usage      model.TokenUsage
	// usageSeen records whether the Anthropic stream emitted a usage block.
	usageSeen           bool
	inputUsageReported  bool
	outputUsageReported bool
	usageChunkEmitted   bool
	started             bool
	complete            bool
	retainedBytes       int
	retainedValues      int
}

func newAnthropicChunkProcessor(
	emit func(model.Chunk) error,
	nameMap map[string]string,
	noArgumentTools map[string]struct{},
	output *model.StructuredOutput,
) *anthropicChunkProcessor {
	return &anthropicChunkProcessor{
		emit:            emit,
		toolBlocks:      make(map[int]*toolBuffer),
		thinkingBlocks:  make(map[int]*thinkingBuffer),
		thinkingIndexes: make(map[int]int),
		openBlocks:      make(map[int]struct{}),
		searchBlocks:    make(map[int]struct{}),
		toolNameMap:     nameMap,
		noArgumentTools: noArgumentTools,
		output:          output,
	}
}

func (p *anthropicChunkProcessor) Handle(event sdk.MessageStreamEventUnion) error {
	switch ev := event.AsAny().(type) {
	case sdk.MessageStartEvent:
		if p.started {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: duplicate message start"),
			)
		}
		p.toolBlocks = make(map[int]*toolBuffer)
		p.thinkingBlocks = make(map[int]*thinkingBuffer)
		p.thinkingIndexes = make(map[int]int)
		p.nextThinking = 0
		p.completion = nil
		p.completionSeen = false
		p.openBlocks = make(map[int]struct{})
		p.searchBlocks = make(map[int]struct{})
		p.stopReason = ""
		p.usage = anthropicUsage(ev.Message.Usage)
		p.usageSeen = anthropicMessageUsageObserved(&ev.Message)
		p.inputUsageReported = ev.Message.Usage.JSON.InputTokens.Valid() ||
			(!anthropicUsageReported(ev.Message.Usage) && ev.Message.Usage.InputTokens > 0)
		p.outputUsageReported = ev.Message.Usage.JSON.OutputTokens.Valid() ||
			(!anthropicUsageReported(ev.Message.Usage) && ev.Message.Usage.OutputTokens > 0)
		p.usageChunkEmitted = false
		p.started = true
		p.complete = false
		if !p.usageSeen {
			return nil
		}
		p.usageChunkEmitted = true
		return p.emit(model.UsageChunk{Usage: p.usage})
	case sdk.ContentBlockStartEvent:
		if !p.started || p.complete {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: content block started outside an active message"),
			)
		}
		idx := int(ev.Index)
		if _, ok := p.openBlocks[idx]; ok {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				fmt.Errorf("anthropic stream: duplicate content block start %d", idx),
			)
		}
		if err := p.retain(""); err != nil {
			return err
		}
		p.openBlocks[idx] = struct{}{}
		start := ev.ContentBlock.AsAny()
		if search, ok := start.(sdk.ServerToolUseBlock); ok {
			if !p.searchEnabled || string(search.Name) != claudeSearchName || search.ID == "" {
				return outputvalidation.New(model.OutputValidationResponseShape,
					errors.New("anthropic stream: invalid or disabled native search call"))
			}
			p.searchBlocks[idx] = struct{}{}
			return nil
		}
		if _, ok := start.(sdk.ToolSearchToolResultBlock); ok {
			if !p.searchEnabled {
				return outputvalidation.New(model.OutputValidationResponseShape,
					errors.New("anthropic stream: native search result without search enabled"))
			}
			return nil
		}
		if text, ok := start.(sdk.TextBlock); ok {
			if p.output != nil {
				if p.completion != nil || p.completionSeen {
					return outputvalidation.New(
						model.OutputValidationStructuredOutput,
						errors.New("anthropic stream: structured output contains multiple text blocks"),
					)
				}
				p.completion = &completionBuffer{
					name:  p.output.Name,
					index: idx,
				}
				return p.emitCompletionDelta(text.Text)
			}
			if text.Text == "" {
				return nil
			}
			return p.emit(model.TextChunk{
				Message: model.Message{
					Role:  model.ConversationRoleAssistant,
					Parts: []model.Part{model.TextPart{Text: text.Text}},
					Meta:  map[string]any{"content_index": idx},
				},
			})
		}
		if toolUse, ok := start.(sdk.ToolUseBlock); ok {
			tb := &toolBuffer{}
			if toolUse.ID == "" {
				return outputvalidation.New(
					model.OutputValidationToolIdentity,
					errors.New("anthropic stream: tool use block missing id"),
				)
			}
			if toolUse.Name == "" {
				return outputvalidation.New(
					model.OutputValidationToolIdentity,
					fmt.Errorf("anthropic stream: tool use block %q missing name", toolUse.ID),
				)
			}
			if err := p.retain(toolUse.ID); err != nil {
				return err
			}
			if err := p.retain(toolUse.Name); err != nil {
				return err
			}
			raw := toolUse.Name
			canonical, ok := p.toolNameMap[raw]
			if !ok {
				return outputvalidation.New(
					model.OutputValidationToolIdentity,
					fmt.Errorf(
						"anthropic stream: translate tool use: %w",
						model.NewUnadvertisedToolNameError(raw),
					),
				)
			}
			tb.name = canonical
			tb.id = toolUse.ID
			_, tb.noArguments = p.noArgumentTools[canonical]
			initialInput := string(toolUse.Input)
			if err := p.retain(initialInput); err != nil {
				return err
			}
			tb.initialEmptyObject = initialInput == "{}"
			tb.fragments.WriteString(initialInput)
			p.toolBlocks[idx] = tb
			return nil
		}
		if thinking, ok := start.(sdk.ThinkingBlock); ok {
			tb := &thinkingBuffer{signature: thinking.Signature}
			if err := p.retain(thinking.Thinking); err != nil {
				return err
			}
			if err := p.retain(thinking.Signature); err != nil {
				return err
			}
			tb.text.WriteString(thinking.Thinking)
			if err := p.retain(""); err != nil {
				return err
			}
			p.thinkingIndexes[idx] = p.nextThinking
			p.nextThinking++
			p.thinkingBlocks[idx] = tb
			return nil
		}
		if redacted, ok := start.(sdk.RedactedThinkingBlock); ok {
			if redacted.Data == "" {
				return outputvalidation.New(
					model.OutputValidationResponseShape,
					errors.New("anthropic stream: redacted thinking block missing data"),
				)
			}
			if err := p.retain(redacted.Data); err != nil {
				return err
			}
			if err := p.retain(""); err != nil {
				return err
			}
			p.thinkingIndexes[idx] = p.nextThinking
			p.nextThinking++
			p.thinkingBlocks[idx] = &thinkingBuffer{redacted: []byte(redacted.Data)}
			return nil
		}
		return outputvalidation.New(
			model.OutputValidationResponseShape,
			fmt.Errorf("anthropic stream: unsupported content block %T", start),
		)
	case sdk.ContentBlockDeltaEvent:
		if !p.started || p.complete {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: content block delta received outside an active message"),
			)
		}
		idx := int(ev.Index)
		if _, ok := p.openBlocks[idx]; !ok {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				fmt.Errorf("anthropic stream: content block delta %d has no matching start", idx),
			)
		}
		switch delta := ev.Delta.AsAny().(type) {
		case sdk.TextDelta:
			if p.output != nil {
				if p.completion == nil || p.completion.index != idx {
					return outputvalidation.New(
						model.OutputValidationStructuredOutput,
						fmt.Errorf(
							"anthropic stream: structured output text delta %d has no matching text block",
							idx,
						),
					)
				}
				return p.emitCompletionDelta(delta.Text)
			}
			if delta.Text == "" {
				return nil
			}
			return p.emit(model.TextChunk{
				Message: model.Message{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{
						model.TextPart{Text: delta.Text},
					},
					Meta: map[string]any{"content_index": idx},
				},
			})
		case sdk.InputJSONDelta:
			if delta.PartialJSON == "" {
				return nil
			}
			if _, ok := p.searchBlocks[idx]; ok {
				// The SDK accumulates native arguments. They never become
				// application tool deltas and are validated at completion.
				return p.retain(delta.PartialJSON)
			}
			if tb := p.toolBlocks[idx]; tb != nil {
				if err := p.retain(delta.PartialJSON); err != nil {
					return err
				}
				if tb.noArguments {
					return nil
				}
				tb.appendFragment(delta.PartialJSON)
				if tb.id == "" {
					return outputvalidation.New(
						model.OutputValidationToolIdentity,
						errors.New("anthropic stream: tool JSON delta missing tool call id"),
					)
				}
				if tb.name == "" {
					return outputvalidation.New(
						model.OutputValidationToolIdentity,
						fmt.Errorf("anthropic stream: tool JSON delta missing tool name for id %q", tb.id),
					)
				}
				return p.emit(model.ToolCallDeltaChunk{
					Delta: model.ToolCallDelta{
						Name:  tools.Ident(tb.name),
						ID:    tb.id,
						Delta: delta.PartialJSON,
					},
				})
			}
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				fmt.Errorf("anthropic stream: input JSON delta %d has no tool-use block", idx),
			)
		case sdk.ThinkingDelta:
			if delta.Thinking == "" {
				return nil
			}
			tb := p.thinkingBlocks[idx]
			if tb == nil {
				if err := p.retain(""); err != nil {
					return err
				}
				tb = &thinkingBuffer{}
				p.thinkingBlocks[idx] = tb
				p.thinkingIndexes[idx] = p.nextThinking
				p.nextThinking++
			}
			if err := p.retain(delta.Thinking); err != nil {
				return err
			}
			tb.text.WriteString(delta.Thinking)
			return p.emit(model.ThinkingChunk{
				Message: model.Message{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{
						model.ThinkingPart{
							Text:  delta.Thinking,
							Index: p.thinkingIndexes[idx],
							Final: false,
						},
					},
				},
			})
		case sdk.SignatureDelta:
			if delta.Signature == "" {
				return nil
			}
			tb := p.thinkingBlocks[idx]
			if tb == nil {
				if err := p.retain(""); err != nil {
					return err
				}
				tb = &thinkingBuffer{}
				p.thinkingBlocks[idx] = tb
				p.thinkingIndexes[idx] = p.nextThinking
				p.nextThinking++
			}
			if err := p.retain(delta.Signature); err != nil {
				return err
			}
			tb.signature = delta.Signature
			return nil
		case sdk.CitationsDelta:
			// Citation deltas have no presentation chunk. The SDK accumulates
			// them into the terminal text block, which translateResponse maps
			// into the canonical CitationsPart returned by Response.
			return nil
		default:
			return outputvalidation.New(
				model.OutputValidationResponseShape,
				fmt.Errorf("anthropic stream: unsupported content block delta %T", delta),
			)
		}
	case sdk.ContentBlockStopEvent:
		if !p.started || p.complete {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: content block stopped outside an active message"),
			)
		}
		idx := int(ev.Index)
		if _, ok := p.openBlocks[idx]; !ok {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				fmt.Errorf("anthropic stream: content block stop %d has no matching start", idx),
			)
		}
		delete(p.openBlocks, idx)
		delete(p.searchBlocks, idx)
		if p.completion != nil && p.completion.index == idx {
			return nil
		}
		if tb := p.thinkingBlocks[idx]; tb != nil {
			delete(p.thinkingBlocks, idx)
			part, err := tb.finalize(p.thinkingIndexes[idx])
			if err != nil {
				return outputvalidation.New(
					model.OutputValidationResponseShape,
					fmt.Errorf("anthropic stream: finalize thinking block %d: %w", idx, err),
				)
			}
			if part != nil {
				if err := p.emit(model.ThinkingChunk{
					Message: model.Message{
						Role:  model.ConversationRoleAssistant,
						Parts: []model.Part{*part},
					},
				}); err != nil {
					return err
				}
			}
		}
		if tb := p.toolBlocks[idx]; tb != nil {
			payload := rawjson.Message(`{}`)
			if !tb.noArguments {
				var err error
				input := tb.finalInput()
				payload, err = decodeToolPayload(input)
				if err != nil {
					// Absent arguments retain the existing missing-input
					// correction contract. A nonempty malformed document
					// cannot establish a completed model decision.
					if input == "" {
						return outputvalidation.New(
							model.OutputValidationToolArguments,
							model.NewMalformedToolArgumentsError(
								tools.Ident(tb.name),
								fmt.Errorf("anthropic stream: finalize tool payload %q: %w", tb.id, err),
							),
						)
					}
					return outputvalidation.New(
						model.OutputValidationResponseShape,
						fmt.Errorf("anthropic stream: finalize tool payload %q: %w", tb.id, err),
					)
				}
			}
			delete(p.toolBlocks, idx)
			return p.emit(model.ToolCallChunk{
				ToolCall: model.ToolCall{
					Name:    tools.Ident(tb.name),
					Payload: payload,
					ID:      tb.id,
				},
			})
		}
		return nil
	case sdk.MessageDeltaEvent:
		if !p.started || p.complete {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: message delta received outside an active message"),
			)
		}
		p.stopReason = string(ev.Delta.StopReason)
		// Anthropic sends cumulative usage but may omit fields that have not
		// changed. Keep the last value for each omitted field before computing
		// the newly consumed tokens emitted to callers.
		cumulative := p.usage
		if ev.Usage.JSON.InputTokens.Valid() {
			cumulative.InputTokens = int(ev.Usage.InputTokens)
			p.inputUsageReported = true
		}
		if ev.Usage.JSON.OutputTokens.Valid() {
			cumulative.OutputTokens = int(ev.Usage.OutputTokens)
			p.outputUsageReported = true
		}
		if ev.Usage.JSON.CacheReadInputTokens.Valid() {
			cumulative.CacheReadTokens = int(ev.Usage.CacheReadInputTokens)
		}
		if ev.Usage.JSON.CacheCreationInputTokens.Valid() {
			cumulative.CacheWriteTokens = int(ev.Usage.CacheCreationInputTokens)
		}
		if ev.Usage.OutputTokensDetails.JSON.ThinkingTokens.Valid() {
			cumulative.ReasoningTokens = int(ev.Usage.OutputTokensDetails.ThinkingTokens)
		}
		cumulative.TotalTokens = cumulative.InputTokens + cumulative.OutputTokens
		delta, err := subtractAnthropicUsage(cumulative, p.usage)
		if err != nil {
			return outputvalidation.New(model.OutputValidationUsage, err)
		}
		deltaReported := anthropicDeltaUsageReported(ev.Usage)
		if deltaReported {
			p.usageSeen = true
		}
		p.usage = cumulative
		if delta == (model.TokenUsage{}) && (!deltaReported || p.usageChunkEmitted) {
			return nil
		}
		p.usageChunkEmitted = true
		return p.emit(model.UsageChunk{Usage: delta})
	case sdk.MessageStopEvent:
		if !p.started {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: message stop received without an active message"),
			)
		}
		if p.complete {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: duplicate message stop"),
			)
		}
		if len(p.openBlocks) > 0 {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				fmt.Errorf("anthropic stream: message stopped with %d open content blocks", len(p.openBlocks)),
			)
		}
		if p.stopReason == "" {
			return outputvalidation.New(
				model.OutputValidationStreamProtocol,
				errors.New("anthropic stream: message stopped without a stop reason"),
			)
		}
		outputLimited := anthropicOutputLimited(p.stopReason)
		if p.completion != nil {
			payload, err := p.completion.finalPayload()
			if err != nil {
				if !outputLimited {
					return outputvalidation.New(
						model.OutputValidationStructuredOutput,
						fmt.Errorf(
							"anthropic stream: finalize structured output %q: %w",
							p.completion.name,
							err,
						),
					)
				}
			} else {
				p.completionSeen = true
				if err := p.emit(model.CompletionChunk{
					Completion: model.Completion{
						Name:    p.completion.name,
						Payload: payload,
					},
				}); err != nil {
					return err
				}
			}
			p.completion = nil
		}
		if p.output != nil && !p.completionSeen {
			if !outputLimited {
				return outputvalidation.New(
					model.OutputValidationStructuredOutput,
					fmt.Errorf(
						"anthropic stream: structured output %q did not produce a text block",
						p.output.Name,
					),
				)
			}
		}
		chunk := model.StopChunk{
			Reason:        p.stopReason,
			OutputLimited: outputLimited,
		}
		p.complete = true
		return p.emit(chunk)
	default:
		return outputvalidation.New(
			model.OutputValidationStreamProtocol,
			fmt.Errorf("anthropic stream: unsupported event %T", ev),
		)
	}
}

// discardSemanticOutput stops chunks after an unadvertised tool name while
// retaining only the state needed to validate normal stream termination and
// capture cumulative usage.
func (p *anthropicChunkProcessor) discardSemanticOutput() {
	clear(p.toolBlocks)
	clear(p.thinkingBlocks)
	clear(p.thinkingIndexes)
	clear(p.openBlocks)
	p.completion = nil
	p.output = nil
	p.emit = func(model.Chunk) error {
		return nil
	}
}

// anthropicTerminalEvidence reports which events can update cumulative usage
// or prove that the provider completed the rejected message normally.
func anthropicTerminalEvidence(event sdk.MessageStreamEventUnion) bool {
	switch event.AsAny().(type) {
	case sdk.MessageDeltaEvent, sdk.MessageStopEvent:
		return true
	default:
		return false
	}
}

// anthropicUsage converts one Anthropic usage report into model.TokenUsage.
// Anthropic already reports the three input counts as disjoint: input_tokens
// excludes cache reads and cache writes. thinking_tokens is the part of
// output_tokens spent reasoning, billed whether or not its text is returned.
func anthropicUsage(usage sdk.Usage) model.TokenUsage {
	return model.TokenUsage{
		InputTokens:      int(usage.InputTokens),
		OutputTokens:     int(usage.OutputTokens),
		TotalTokens:      int(usage.InputTokens + usage.OutputTokens),
		CacheReadTokens:  int(usage.CacheReadInputTokens),
		CacheWriteTokens: int(usage.CacheCreationInputTokens),
		ReasoningTokens:  int(usage.OutputTokensDetails.ThinkingTokens),
	}
}

// anthropicDeltaUsageReported reports whether an Anthropic message_delta event
// included any explicit JSON usage field.
func anthropicDeltaUsageReported(usage sdk.MessageDeltaUsage) bool {
	return usage.JSON.InputTokens.Valid() ||
		usage.JSON.OutputTokens.Valid() ||
		usage.JSON.CacheReadInputTokens.Valid() ||
		usage.JSON.CacheCreationInputTokens.Valid()
}

// subtractAnthropicUsage turns successive cumulative provider snapshots into
// non-negative deltas whose sum equals the terminal response usage.
func subtractAnthropicUsage(current, previous model.TokenUsage) (model.TokenUsage, error) {
	delta := model.TokenUsage{
		InputTokens:      current.InputTokens - previous.InputTokens,
		OutputTokens:     current.OutputTokens - previous.OutputTokens,
		TotalTokens:      current.TotalTokens - previous.TotalTokens,
		CacheReadTokens:  current.CacheReadTokens - previous.CacheReadTokens,
		CacheWriteTokens: current.CacheWriteTokens - previous.CacheWriteTokens,
		ReasoningTokens:  current.ReasoningTokens - previous.ReasoningTokens,
	}
	if delta.InputTokens < 0 ||
		delta.OutputTokens < 0 ||
		delta.TotalTokens < 0 ||
		delta.CacheReadTokens < 0 ||
		delta.CacheWriteTokens < 0 ||
		delta.ReasoningTokens < 0 {
		return model.TokenUsage{}, errors.New("anthropic stream: cumulative usage decreased")
	}
	return delta, nil
}

// attributedUsage returns the cumulative counters accepted by the stream
// processor with the model identity owned by this invocation.
func (p *anthropicChunkProcessor) attributedUsage(modelID string, modelClass model.ModelClass) model.TokenUsage {
	usage := p.usage
	usage.Model = modelID
	usage.ModelClass = modelClass
	return usage
}

type toolBuffer struct {
	name               string
	id                 string
	noArguments        bool
	initialEmptyObject bool
	deltaSeen          bool
	fragments          strings.Builder
}

// appendFragment replaces Anthropic's initial empty-object placeholder with
// the JSON deltas that contain the model-authored arguments.
func (tb *toolBuffer) appendFragment(fragment string) {
	if !tb.deltaSeen && tb.initialEmptyObject {
		tb.fragments.Reset()
	}
	tb.deltaSeen = true
	tb.fragments.WriteString(fragment)
}

// finalInput returns the initial input when Anthropic emitted no JSON deltas,
// or the complete delta document when the streamed arguments replaced it.
func (tb *toolBuffer) finalInput() string {
	return tb.fragments.String()
}

// completionBuffer retains the one text block Anthropic uses for native
// structured output until the complete JSON document can be validated.
type completionBuffer struct {
	name      string
	index     int
	fragments strings.Builder
}

// finalPayload returns the complete JSON document emitted for structured
// output. Invalid or incomplete JSON fails the stream.
func (cb *completionBuffer) finalPayload() (rawjson.Message, error) {
	data := []byte(cb.fragments.String())
	if !json.Valid(data) {
		return nil, errors.New("structured completion payload is not valid JSON")
	}
	return rawjson.Message(data), nil
}

type thinkingBuffer struct {
	text      strings.Builder
	signature string
	redacted  []byte
}

// emitCompletionDelta retains one native structured-output fragment and emits
// the same fragment as a preview for streaming callers.
func (p *anthropicChunkProcessor) emitCompletionDelta(delta string) error {
	if delta == "" {
		return nil
	}
	if p.completion == nil {
		return outputvalidation.New(
			model.OutputValidationStructuredOutput,
			errors.New("anthropic stream: structured output fragment has no text block"),
		)
	}
	if err := p.retain(delta); err != nil {
		return err
	}
	p.completion.fragments.WriteString(delta)
	return p.emit(model.CompletionDeltaChunk{
		Delta: model.CompletionDelta{
			Name:  p.completion.name,
			Delta: delta,
		},
	})
}

func (tb *thinkingBuffer) finalize(index int) (*model.ThinkingPart, error) {
	text := tb.text.String()
	if len(tb.redacted) > 0 {
		if text != "" || tb.signature != "" {
			return nil, errors.New("thinking block contains both redacted and plaintext content")
		}
		return &model.ThinkingPart{
			Redacted: append([]byte(nil), tb.redacted...),
			Index:    index,
			Final:    true,
		}, nil
	}
	if text == "" && tb.signature == "" {
		return nil, nil
	}
	if tb.signature == "" {
		return nil, errors.New("thinking plaintext is missing provider signature")
	}
	// Signature with empty text is canonical output for thinking display
	// "omitted" (the Opus 4.8-class default); preserve it for verbatim replay.
	return &model.ThinkingPart{
		Text:      text,
		Signature: tb.signature,
		Index:     index,
		Final:     true,
	}, nil
}

func decodeToolPayload(raw string) (rawjson.Message, error) {
	data := []byte(raw)
	if !json.Valid(data) {
		return nil, errors.New("tool payload is not valid JSON")
	}
	return rawjson.Message(data), nil
}

// retain charges provider fragments before any private accumulator grows.
func (p *anthropicChunkProcessor) retain(value string) error {
	if p.retainedValues >= 100_000 {
		return outputvalidation.New(
			model.OutputValidationOutputBounds,
			errors.New("anthropic stream: retained output exceeds 100000 values"),
		)
	}
	if len(value) > 16<<20-p.retainedBytes {
		return outputvalidation.New(
			model.OutputValidationOutputBounds,
			errors.New("anthropic stream: retained output exceeds 16777216 bytes"),
		)
	}
	p.retainedValues++
	p.retainedBytes += len(value)
	return nil
}

// retainSDKSnapshot charges the provider event before the Anthropic SDK
// accumulator copies it into the final response snapshot.
func (p *anthropicChunkProcessor) retainSDKSnapshot(event sdk.MessageStreamEventUnion) error {
	data, err := json.Marshal(event)
	if err != nil {
		return outputvalidation.New(
			model.OutputValidationResponseShape,
			fmt.Errorf("anthropic stream: encode provider event for retention budget: %w", err),
		)
	}
	if p.retainedValues >= 100_000 {
		return outputvalidation.New(
			model.OutputValidationOutputBounds,
			errors.New("anthropic stream: retained output exceeds 100000 values"),
		)
	}
	if len(data) > 16<<20-p.retainedBytes {
		return outputvalidation.New(
			model.OutputValidationOutputBounds,
			errors.New("anthropic stream: retained output exceeds 16777216 bytes"),
		)
	}
	p.retainedValues++
	p.retainedBytes += len(data)
	return nil
}
