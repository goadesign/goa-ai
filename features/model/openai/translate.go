// Package openai translates OpenAI Responses API objects back into the
// provider-neutral model.Response and model.ToolCall structures expected by
// planners and runtimes.
package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/openai/openai-go/v3/responses"

	"goa.design/goa-ai/features/model/internal/outputvalidation"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

const openAIMaxOutputTokensReason = "max_output_tokens"

func translateResponse(
	resp *responses.Response,
	codec *toolCodec,
	resolvedModelID string,
	resolvedModelClass model.ModelClass,
	output *model.StructuredOutput,
	outputProjection *strictSchemaProjection,
	search *toolSearch,
) (*model.Response, error) {
	if resp == nil {
		return nil, outputvalidation.New(
			model.OutputValidationResponseShape,
			errors.New("openai: response is nil"),
		)
	}
	if resp.Status == responses.ResponseStatusFailed || resp.Error.Message != "" {
		return nil, providerErrorFromResponseFailure(
			"responses.create",
			string(resp.Error.Code),
			resp.Error.Message,
			errors.New(resp.Error.Message),
		)
	}
	if err := preflightResponseSnapshot(resp); err != nil {
		return nil, outputvalidation.New(model.OutputValidationOutputBounds, err)
	}
	usage, err := translateUsage(resp.Usage, chooseModelID(resp.Model, resolvedModelID), resolvedModelClass)
	if err != nil {
		return nil, err
	}
	reported := openAIResponseUsageReported(resp)
	observed := openAIResponseUsageObserved(resp)
	translated := &model.Response{
		Usage:           usage,
		UsageReported:   reported,
		UsageIncomplete: !reported && observed,
	}
	var (
		pendingThinking    []model.Part
		reasoningRaw       []string
		thinkingIndex      int
		skippedPlaceholder bool
		hasAnswerOrCall    bool
	)
	if search != nil {
		thinkingIndex = search.thinking
	}
	appendMessage := func(message model.Message) {
		if search != nil {
			search.appendMessage(&translated.Content, message)
		} else {
			translated.Content = append(translated.Content, message)
		}
	}
	flushThinking := func() {
		if len(pendingThinking) == 0 {
			return
		}
		message := model.Message{
			Role:  model.ConversationRoleAssistant,
			Parts: append([]model.Part(nil), pendingThinking...),
		}
		if len(reasoningRaw) > 0 {
			message.Meta = map[string]any{
				openAIReasoningItemsMetaKey: append([]string(nil), reasoningRaw...),
			}
		}
		appendMessage(message)
		pendingThinking = nil
		reasoningRaw = nil
	}
	for _, item := range resp.Output {
		switch actual := item.AsAny().(type) {
		case responses.ResponseReasoningItem:
			part, ok := translateReasoningItem(actual)
			if !ok {
				return nil, outputvalidation.New(
					model.OutputValidationResponseShape,
					errors.New("openai: reasoning item has no summary or encrypted content"),
				)
			}
			part.Index = thinkingIndex
			thinkingIndex++
			pendingThinking = append(pendingThinking, part)
			reasoningRaw = append(reasoningRaw, actual.RawJSON())
		case responses.ResponseOutputMessage:
			message, err := translateAssistantMessage(actual, pendingThinking, reasoningRaw)
			if err != nil {
				return nil, err
			}
			if len(message.Parts) == 0 {
				// Keep reasoning in order for the next real output item.
				skippedPlaceholder = true
				continue
			}
			hasAnswerOrCall = hasAnswerOrCall || len(message.Parts) > len(pendingThinking)
			appendMessage(message)
			pendingThinking = nil
			reasoningRaw = nil
		case responses.ResponseFunctionToolCall:
			flushThinking()
			if output != nil {
				return nil, outputvalidation.New(
					model.OutputValidationStructuredOutput,
					fmt.Errorf("openai: structured output %q emitted tool calls", output.Name),
				)
			}
			toolCall, err := translateToolCall(actual, codec)
			if err != nil {
				return nil, err
			}
			if search != nil {
				if _, deferred := search.functions[string(toolCall.Name)]; deferred && actual.Namespace != actual.Name {
					return nil, outputvalidation.New(model.OutputValidationToolIdentity,
						fmt.Errorf("openai: discovered tool %q requires namespace %q, received %q",
							actual.Name, actual.Name, actual.Namespace))
				}
			}
			hasAnswerOrCall = true
			appendMessage(model.Message{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{model.ToolUsePart{
					ID:    toolCall.ID,
					Name:  string(toolCall.Name),
					Input: toolCall.Payload,
				}},
				Meta: map[string]any{
					openAIFunctionCallItemMetaKey:    actual.RawJSON(),
					openAIFunctionCallVersionMetaKey: openAIFunctionCallMetadataVersion2,
					openAIFunctionCallPayloadMetaKey: string(toolCall.Payload),
				},
			})
		case responses.ResponseToolSearchCall:
			flushThinking()
			if search == nil {
				return nil, outputvalidation.New(model.OutputValidationResponseShape,
					errors.New("openai: native search call was not enabled"))
			}
			if err := search.record(actual); err != nil {
				return nil, outputvalidation.New(model.OutputValidationResponseShape, err)
			}
			hasAnswerOrCall = true
		default:
			return nil, outputvalidation.New(
				model.OutputValidationResponseShape,
				fmt.Errorf("openai: unsupported response output item %T", actual),
			)
		}
	}
	flushThinking()
	if skippedPlaceholder && !hasAnswerOrCall && len(translated.Content) > 0 {
		// Reasoning alone cannot stand in for an empty assistant message.
		return nil, outputvalidation.New(
			model.OutputValidationResponseShape,
			errors.New("openai: response contains only reasoning and empty assistant text"),
		)
	}
	if search != nil {
		search.thinking = thinkingIndex
	}
	translated.StopReason = translateStopReason(resp, len(translated.ToolCalls()) > 0)
	translated.OutputLimited = openAIOutputLimited(resp)
	if output != nil && (search == nil || search.searches == 0) {
		payload, err := structuredOutputPayload(translated.Content, output, outputProjection)
		if err != nil {
			if !translated.OutputLimited {
				return nil, err
			}
		} else {
			translated.Content = replaceStructuredOutputText(translated.Content, string(payload))
		}
	}
	return translated, nil
}

// preflightResponseSnapshot bounds the SDK response snapshot before
// translation copies provider-controlled output into model values.
func preflightResponseSnapshot(resp *responses.Response) error {
	raw := resp.RawJSON()
	if len(raw) > 16<<20 {
		return errors.New("openai: response snapshot exceeds 16777216 bytes")
	}
	values := len(resp.Output)
	for _, item := range resp.Output {
		switch actual := item.AsAny().(type) {
		case responses.ResponseReasoningItem:
			values += len(actual.Summary)
		case responses.ResponseOutputMessage:
			values += len(actual.Content)
			for _, content := range actual.Content {
				if text, ok := content.AsAny().(responses.ResponseOutputText); ok {
					values += len(text.Annotations)
				}
			}
		}
		if values > 100_000 {
			return errors.New("openai: response snapshot exceeds 100000 values")
		}
	}
	return nil
}

// openAIOutputLimited identifies an incomplete Responses API result whose
// generated output consumed the request's maximum output tokens.
func openAIOutputLimited(response *responses.Response) bool {
	return response.Status == responses.ResponseStatusIncomplete &&
		response.IncompleteDetails.Reason == openAIMaxOutputTokensReason
}

// translateAssistantMessage returns no parts for a provider placeholder
// message. The caller retains any preceding reasoning until real output.
func translateAssistantMessage(
	message responses.ResponseOutputMessage,
	thinking []model.Part,
	reasoningRaw []string,
) (model.Message, error) {
	parts := make([]model.Part, 0, len(thinking)+len(message.Content))
	parts = append(parts, thinking...)
	for _, content := range message.Content {
		switch actual := content.AsAny().(type) {
		case responses.ResponseOutputText:
			if actual.Text == "" && actual.JSON.Text.Valid() && len(actual.Annotations) == 0 {
				continue
			}
			part, err := translateTextContent(actual)
			if err != nil {
				return model.Message{}, err
			}
			parts = append(parts, part)
		case responses.ResponseOutputRefusal:
			parts = append(parts, model.TextPart{Text: actual.Refusal})
		default:
			return model.Message{}, outputvalidation.New(
				model.OutputValidationResponseShape,
				fmt.Errorf("openai: unsupported assistant content item %T", actual),
			)
		}
	}
	if len(message.Content) > 0 && len(parts) == len(thinking) {
		return model.Message{}, nil
	}
	if len(parts) == 0 {
		return model.Message{}, outputvalidation.New(
			model.OutputValidationResponseShape,
			errors.New("openai: assistant output message has no content"),
		)
	}
	meta := map[string]any{
		openAIOutputItemMetaKey: message.RawJSON(),
	}
	if len(reasoningRaw) > 0 {
		meta[openAIReasoningItemsMetaKey] = append([]string(nil), reasoningRaw...)
	}
	return model.Message{
		Role:  model.ConversationRoleAssistant,
		Parts: parts,
		Meta:  meta,
	}, nil
}

func translateTextContent(content responses.ResponseOutputText) (model.Part, error) {
	if len(content.Annotations) == 0 {
		return model.TextPart{Text: content.Text}, nil
	}
	citations, err := translateCitations(content.Annotations)
	if err != nil {
		return nil, err
	}
	return model.CitationsPart{
		Text:      content.Text,
		Citations: citations,
	}, nil
}

func translateReasoningItem(item responses.ResponseReasoningItem) (model.ThinkingPart, bool) {
	texts := make([]string, 0, len(item.Summary))
	for _, summary := range item.Summary {
		if summary.Text == "" {
			continue
		}
		texts = append(texts, summary.Text)
	}
	if len(texts) == 0 && item.EncryptedContent == "" {
		return model.ThinkingPart{}, false
	}
	part := model.ThinkingPart{
		Text:  strings.Join(texts, "\n"),
		Final: true,
	}
	if part.Text == "" && item.EncryptedContent != "" {
		part.Redacted = []byte(item.EncryptedContent)
	}
	return part, true
}

func translateCitations(annotations []responses.ResponseOutputTextAnnotationUnion) ([]model.Citation, error) {
	citations := make([]model.Citation, 0, len(annotations))
	for _, annotation := range annotations {
		switch actual := annotation.AsAny().(type) {
		case responses.ResponseOutputTextAnnotationFileCitation:
			citations = append(citations, model.Citation{
				Title:  actual.Filename,
				Source: actual.FileID,
			})
		case responses.ResponseOutputTextAnnotationURLCitation:
			citations = append(citations, model.Citation{
				Title:  actual.Title,
				Source: actual.URL,
			})
		case responses.ResponseOutputTextAnnotationContainerFileCitation:
			citations = append(citations, model.Citation{
				Title:  actual.Filename,
				Source: actual.FileID,
			})
		case responses.ResponseOutputTextAnnotationFilePath:
			citations = append(citations, model.Citation{
				Source: actual.FileID,
			})
		default:
			return nil, outputvalidation.New(
				model.OutputValidationResponseShape,
				fmt.Errorf("openai: unsupported output text annotation %T", actual),
			)
		}
	}
	return citations, nil
}

func translateToolCall(
	call responses.ResponseFunctionToolCall,
	codec *toolCodec,
) (model.ToolCall, error) {
	if call.CallID == "" {
		return model.ToolCall{}, outputvalidation.New(
			model.OutputValidationToolIdentity,
			errors.New("openai: tool call missing call_id"),
		)
	}
	if call.Name == "" {
		return model.ToolCall{}, outputvalidation.New(
			model.OutputValidationToolIdentity,
			fmt.Errorf("openai: tool call %q missing function name", call.CallID),
		)
	}
	name, ok := codec.canonicalName(call.Name)
	if !ok {
		return model.ToolCall{}, outputvalidation.New(
			model.OutputValidationToolIdentity,
			fmt.Errorf(
				"openai: translate response tool call: %w",
				model.NewUnadvertisedToolNameError(call.Name),
			),
		)
	}
	if call.Namespace != "" && call.Namespace != call.Name {
		return model.ToolCall{}, outputvalidation.New(model.OutputValidationToolIdentity,
			fmt.Errorf("openai: tool %q returned unadvertised namespace %q", call.Name, call.Namespace))
	}
	payload, err := decodeToolPayload(call.Arguments)
	if err != nil {
		return model.ToolCall{}, outputvalidation.New(
			model.OutputValidationToolArguments,
			model.NewMalformedToolArgumentsError(
				tools.Ident(name),
				fmt.Errorf("openai: tool call %q payload: %w", call.CallID, err),
			),
		)
	}
	payload, err = codec.canonicalPayload(call.Name, payload)
	if err != nil {
		return model.ToolCall{}, outputvalidation.New(
			model.OutputValidationToolArguments,
			fmt.Errorf("openai: tool call %q canonical payload: %w", call.CallID, err),
		)
	}
	return model.ToolCall{
		Name:    tools.Ident(name),
		Payload: payload,
		ID:      call.CallID,
	}, nil
}

func translateStopReason(resp *responses.Response, hasToolCalls bool) string {
	switch resp.Status {
	case responses.ResponseStatusFailed:
		return string(resp.Status)
	case responses.ResponseStatusInProgress:
		return string(resp.Status)
	case responses.ResponseStatusQueued:
		return string(resp.Status)
	case responses.ResponseStatusIncomplete:
		if resp.IncompleteDetails.Reason != "" {
			return resp.IncompleteDetails.Reason
		}
		return string(resp.Status)
	case responses.ResponseStatusCancelled:
		return "cancelled"
	case responses.ResponseStatusCompleted:
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	default:
		if hasToolCalls {
			return "tool_calls"
		}
		return string(resp.Status)
	}
}

func structuredOutputPayload(
	content []model.Message,
	output *model.StructuredOutput,
	projection *strictSchemaProjection,
) (rawjson.Message, error) {
	if output == nil {
		return nil, nil
	}
	text := extractAssistantText(content)
	if strings.TrimSpace(text) == "" {
		return nil, outputvalidation.New(
			model.OutputValidationStructuredOutput,
			fmt.Errorf("openai: structured output %q completed without content", output.Name),
		)
	}
	if !json.Valid([]byte(text)) {
		return nil, outputvalidation.New(
			model.OutputValidationStructuredOutput,
			fmt.Errorf("openai: structured output %q payload is not valid JSON", structuredOutputName(output)),
		)
	}
	payload, err := projection.canonicalize([]byte(text))
	if err != nil {
		return nil, outputvalidation.New(model.OutputValidationStructuredOutput, err)
	}
	return payload, nil
}

// replaceStructuredOutputText keeps thinking and metadata but replaces all
// provider text fragments with one canonical structured-output document.
func replaceStructuredOutputText(content []model.Message, payload string) []model.Message {
	replaced := false
	for messageIndex := range content {
		if content[messageIndex].Role != model.ConversationRoleAssistant {
			continue
		}
		parts := content[messageIndex].Parts[:0]
		for _, part := range content[messageIndex].Parts {
			if _, ok := part.(model.TextPart); !ok {
				parts = append(parts, part)
				continue
			}
			if !replaced {
				parts = append(parts, model.TextPart{Text: payload})
				replaced = true
			}
		}
		content[messageIndex].Parts = parts
	}
	return content
}

func extractAssistantText(content []model.Message) string {
	var text strings.Builder
	for _, message := range content {
		if message.Role != model.ConversationRoleAssistant {
			continue
		}
		for _, part := range message.Parts {
			switch actual := part.(type) {
			case model.TextPart:
				text.WriteString(actual.Text)
			case model.CitationsPart:
				text.WriteString(actual.Text)
			}
		}
	}
	return text.String()
}

// openAIResponseUsageReported reports whether an OpenAI response explicitly
// included complete token usage counters.
func openAIResponseUsageReported(resp *responses.Response) bool {
	if resp == nil {
		return false
	}
	return openAIUsageReported(resp.Usage)
}

// openAIResponseUsageObserved reports whether an OpenAI response included any
// explicit or non-zero token usage counters.
func openAIResponseUsageObserved(resp *responses.Response) bool {
	if resp == nil {
		return false
	}
	return openAIUsageObserved(resp.Usage)
}

// openAIUsageReported reports whether a ResponseUsage block carries explicit
// input and output token fields (or non-zero counts when constructed directly).
func openAIUsageReported(usage responses.ResponseUsage) bool {
	if usage.JSON.InputTokens.Valid() || usage.JSON.OutputTokens.Valid() {
		return usage.JSON.InputTokens.Valid() && usage.JSON.OutputTokens.Valid()
	}
	return usage.InputTokens > 0 && usage.OutputTokens > 0
}

// openAIUsageObserved reports whether a ResponseUsage block carries any
// explicit JSON usage field or non-zero counter.
func openAIUsageObserved(usage responses.ResponseUsage) bool {
	return usage.JSON.InputTokens.Valid() ||
		usage.JSON.OutputTokens.Valid() ||
		usage.JSON.TotalTokens.Valid() ||
		usage.JSON.InputTokensDetails.Valid() ||
		usage.JSON.OutputTokensDetails.Valid() ||
		usage.InputTokens != 0 ||
		usage.OutputTokens != 0 ||
		usage.TotalTokens != 0 ||
		usage.InputTokensDetails.CachedTokens != 0 ||
		usage.InputTokensDetails.CacheWriteTokens != 0 ||
		usage.OutputTokensDetails.ReasoningTokens != 0
}

// translateUsage maps an OpenAI Responses usage object into model.TokenUsage.
// OpenAI reports input_tokens inclusive of cached and cache-write input, so
// standard InputTokens subtracts both cache counts and rejects inconsistent or
// negative counts instead of clamping. Preserve the upstream total for
// middleware beneath model.Client.
func translateUsage(usage responses.ResponseUsage, modelID string, modelClass model.ModelClass) (model.TokenUsage, error) {
	cached := usage.InputTokensDetails.CachedTokens
	cacheWrite := usage.InputTokensDetails.CacheWriteTokens
	reasoning := usage.OutputTokensDetails.ReasoningTokens
	if usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.TotalTokens < 0 ||
		cached < 0 || cacheWrite < 0 || reasoning < 0 {
		return model.TokenUsage{}, outputvalidation.New(
			model.OutputValidationUsage,
			errors.New("openai: token usage contains negative counts"),
		)
	}
	if cached > usage.InputTokens || cacheWrite > usage.InputTokens-cached {
		return model.TokenUsage{}, outputvalidation.New(
			model.OutputValidationUsage,
			fmt.Errorf(
				"openai: cached (%d) and cache_write (%d) tokens exceed input_tokens (%d)",
				cached,
				cacheWrite,
				usage.InputTokens,
			),
		)
	}
	if reasoning > usage.OutputTokens {
		return model.TokenUsage{}, outputvalidation.New(
			model.OutputValidationUsage,
			fmt.Errorf(
				"openai: reasoning_tokens (%d) exceed output_tokens (%d)",
				reasoning,
				usage.OutputTokens,
			),
		)
	}
	if usage.InputTokens > math.MaxInt64-usage.OutputTokens {
		return model.TokenUsage{}, outputvalidation.New(
			model.OutputValidationUsage,
			errors.New("openai: total token usage exceeds the supported integer range"),
		)
	}
	categorized := usage.InputTokens + usage.OutputTokens
	total := usage.TotalTokens
	if total == 0 {
		total = categorized
	}
	var unclassified int64
	if !openAIUsageReported(usage) && total > categorized {
		// OpenAI's total measures the entire response. Count any part it
		// reported without assigning it to a missing billing category.
		unclassified = total - categorized
	}
	return model.TokenUsage{
		Model:              modelID,
		ModelClass:         modelClass,
		InputTokens:        int(usage.InputTokens - cached - cacheWrite),
		OutputTokens:       int(usage.OutputTokens),
		TotalTokens:        int(total),
		CacheReadTokens:    int(cached),
		CacheWriteTokens:   int(cacheWrite),
		ReasoningTokens:    int(reasoning),
		UnclassifiedTokens: int(unclassified),
	}, nil
}

func chooseModelID(providerModel, resolvedModelID string) string {
	if providerModel != "" {
		return providerModel
	}
	return resolvedModelID
}

func decodeToolPayload(raw string) (rawjson.Message, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("tool payload is empty")
	}
	if !json.Valid([]byte(raw)) {
		return nil, errors.New("tool payload is not valid JSON")
	}
	return rawjson.Message([]byte(raw)), nil
}
