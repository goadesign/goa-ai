package vertex

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/runtime/agent/model"
)

// TestVertexUsageDisjointCountsAndReasoning exercises live Gemini 3 usage
// shapes (explicit cache read, built-in tool-use prompt tokens, and reasoning
// tokens) through model.Client in both unary and streaming paths, asserting
// disjoint counts, ReasoningTokens, and client-derived totals.
func TestVertexUsageDisjointCountsAndReasoning(t *testing.T) {
	tests := []struct {
		name       string
		md         *genai.GenerateContentResponseUsageMetadata
		want       model.TokenUsage
		incomplete bool
	}{
		{
			name: "cached content subtracted from prompt and thoughts reported as reasoning",
			// Live gemini-3-flash-preview explicit cache capture (with bogus TotalTokenCount to prove derivation).
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        7364,
				CachedContentTokenCount: 7347,
				CandidatesTokenCount:    10,
				ThoughtsTokenCount:      323,
				TotalTokenCount:         1,
			},
			want: model.TokenUsage{
				Model:           "gemini-3-flash-preview",
				ModelClass:      model.ModelClassDefault,
				InputTokens:     17,
				CacheReadTokens: 7347,
				OutputTokens:    333,
				ReasoningTokens: 323,
				TotalTokens:     7697,
			},
		},
		{
			name: "tool use prompt tokens added to standard input",
			// Live gemini-3-flash-preview code execution capture: 25 prompt + 93 toolUsePrompt = 118 input; 212 + 531 = 743 output.
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        25,
				ToolUsePromptTokenCount: 93,
				CandidatesTokenCount:    212,
				ThoughtsTokenCount:      531,
				TotalTokenCount:         99999,
			},
			want: model.TokenUsage{
				Model:           "gemini-3-flash-preview",
				ModelClass:      model.ModelClassDefault,
				InputTokens:     118,
				OutputTokens:    743,
				ReasoningTokens: 531,
				TotalTokens:     861,
			},
		},
		{
			name: "cached prompt combined with tool use prompt tokens",
			// Live gemini-3.1-pro-preview explicit cache + code execution tool prompt.
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        7364,
				CachedContentTokenCount: 7347,
				ToolUsePromptTokenCount: 102,
				CandidatesTokenCount:    109,
				ThoughtsTokenCount:      486,
				TotalTokenCount:         0,
			},
			want: model.TokenUsage{
				Model:           "gemini-3-flash-preview",
				ModelClass:      model.ModelClassDefault,
				InputTokens:     119,
				CacheReadTokens: 7347,
				OutputTokens:    595,
				ReasoningTokens: 486,
				TotalTokens:     8061,
			},
		},
		{
			name: "measured total with missing output usage",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        100,
				CachedContentTokenCount: 70,
				TotalTokenCount:         105,
			},
			want: model.TokenUsage{
				Model:              "gemini-3-flash-preview",
				ModelClass:         model.ModelClassDefault,
				InputTokens:        30,
				CacheReadTokens:    70,
				UnclassifiedTokens: 5,
				TotalTokens:        105,
			},
			incomplete: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/unary", func(t *testing.T) {
			resp := textResp("ok")
			resp.UsageMetadata = tc.md
			client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			req := vertexTextRequest()
			req.ModelClass = model.ModelClassDefault
			out, err := client.Complete(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, out.Usage)
			assert.Equal(t, !tc.incomplete, out.UsageReported)
			assert.Equal(t, tc.incomplete, out.UsageIncomplete)
		})

		t.Run(tc.name+"/stream", func(t *testing.T) {
			stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
				{
					Candidates:    []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}}},
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{TrafficType: genai.TrafficTypeOnDemand},
				},
				{
					Candidates:    []*genai.Candidate{{FinishReason: genai.FinishReasonStop}},
					UsageMetadata: tc.md,
				},
			}}
			client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			req := vertexTextRequest()
			req.ModelClass = model.ModelClassDefault
			stream, err := client.Stream(context.Background(), req)
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			chunks := drain(t, stream)
			var usageChunk *model.TokenUsage
			for _, ch := range chunks {
				if uc, ok := ch.(model.UsageChunk); ok {
					copied := uc.Usage
					usageChunk = &copied
				}
			}
			require.NotNil(t, usageChunk)
			assert.Equal(t, tc.want, *usageChunk)
			require.NotNil(t, stream.Response())
			assert.Equal(t, tc.want, stream.Response().Usage)
			assert.Equal(t, tc.incomplete, stream.Response().UsageIncomplete)
		})
	}
}

// TestVertexUsageRejectsCachedExceedingPromptAndNegativeCounts verifies that
// invalid Gemini usage metadata fails with OutputValidationUsage instead of
// clamping negative counts to zero.
func TestVertexUsageRejectsCachedExceedingPromptAndNegativeCounts(t *testing.T) {
	tests := []struct {
		name string
		md   *genai.GenerateContentResponseUsageMetadata
	}{
		{
			name: "cached exceeds prompt",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        100,
				CachedContentTokenCount: 101,
				CandidatesTokenCount:    5,
			},
		},
		{
			name: "negative thoughts count",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 5,
				ThoughtsTokenCount:   -1,
			},
		},
		{
			name: "negative tool use prompt count",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        10,
				ToolUsePromptTokenCount: -2,
				CandidatesTokenCount:    5,
			},
		},
		{
			name: "lone negative prompt count",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: -1,
			},
		},
		{
			name: "negative cached content count",
			md: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        10,
				CachedContentTokenCount: -1,
				CandidatesTokenCount:    5,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/unary", func(t *testing.T) {
			resp := textResp("ok")
			resp.UsageMetadata = tc.md
			client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			_, err = client.Complete(context.Background(), vertexTextRequest())
			requireVertexOutputValidationKind(t, err, model.OutputValidationUsage)
		})

		t.Run(tc.name+"/stream", func(t *testing.T) {
			stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
				{
					Candidates: []*genai.Candidate{{
						Content:      &genai.Content{Parts: []*genai.Part{{Text: "ok"}}},
						FinishReason: genai.FinishReasonStop,
					}},
					UsageMetadata: tc.md,
				},
			}}
			client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			stream, err := client.Stream(context.Background(), vertexTextRequest())
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			err = drainToError(t, stream)
			requireVertexOutputValidationKind(t, err, model.OutputValidationUsage)
		})
	}
}

// TestVertexUsagePreservesTotalOnlyMetadata verifies that a measured total survives without
// crediting any input or output breakdown.
func TestVertexUsagePreservesTotalOnlyMetadata(t *testing.T) {
	md := &genai.GenerateContentResponseUsageMetadata{TotalTokenCount: 50}

	t.Run("unary", func(t *testing.T) {
		resp := textResp("ok")
		resp.UsageMetadata = md
		client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)

		out, err := client.Complete(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		assert.False(t, out.UsageReported)
		assert.True(t, out.UsageIncomplete)
		assert.True(t, out.HasObservedUsage())
		assert.Equal(t, 50, out.Usage.TotalTokens)
		assert.Zero(t, out.Usage.InputTokens)
		assert.Zero(t, out.Usage.OutputTokens)
	})

	t.Run("stream", func(t *testing.T) {
		stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{{
			Candidates: []*genai.Candidate{{
				Content:      &genai.Content{Parts: []*genai.Part{{Text: "ok"}}},
				FinishReason: genai.FinishReasonStop,
			}},
			UsageMetadata: md,
		}}}
		client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)

		stream, err := client.Stream(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		var usageChunks int
		for _, ch := range drain(t, stream) {
			if usage, ok := ch.(model.UsageChunk); ok {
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
		assert.Zero(t, stream.Response().Usage.InputTokens)
		assert.Zero(t, stream.Response().Usage.OutputTokens)
	})
}

// TestVertexStreamPreservesProviderLoadAcrossUsageFrames checks that the raw
// counter uses the input and output snapshots together when total is absent.
func TestVertexStreamPreservesProviderLoadAcrossUsageFrames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported int32
		want     int
	}{
		{name: "omitted total uses inclusive prompt and output", want: 119},
		{name: "reported total survives a later partial frame", reported: 137, want: 137},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
				{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}}},
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount:        100,
						CachedContentTokenCount: 90,
						ToolUsePromptTokenCount: 7,
						TotalTokenCount:         tc.reported,
					},
				},
				{
					Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop}},
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						CandidatesTokenCount: 14,
						ThoughtsTokenCount:   5,
					},
				},
			}}
			provider, err := NewProvider(stub, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)
			stream, err := provider.Stream(t.Context(), vertexTextRequest())
			require.NoError(t, err)
			defer func() { assert.NoError(t, stream.Close()) }()

			var raw *model.TokenUsage
			for {
				chunk, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				if usage, ok := chunk.(model.UsageChunk); ok {
					raw = &usage.Usage
				}
			}
			require.NotNil(t, raw)
			assert.Equal(t, tc.want, raw.TotalTokens)
			assert.Equal(t, 17, raw.InputTokens)
			assert.Equal(t, 90, raw.CacheReadTokens)
			assert.Equal(t, 19, raw.OutputTokens)
			assert.Equal(t, 5, raw.ReasoningTokens)
			assert.Equal(t, *raw, stream.Response().Usage)
		})
	}
}

// TestVertexStreamInvalidLaterUsageRetainsObservedSnapshot verifies that a
// malformed final usage frame retains the last valid counts as incomplete.
func TestVertexStreamClassifiesPreviouslyUnclassifiedUsage(t *testing.T) {
	client, err := New(&stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Parts: []*genai.Part{{Text: "ok"}},
			}}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        100,
				CachedContentTokenCount: 70,
				TotalTokenCount:         105,
			},
		},
		{
			Candidates:    []*genai.Candidate{{FinishReason: genai.FinishReasonStop}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{CandidatesTokenCount: 5},
		},
	}}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	stream, err := client.Stream(t.Context(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	drain(t, stream)

	response := stream.Response()
	require.NotNil(t, response)
	assert.True(t, response.UsageReported)
	assert.Equal(t, 105, response.Usage.TotalTokens)
	assert.Equal(t, 5, response.Usage.OutputTokens)
	assert.Zero(t, response.Usage.UnclassifiedTokens)
}

func TestVertexStreamInvalidLaterUsageRetainsObservedSnapshot(t *testing.T) {
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{
			Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        100,
				CachedContentTokenCount: 70,
				CandidatesTokenCount:    5,
				TotalTokenCount:         105,
			},
		},
		{
			Candidates:    []*genai.Candidate{{FinishReason: genai.FinishReasonStop}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{ThoughtsTokenCount: -1},
		},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	stream, err := client.Stream(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	err = drainToError(t, stream)
	requireVertexOutputValidationKind(t, err, model.OutputValidationUsage)
	usage := model.UsageFromError(err)
	require.NotNil(t, usage)
	assert.Equal(t, model.TokenUsage{
		Model:           "gemini-3-flash-preview",
		InputTokens:     30,
		CacheReadTokens: 70,
		OutputTokens:    5,
		TotalTokens:     105,
	}, *usage)
	assert.True(t, model.UsageIncompleteFromError(err))
}
