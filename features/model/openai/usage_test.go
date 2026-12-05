package openai

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/openai/openai-go/v3/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
)

// TestOpenAIUsageDisjointCountsAndReasoning exercises live Bedrock/OpenAI
// Responses usage shapes (uncached, explicit cache write, explicit cache read,
// reasoning-only max_output_tokens) through model.Client in unary and streaming
// paths, verifying disjoint counts, ReasoningTokens, and client-derived totals.
func TestOpenAIUsageDisjointCountsAndReasoning(t *testing.T) {
	tests := []struct {
		name          string
		usageJSON     string
		providerTotal int
		want          model.TokenUsage
	}{
		{
			name: "uncached with reasoning ignores provider total",
			// Uncached report with reasoning tokens and a bogus provider total_tokens to prove client derivation.
			usageJSON:     `{"input_tokens":5711,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":45,"output_tokens_details":{"reasoning_tokens":40},"total_tokens":1}`,
			providerTotal: 1,
			want: model.TokenUsage{
				Model:            "us.amazon.ergo-1.0",
				ModelClass:       model.ModelClassDefault,
				InputTokens:      5711,
				OutputTokens:     45,
				TotalTokens:      5756,
				CacheReadTokens:  0,
				CacheWriteTokens: 0,
				ReasoningTokens:  40,
			},
		},
		{
			name: "explicit cache write subtracts from input",
			// 5711 total input = 42 standard + 5669 cache_write.
			usageJSON:     `{"input_tokens":5711,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":5669},"output_tokens":78,"output_tokens_details":{"reasoning_tokens":73},"total_tokens":99999}`,
			providerTotal: 99999,
			want: model.TokenUsage{
				Model:            "us.amazon.ergo-1.0",
				ModelClass:       model.ModelClassDefault,
				InputTokens:      42,
				OutputTokens:     78,
				TotalTokens:      5789,
				CacheReadTokens:  0,
				CacheWriteTokens: 5669,
				ReasoningTokens:  73,
			},
		},
		{
			name: "explicit cache read subtracts from input",
			// 5711 total input = 42 standard + 5669 cached.
			usageJSON:     `{"input_tokens":5711,"input_tokens_details":{"cached_tokens":5669,"cache_write_tokens":0},"output_tokens":68,"output_tokens_details":{"reasoning_tokens":63}}`,
			providerTotal: 5779,
			want: model.TokenUsage{
				Model:            "us.amazon.ergo-1.0",
				ModelClass:       model.ModelClassDefault,
				InputTokens:      42,
				OutputTokens:     68,
				TotalTokens:      5779,
				CacheReadTokens:  5669,
				CacheWriteTokens: 0,
				ReasoningTokens:  63,
			},
		},
		{
			name:          "mixed cache read and cache write subtract from input",
			usageJSON:     `{"input_tokens":100,"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":11},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":105}`,
			providerTotal: 105,
			want: model.TokenUsage{
				Model:            "us.amazon.ergo-1.0",
				ModelClass:       model.ModelClassDefault,
				InputTokens:      82,
				OutputTokens:     5,
				TotalTokens:      105,
				CacheReadTokens:  7,
				CacheWriteTokens: 11,
				ReasoningTokens:  3,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/provider total", func(t *testing.T) {
			response := mustResponse(t, `{"usage":`+tc.usageJSON+`}`)
			got, err := translateUsage(response.Usage, tc.want.Model, tc.want.ModelClass)
			require.NoError(t, err)
			assert.Equal(t, tc.providerTotal, got.TotalTokens)
		})
		t.Run(tc.name+"/unary", func(t *testing.T) {
			raw := `{"id":"resp_1","model":"us.amazon.ergo-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],"usage":` + tc.usageJSON + `}`
			client, err := New(Options{
				DefaultModel: "us.amazon.ergo-1.0",
				transport:    &mockTransport{completeResponse: mustResponse(t, raw)},
			})
			require.NoError(t, err)

			resp, err := client.Complete(context.Background(), &model.Request{
				Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.Usage)
			assert.True(t, resp.UsageReported)
			assert.False(t, resp.UsageIncomplete)
		})

		t.Run(tc.name+"/stream", func(t *testing.T) {
			ev := mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":1,
				"response":{
					"id":"resp_1",
					"model":"us.amazon.ergo-1.0",
					"status":"completed",
					"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],
					"usage":`+tc.usageJSON+`
				}
			}`)
			client, err := New(Options{
				DefaultModel: "us.amazon.ergo-1.0",
				transport:    &mockTransport{stream: &mockStream{events: []responses.ResponseStreamEventUnion{ev}}},
			})
			require.NoError(t, err)

			stream, err := client.Stream(context.Background(), &model.Request{
				Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			var usageChunk *model.TokenUsage
			for {
				chunk, rerr := stream.Recv()
				if errors.Is(rerr, io.EOF) {
					break
				}
				require.NoError(t, rerr)
				if uc, ok := chunk.(model.UsageChunk); ok {
					copied := uc.Usage
					usageChunk = &copied
				}
			}
			require.NotNil(t, usageChunk)
			assert.Equal(t, tc.want, *usageChunk)
			require.NotNil(t, stream.Response())
			assert.Equal(t, tc.want, stream.Response().Usage)
		})
	}
}

// TestOpenAIUsageRejectsInvalidSubtractionAndReasoningBounds verifies that a
// provider report whose cached/cache-write tokens exceed input_tokens (or whose
// reasoning_tokens exceed output_tokens) fails with OutputValidationUsage
// rather than clamping to zero.
func TestOpenAIUsageRejectsInvalidSubtractionAndReasoningBounds(t *testing.T) {
	tests := []struct {
		name      string
		usageJSON string
	}{
		{
			name:      "cached exceeds input",
			usageJSON: `{"input_tokens":100,"input_tokens_details":{"cached_tokens":101,"cache_write_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":105}`,
		},
		{
			name:      "cached plus cache_write exceeds input",
			usageJSON: `{"input_tokens":100,"input_tokens_details":{"cached_tokens":60,"cache_write_tokens":41},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":105}`,
		},
		{
			name:      "reasoning exceeds output",
			usageJSON: `{"input_tokens":100,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":6},"total_tokens":105}`,
		},
		{
			name:      "negative input tokens",
			usageJSON: `{"input_tokens":-1}`,
		},
		{
			name:      "negative cache write tokens",
			usageJSON: `{"input_tokens":100,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":-1},"output_tokens":5}`,
		},
		{
			name:      "negative reasoning tokens",
			usageJSON: `{"input_tokens":100,"output_tokens":5,"output_tokens_details":{"reasoning_tokens":-1}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/unary", func(t *testing.T) {
			raw := `{"id":"resp_1","model":"gpt-5.4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],"usage":` + tc.usageJSON + `}`
			client, err := New(Options{
				DefaultModel: "gpt-5.4",
				transport:    &mockTransport{completeResponse: mustResponse(t, raw)},
			})
			require.NoError(t, err)

			_, err = client.Complete(context.Background(), &model.Request{
				Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
			})
			var validationErr *model.OutputValidationError
			require.ErrorAs(t, err, &validationErr)
			assert.Equal(t, model.OutputValidationUsage, validationErr.Kind())
		})

		t.Run(tc.name+"/stream", func(t *testing.T) {
			ev := mustStreamEvent(t, `{
				"type":"response.completed",
				"sequence_number":1,
				"response":{
					"id":"resp_1",
					"model":"gpt-5.4",
					"status":"completed",
					"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],
					"usage":`+tc.usageJSON+`
				}
			}`)
			client, err := New(Options{
				DefaultModel: "gpt-5.4",
				transport:    &mockTransport{stream: &mockStream{events: []responses.ResponseStreamEventUnion{ev}}},
			})
			require.NoError(t, err)

			stream, err := client.Stream(context.Background(), &model.Request{
				Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			var recvErr error
			for recvErr == nil {
				_, recvErr = stream.Recv()
			}
			var validationErr *model.OutputValidationError
			require.ErrorAs(t, recvErr, &validationErr)
			assert.Equal(t, model.OutputValidationUsage, validationErr.Kind())
		})
	}
}

// TestOpenAISearchSumsDisjointCountsAndReasoning verifies that multi-round
// client tool_search accumulates disjoint input/cache/output/reasoning counts
// across rounds and leaves TotalTokens derived by model.Client.
func TestOpenAISearchSumsDisjointCountsAndReasoning(t *testing.T) {
	round1 := mustResponse(t, `{
		"id":"resp_1",
		"model":"gpt-5.4",
		"status":"completed",
		"output":[`+searchCallJSON+`],
		"usage":{
			"input_tokens":1000,
			"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":100},
			"output_tokens":50,
			"output_tokens_details":{"reasoning_tokens":35},
			"total_tokens":1050
		}
	}`)
	round2 := mustResponse(t, `{
		"id":"resp_2",
		"model":"gpt-5.4",
		"status":"completed",
		"output":[`+searchTextJSON+`],
		"usage":{
			"input_tokens":1200,
			"input_tokens_details":{"cached_tokens":900,"cache_write_tokens":0},
			"output_tokens":80,
			"output_tokens_details":{"reasoning_tokens":45},
			"total_tokens":1280
		}
	}`)
	want := model.TokenUsage{
		Model:            "gpt-5.4",
		ModelClass:       model.ModelClassDefault,
		InputTokens:      300 + 300,
		CacheReadTokens:  600 + 900,
		CacheWriteTokens: 100,
		OutputTokens:     50 + 80,
		ReasoningTokens:  35 + 45,
		TotalTokens:      600 + 1500 + 100 + 130,
	}

	t.Run("unary", func(t *testing.T) {
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchTransport{responses: []*responses.Response{round1, round2}},
		})
		require.NoError(t, err)

		req := searchRequest()
		req.MaxTokens = 500
		resp, err := client.Complete(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, want, resp.Usage)
	})

	t.Run("stream", func(t *testing.T) {
		stream1 := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","sequence_number":1,"response":`+round1.RawJSON()+`}`),
		}}
		stream2 := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","sequence_number":1,"response":`+round2.RawJSON()+`}`),
		}}
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchStreamTransport{streams: []responseStream{stream1, stream2}},
		})
		require.NoError(t, err)

		req := searchRequest()
		req.MaxTokens = 500
		stream, err := client.Stream(context.Background(), req)
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		var usageChunk *model.TokenUsage
		for {
			chunk, rerr := stream.Recv()
			if errors.Is(rerr, io.EOF) {
				break
			}
			require.NoError(t, rerr)
			if uc, ok := chunk.(model.UsageChunk); ok {
				copied := uc.Usage
				usageChunk = &copied
			}
		}
		require.NotNil(t, usageChunk)
		assert.Equal(t, want, *usageChunk)
		require.NotNil(t, stream.Response())
		assert.Equal(t, want, stream.Response().Usage)
	})
}

func TestOpenAISearchPreservesMeasuredTotalWithoutBreakdown(t *testing.T) {
	first := mustResponse(t, `{"id":"resp_1","model":"gpt-5.4","status":"completed","output":[`+searchCallJSON+`],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":6},"output_tokens":5,"total_tokens":15}}`)
	second := mustResponse(t, `{"id":"resp_2","model":"gpt-5.4","status":"completed","output":[`+searchTextJSON+`],"usage":{"total_tokens":17}}`)

	t.Run("unary", func(t *testing.T) {
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchTransport{responses: []*responses.Response{first, second}},
		})
		require.NoError(t, err)
		req := searchRequest()
		req.MaxTokens = 500
		response, err := client.Complete(t.Context(), req)
		require.NoError(t, err)
		assert.True(t, response.UsageIncomplete)
		assert.Equal(t, 15+17, response.Usage.TotalTokens)
		assert.Equal(t, 17, response.Usage.UnclassifiedTokens)
	})

	t.Run("stream", func(t *testing.T) {
		firstStream := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","response":`+first.RawJSON()+`}`),
		}}
		secondStream := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","response":`+second.RawJSON()+`}`),
		}}
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchStreamTransport{streams: []responseStream{firstStream, secondStream}},
		})
		require.NoError(t, err)
		req := searchRequest()
		req.MaxTokens = 500
		stream, err := client.Stream(t.Context(), req)
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()
		for {
			_, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
		}
		response := stream.Response()
		require.NotNil(t, response)
		assert.True(t, response.UsageIncomplete)
		assert.Equal(t, 15+17, response.Usage.TotalTokens)
		assert.Equal(t, 17, response.Usage.UnclassifiedTokens)
	})
}

// TestOpenAIUsagePreservesTotalOnlyPayload verifies that a measured total survives without
// crediting any input or output breakdown.
func TestOpenAIUsagePreservesTotalOnlyPayload(t *testing.T) {
	raw := `{"id":"resp_1","model":"gpt-5.4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[],"logprobs":[]}]}],"usage":{"total_tokens":50}}`

	t.Run("unary", func(t *testing.T) {
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &mockTransport{completeResponse: mustResponse(t, raw)},
		})
		require.NoError(t, err)

		resp, err := client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
		})
		require.NoError(t, err)
		assert.False(t, resp.UsageReported)
		assert.True(t, resp.UsageIncomplete)
		assert.True(t, resp.HasObservedUsage())
		assert.Equal(t, 50, resp.Usage.TotalTokens)
		assert.Equal(t, 50, resp.Usage.UnclassifiedTokens)
		assert.Zero(t, resp.Usage.InputTokens)
		assert.Zero(t, resp.Usage.OutputTokens)
	})

	t.Run("stream", func(t *testing.T) {
		ev := mustStreamEvent(t, `{"type":"response.completed","sequence_number":1,"response":`+raw+`}`)
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &mockTransport{stream: &mockStream{events: []responses.ResponseStreamEventUnion{ev}}},
		})
		require.NoError(t, err)

		stream, err := client.Stream(context.Background(), &model.Request{
			Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		var usageChunks int
		for {
			chunk, rerr := stream.Recv()
			if errors.Is(rerr, io.EOF) {
				break
			}
			require.NoError(t, rerr)
			if usage, ok := chunk.(model.UsageChunk); ok {
				usageChunks++
				assert.Equal(t, 50, usage.Usage.TotalTokens)
			}
		}
		assert.Equal(t, 1, usageChunks)
		require.NotNil(t, stream.Response())
		assert.False(t, stream.Response().UsageReported)
		assert.True(t, stream.Response().UsageIncomplete)
		assert.True(t, stream.Response().HasObservedUsage())
		assert.Equal(t, 50, stream.Response().Usage.TotalTokens)
		assert.Equal(t, 50, stream.Response().Usage.UnclassifiedTokens)
		assert.Zero(t, stream.Response().Usage.InputTokens)
		assert.Zero(t, stream.Response().Usage.OutputTokens)
	})
}

// TestOpenAISearchInvalidLaterRoundRetainsEarlierUsage verifies that an
// invalid usage report on a continuation round rejects with OutputValidationUsage
// while retaining earlier completed rounds' valid disjoint usage as incomplete.
func TestOpenAISearchInvalidLaterRoundRetainsEarlierUsage(t *testing.T) {
	round1 := mustResponse(t, `{
		"id":"resp_1",
		"model":"gpt-5.4",
		"status":"completed",
		"output":[`+searchCallJSON+`],
		"usage":{
			"input_tokens":1000,
			"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":100},
			"output_tokens":50,
			"output_tokens_details":{"reasoning_tokens":35},
			"total_tokens":1
		}
	}`)
	round2Invalid := mustResponse(t, `{
		"id":"resp_2",
		"model":"gpt-5.4",
		"status":"completed",
		"output":[`+searchTextJSON+`],
		"usage":{
			"input_tokens":100,
			"input_tokens_details":{"cached_tokens":101,"cache_write_tokens":0},
			"output_tokens":10
		}
	}`)
	wantRetained := model.TokenUsage{
		Model:            "gpt-5.4",
		ModelClass:       model.ModelClassDefault,
		InputTokens:      300,
		CacheReadTokens:  600,
		CacheWriteTokens: 100,
		OutputTokens:     50,
		ReasoningTokens:  35,
		TotalTokens:      1050,
	}

	t.Run("unary", func(t *testing.T) {
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchTransport{responses: []*responses.Response{round1, round2Invalid}},
		})
		require.NoError(t, err)

		req := searchRequest()
		req.ModelClass = model.ModelClassDefault
		req.MaxTokens = 500
		_, err = client.Complete(context.Background(), req)
		var validationErr *model.OutputValidationError
		require.ErrorAs(t, err, &validationErr)
		assert.Equal(t, model.OutputValidationUsage, validationErr.Kind())
		retained := model.UsageFromError(err)
		require.NotNil(t, retained)
		assert.Equal(t, wantRetained, *retained)
		assert.True(t, model.UsageIncompleteFromError(err))
	})

	t.Run("stream", func(t *testing.T) {
		stream1 := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","sequence_number":1,"response":`+round1.RawJSON()+`}`),
		}}
		stream2 := &mockStream{events: []responses.ResponseStreamEventUnion{
			mustStreamEvent(t, `{"type":"response.completed","sequence_number":1,"response":`+round2Invalid.RawJSON()+`}`),
		}}
		client, err := New(Options{
			DefaultModel: "gpt-5.4",
			transport:    &searchStreamTransport{streams: []responseStream{stream1, stream2}},
		})
		require.NoError(t, err)

		req := searchRequest()
		req.ModelClass = model.ModelClassDefault
		req.MaxTokens = 500
		stream, err := client.Stream(context.Background(), req)
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		var recvErr error
		for recvErr == nil {
			_, recvErr = stream.Recv()
		}
		var validationErr *model.OutputValidationError
		require.ErrorAs(t, recvErr, &validationErr)
		assert.Equal(t, model.OutputValidationUsage, validationErr.Kind())
		retained := model.UsageFromError(recvErr)
		require.NotNil(t, retained)
		assert.Equal(t, wantRetained, *retained)
		assert.True(t, model.UsageIncompleteFromError(recvErr))
	})
}
