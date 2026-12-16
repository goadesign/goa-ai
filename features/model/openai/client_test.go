package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go/v3/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/features/model/internal/outputvalidation"
	"goa.design/goa-ai/features/model/toolname"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/runlog"
	"goa.design/goa-ai/runtime/agent/session"
	"goa.design/goa-ai/runtime/agent/storage"
	storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/agent/transcript"
)

func TestOpenAIOutputLimited(t *testing.T) {
	response := &responses.Response{Status: responses.ResponseStatusIncomplete}
	response.IncompleteDetails.Reason = "max_output_tokens"
	translated, err := translateResponse(
		response,
		nil,
		"openai-test",
		model.ModelClassDefault,
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.True(t, translated.OutputLimited)

	response.IncompleteDetails.Reason = "content_filter"
	translated, err = translateResponse(
		response,
		nil,
		"openai-test",
		model.ModelClassDefault,
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.False(t, translated.OutputLimited)

	response.Status = responses.ResponseStatusCompleted
	response.IncompleteDetails.Reason = ""
	translated, err = translateResponse(
		response,
		nil,
		"openai-test",
		model.ModelClassDefault,
		nil,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.False(t, translated.OutputLimited)

	// An incomplete response whose output budget was exhausted during reasoning
	// emits only the reasoning item without assistant text.
	reasoningOnlyJSON := `{
		"id":"resp_reasoning_limited",
		"model":"us.amazon.ergo-1.0",
		"status":"incomplete",
		"incomplete_details":{"reason":"max_output_tokens"},
		"usage":{
			"input_tokens":114,
			"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},
			"output_tokens":256,
			"output_tokens_details":{"reasoning_tokens":256},
			"total_tokens":370
		},
		"output":[` + bedrockReasoning + `]
	}`
	t.Run("reasoning_only_unary", func(t *testing.T) {
		client, err := New(Options{
			DefaultModel: "us.amazon.ergo-1.0",
			transport:    &mockTransport{completeResponse: mustResponse(t, reasoningOnlyJSON)},
		})
		require.NoError(t, err)
		got, err := client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "Solve step by step."}},
			}},
			MaxTokens: 256,
		})
		require.NoError(t, err)
		assert.Equal(t, "max_output_tokens", got.StopReason)
		assert.True(t, got.OutputLimited)
		assert.Equal(t, 256, got.Usage.OutputTokens)
		assert.Empty(t, got.ToolCalls())
		require.Len(t, got.Content, 1)
		assert.Equal(t, model.ConversationRoleAssistant, got.Content[0].Role)
		require.Len(t, got.Content[0].Parts, 1)
		thinking, ok := got.Content[0].Parts[0].(model.ThinkingPart)
		require.True(t, ok)
		assert.True(t, thinking.Final)
		assert.Equal(t, []byte(`opaque+/=\unchanged`), thinking.Redacted)
		assert.Equal(t, []string{bedrockReasoning}, got.Content[0].Meta[openAIReasoningItemsMetaKey])
	})
	t.Run("reasoning_only_stream", func(t *testing.T) {
		stream := &mockStream{
			events: []responses.ResponseStreamEventUnion{
				mustStreamEvent(t, `{
					"type":"response.incomplete",
					"sequence_number":1,
					"response":`+reasoningOnlyJSON+`
				}`),
			},
		}
		client, err := New(Options{
			DefaultModel: "us.amazon.ergo-1.0",
			transport:    &mockTransport{stream: stream},
		})
		require.NoError(t, err)
		streamer, err := client.Stream(context.Background(), &model.Request{
			Messages: []*model.Message{{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "Solve step by step."}},
			}},
			MaxTokens: 256,
		})
		require.NoError(t, err)
		defer func() {
			assert.NoError(t, streamer.Close())
		}()
		var chunks []model.Chunk
		for {
			chunk, recvErr := streamer.Recv()
			if errors.Is(recvErr, io.EOF) {
				break
			}
			require.NoError(t, recvErr)
			chunks = append(chunks, chunk)
		}
		require.Len(t, chunks, 3)
		thinkingChunk, ok := chunks[0].(model.ThinkingChunk)
		require.True(t, ok)
		require.Len(t, thinkingChunk.Message.Parts, 1)
		assert.Equal(t, []byte(`opaque+/=\unchanged`), thinkingChunk.Message.Parts[0].(model.ThinkingPart).Redacted)
		assert.Equal(t, 370, chunks[1].(model.UsageChunk).Usage.TotalTokens)
		stop := chunks[2].(model.StopChunk)
		assert.Equal(t, "max_output_tokens", stop.Reason)
		assert.True(t, stop.OutputLimited)
		got := streamer.Response()
		require.NotNil(t, got)
		assert.True(t, got.OutputLimited)
		assert.Equal(t, "max_output_tokens", got.StopReason)
		require.Len(t, got.Content, 1)
		require.Len(t, got.Content[0].Parts, 1)
		assert.Equal(t, []string{bedrockReasoning}, got.Content[0].Meta[openAIReasoningItemsMetaKey])
	})
}

// mustOpenAIToolInput compiles a static test schema.
func mustOpenAIToolInput(schema rawjson.Message) model.ToolInput {
	input, err := model.AdvertisedToolInputFromSchema(schema)
	if err != nil {
		panic(err)
	}
	return input
}

func TestNewRequiresDefaultModel(t *testing.T) {
	_, err := New(Options{transport: &mockTransport{}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default model")
}

func TestTranslateToolCallPreservesExactJSONArguments(t *testing.T) {
	codec := &toolCodec{providerToCanonical: map[string]string{
		"lookup": "svc.lookup",
	}, projections: map[string]*strictSchemaProjection{
		"lookup": {root: &strictNullProjection{}},
	}}
	arguments := " {\n  \"value\": 1,\n  \"optional\": null\n} "
	call, err := translateToolCall(responses.ResponseFunctionToolCall{
		CallID:    "call-1",
		Name:      "lookup",
		Arguments: arguments,
	}, codec)
	require.NoError(t, err)
	require.Equal(t, arguments, string(call.Payload))
	require.Equal(t, tools.Ident("svc.lookup"), call.Name)
}

func TestTranslateToolCallRejectsEmptyAndUnknownArguments(t *testing.T) {
	codec := &toolCodec{providerToCanonical: map[string]string{
		"lookup": "svc.lookup",
	}}
	_, err := translateToolCall(responses.ResponseFunctionToolCall{
		CallID:    "call-1",
		Name:      "lookup",
		Arguments: " \n ",
	}, codec)
	require.ErrorContains(t, err, "tool arguments are not valid JSON")
	contract, contractErr := model.NewRequestContract(&model.Request{Tools: []*model.ToolDefinition{{
		Name: "svc.lookup", Input: mustOpenAIToolInput(rawjson.Message(`{"type":"object"}`)),
	}}})
	require.NoError(t, contractErr)
	rejected := contract.RejectProviderOutput(outputvalidation.RequiredKind(err), nil, err)
	require.Contains(t, rejected.RecoveryCorrection(), `Input contract "svc.lookup" (diagnostic identifier, not a callable tool name):`)
	require.NotContains(t, rejected.RecoveryCorrection(), "call-1")

	_, err = translateToolCall(responses.ResponseFunctionToolCall{
		CallID:    "call-2",
		Name:      "invented",
		Arguments: `{}`,
	}, codec)
	name, ok := model.UnadvertisedToolName(err)
	require.True(t, ok)
	require.Equal(t, "invented", name)
	require.NotContains(t, err.Error(), name)
}

func TestStructuredOutputPayloadPreservesExactJSON(t *testing.T) {
	payload := " {\n  \"value\": 1,\n  \"optional\": null\n} "
	actual, err := structuredOutputPayload(
		[]model.Message{{
			Role:  model.ConversationRoleAssistant,
			Parts: []model.Part{model.TextPart{Text: payload}},
		}},
		&model.StructuredOutput{Name: "answer", Schema: rawjson.Message(`{"type":"object"}`)},
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, payload, string(actual))
}

func TestOpenAIChunkProcessorChargesPendingToolDeltaBeforeAppend(t *testing.T) {
	processor := &openAIChunkProcessor{
		toolCalls: map[string]*streamToolBuffer{
			"item-1": {itemID: "item-1"},
		},
		retainedBytes: 16 << 20,
	}

	err := processor.handleToolCallArgumentsDelta(responses.ResponseFunctionCallArgumentsDeltaEvent{
		ItemID: "item-1",
		Delta:  "x",
	})

	require.ErrorContains(t, err, "retained stream output exceeds 16777216 bytes")
	assert.Equal(t, 16<<20, processor.retainedBytes)
}

func TestClientCompleteUsesExplicitToolLoopTranscript(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{
			{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{
					model.TextPart{Text: "Need a tool."},
					model.ToolUsePart{
						ID:    "call_1",
						Name:  "reports.summarize",
						Input: rawjson.Message(`{"query":"sales"}`),
					},
				},
			},
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{model.ToolResultPart{
					ToolUseID: "call_1",
					Content:   map[string]any{"status": "ok"},
				}},
			},
		},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	})
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	items := transport.completeRequests[0].Input.OfInputItemList
	require.Len(t, items, 3)
	require.NotNil(t, items[0].OfOutputMessage)
	require.Len(t, items[0].OfOutputMessage.Content, 1)
	assert.Equal(t, "Need a tool.", items[0].OfOutputMessage.Content[0].OfOutputText.Text)
	require.NotNil(t, items[1].OfFunctionCall)
	assert.Equal(t, "call_1", items[1].OfFunctionCall.CallID)
	assert.Equal(t, toolname.Sanitize("reports.summarize"), items[1].OfFunctionCall.Name)
	assert.JSONEq(t, `{"query":"sales"}`, items[1].OfFunctionCall.Arguments)
	require.NotNil(t, items[2].OfFunctionCallOutput)
	assert.Equal(t, "call_1", items[2].OfFunctionCallOutput.CallID.Value)
	assert.JSONEq(t, `{"status":"ok"}`, items[2].OfFunctionCallOutput.Output.OfString.Value)
}

func TestClientCompleteRejectsUnrepresentableExplicitTranscript(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					ID:    "call_1",
					Name:  "reports.summarize",
					Input: rawjson.Message(`{"query":"sales"}`),
				},
				model.TextPart{Text: "post tool text"},
			},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assistant text after tool_use")
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsThinkingWithoutProviderMetadata(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ThinkingPart{Text: "reasoning", Final: true},
				model.TextPart{Text: "answer"},
			},
		}},
	})

	require.EqualError(t, err, "openai: thinking replay requires provider reasoning metadata")
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsMalformedProviderMetadata(t *testing.T) {
	transport := &mockTransport{completeResponse: mustCompletedResponse(t)}
	client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ThinkingPart{Text: "reasoning", Final: true},
				model.TextPart{Text: "answer"},
			},
			Meta: map[string]any{openAIReasoningItemsMetaKey: []any{42}},
		}},
	})

	require.ErrorContains(t, err, `metadata "openai_reasoning_items" item 0 must be a string`)
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteLowersRunlogReplayedTranscript(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	messages := replayedToolLoopMessages(t)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: messages,
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	})
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	items := transport.completeRequests[0].Input.OfInputItemList
	require.Len(t, items, 5)
	require.NotNil(t, items[0].OfMessage)
	require.NotNil(t, items[1].OfReasoning)
	require.NotNil(t, items[2].OfOutputMessage)
	require.NotNil(t, items[3].OfFunctionCall)
	require.NotNil(t, items[4].OfFunctionCallOutput)
	assert.Equal(t, "call_1", items[3].OfFunctionCall.CallID)
	assert.Equal(t, "call_1", items[4].OfFunctionCallOutput.CallID.Value)
}

func TestClientCompleteEncodesToolLoopTranscript(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustResponse(t, `{
			"model":"gpt-4o",
			"status":"completed",
			"usage":{
				"input_tokens":11,
				"input_tokens_details":{"cached_tokens":0},
				"output_tokens":7,
				"output_tokens_details":{"reasoning_tokens":0},
				"total_tokens":18
			},
			"output":[
				{
					"id":"msg_1",
					"type":"message",
					"role":"assistant",
					"status":"completed",
					"content":[{"type":"output_text","text":"Need a tool.","annotations":[],"logprobs":[]}]
				},
				{
					"id":"fc_1",
					"type":"function_call",
					"call_id":"call_2",
					"name":"reports_summarize",
					"arguments":"{\"query\":\"docs\"}",
					"status":"completed"
				}
			]
		}`),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{
			{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "Ping"}},
			},
			{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{
					model.TextPart{Text: "Need a tool."},
					model.ToolUsePart{
						ID:    "call_1",
						Name:  "reports.summarize",
						Input: rawjson.Message(`{"query":"sales"}`),
					},
				},
			},
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{model.ToolResultPart{
					ToolUseID: "call_1",
					Content:   map[string]any{"status": "ok"},
				}},
			},
		},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	}
	resp, err := client.Complete(context.Background(), modelRequest)
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	request := transport.completeRequests[0]
	items := request.Input.OfInputItemList
	require.Len(t, items, 4)
	assert.Equal(t, "gpt-4o", request.Model)
	assert.False(t, request.Store.Value)
	require.NotNil(t, items[0].OfMessage)
	require.Len(t, items[0].OfMessage.Content.OfInputItemContentList, 1)
	assert.Equal(t, "Ping", items[0].OfMessage.Content.OfInputItemContentList[0].OfInputText.Text)
	require.NotNil(t, items[1].OfOutputMessage)
	require.Len(t, items[1].OfOutputMessage.Content, 1)
	assert.Equal(t, "Need a tool.", items[1].OfOutputMessage.Content[0].OfOutputText.Text)
	require.NotNil(t, items[2].OfFunctionCall)
	assert.Equal(t, toolname.Sanitize("reports.summarize"), items[2].OfFunctionCall.Name)
	assert.Equal(t, "call_1", items[2].OfFunctionCall.CallID)
	assert.JSONEq(t, `{"query":"sales"}`, items[2].OfFunctionCall.Arguments)
	require.NotNil(t, items[3].OfFunctionCallOutput)
	assert.Equal(t, "call_1", items[3].OfFunctionCallOutput.CallID.Value)
	assert.JSONEq(t, `{"status":"ok"}`, items[3].OfFunctionCallOutput.Output.OfString.Value)

	require.Len(t, resp.Content, 2)
	assert.Equal(t, model.ConversationRoleAssistant, resp.Content[0].Role)
	text, ok := resp.Content[0].Parts[0].(model.TextPart)
	require.True(t, ok)
	assert.Equal(t, "Need a tool.", text.Text)
	_, ok = resp.Content[1].Parts[0].(model.ToolUsePart)
	require.True(t, ok)

	require.Len(t, resp.ToolCalls(), 1)
	assert.Equal(t, tools.Ident("reports.summarize"), resp.ToolCalls()[0].Name)
	assert.Equal(t, "call_2", resp.ToolCalls()[0].ID)
	assert.JSONEq(t, `{"query":"docs"}`, string(resp.ToolCalls()[0].Payload))
	assert.Equal(t, "tool_calls", resp.StopReason)
	assert.Equal(t, 18, resp.Usage.TotalTokens)
	assert.Equal(t, "gpt-4o", resp.Usage.Model)
	assert.Equal(t, model.ModelClassDefault, resp.Usage.ModelClass)
}

func TestClientCompleteProjectsHistoryOnlyToolName(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{model.ToolUsePart{
				ID:    "call_1",
				Name:  "catalog.read.unknown",
				Input: rawjson.Message(`{"from":"2026-04-03T00:00:00Z"}`),
			}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        tools.ToolUnavailable.String(),
			Description: "Report that a previously used tool is unavailable.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","additionalProperties":false}`)),
		}},
	}
	_, err = client.Complete(context.Background(), modelRequest)
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	items := transport.completeRequests[0].Input.OfInputItemList
	require.Len(t, items, 1)
	require.NotNil(t, items[0].OfFunctionCall)
	assert.Equal(t, toolname.Sanitize("catalog.read.unknown"), items[0].OfFunctionCall.Name)
	assert.JSONEq(t, `{"from":"2026-04-03T00:00:00Z"}`, items[0].OfFunctionCall.Arguments)
}

func TestValidateFunctionCallAgreementUsesPersistedCanonicalPayload(t *testing.T) {
	t.Parallel()

	const name = "catalog.search"
	item := responses.ResponseFunctionToolCallParam{
		CallID:    "call_1",
		Name:      toolname.Sanitize(name),
		Arguments: `{"q":"status","limit":null}`,
	}
	meta := map[string]any{
		openAIFunctionCallVersionMetaKey: openAIFunctionCallMetadataVersion2,
		openAIFunctionCallPayloadMetaKey: `{"q":"status"}`,
	}
	active := map[string]string{"catalog.list": "catalog_list"}
	for _, test := range []struct {
		name    string
		part    model.ToolUsePart
		wantErr string
	}{
		{
			name: "history-only strict call",
			part: model.ToolUsePart{
				ID:    "call_1",
				Name:  name,
				Input: rawjson.Message(`{"q":"status"}`),
			},
		},
		{
			name: "canonical payload divergence",
			part: model.ToolUsePart{
				ID:    "call_1",
				Name:  name,
				Input: rawjson.Message(`{"q":"alarms"}`),
			},
			wantErr: "diverged",
		},
		{
			name: "call id divergence",
			part: model.ToolUsePart{
				ID:    "call_2",
				Name:  name,
				Input: rawjson.Message(`{"q":"status"}`),
			},
			wantErr: "diverged",
		},
		{
			name: "canonical name divergence",
			part: model.ToolUsePart{
				ID:    "call_1",
				Name:  "catalog.other",
				Input: rawjson.Message(`{"q":"status"}`),
			},
			wantErr: "diverged",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateFunctionCallAgreement(item, test.part, meta, active)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}

	err := validateFunctionCallAgreement(
		item,
		model.ToolUsePart{
			ID:    "call_1",
			Name:  name,
			Input: rawjson.Message(`{"q":"status"}`),
		},
		map[string]any{
			openAIFunctionCallVersionMetaKey: openAIFunctionCallMetadataVersion2,
		},
		active,
	)
	require.ErrorContains(t, err, "missing canonical agreement payload")
}

func TestValidateFunctionCallAgreementSupportsUnversionedExactArguments(t *testing.T) {
	t.Parallel()

	const name = "catalog.search"
	item := responses.ResponseFunctionToolCallParam{
		CallID:    "call_1",
		Name:      toolname.Sanitize(name),
		Arguments: `{"q":"status"}`,
	}
	part := model.ToolUsePart{
		ID:    "call_1",
		Name:  name,
		Input: rawjson.Message(`{"q":"status"}`),
	}

	require.NoError(t, validateFunctionCallAgreement(item, part, nil, nil))

	part.Input = rawjson.Message(`{"q":"alarms"}`)
	require.ErrorContains(t, validateFunctionCallAgreement(item, part, nil, nil), "diverged")
}

func TestValidateFunctionCallAgreementRejectsMalformedVersions(t *testing.T) {
	t.Parallel()

	item := responses.ResponseFunctionToolCallParam{
		CallID:    "call_1",
		Name:      "catalog_search",
		Arguments: `{"q":"status"}`,
	}
	part := model.ToolUsePart{
		ID:    "call_1",
		Name:  "catalog.search",
		Input: rawjson.Message(`{"q":"status"}`),
	}
	cases := []struct {
		name    string
		meta    map[string]any
		wantErr string
	}{
		{
			name:    "unknown version",
			meta:    map[string]any{openAIFunctionCallVersionMetaKey: "3"},
			wantErr: "unsupported function-call metadata version",
		},
		{
			name: "unversioned payload",
			meta: map[string]any{
				openAIFunctionCallPayloadMetaKey: `{"q":"status"}`,
			},
			wantErr: "unversioned function-call metadata cannot carry",
		},
		{
			name: "invalid version 2 payload",
			meta: map[string]any{
				openAIFunctionCallVersionMetaKey: openAIFunctionCallMetadataVersion2,
				openAIFunctionCallPayloadMetaKey: `{`,
			},
			wantErr: "invalid canonical function-call metadata payload",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.ErrorContains(
				t,
				validateFunctionCallAgreement(item, part, c.meta, nil),
				c.wantErr,
			)
		})
	}
}

func TestEncodeAssistantMessageRejectsOrphanFunctionCallAgreementMetadata(t *testing.T) {
	t.Parallel()

	for _, meta := range []map[string]any{
		{openAIFunctionCallVersionMetaKey: openAIFunctionCallMetadataVersion2},
		{openAIFunctionCallPayloadMetaKey: `{"q":"status"}`},
	} {
		_, err := encodeAssistantMessage(&model.Message{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{model.ToolUsePart{
				ID:    "call_1",
				Name:  "catalog.search",
				Input: rawjson.Message(`{"q":"status"}`),
			}},
			Meta: meta,
		}, nil, 0)
		require.ErrorContains(t, err, "requires function-call item metadata")
	}
}

func TestClientCompleteEncodesToolResultErrorsExplicitly(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{
			{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{model.ToolUsePart{
					ID:    "call_1",
					Name:  "reports.summarize",
					Input: rawjson.Message(`{"query":"sales"}`),
				}},
			},
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{model.ToolResultPart{
					ToolUseID: "call_1",
					Content:   "analysis backend unavailable",
					IsError:   true,
				}},
			},
		},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	})
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	items := transport.completeRequests[0].Input.OfInputItemList
	require.Len(t, items, 2)
	require.NotNil(t, items[1].OfFunctionCallOutput)
	assert.Equal(t, "call_1", items[1].OfFunctionCallOutput.CallID.Value)
	assert.JSONEq(t, `{"is_error":true,"error":"analysis backend unavailable"}`, items[1].OfFunctionCallOutput.Output.OfString.Value)
}

func TestClientCompleteRejectsAssistantTextAfterToolUse(t *testing.T) {
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{},
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					ID:    "call_1",
					Name:  "reports.summarize",
					Input: rawjson.Message(`{"query":"sales"}`),
				},
				model.TextPart{Text: "post tool text"},
			},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "assistant text after tool_use")
}

func TestClientCompleteRoutesModelsAndToolChoice(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustCompletedResponse(t),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		SmallModel:   "gpt-5-mini",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		ModelClass: model.ModelClassSmall,
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
		ToolChoice: &model.ToolChoice{Mode: model.ToolChoiceModeAny},
	})
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "tool choice any")

	require.Len(t, transport.completeRequests, 1)
	request := transport.completeRequests[0]
	assert.Equal(t, "gpt-5-mini", request.Model)
	assert.Equal(t, responses.ToolChoiceOptionsRequired, request.ToolChoice.OfToolChoiceMode.Value)
}

func TestClientCompleteProjectsStrictToolSchemasAndPreservesArguments(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustResponse(t, `{
			"model":"gpt-4o",
			"status":"completed",
			"output":[
				{
					"id":"fc_1",
					"type":"function_call",
					"call_id":"call_1",
					"name":"helpers_answer",
					"arguments":"{\"question\":\"What is the capital of Japan?\",\"style\":null}",
					"status":"completed"
				}
			]
		}`),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "helpers.answer",
			Description: "Answer a simple question.",
			Input: mustOpenAIToolInput(rawjson.Message(`{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"type": "object",
				"properties": {
					"question": {"type": "string", "description": "User question", "example": "What?"},
					"style": {"type": "string"}
				},
				"example": {"question": "What is the capital of Japan?"},
				"additionalProperties": false,
				"required": ["question"]
			}`)),
		}},
	}
	resp, err := client.Complete(context.Background(), modelRequest)
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	request := transport.completeRequests[0]
	require.Len(t, request.Tools, 1)
	function := request.Tools[0].OfFunction
	require.NotNil(t, function)
	assert.True(t, function.Strict.Value)
	parameters, err := json.Marshal(function.Parameters)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"question": {"type": "string", "description": "User question"},
			"style": {"anyOf": [{"type": "string"}, {"type": "null"}]}
		},
		"required": ["question", "style"]
	}`, string(parameters))

	require.Len(t, resp.ToolCalls(), 1)
	assert.Equal(t, tools.Ident("helpers.answer"), resp.ToolCalls()[0].Name)
	assert.JSONEq(t, `{"question":"What is the capital of Japan?"}`, string(resp.ToolCalls()[0].Payload))
	require.Len(t, resp.Content, 1)
	version, err := metaString(resp.Content[0].Meta, openAIFunctionCallVersionMetaKey)
	require.NoError(t, err)
	assert.Equal(t, openAIFunctionCallMetadataVersion2, version)
	agreement, err := metaString(resp.Content[0].Meta, openAIFunctionCallPayloadMetaKey)
	require.NoError(t, err)
	assert.JSONEq(t, `{"question":"What is the capital of Japan?"}`, agreement)
	replayed, err := encodeAssistantMessage(
		&resp.Content[0],
		map[string]string{"catalog.list": "catalog_list"},
		0,
	)
	require.NoError(t, err)
	require.Len(t, replayed, 1)
	require.NotNil(t, replayed[0].OfFunctionCall)
	const rawProviderArguments = `{"question":"What is the capital of Japan?","style":null}`
	if replayed[0].OfFunctionCall.Arguments != rawProviderArguments {
		t.Fatalf(
			"replayed provider arguments = %q, want exact %q",
			replayed[0].OfFunctionCall.Arguments,
			rawProviderArguments,
		)
	}
}

func TestClientCompleteRejectsMissingRequestedModelClassConfig(t *testing.T) {
	tests := []struct {
		name       string
		modelClass model.ModelClass
		wantErr    string
	}{
		{
			name:       "high reasoning missing",
			modelClass: model.ModelClassHighReasoning,
			wantErr:    "HighModel is not configured",
		},
		{
			name:       "small missing",
			modelClass: model.ModelClassSmall,
			wantErr:    "SmallModel is not configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &mockTransport{}
			client, err := New(Options{
				DefaultModel: "gpt-4o",
				transport:    transport,
			})
			require.NoError(t, err)

			_, err = client.Complete(context.Background(), &model.Request{
				ModelClass: tt.modelClass,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "Ping"}},
				}},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, transport.completeRequests)
		})
	}
}

func TestClientCompleteSupportsStructuredOutput(t *testing.T) {
	transport := &mockTransport{
		completeResponse: mustResponse(t, `{
			"status":"completed",
			"output":[
				{
					"id":"msg_1",
					"type":"message",
					"role":"assistant",
					"status":"completed",
					"content":[{"type":"output_text","text":"{\"answer\":\"ok\"}","annotations":[],"logprobs":[]}]
				}
			]
		}`),
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name: "draft_from_transcript",
			Schema: tools.RawJSON(`{
				"type":"object",
				"properties":{"answer":{"type":"string"}},
				"required":["answer"],
				"additionalProperties":false
			}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		modelRequest,
		func(*model.Response, *model.Completion) error { return nil },
	))
	resp, err := client.Complete(context.Background(), modelRequest)
	require.NoError(t, err)

	require.Len(t, transport.completeRequests, 1)
	request := transport.completeRequests[0]
	require.NotNil(t, request.Text.Format.OfJSONSchema)
	assert.Equal(t, "draft_from_transcript", request.Text.Format.OfJSONSchema.Name)
	schema, err := json.Marshal(request.Text.Format.OfJSONSchema.Schema)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"type":"object",
		"properties":{"answer":{"type":"string"}},
		"required":["answer"],
		"additionalProperties":false
	}`, string(schema))
	require.Len(t, resp.Content, 1)
	assert.Equal(t, "stop", resp.StopReason)
}

func TestClientCompleteUsageCompletenessAndValidationErrorUsage(t *testing.T) {
	t.Run("empty_usage_object_is_unreported", func(t *testing.T) {
		transport := &mockTransport{
			completeResponse: mustResponse(t, `{
				"status":"completed",
				"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],
				"usage":{}
			}`),
		}
		client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
		require.NoError(t, err)
		resp, err := client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
		})
		require.NoError(t, err)
		assert.False(t, resp.UsageReported)
		assert.False(t, resp.UsageIncomplete)
		assert.False(t, resp.HasObservedUsage())
	})

	t.Run("partial_usage_sets_usage_incomplete", func(t *testing.T) {
		transport := &mockTransport{
			completeResponse: mustResponse(t, `{
				"status":"completed",
				"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],
				"usage":{"input_tokens":19}
			}`),
		}
		client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
		require.NoError(t, err)
		resp, err := client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
		})
		require.NoError(t, err)
		assert.False(t, resp.UsageReported)
		assert.True(t, resp.UsageIncomplete)
		assert.True(t, resp.HasObservedUsage())
		assert.Equal(t, 19, resp.Usage.InputTokens)
	})

	t.Run("validation_failure_without_usage_leaves_error_usage_nil", func(t *testing.T) {
		transport := &mockTransport{
			completeResponse: mustResponse(t, `{
				"status":"completed",
				"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"not-json","annotations":[],"logprobs":[]}]}]
			}`),
		}
		client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
		require.NoError(t, err)
		req := &model.Request{
			Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
			StructuredOutput: &model.StructuredOutput{
				Name:   "answer",
				Schema: tools.RawJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`),
			},
		}
		require.NoError(t, model.SetCompletionValidator(req, func(*model.Response, *model.Completion) error { return nil }))
		_, err = client.Complete(context.Background(), req)
		var valErr *model.OutputValidationError
		require.ErrorAs(t, err, &valErr)
		assert.Nil(t, valErr.Usage())
	})
}

func TestOpenAIProviderErrorsPreserveRateLimitsAndCancellation(t *testing.T) {
	rateLimitErr := providerErrorFromResponseFailure(
		"stream",
		"rate_limit_exceeded",
		"slow down",
		nil,
	)
	require.ErrorIs(t, rateLimitErr, model.ErrRateLimited)
	providerErr, ok := model.AsProviderError(rateLimitErr)
	require.True(t, ok)
	assert.Equal(t, model.ProviderErrorKindRateLimited, providerErr.Kind())

	cancellationErr := wrapOpenAIError("complete", context.Canceled)
	require.ErrorIs(t, cancellationErr, context.Canceled)
	_, ok = model.AsProviderError(cancellationErr)
	assert.False(t, ok)
}

func TestPrepareRequestRejectsTemperatureWithThinking(t *testing.T) {
	client := &provider{
		defaultModel: "gpt-5.6",
	}

	for _, tc := range []struct {
		name     string
		thinking *model.ThinkingOptions
	}{
		{name: "low", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow}},
		{name: "default_with_summaries", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := client.prepareRequest(&model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
				}},
				Temperature: 0.4,
				Thinking:    tc.thinking,
			})

			require.Nil(t, prepared)
			require.ErrorContains(t, err, "temperature is not supported when reasoning is requested")
		})
	}
}

func TestPrepareRequestOmitsConfiguredTemperatureWithThinking(t *testing.T) {
	client := &provider{
		defaultModel: "gpt-5.6",
		temperature:  0.4,
	}

	for _, tc := range []struct {
		name     string
		thinking *model.ThinkingOptions
		wantTemp bool
	}{
		{name: "nil", thinking: nil, wantTemp: true},
		{name: "default_no_summaries", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault}, wantTemp: true},
		{name: "none", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone}, wantTemp: true},
		{name: "default_with_summaries", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true}, wantTemp: false},
		{name: "low", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow}, wantTemp: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := client.prepareRequest(&model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "answer"}},
				}},
				Thinking: tc.thinking,
			})

			require.NoError(t, err)
			encoded, err := json.Marshal(prepared.request)
			require.NoError(t, err)
			if tc.wantTemp {
				assert.Contains(t, string(encoded), `"temperature"`)
			} else {
				assert.NotContains(t, string(encoded), `"temperature"`)
			}
		})
	}
}

func TestClientCompleteRejectsRequestCacheOptions(t *testing.T) {
	transport := &mockTransport{}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		Cache: &model.CacheOptions{AfterSystem: true},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request caching is not supported")
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsCacheCheckpointParts(t *testing.T) {
	transport := &mockTransport{}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	_, err = client.Complete(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.TextPart{Text: "Ping"},
				model.CacheCheckpointPart{},
			},
		}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache checkpoints are not supported")
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsStructuredOutputWithTools(t *testing.T) {
	transport := &mockTransport{}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:   "draft_from_transcript",
			Schema: tools.RawJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		modelRequest,
		func(*model.Response, *model.Completion) error { return nil },
	))
	_, err = client.Complete(context.Background(), modelRequest)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "structured output cannot include tools")
	assert.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsInvalidToolDefinitions(t *testing.T) {
	tests := []struct {
		name    string
		tools   []*model.ToolDefinition
		wantErr string
	}{
		{
			name:    "nil tool definition",
			tools:   []*model.ToolDefinition{nil},
			wantErr: "model request tool 0 is nil",
		},
		{
			name: "missing tool name",
			tools: []*model.ToolDefinition{{
				Description: "Run an analysis.",
				Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object"}`)),
			}},
			wantErr: "model request contains a tool definition with an empty name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &mockTransport{}
			client, err := New(Options{
				DefaultModel: "gpt-4o",
				transport:    transport,
			})
			require.NoError(t, err)

			_, err = client.Complete(context.Background(), &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "Ping"}},
				}},
				Tools: tt.tools,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, transport.completeRequests)
		})
	}
}

func TestClientCompleteRejectsStructuredOutputWithoutNameBeforeProviderCall(t *testing.T) {
	transport := &mockTransport{}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    transport,
	})
	require.NoError(t, err)
	request := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Schema: tools.RawJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`),
		},
	}

	response, err := client.Complete(t.Context(), request)

	require.Nil(t, response)
	require.EqualError(t, err, "model request structured output name is required")
	require.Empty(t, transport.completeRequests)
}

func TestClientCompleteRejectsMissingToolCallIDWithUsage(t *testing.T) {
	transport := &mockTransport{completeResponse: mustResponse(t, `{
		"model":"gpt-4o",
		"status":"completed",
		"usage":{
			"input_tokens":7,
			"input_tokens_details":{"cached_tokens":0},
			"output_tokens":2,
			"output_tokens_details":{"reasoning_tokens":0},
			"total_tokens":9
		},
		"output":[{
			"id":"fc_1",
			"type":"function_call",
			"name":"lookup",
			"arguments":"{\"id\":\"a\"}",
			"status":"completed"
		}]
	}`)}
	client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
	require.NoError(t, err)

	response, err := client.Complete(t.Context(), openAIToolRequest())

	require.Nil(t, response)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "tool call missing call_id")
	require.Equal(t, &model.TokenUsage{
		Model:        "gpt-4o",
		InputTokens:  7,
		OutputTokens: 2,
		TotalTokens:  9,
	}, validationErr.Usage())
}

func TestClientStreamRejectsMissingToolCallIDWithUsage(t *testing.T) {
	transport := &mockTransport{stream: &mockStream{events: []responses.ResponseStreamEventUnion{
		mustStreamEvent(t, `{
			"type":"response.completed",
			"sequence_number":1,
			"response":{
				"model":"gpt-4o",
				"status":"completed",
				"usage":{
					"input_tokens":7,
					"input_tokens_details":{"cached_tokens":0},
					"output_tokens":2,
					"output_tokens_details":{"reasoning_tokens":0},
					"total_tokens":9
				},
				"output":[{
					"id":"fc_1",
					"type":"function_call",
					"name":"lookup",
					"arguments":"{\"id\":\"a\"}",
					"status":"completed"
				}]
			}
		}`),
	}}}
	client, err := New(Options{DefaultModel: "gpt-4o", transport: transport})
	require.NoError(t, err)
	stream, err := client.Stream(t.Context(), openAIToolRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	_, err = stream.Recv()

	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "tool call missing call_id")
	require.Equal(t, &model.TokenUsage{
		Model:        "gpt-4o",
		InputTokens:  7,
		OutputTokens: 2,
		TotalTokens:  9,
	}, validationErr.Usage())
}

func TestOpenAIStreamerEmitsTextToolCallsUsageAndStop(t *testing.T) {
	stream := &mockStream{
		events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{
				"type":"response.output_text.delta",
				"sequence_number":1,
				"item_id":"msg_1",
				"output_index":0,
				"content_index":0,
				"delta":"Hel",
				"logprobs":[]
			}`),
			mustStreamEvent(t, `{
				"type":"response.output_text.delta",
				"sequence_number":2,
				"item_id":"msg_1",
				"output_index":0,
				"content_index":0,
				"delta":"lo",
				"logprobs":[]
			}`),
			mustStreamEvent(t, `{
				"type":"response.output_item.added",
				"sequence_number":3,
				"output_index":1,
				"item":{
					"id":"fc_1",
					"type":"function_call",
					"call_id":"call_1",
					"name":"reports_summarize",
					"arguments":"",
					"status":"in_progress"
				}
			}`),
			mustStreamEvent(t, `{
				"type":"response.function_call_arguments.delta",
				"sequence_number":4,
				"item_id":"fc_1",
				"output_index":1,
				"delta":"{\"query\""
			}`),
			mustStreamEvent(t, `{
				"type":"response.function_call_arguments.delta",
				"sequence_number":5,
				"item_id":"fc_1",
				"output_index":1,
				"delta":":\"docs\"}"
			}`),
			mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":6,
				"response":{
					"model":"gpt-4o",
					"status":"completed",
					"usage":{
						"input_tokens":10,
						"input_tokens_details":{"cached_tokens":0},
						"output_tokens":5,
						"output_tokens_details":{"reasoning_tokens":0},
						"total_tokens":15
					},
					"output":[
						{
							"id":"msg_1",
							"type":"message",
							"role":"assistant",
							"status":"completed",
							"content":[{"type":"output_text","text":"Hello","annotations":[],"logprobs":[]}]
						},
						{
							"id":"fc_1",
							"type":"function_call",
							"call_id":"call_1",
							"name":"reports_summarize",
							"arguments":"{\"query\":\"docs\"}",
							"status":"completed"
						}
					]
				}
			}`),
		},
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "reports.summarize",
			Description: "Run an analysis.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)),
		}},
	}
	streamer, err := client.Stream(context.Background(), modelRequest)
	require.NoError(t, err)
	defer func() {
		_ = streamer.Close()
	}()

	var chunks []model.Chunk
	for {
		chunk, recvErr := streamer.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		chunks = append(chunks, chunk)
	}

	require.Len(t, chunks, 7)
	assert.Equal(t, "Hel", chunks[0].(model.TextChunk).Message.Parts[0].(model.TextPart).Text)
	assert.Equal(t, "lo", chunks[1].(model.TextChunk).Message.Parts[0].(model.TextPart).Text)
	assert.Equal(t, "call_1", chunks[2].(model.ToolCallDeltaChunk).Delta.ID)
	assert.Equal(t, tools.Ident("reports.summarize"), chunks[2].(model.ToolCallDeltaChunk).Delta.Name)
	assert.Equal(t, `{"query"`, chunks[2].(model.ToolCallDeltaChunk).Delta.Delta)
	assert.Equal(t, `:"docs"}`, chunks[3].(model.ToolCallDeltaChunk).Delta.Delta)
	call := chunks[4].(model.ToolCallChunk).ToolCall
	assert.Equal(t, "call_1", call.ID)
	assert.JSONEq(t, `{"query":"docs"}`, string(call.Payload))
	assert.Equal(t, 15, chunks[5].(model.UsageChunk).Usage.TotalTokens)
	assert.Equal(t, "tool_calls", chunks[6].(model.StopChunk).Reason)
	response := streamer.Response()
	require.NotNil(t, response)
	assert.Equal(t, 15, response.Usage.TotalTokens)
	assert.Equal(t, "gpt-4o", response.Usage.Model)
}

func TestOpenAIChunkProcessorDefersDeltasThatNeedCanonicalization(t *testing.T) {
	_, codec, err := encodeTools([]*model.ToolDefinition{{
		Name:        "helpers.answer",
		Description: "Answer a question.",
		Input: mustOpenAIToolInput(rawjson.Message(`{
			"type":"object",
			"properties":{
				"question":{"type":"string"},
				"style":{"type":"string"}
			},
			"additionalProperties":false,
			"required":["question"]
		}`)),
	}}, "gpt-5.6", false)
	require.NoError(t, err)
	var chunks []model.Chunk
	processor := &openAIChunkProcessor{
		emit: func(chunk model.Chunk) error {
			chunks = append(chunks, chunk)
			return nil
		},
		codec: codec,
		toolCalls: map[string]*streamToolBuffer{
			"fc_1": {
				itemID:       "fc_1",
				callID:       "call_1",
				name:         tools.Ident("helpers.answer"),
				providerName: "helpers_answer",
			},
		},
		streamedCallIDs: make(map[string]struct{}),
	}

	err = processor.handleToolCallArgumentsDelta(
		responses.ResponseFunctionCallArgumentsDeltaEvent{
			ItemID: "fc_1",
			Delta:  `{"question":"What?","style":null}`,
		},
	)

	require.NoError(t, err)
	require.Empty(t, chunks)
	require.Empty(t, processor.streamedCallIDs)
}

func TestOpenAIReasoningStreamSatisfiesModelValidator(t *testing.T) {
	stream := &mockStream{
		events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{
				"type":"response.reasoning_summary_text.delta",
				"sequence_number":1,
				"item_id":"rs_1",
				"output_index":0,
				"summary_index":0,
				"delta":"Need the sales data first."
			}`),
			mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":2,
				"response":{
					"model":"gpt-5",
					"status":"completed",
					"output":[
						{
							"id":"rs_1",
							"type":"reasoning",
							"status":"completed",
							"summary":[{"type":"summary_text","text":"Need the sales data first."}]
						},
						{
							"id":"msg_1",
							"type":"message",
							"role":"assistant",
							"status":"completed",
							"content":[{"type":"output_text","text":"I need the sales data.","annotations":[],"logprobs":[]}]
						}
					]
				}
			}`),
		},
	}
	client, err := New(Options{
		DefaultModel: "gpt-5",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)
	request := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Analyze sales"}},
		}},
	}
	validated, err := client.Stream(context.Background(), request)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, validated.Close())
	}()

	for {
		_, err = validated.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
	}

	require.NotNil(t, validated.Response())
}

func TestOpenAIStreamerHandlesIncompleteResponse(t *testing.T) {
	stream := &mockStream{
		events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{
				"type":"response.incomplete",
				"sequence_number":1,
				"response":{
					"model":"gpt-4o",
					"status":"incomplete",
					"incomplete_details":{"reason":"max_output_tokens"},
					"usage":{
						"input_tokens":10,
						"input_tokens_details":{"cached_tokens":0},
						"output_tokens":5,
						"output_tokens_details":{"reasoning_tokens":0},
						"total_tokens":15
					},
					"output":[
						{
							"id":"msg_1",
							"type":"message",
							"role":"assistant",
							"status":"completed",
							"content":[{"type":"output_text","text":"Hello","annotations":[],"logprobs":[]}]
						}
					]
				}
			}`),
		},
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
	}
	streamer, err := client.Stream(context.Background(), modelRequest)
	require.NoError(t, err)
	defer func() {
		_ = streamer.Close()
	}()

	var chunks []model.Chunk
	for {
		chunk, recvErr := streamer.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		chunks = append(chunks, chunk)
	}

	require.Len(t, chunks, 3)
	assert.Equal(t, "Hello", chunks[0].(model.TextChunk).Message.Parts[0].(model.TextPart).Text)
	assert.Equal(t, 15, chunks[1].(model.UsageChunk).Usage.TotalTokens)
	stop := chunks[2].(model.StopChunk)
	assert.Equal(t, "max_output_tokens", stop.Reason)
	assert.True(t, stop.OutputLimited)
	response := streamer.Response()
	require.NotNil(t, response)
	assert.True(t, response.OutputLimited)
}

func TestOpenAIStreamerStructuredOutput(t *testing.T) {
	stream := &mockStream{
		events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{
				"type":"response.output_text.delta",
				"sequence_number":1,
				"item_id":"msg_1",
				"output_index":0,
				"content_index":0,
				"delta":"{\"answer\":\"ok\"}",
				"logprobs":[]
			}`),
			mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":2,
				"response":{
					"model":"gpt-4o",
					"status":"completed",
					"output":[
						{
							"id":"msg_1",
							"type":"message",
							"role":"assistant",
							"status":"completed",
							"content":[{"type":"output_text","text":"{\"answer\":\"ok\"}","annotations":[],"logprobs":[]}]
						}
					]
				}
			}`),
		},
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)

	modelRequest := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:   "draft_from_transcript",
			Schema: tools.RawJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		modelRequest,
		func(*model.Response, *model.Completion) error { return nil },
	))
	streamer, err := client.Stream(context.Background(), modelRequest)
	require.NoError(t, err)
	defer func() {
		_ = streamer.Close()
	}()

	var chunks []model.Chunk
	for {
		chunk, recvErr := streamer.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		chunks = append(chunks, chunk)
	}

	require.Len(t, chunks, 2)
	completion := chunks[0].(model.CompletionChunk).Completion
	assert.Equal(t, "draft_from_transcript", completion.Name)
	assert.JSONEq(t, `{"answer":"ok"}`, string(completion.Payload))
	assert.Equal(t, "stop", chunks[1].(model.StopChunk).Reason)
	require.NotNil(t, streamer.Response())
	assert.False(t, streamer.Response().HasUsage())
	assert.False(t, streamer.Response().HasObservedUsage())
}

func TestOpenAIStreamerRejectsSchemaInvalidStructuredOutput(t *testing.T) {
	stream := &mockStream{
		events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":1,
				"response":{
					"model":"gpt-4o",
					"status":"completed",
					"output":[{
						"id":"msg_1",
						"type":"message",
						"role":"assistant",
						"status":"completed",
						"content":[{"type":"output_text","text":"{\"answer\":42}","annotations":[],"logprobs":[]}]
					}]
				}
			}`),
		},
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)
	streamer, err := client.Stream(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name: "answer",
			Schema: tools.RawJSON(
				`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`,
			),
		},
	})
	require.NoError(t, err)
	defer func() {
		require.NoError(t, streamer.Close())
	}()

	chunk, err := streamer.Recv()

	require.Nil(t, chunk)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "does not match its schema")
	require.Nil(t, streamer.Response())
}

func TestOpenAIStreamerRetainsFailedResponseUsage(t *testing.T) {
	stream := &mockStream{events: []responses.ResponseStreamEventUnion{mustStreamEvent(t, `{
		"type":"response.failed",
		"response":{
			"status":"failed",
			"model":"gpt-5.4",
			"output":[],
			"error":{"code":"server_error","message":"provider stopped"},
			"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}
		}
	}`)}}
	client, err := New(Options{
		DefaultModel: "gpt-5.4",
		transport:    &mockTransport{stream: stream},
	})
	require.NoError(t, err)
	streamer, err := client.Stream(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, streamer.Close()) }()

	chunk, err := streamer.Recv()

	assert.Nil(t, chunk)
	require.ErrorContains(t, err, "provider stopped")
	_, providerFailure := model.AsProviderError(err)
	assert.True(t, providerFailure)
	usage := model.UsageFromError(err)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.InputTokens)
	assert.Equal(t, 2, usage.OutputTokens)
	assert.Equal(t, 9, usage.TotalTokens)
	assert.False(t, model.UsageIncompleteFromError(err))
	assert.Nil(t, streamer.Response())
}

func TestOpenAIStreamerClosesProviderStreamOnce(t *testing.T) {
	cleanupErr := errors.New("openai cleanup failed")
	providerStream := &mockStream{
		closeErr:      cleanupErr,
		nonIdempotent: true,
	}
	client, err := New(Options{
		DefaultModel: "gpt-4o",
		transport:    &mockTransport{stream: providerStream},
	})
	require.NoError(t, err)
	streamer, err := client.Stream(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Ping"}},
		}},
	})
	require.NoError(t, err)

	_, recvErr := streamer.Recv()
	require.Error(t, recvErr)
	require.ErrorIs(t, streamer.Close(), cleanupErr)
	require.ErrorIs(t, streamer.Close(), cleanupErr)
	providerStream.mu.Lock()
	closeCalls := providerStream.closeCalls
	providerStream.mu.Unlock()
	require.Equal(t, 1, closeCalls)
}

type mockTransport struct {
	completeResponse *responses.Response
	completeErr      error
	stream           responseStream

	completeRequests []responses.ResponseNewParams
	streamRequests   []responses.ResponseNewParams
}

func (m *mockTransport) Complete(_ context.Context, request responses.ResponseNewParams) (*responses.Response, error) {
	m.completeRequests = append(m.completeRequests, request)
	return m.completeResponse, m.completeErr
}

func (m *mockTransport) Stream(_ context.Context, request responses.ResponseNewParams) responseStream {
	m.streamRequests = append(m.streamRequests, request)
	return m.stream
}

type mockStream struct {
	mu            sync.Mutex
	events        []responses.ResponseStreamEventUnion
	index         int
	err           error
	closeErr      error
	closeCalls    int
	nonIdempotent bool
}

func (m *mockStream) Next() bool {
	if m.index >= len(m.events) || m.err != nil {
		return false
	}
	m.index++
	return true
}

func (m *mockStream) Current() responses.ResponseStreamEventUnion {
	return m.events[m.index-1]
}

func (m *mockStream) Err() error {
	return m.err
}

func (m *mockStream) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	if m.nonIdempotent && m.closeCalls > 1 {
		return errors.New("openai stream closed more than once")
	}
	return m.closeErr
}

func mustResponse(t *testing.T, raw string) *responses.Response {
	t.Helper()
	var resp responses.Response
	require.NoError(t, json.Unmarshal([]byte(raw), &resp))
	return &resp
}

func mustCompletedResponse(t *testing.T) *responses.Response {
	t.Helper()
	return mustResponse(t, `{
		"status":"completed",
		"output":[{
			"id":"msg_1",
			"type":"message",
			"role":"assistant",
			"status":"completed",
			"content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]
		}]
	}`)
}

// openAIToolRequest builds the advertised lookup contract shared by tool-call
// output tests.
func openAIToolRequest() *model.Request {
	return &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "look up a"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "lookup",
			Description: "Look up a value.",
			Input:       mustOpenAIToolInput(rawjson.Message(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`)),
		}},
	}
}

func mustStreamEvent(t *testing.T, raw string) responses.ResponseStreamEventUnion {
	t.Helper()
	var event responses.ResponseStreamEventUnion
	require.NoError(t, json.Unmarshal([]byte(raw), &event))
	return event
}

func replayedToolLoopMessages(t *testing.T) []*model.Message {
	t.Helper()

	ctx := context.Background()
	store := newReplayTranscriptStore(t, ctx)
	appendReplayTranscriptDelta(t, ctx, store, []*model.Message{{
		Role:  model.ConversationRoleUser,
		Parts: []model.Part{model.TextPart{Text: "Summarize sales"}},
	}})
	appendReplayTranscriptDelta(t, ctx, store, []*model.Message{{
		Role: model.ConversationRoleAssistant,
		Parts: []model.Part{
			model.ThinkingPart{Text: "Need the sales data first.", Index: 0, Final: true},
			model.TextPart{Text: "Need the sales data first."},
			model.ToolUsePart{
				ID:    "call_1",
				Name:  "reports.summarize",
				Input: rawjson.Message(`{"query":"sales"}`),
			},
		},
		Meta: map[string]any{
			openAIReasoningItemsMetaKey: []string{
				`{"id":"rs_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Need the sales data first."}]}`,
			},
			openAIOutputItemMetaKey: `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Need the sales data first."}]}`,
		},
	}})
	appendReplayTranscriptDelta(t, ctx, store, []*model.Message{{
		Role: model.ConversationRoleUser,
		Parts: []model.Part{model.ToolResultPart{
			ToolUseID: "call_1",
			Content:   map[string]any{"status": "ok", "rows": 3},
		}},
	}})

	messages, err := transcript.BuildMessagesFromRunLog(ctx, store, "run-1")
	require.NoError(t, err)
	return messages
}

func appendReplayTranscriptDelta(t *testing.T, ctx context.Context, store storage.Store, messages []*model.Message) {
	t.Helper()

	payload, err := transcript.EncodeRunLogDelta(messages)
	require.NoError(t, err)

	_, err = store.AppendRunRecord(ctx, &runlog.Event{
		EventKey:  time.Now().UTC().Format(time.RFC3339Nano),
		RunID:     "run-1",
		Subject:   genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("agent-1")},
		SessionID: "session-1",
		TurnID:    "turn-1",
		Type:      transcript.RunLogMessagesAppended,
		Payload:   payload,
		Timestamp: time.Now().UTC().Truncate(time.Millisecond),
	})
	require.NoError(t, err)
}

// newReplayTranscriptStore creates the run used by transcript encoding tests.
func newReplayTranscriptStore(t *testing.T, ctx context.Context) *storageinmem.Store {
	t.Helper()
	store := storageinmem.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, err := store.CreateSession(ctx, "session-1", now)
	require.NoError(t, err)
	origin := genregistry.ExecutionInvocation{Invocation: genregistry.NewExecutionInvocationKindRoot(&genregistry.RootInvocation{RunID: "run-1"})}
	decision, err := store.BeginRunPreparationOperation(ctx, storage.RunPreparationBegin{
		Operation: storage.PreparationOperation{Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("agent-1")}, RunID: "run-1", SessionID: "session-1", CommandID: "run-1"},
		Origin:    origin,
	})
	require.NoError(t, err)
	_, proceed := decision.State.AsProceed()
	require.True(t, proceed)
	_, err = store.BeginRunSeed(ctx, storage.SeedDeclaration{
		Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("agent-1")}, RunID: "run-1", SessionID: "session-1", CommandID: "run-1", AttemptID: "run-1", Kind: storage.SeedLiteral,
	})
	require.NoError(t, err)
	prepared := []byte(`{}`)
	end, err := store.AppendRunSeed(ctx, storage.SeedAppend{
		RunID: "run-1", AttemptID: "run-1",
		Record: storage.SeedRecord{Key: "prepared", PreviousID: storage.EmptySeedEndID, Prepared: prepared},
	})
	require.NoError(t, err)
	require.NoError(t, store.PublishRunSeed(ctx, storage.SeedPublication{
		RunID: "run-1", AttemptID: "run-1", SeedEndID: storage.EmptySeedEndID,
		EndID: end, PreparedBytes: int64(len(prepared)),
	}))
	started := replayLifecycleRecord(t, hooks.NewRunStartedEvent("run-1", genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("agent-1")}, "session-1", "", "", nil), "run-started", now)
	_, err = store.StartRootRun(ctx, storage.RootRunStart{RequestDigest: [32]byte{1},
		Run:     session.RunStart{Subject: genrunidentity.RunSubject{Executor: genrunidentity.NewRunExecutorAgent("agent-1")}, RunID: "run-1", SessionID: "session-1", StartedAt: now, SeedEndID: storage.EmptySeedEndID},
		Started: started,
	})
	require.NoError(t, err)
	return store
}

// replayLifecycleRecord encodes a typed lifecycle event for transcript replay
// tests that set up the integrated store directly.
func replayLifecycleRecord(t *testing.T, event hooks.Event, key string, at time.Time) *runlog.Event {
	t.Helper()
	input, err := hooks.EncodeToRecordInput(event, hooks.EncodeOptions{EventKey: key, TimestampMS: at.UnixMilli()})
	require.NoError(t, err)
	return &runlog.Event{
		EventKey:  input.EventKey,
		RunID:     input.RunID,
		Subject:   input.Subject,
		SessionID: input.SessionID,
		TurnID:    input.TurnID,
		Type:      input.Type,
		Payload:   input.Payload,
		Timestamp: time.UnixMilli(input.TimestampMS).UTC(),
	}
}
