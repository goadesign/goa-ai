package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"goa.design/goa-ai/runtime/agent/model"
)

// recordingConverseRuntime returns a fixed Converse response so tests can
// exercise Client.Complete's response-decoding path without a live Bedrock
// endpoint.
type recordingConverseRuntime struct {
	output        *bedrockruntime.ConverseOutput
	converseCalls int
}

func (r *recordingConverseRuntime) Converse(
	_ context.Context,
	_ *bedrockruntime.ConverseInput,
	_ ...func(*bedrockruntime.Options),
) (*bedrockruntime.ConverseOutput, error) {
	r.converseCalls++
	return r.output, nil
}

func (r *recordingConverseRuntime) ConverseStream(
	_ context.Context,
	_ *bedrockruntime.ConverseStreamInput,
	_ ...func(*bedrockruntime.Options),
) (*bedrockruntime.ConverseStreamOutput, error) {
	return nil, nil
}

func (r *recordingConverseRuntime) CountTokens(
	_ context.Context,
	_ *bedrockruntime.CountTokensInput,
	_ ...func(*bedrockruntime.Options),
) (*bedrockruntime.CountTokensOutput, error) {
	return nil, nil
}

func strPtr(s string) *string { return &s }

// smithyDocumentFromJSON builds the document.Interface Bedrock's SDK returns
// for a ToolUseBlock.Input, so tests can simulate a decoded tool_use payload.
func smithyDocumentFromJSON(t *testing.T, raw string) document.Interface {
	var v any
	require.NoError(t, json.Unmarshal([]byte(raw), &v))
	return document.NewLazyDocument(v)
}

// These tests prove that Bedrock uses one strict private tool when AWS can
// enforce its schema, rejects unsupported Claude models, and uses OutputConfig
// for models with a native structured-output contract.

func TestPrepareRequestAnthropicStructuredOutputUsesStrictTool(t *testing.T) {
	client := &provider{defaultModel: "global.anthropic.claude-opus-4-6-v1"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:                     "complete_draft",
			Description:              "Return the completed task draft.",
			Schema:                   []byte(`{"type":"object","example":{"title":"Inspect evaporator"},"required":["title"],"properties":{"title":{"type":"string"}}}`),
			SchemaWithoutRootExample: []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
			ExampleJSON:              []byte(`{"title":"Inspect evaporator"}`),
		},
	}

	parts, err := client.prepareRequest(req)
	require.NoError(t, err)
	require.Nil(t, parts.outputConfig, "must not use native OutputConfig for Anthropic models")
	require.NotNil(t, parts.toolConfig, "must force a single tool call instead")
	require.Len(t, parts.toolConfig.Tools, 1)

	choice, ok := parts.toolConfig.ToolChoice.(*brtypes.ToolChoiceMemberTool)
	require.True(t, ok, "expected ToolChoiceMemberTool")
	require.Equal(t, "complete_draft", parts.toolNameProvToCanonical[*choice.Value.Name])

	spec, ok := parts.toolConfig.Tools[0].(*brtypes.ToolMemberToolSpec)
	require.True(t, ok)
	require.Equal(t, "Return the completed task draft.", *spec.Value.Description)
	require.Nil(t, spec.Value.Strict, "provider-native example fields replace ToolConfig on the wire")
	require.Equal(t, []string{"tool-examples-2025-10-29"}, parts.additionalModelFields["anthropic_beta"])
	tools, ok := parts.additionalModelFields["tools"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, tools, 1)
	require.Equal(t, true, tools[0]["strict"])
	require.Equal(t, []map[string]any{{
		"value": map[string]any{"title": "Inspect evaporator"},
	}}, tools[0]["input_examples"])
	require.Equal(t, map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"value"},
		"properties": map[string]any{
			"value": map[string]any{
				"type":       "object",
				"required":   []any{"title"},
				"properties": map[string]any{"title": map[string]any{"type": "string"}},
			},
		},
	}, tools[0]["input_schema"])
}

func TestPrepareRequestNovaStructuredOutputUsesNativeOutputConfig(t *testing.T) {
	client := &provider{defaultModel: "amazon.nova-pro-v1:0"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
		},
	}

	parts, err := client.prepareRequest(req)
	require.NoError(t, err)
	require.NotNil(t, parts.outputConfig, "Nova must keep using native OutputConfig")
	require.Nil(t, parts.toolConfig)
}

func TestPrepareRequestRejectsUnsupportedAnthropicStructuredOutput(t *testing.T) {
	client := &provider{defaultModel: "global.anthropic.claude-sonnet-5"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object"}`),
		},
	}

	parts, err := client.prepareRequest(req)

	require.ErrorIs(t, err, model.ErrStructuredOutputUnsupported)
	require.Nil(t, parts)
}

func TestPrepareRequestChecksTheSelectedAnthropicModel(t *testing.T) {
	tests := []struct {
		name       string
		client     *provider
		model      string
		modelClass model.ModelClass
		wantModel  string
	}{
		{
			name:       "configured high reasoning model",
			client:     &provider{defaultModel: "global.anthropic.claude-opus-4-6-v1", highModel: "us.anthropic.claude-opus-5"},
			modelClass: model.ModelClassHighReasoning,
			wantModel:  "us.anthropic.claude-opus-5",
		},
		{
			name:      "explicit model",
			client:    &provider{defaultModel: "global.anthropic.claude-opus-4-6-v1", highModel: "global.anthropic.claude-opus-4-6-v1"},
			model:     "global.anthropic.claude-sonnet-5",
			wantModel: "global.anthropic.claude-sonnet-5",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parts, err := test.client.prepareRequest(&model.Request{
				Model:      test.model,
				ModelClass: test.modelClass,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "draft the task"}},
				}},
				StructuredOutput: &model.StructuredOutput{
					Name:   "complete_draft",
					Schema: []byte(`{"type":"object"}`),
				},
			})

			require.ErrorIs(t, err, model.ErrStructuredOutputUnsupported)
			require.ErrorContains(t, err, test.wantModel)
			require.Nil(t, parts)
		})
	}
}

func TestPrepareRequestClaude45StructuredOutputUsesNativeOutputConfig(t *testing.T) {
	client := &provider{defaultModel: "us.anthropic.claude-sonnet-4-5-20250929-v1:0"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
		},
	}

	parts, err := client.prepareRequest(req)

	require.NoError(t, err)
	require.NotNil(t, parts.outputConfig)
	require.Nil(t, parts.toolConfig)
}

func TestPrepareRequestStructuredOutputRejectsExplicitTools(t *testing.T) {
	client := &provider{defaultModel: "global.anthropic.claude-opus-4-6-v1"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object"}`),
		},
		ToolChoice: &model.ToolChoice{Mode: model.ToolChoiceModeAny},
	}

	_, err := client.prepareRequest(req)
	require.ErrorContains(t, err, "structured output cannot be combined with request tool definitions")
}

// TestErgoConverseCombinesEffortWithStructuredOutput verifies both wire
// inputs carry the schema and effort in the same typed OutputConfig.
func TestErgoConverseCombinesEffortWithStructuredOutput(t *testing.T) {
	client := &provider{defaultModel: "us.amazon.ergo-1.0"}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow},
		StructuredOutput: &model.StructuredOutput{
			Name:   "complete_draft",
			Schema: []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
		},
	}

	parts, err := client.prepareRequest(req)
	require.NoError(t, err)
	unary, err := client.buildConverseInput(parts, req)
	require.NoError(t, err)
	stream, err := client.buildConverseStreamInput(parts, req)
	require.NoError(t, err)
	require.NotNil(t, unary.OutputConfig)
	require.NotNil(t, unary.OutputConfig.TextFormat)
	assert.Equal(t, brtypes.OutputFormatTypeJsonSchema, unary.OutputConfig.TextFormat.Type)
	assert.Equal(t, "low", aws.ToString(unary.OutputConfig.Effort))
	assert.Equal(t, unary.OutputConfig, stream.OutputConfig)
}

// TestCompleteAnthropicStructuredOutputReifiesToolCall proves the adapter turns
// Bedrock's forced tool response into the completion text required by the
// provider-neutral contract while preserving provider-issued thinking.
func TestCompleteAnthropicStructuredOutputReifiesToolCall(t *testing.T) {
	runtime := &recordingConverseRuntime{
		output: &bedrockruntime.ConverseOutput{
			StopReason: brtypes.StopReasonToolUse,
			Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
				Role: brtypes.ConversationRoleAssistant,
				Content: []brtypes.ContentBlock{
					&brtypes.ContentBlockMemberReasoningContent{
						Value: &brtypes.ReasoningContentBlockMemberReasoningText{
							Value: brtypes.ReasoningTextBlock{
								Text:      aws.String("reasoning"),
								Signature: aws.String("signature"),
							},
						},
					},
					&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
						ToolUseId: strPtr("tooluse_1"),
						Name:      strPtr("complete_draft"),
						Input:     smithyDocumentFromJSON(t, `{"value":{"title":"Inspect evaporator"}}`),
					}},
				},
			}},
		},
	}
	client := &provider{defaultModel: "global.anthropic.claude-opus-4-6-v1", runtime: runtime}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		req,
		func(*model.Response, *model.Completion) error { return nil },
	))

	resp, err := client.Complete(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.Len(t, resp.Content[0].Parts, 2)
	require.Equal(t, model.ThinkingPart{Text: "reasoning", Signature: "signature", Final: true}, resp.Content[0].Parts[0])
	text, ok := resp.Content[0].Parts[1].(model.TextPart)
	require.True(t, ok, "forced tool call must be reified into a TextPart")
	require.JSONEq(t, `{"title":"Inspect evaporator"}`, text.Text)
	require.Empty(t, resp.ToolCalls(), "the canonical response must not surface tool calls")
}

// TestCompleteAnthropicStructuredOutputMissingToolClassifiesStopCondition proves
// that when Claude 4.6 stops without emitting the forced structured-output tool
// call, unary Complete classifies max_tokens as output_limited and an ordinary
// stop as structured_output.
func TestCompleteAnthropicStructuredOutputMissingToolClassifiesStopCondition(t *testing.T) {
	tests := []struct {
		name       string
		stopReason brtypes.StopReason
		wantKind   model.OutputValidationKind
	}{
		{
			name:       "max tokens after reasoning without tool call",
			stopReason: brtypes.StopReasonMaxTokens,
			wantKind:   model.OutputValidationOutputLimited,
		},
		{
			name:       "ordinary stop after reasoning without tool call",
			stopReason: brtypes.StopReasonEndTurn,
			wantKind:   model.OutputValidationStructuredOutput,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runtime := &recordingConverseRuntime{
				output: &bedrockruntime.ConverseOutput{
					StopReason: tc.stopReason,
					Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
						Role: brtypes.ConversationRoleAssistant,
						Content: []brtypes.ContentBlock{
							&brtypes.ContentBlockMemberReasoningContent{
								Value: &brtypes.ReasoningContentBlockMemberReasoningText{
									Value: brtypes.ReasoningTextBlock{
										Text:      aws.String("thinking exhausted budget"),
										Signature: aws.String("signature"),
									},
								},
							},
						},
					}},
				},
			}
			client, err := model.NewClient(&provider{
				defaultModel: "global.anthropic.claude-opus-4-6-v1",
				runtime:      runtime,
			})
			require.NoError(t, err)
			req := &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "draft the task"}},
				}},
				StructuredOutput: &model.StructuredOutput{
					Name:        "complete_draft",
					Description: "Return the completed task draft.",
					Schema:      []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
				},
			}

			resp, err := client.Complete(t.Context(), req)
			require.Nil(t, resp)
			var validationErr *model.OutputValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, tc.wantKind, validationErr.Kind())
		})
	}
}

// TestCompleteRejectsUnsupportedAnthropicStructuredOutputBeforeInference proves
// that local JSON validation never substitutes for provider enforcement.
func TestCompleteRejectsUnsupportedAnthropicStructuredOutputBeforeInference(t *testing.T) {
	runtime := &recordingConverseRuntime{
		output: &bedrockruntime.ConverseOutput{
			StopReason: brtypes.StopReasonToolUse,
			Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
				Role: brtypes.ConversationRoleAssistant,
				Content: []brtypes.ContentBlock{
					&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
						ToolUseId: strPtr("tooluse_1"),
						Name:      strPtr("complete_draft"),
						Input:     smithyDocumentFromJSON(t, `{"value":{"title":42}}`),
					}},
				},
			}},
		},
	}
	client, err := model.NewClient(&provider{
		defaultModel: "global.anthropic.claude-sonnet-5",
		runtime:      runtime,
	})
	require.NoError(t, err)
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "draft the task"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:        "complete_draft",
			Description: "Return the completed task draft.",
			Schema:      []byte(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`),
		},
	}
	response, err := client.Complete(t.Context(), req)

	require.Nil(t, response)
	require.ErrorIs(t, err, model.ErrStructuredOutputUnsupported)
	require.Zero(t, runtime.converseCalls)
}

// TestChunkProcessorStructuredOutputToolEmitsCompletion proves the
// streaming decoder removes the private tool envelope and emits the same final
// completion payload as native OutputConfig streaming. It suppresses preview
// deltas because the synthetic tool fragments contain the private envelope.
func TestChunkProcessorStructuredOutputToolEmitsCompletion(t *testing.T) {
	idx := int32(0)
	var chunks []model.Chunk

	cp := newChunkProcessor(
		func(ch model.Chunk) error {
			chunks = append(chunks, ch)
			return nil
		},
		map[string]string{"complete_draft": "complete_draft"},
		"test-model-id",
		model.ModelClassDefault,
		&model.StructuredOutput{
			Name:   "complete_draft",
			Schema: []byte(`{"type":"object"}`),
		},
		"complete_draft",
	)

	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberMessageStart{}))
	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberContentBlockStart{
		Value: brtypes.ContentBlockStartEvent{
			ContentBlockIndex: &idx,
			Start: &brtypes.ContentBlockStartMemberToolUse{
				Value: brtypes.ToolUseBlockStart{
					ToolUseId: strPtr("tooluse_1"),
					Name:      strPtr("complete_draft"),
				},
			},
		},
	}))
	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberContentBlockDelta{
		Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: &idx,
			Delta: &brtypes.ContentBlockDeltaMemberToolUse{
				Value: brtypes.ToolUseBlockDelta{Input: strPtr(`{"value":{"title":"Inspect evaporator"}}`)},
			},
		},
	}))
	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberContentBlockStop{
		Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: &idx},
	}))
	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberMessageStop{
		Value: brtypes.MessageStopEvent{StopReason: brtypes.StopReasonToolUse},
	}))
	require.NoError(t, cp.Handle(&brtypes.ConverseStreamOutputMemberMetadata{
		Value: brtypes.ConverseStreamMetadataEvent{},
	}))

	require.Len(t, chunks, 2)
	completion, ok := chunks[0].(model.CompletionChunk)
	require.True(t, ok, "expected a canonical completion, not a tool call")
	require.JSONEq(t, `{"title":"Inspect evaporator"}`, string(completion.Completion.Payload))

	response := cp.response()
	require.NoError(t, model.ValidateResponse(response))
	require.Equal(t, model.TextPart{Text: `{"title":"Inspect evaporator"}`}, response.Content[0].Parts[0])
	require.Empty(t, response.ToolCalls())
}

func TestBedrockStreamerRejectsSchemaInvalidStructuredOutput(t *testing.T) {
	index := int32(0)
	events := make(chan brtypes.ConverseStreamOutput, 5)
	events <- &brtypes.ConverseStreamOutputMemberMessageStart{}
	events <- &brtypes.ConverseStreamOutputMemberContentBlockDelta{
		Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: &index,
			Delta: &brtypes.ContentBlockDeltaMemberText{
				Value: `{"answer":42}`,
			},
		},
	}
	events <- &brtypes.ConverseStreamOutputMemberContentBlockStop{
		Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: &index},
	}
	events <- &brtypes.ConverseStreamOutputMemberMessageStop{
		Value: brtypes.MessageStopEvent{StopReason: brtypes.StopReasonEndTurn},
	}
	events <- &brtypes.ConverseStreamOutputMemberMetadata{
		Value: brtypes.ConverseStreamMetadataEvent{},
	}
	close(events)
	reader := &nonIdempotentBedrockReader{events: events}
	providerStream := bedrockruntime.NewConverseStreamEventStream(
		func(stream *bedrockruntime.ConverseStreamEventStream) {
			stream.Reader = reader
		},
	)
	request := &model.Request{StructuredOutput: &model.StructuredOutput{
		Name: "answer",
		Schema: []byte(
			`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`,
		),
	}}
	contract, err := model.NewRequestContract(request)
	require.NoError(t, err)
	raw := newBedrockStreamer(
		t.Context(),
		providerStream,
		nil,
		"test-model",
		model.ModelClassDefault,
		request.StructuredOutput,
		"",
		nil,
		nil,
		contract,
	)
	stream, err := contract.ValidateStream(raw)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, stream.Close())
	}()

	preview, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, `{"answer":42}`, preview.(model.CompletionDeltaChunk).Delta.Delta)
	final, err := stream.Recv()

	require.Nil(t, final)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "does not match its schema")
	require.Nil(t, stream.Response())
}
