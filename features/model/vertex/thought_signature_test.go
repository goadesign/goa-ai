package vertex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/internal/modelmetadata"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/transcript"
)

// These tests reduce live Gemini 3 unary and streaming captures (text,
// structured output, single/parallel tool calls, IncludeThoughts true/false,
// and grounding) to synthetic fixtures and verify canonical decoding, durable
// run-log/gateway metadata round-trips, tampering rejection, and wire-faithful
// next-call replay through model.Client.

// durableRoundTripMessage exercises both durable run-log JSON persistence and
// the gateway metadata codec on one message before next-call replay.
func durableRoundTripMessage(t *testing.T, msg model.Message) model.Message {
	t.Helper()
	delta, err := transcript.EncodeRunLogDelta([]*model.Message{&msg})
	require.NoError(t, err)
	decoded, err := transcript.DecodeRunLogDelta(delta)
	require.NoError(t, err)
	require.Len(t, decoded, 1)

	metaJSON, err := model.MarshalMetadata(decoded[0].Meta)
	require.NoError(t, err)
	meta, err := model.UnmarshalMetadata(metaJSON)
	require.NoError(t, err)
	decoded[0].Meta = meta

	cloned, err := model.CloneMessages(decoded)
	require.NoError(t, err)
	return *cloned[0]
}

// replayNextTurn sends msg as the prior assistant turn in a real next call
// through model.Client (both Complete and CountTokens) and returns the exact
// Gemini wire parts emitted for the replayed assistant turn.
func replayNextTurn(t *testing.T, msg model.Message) []*genai.Part {
	t.Helper()
	stub := &stubGenerativeClient{
		resp:      textResp("follow-up"),
		countResp: &genai.CountTokensResponse{TotalTokens: 42},
	}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	req := &model.Request{
		Messages: []*model.Message{
			{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 1"}}},
			&msg,
			{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 2"}}},
		},
	}
	_, err = client.Complete(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, stub.lastContents, 3)
	completeParts := stub.lastContents[1].Parts

	_, err = client.CountTokens(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, stub.lastContents, 3)
	assert.Equal(t, completeParts, stub.lastContents[1].Parts)
	return completeParts
}

func TestGemini3UnarySignedThoughtFollowedByTextPreservesThoughtOwner(t *testing.T) {
	sig := []byte("signed-thought-owner-sig")
	wire := []*genai.Part{
		{Thought: true, Text: "reasoning", ThoughtSignature: sig},
		{Text: "answer"},
	}
	client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Role: "model", Parts: wire},
		}},
	}}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	out, err := client.Complete(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	assert.Nil(t, out.Content[0].Meta)
	require.Equal(t, []model.Part{
		model.ThinkingPart{
			Text:      "reasoning",
			Signature: base64.StdEncoding.EncodeToString(sig),
			Index:     0,
			Final:     true,
		},
		model.TextPart{Text: "answer"},
	}, out.Content[0].Parts)

	persisted := durableRoundTripMessage(t, out.Content[0])
	assert.Equal(t, wire, replayNextTurn(t, persisted))
}

func TestGemini3UnaryTextWithThoughtsAndSignature(t *testing.T) {
	sig := []byte("gemini-3-unary-text-sig")
	wire := []*genai.Part{
		{Thought: true, Text: "Compute 37 * 43 via difference of squares."},
		{Text: "1591", ThoughtSignature: sig},
	}
	client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Role: "model", Parts: wire},
		}},
	}}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	out, err := client.Complete(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.Equal(t, []model.Part{
		model.ThinkingPart{
			Text:  "Compute 37 * 43 via difference of squares.",
			Index: 0,
			Final: true,
		},
		model.TextPart{Text: "1591"},
	}, out.Content[0].Parts)
	assert.Contains(t, out.Content[0].Meta, modelmetadata.VertexThoughtSignatures)

	persisted := durableRoundTripMessage(t, out.Content[0])
	assert.Equal(t, wire, replayNextTurn(t, persisted))
}

func TestGemini3UnaryTextWithoutThoughtsPreservesSignature(t *testing.T) {
	sig := []byte("gemini-3-hidden-thoughts-text-sig")
	wire := []*genai.Part{
		{Text: "1591", ThoughtSignature: sig},
	}
	client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Role: "model", Parts: wire},
		}},
	}}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	out, err := client.Complete(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.Equal(t, []model.Part{
		model.TextPart{Text: "1591"},
	}, out.Content[0].Parts)
	assert.Contains(t, out.Content[0].Meta, modelmetadata.VertexThoughtSignatures)

	persisted := durableRoundTripMessage(t, out.Content[0])
	assert.Equal(t, wire, replayNextTurn(t, persisted))
}

func TestGemini3HiddenThoughtTextSignatureRoundTripsMultipleTextParts(t *testing.T) {
	sig1 := []byte("gemini-3-hidden-sig-1")
	sig2 := []byte("gemini-3-hidden-sig-2")
	tests := []struct {
		name string
		wire []*genai.Part
	}{
		{
			name: "signed text followed by unsigned text",
			wire: []*genai.Part{
				{Text: "first", ThoughtSignature: sig1},
				{Text: "second"},
			},
		},
		{
			name: "two signed text parts",
			wire: []*genai.Part{
				{Text: "first", ThoughtSignature: sig1},
				{Text: "second", ThoughtSignature: sig2},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content:      &genai.Content{Role: "model", Parts: tc.wire},
				}},
			}}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			out, err := client.Complete(context.Background(), vertexTextRequest())
			require.NoError(t, err)
			require.Len(t, out.Content, 1)

			persisted := durableRoundTripMessage(t, out.Content[0])
			assert.Equal(t, tc.wire, replayNextTurn(t, persisted))
		})
	}
}

func TestGemini3TextPartWithPartMetadataDecodesAsText(t *testing.T) {
	part := &genai.Part{
		Text:         "hello",
		PartMetadata: map[string]any{"source": "test"},
	}
	t.Run("unary", func(t *testing.T) {
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: []*genai.Part{part}},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)

		out, err := client.Complete(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		require.Len(t, out.Content, 1)
		assert.Equal(t, []model.Part{model.TextPart{Text: "hello"}}, out.Content[0].Parts)
	})
	t.Run("stream", func(t *testing.T) {
		client, err := New(&stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: []*genai.Part{part}},
			}},
		}}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)

		stream, err := client.Stream(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		drain(t, stream)
		resp := stream.Response()
		require.NotNil(t, resp)
		require.Len(t, resp.Content, 1)
		assert.Equal(t, []model.Part{model.TextPart{Text: "hello"}}, resp.Content[0].Parts)
	})
}

func TestGemini3UnaryTextSignaturePreservesGroundingPartIndex(t *testing.T) {
	sig := []byte("gemini-3-grounded-text-sig")
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{Text: "grounded answer", ThoughtSignature: sig},
				},
			},
			GroundingMetadata: &genai.GroundingMetadata{
				GroundingChunks: []*genai.GroundingChunk{{
					Web: &genai.GroundingChunkWeb{Title: "Doc", URI: "https://example.com/doc"},
				}},
				GroundingSupports: []*genai.GroundingSupport{{
					Segment:               &genai.Segment{PartIndex: 0},
					GroundingChunkIndices: []int32{0},
				}},
			},
		}},
	}
	out, err := translateResponse(resp, "gemini-3-flash-preview", model.ModelClassDefault, nil, nil)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.Len(t, out.Content[0].Parts, 1)
	cit, ok := out.Content[0].Parts[0].(model.CitationsPart)
	require.True(t, ok)
	assert.Equal(t, "grounded answer", cit.Text)
	assert.Contains(t, out.Content[0].Meta, modelmetadata.VertexThoughtSignatures)
}

func TestGemini3UnaryParallelToolCallsWithUnsignedThought(t *testing.T) {
	sig := []byte("gemini-3-parallel-fc-sig")
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{Thought: true, Text: "Call weather and time in parallel."},
					{
						FunctionCall:     &genai.FunctionCall{ID: "call-1", Name: "get_weather", Args: map[string]any{"city": "Paris"}},
						ThoughtSignature: sig,
					},
					{
						FunctionCall: &genai.FunctionCall{ID: "call-2", Name: "get_time", Args: map[string]any{"city": "Paris"}},
					},
				},
			},
		}},
	}
	client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	req := &model.Request{
		Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Paris?"}}}},
		Tools: []*model.ToolDefinition{
			toolDef(t, "get_weather", `{"type":"object","properties":{"city":{"type":"string"}}}`),
			toolDef(t, "get_time", `{"type":"object","properties":{"city":{"type":"string"}}}`),
		},
	}

	out, err := client.Complete(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	assert.Nil(t, out.Content[0].Meta)
	require.Len(t, out.Content[0].Parts, 3)

	tp, ok := out.Content[0].Parts[0].(model.ThinkingPart)
	require.True(t, ok)
	assert.Equal(t, "Call weather and time in parallel.", tp.Text)
	assert.Empty(t, tp.Signature)
	assert.True(t, tp.Final)

	calls := out.ToolCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, base64.StdEncoding.EncodeToString(sig), calls[0].ThoughtSignature)
	assert.Empty(t, calls[1].ThoughtSignature)

	persisted := durableRoundTripMessage(t, out.Content[0])
	canonToProv, _, err := buildToolNameMaps(req.Tools)
	require.NoError(t, err)
	_, contents, err := encodeContents([]*model.Message{&persisted}, canonToProv)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Len(t, contents[0].Parts, 3)
	assert.True(t, contents[0].Parts[0].Thought)
	assert.Equal(t, "Call weather and time in parallel.", contents[0].Parts[0].Text)
	assert.Empty(t, contents[0].Parts[0].ThoughtSignature)
	assert.Equal(t, sig, contents[0].Parts[1].ThoughtSignature)
	assert.Empty(t, contents[0].Parts[2].ThoughtSignature)
}

func TestGemini3StreamTextWithTrailingSignatureOnlyPart(t *testing.T) {
	sig := []byte("gemini-3-stream-trailing-sig")
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "Step 1. "}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "Step 2."}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "Hello "}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "world."}}}}}},
		{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}},
			}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 4,
				ThoughtsTokenCount:   20,
				TotalTokenCount:      34,
			},
		},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	stream, err := client.Stream(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	chunks := drain(t, stream)
	var finalThinking []model.ThinkingPart
	for _, ch := range chunks {
		if tc, ok := ch.(model.ThinkingChunk); ok {
			for _, p := range tc.Message.Parts {
				if tp, ok := p.(model.ThinkingPart); ok && tp.Final {
					finalThinking = append(finalThinking, tp)
				}
			}
		}
	}
	require.Len(t, finalThinking, 1)
	assert.Equal(t, "Step 1. Step 2.", finalThinking[0].Text)
	assert.Empty(t, finalThinking[0].Signature)
	assert.Equal(t, 0, finalThinking[0].Index)

	resp := stream.Response()
	require.NotNil(t, resp)
	require.Equal(t, []model.Part{
		model.ThinkingPart{
			Text:  "Step 1. Step 2.",
			Index: 0,
			Final: true,
		},
		model.TextPart{Text: "Hello "},
		model.TextPart{Text: "world."},
	}, resp.Content[0].Parts)
	assert.Contains(t, resp.Content[0].Meta, modelmetadata.VertexThoughtSignatures)

	persisted := durableRoundTripMessage(t, resp.Content[0])
	assert.Equal(t, []*genai.Part{
		{Thought: true, Text: "Step 1. Step 2."},
		{Text: "Hello "},
		{Text: "world."},
		{ThoughtSignature: sig},
	}, replayNextTurn(t, persisted))
}

func TestGemini3StreamTextHiddenThoughtsTrailingSignature(t *testing.T) {
	sig := []byte("gemini-3-stream-hidden-thoughts-sig")
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "Hi "}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "there."}}}}}},
		{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}},
			}},
		},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	stream, err := client.Stream(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	for _, ch := range drain(t, stream) {
		_, isThinking := ch.(model.ThinkingChunk)
		assert.False(t, isThinking, "hidden thoughts must not emit synthetic ThinkingChunk")
	}
	resp := stream.Response()
	require.NotNil(t, resp)
	require.Equal(t, []model.Part{
		model.TextPart{Text: "Hi "},
		model.TextPart{Text: "there."},
	}, resp.Content[0].Parts)
	assert.Contains(t, resp.Content[0].Meta, modelmetadata.VertexThoughtSignatures)

	persisted := durableRoundTripMessage(t, resp.Content[0])
	assert.Equal(t, []*genai.Part{
		{Text: "Hi "},
		{Text: "there."},
		{ThoughtSignature: sig},
	}, replayNextTurn(t, persisted))
}

func TestGemini3StreamParallelToolCallsWithEmptyStopPlaceholder(t *testing.T) {
	sig := []byte("gemini-3-stream-parallel-fc-sig")
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "Planning parallel calls."}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall:     &genai.FunctionCall{ID: "call-1", Name: "get_weather", Args: map[string]any{"city": "Tokyo"}},
			ThoughtSignature: sig,
		}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "call-2", Name: "get_time", Args: map[string]any{"city": "Tokyo"}},
		}}}}}},
		// Live Gemini 3 emits an empty Part{} placeholder on the terminal STOP frame.
		{Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Parts: []*genai.Part{{}}},
		}}},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	req := &model.Request{
		Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Tokyo?"}}}},
		Tools: []*model.ToolDefinition{
			toolDef(t, "get_weather", `{"type":"object","properties":{"city":{"type":"string"}}}`),
			toolDef(t, "get_time", `{"type":"object","properties":{"city":{"type":"string"}}}`),
		},
	}

	stream, err := client.Stream(context.Background(), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	drain(t, stream)
	resp := stream.Response()
	require.NotNil(t, resp)
	require.Len(t, resp.Content, 1)
	assert.Nil(t, resp.Content[0].Meta)
	require.Len(t, resp.Content[0].Parts, 3)

	tp, ok := resp.Content[0].Parts[0].(model.ThinkingPart)
	require.True(t, ok)
	assert.Equal(t, "Planning parallel calls.", tp.Text)
	assert.Empty(t, tp.Signature)
	assert.True(t, tp.Final)

	calls := resp.ToolCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, base64.StdEncoding.EncodeToString(sig), calls[0].ThoughtSignature)
	assert.Empty(t, calls[1].ThoughtSignature)
}

func TestGemini3StructuredOutputPreservesExactSignatureOwnership(t *testing.T) {
	sig := []byte("gemini-3-structured-sig")

	t.Run("stream_with_thoughts_trailing_standalone", func(t *testing.T) {
		frames := []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "Compute 19 * 23 = 437."}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `{"answer":`}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `437}`}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}}}}},
		}
		client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		drain(t, stream)
		resp := stream.Response()
		require.NotNil(t, resp)
		require.Equal(t, []model.Part{
			model.ThinkingPart{Text: "Compute 19 * 23 = 437.", Index: 0, Final: true},
			model.TextPart{Text: `{"answer":437}`},
		}, resp.Content[0].Parts)

		persisted := durableRoundTripMessage(t, resp.Content[0])
		assert.Equal(t, []*genai.Part{
			{Thought: true, Text: "Compute 19 * 23 = 437."},
			{Text: `{"answer":437}`},
			{ThoughtSignature: sig},
		}, replayNextTurn(t, persisted))
	})

	t.Run("stream_without_thoughts_trailing_standalone", func(t *testing.T) {
		frames := []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `{"answer":`}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `437}`}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}}}}},
		}
		client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		drain(t, stream)
		resp := stream.Response()
		require.NotNil(t, resp)
		require.Equal(t, []model.Part{
			model.TextPart{Text: `{"answer":437}`},
		}, resp.Content[0].Parts)

		persisted := durableRoundTripMessage(t, resp.Content[0])
		assert.Equal(t, []*genai.Part{
			{Text: `{"answer":437}`},
			{ThoughtSignature: sig},
		}, replayNextTurn(t, persisted))
	})

	t.Run("stream_multi_chunk_signed_text_does_not_merge_signed_part", func(t *testing.T) {
		frames := []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `{"answer":`, ThoughtSignature: sig}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: `437}`}}}}}},
		}
		client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		chunks := drain(t, stream)
		var completions []model.Completion
		for _, ch := range chunks {
			if cc, ok := ch.(model.CompletionChunk); ok {
				completions = append(completions, cc.Completion)
			}
		}
		require.Len(t, completions, 1)
		assert.Equal(t, `{"answer":437}`, string(completions[0].Payload))

		resp := stream.Response()
		require.NotNil(t, resp)
		require.Equal(t, []model.Part{
			model.TextPart{Text: `{"answer":`},
			model.TextPart{Text: `437}`},
		}, resp.Content[0].Parts)

		persisted := durableRoundTripMessage(t, resp.Content[0])
		assert.Equal(t, []*genai.Part{
			{Text: `{"answer":`, ThoughtSignature: sig},
			{Text: `437}`},
		}, replayNextTurn(t, persisted))
	})

	t.Run("stream_signed_text_interleaved_with_thought_preserves_wire_order", func(t *testing.T) {
		frames := []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `{"answer":`, ThoughtSignature: sig}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "verify 19 * 23 = 437."}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: `437}`}}}}}},
		}
		client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		chunks := drain(t, stream)
		var completions []model.Completion
		for _, ch := range chunks {
			if cc, ok := ch.(model.CompletionChunk); ok {
				completions = append(completions, cc.Completion)
			}
		}
		require.Len(t, completions, 1)
		assert.Equal(t, `{"answer":437}`, string(completions[0].Payload))

		resp := stream.Response()
		require.NotNil(t, resp)
		require.Equal(t, []model.Part{
			model.TextPart{Text: `{"answer":`},
			model.ThinkingPart{Text: "verify 19 * 23 = 437.", Index: 0, Final: true},
			model.TextPart{Text: `437}`},
		}, resp.Content[0].Parts)

		persisted := durableRoundTripMessage(t, resp.Content[0])
		assert.Equal(t, []*genai.Part{
			{Text: `{"answer":`, ThoughtSignature: sig},
			{Thought: true, Text: "verify 19 * 23 = 437."},
			{Text: `437}`},
		}, replayNextTurn(t, persisted))
	})

	t.Run("stream_mid_json_standalone_signature_preserves_wire_order", func(t *testing.T) {
		frames := []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: `{"answer":`}}}}}},
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: `437}`}}}}}},
		}
		client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()

		drain(t, stream)
		resp := stream.Response()
		require.NotNil(t, resp)
		persisted := durableRoundTripMessage(t, resp.Content[0])
		assert.Equal(t, []*genai.Part{
			{Text: `{"answer":`},
			{ThoughtSignature: sig},
			{Text: `437}`},
		}, replayNextTurn(t, persisted))
	})

	t.Run("unary_structured_output_signed_text", func(t *testing.T) {
		wire := []*genai.Part{{Text: `{"answer":437}`, ThoughtSignature: sig}}
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: wire},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)

		out, err := client.Complete(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)
		require.Len(t, out.Content, 1)
		persisted := durableRoundTripMessage(t, out.Content[0])
		assert.Equal(t, wire, replayNextTurn(t, persisted))
	})
}

func TestGemini3ThoughtSignatureMetadataTamperingAndValidation(t *testing.T) {
	sig := []byte("tamper-check-sig")

	decodeSignedPair := func(t *testing.T) model.Message {
		t.Helper()
		wire := []*genai.Part{
			{Text: "first", ThoughtSignature: sig},
			{Text: "second"},
		}
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: wire},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		out, err := client.Complete(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		return durableRoundTripMessage(t, out.Content[0])
	}

	replayWithError := func(t *testing.T, msg model.Message) error {
		t.Helper()
		client, err := New(&stubGenerativeClient{resp: textResp("ok")}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		_, err = client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{
				{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 1"}}},
				&msg,
				{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 2"}}},
			},
		})
		return err
	}

	t.Run("reordered equal-count text parts rejected", func(t *testing.T) {
		msg := decodeSignedPair(t)
		msg.Parts = []model.Part{model.TextPart{Text: "second"}, model.TextPart{Text: "first"}}
		err := replayWithError(t, msg)
		require.ErrorContains(t, err, "does not match message parts")
	})

	t.Run("edited equal-count text parts rejected", func(t *testing.T) {
		msg := decodeSignedPair(t)
		msg.Parts = []model.Part{model.TextPart{Text: "changed"}, model.TextPart{Text: "second"}}
		err := replayWithError(t, msg)
		require.ErrorContains(t, err, "does not match message parts")
	})

	t.Run("edited text part with standalone signature rejected", func(t *testing.T) {
		stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
			{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "original"}}}}}},
			{Candidates: []*genai.Candidate{{FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}}}}},
		}}
		client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()
		drain(t, stream)

		msg := durableRoundTripMessage(t, stream.Response().Content[0])
		msg.Parts = []model.Part{model.TextPart{Text: "mutated"}}
		err = replayWithError(t, msg)
		require.ErrorContains(t, err, "does not match message parts")
	})

	t.Run("reformatted structured output json rejected", func(t *testing.T) {
		wire := []*genai.Part{{Text: `{"answer": 437}`, ThoughtSignature: sig}}
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: wire},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		out, err := client.Complete(context.Background(), vertexStructuredOutputRequest(t))
		require.NoError(t, err)

		msg := durableRoundTripMessage(t, out.Content[0])
		msg.Parts = []model.Part{model.TextPart{Text: `{"answer":437}`}}
		err = replayWithError(t, msg)
		require.ErrorContains(t, err, "does not match message parts")
	})

	t.Run("dropped thinking part without clearing metadata rejected", func(t *testing.T) {
		wire := []*genai.Part{
			{Thought: true, Text: "plan"},
			{Text: "answer", ThoughtSignature: sig},
		}
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: wire},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		out, err := client.Complete(context.Background(), vertexTextRequest())
		require.NoError(t, err)

		msg := durableRoundTripMessage(t, out.Content[0])
		msg.Parts = []model.Part{model.TextPart{Text: "answer"}}
		err = replayWithError(t, msg)
		require.ErrorContains(t, err, "does not match message parts")
	})

	parts := []model.Part{model.TextPart{Text: "ok"}}
	digest, err := hashAssistantParts(parts)
	require.NoError(t, err)
	encodedSig := base64.StdEncoding.EncodeToString(sig)

	badMetaCases := []struct {
		name  string
		meta  any
		match string
	}{
		{name: "non-string value", meta: 42, match: "non-empty string"},
		{name: "unknown json field", meta: `{"parts_sha256":"` + digest + `","extra":1,"signatures":[{"owner":"text","index":0,"signature":"` + encodedSig + `"}]}`, match: "unknown field"},
		{name: "trailing json value", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"text","index":0,"signature":"` + encodedSig + `"}]}{}`, match: "one JSON value"},
		{name: "empty signatures", meta: `{"parts_sha256":"` + digest + `","signatures":[]}`, match: "no signatures"},
		{name: "missing digest", meta: `{"signatures":[{"owner":"text","index":0,"signature":"` + encodedSig + `"}]}`, match: "missing parts_sha256"},
		{name: "invalid base64", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"text","index":0,"signature":"not*base64!"}]}`, match: "invalid base64"},
		{name: "unsupported owner", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"tool","index":0,"signature":"` + encodedSig + `"}]}`, match: "unsupported thought signature owner"},
		{name: "duplicate text index", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"text","index":0,"signature":"` + encodedSig + `"},{"owner":"text","index":0,"signature":"` + encodedSig + `"}]}`, match: "duplicate thought signature"},
		{name: "text index out of range", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"text","index":1,"signature":"` + encodedSig + `"}]}`, match: "out-of-range part 1"},
		{name: "standalone index out of range", meta: `{"parts_sha256":"` + digest + `","signatures":[{"owner":"standalone","index":2,"signature":"` + encodedSig + `"}]}`, match: "out-of-range position 2"},
	}
	for _, tc := range badMetaCases {
		t.Run("malformed_"+tc.name, func(t *testing.T) {
			msg := model.Message{
				Role:  model.ConversationRoleAssistant,
				Parts: parts,
				Meta:  map[string]any{modelmetadata.VertexThoughtSignatures: tc.meta},
			}
			err := replayWithError(t, msg)
			require.ErrorContains(t, err, tc.match)
		})
	}

	t.Run("metadata on user or system message rejected", func(t *testing.T) {
		validMeta := `{"parts_sha256":"` + digest + `","signatures":[{"owner":"text","index":0,"signature":"` + encodedSig + `"}]}`
		for _, role := range []model.ConversationRole{model.ConversationRoleSystem, model.ConversationRoleUser} {
			_, _, err := encodeContents([]*model.Message{{
				Role:  role,
				Parts: parts,
				Meta:  map[string]any{modelmetadata.VertexThoughtSignatures: validMeta},
			}}, nil)
			require.ErrorContains(t, err, "only supported on assistant messages")
		}
	})
}

func TestGemini3MetadataOnlyReplayAndWithoutCompletedReasoning(t *testing.T) {
	sig := []byte("meta-only-sig")

	t.Run("signature-only response without content parts rejected", func(t *testing.T) {
		bare := &genai.Part{ThoughtSignature: sig}
		t.Run("unary", func(t *testing.T) {
			client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content:      &genai.Content{Role: "model", Parts: []*genai.Part{bare}},
				}},
			}}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)
			_, err = client.Complete(context.Background(), vertexTextRequest())
			requireVertexOutputValidationKind(t, err, model.OutputValidationResponseShape)
		})
		t.Run("stream", func(t *testing.T) {
			client, err := New(&stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content:      &genai.Content{Role: "model", Parts: []*genai.Part{bare}},
				}},
			}}}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)
			stream, err := client.Stream(context.Background(), vertexTextRequest())
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()
			err = drainToError(t, stream)
			requireVertexOutputValidationKind(t, err, model.OutputValidationResponseShape)
		})
	})

	t.Run("metadata-only message replay behavior", func(t *testing.T) {
		emptyDigest, err := hashAssistantParts(nil)
		require.NoError(t, err)
		rawMeta, err := json.Marshal(vertexThoughtSignatures{
			PartsSHA256: emptyDigest,
			Signatures: []vertexThoughtSignature{{
				Owner:     vertexThoughtSignatureOwnerStandalone,
				Index:     0,
				Signature: base64.StdEncoding.EncodeToString(sig),
			}},
		})
		require.NoError(t, err)
		metaOnly := model.Message{
			Role: model.ConversationRoleAssistant,
			Meta: map[string]any{modelmetadata.VertexThoughtSignatures: string(rawMeta)},
		}

		// model.Client rejects any 0-part request message before calling the adapter.
		client, err := New(&stubGenerativeClient{resp: textResp("ok")}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		_, err = client.Complete(context.Background(), &model.Request{
			Messages: []*model.Message{
				{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 1"}}},
				&metaOnly,
				{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "turn 2"}}},
			},
		})
		require.ErrorContains(t, err, "message has no parts")

		// Direct encodeContents emits the standalone signature part when the digest matches empty Parts.
		_, contents, err := encodeContents([]*model.Message{&metaOnly}, nil)
		require.NoError(t, err)
		require.Len(t, contents, 1)
		assert.Equal(t, []*genai.Part{{ThoughtSignature: sig}}, contents[0].Parts)

		// Direct encodeContents rejects stale metadata when Parts were stripped without clearing Meta.
		nonEmptyDigest, err := hashAssistantParts([]model.Part{model.TextPart{Text: "removed"}})
		require.NoError(t, err)
		staleRaw, err := json.Marshal(vertexThoughtSignatures{
			PartsSHA256: nonEmptyDigest,
			Signatures: []vertexThoughtSignature{{
				Owner:     vertexThoughtSignatureOwnerText,
				Index:     0,
				Signature: base64.StdEncoding.EncodeToString(sig),
			}},
		})
		require.NoError(t, err)
		_, _, err = encodeContents([]*model.Message{{
			Role: model.ConversationRoleAssistant,
			Meta: map[string]any{modelmetadata.VertexThoughtSignatures: string(staleRaw)},
		}}, nil)
		require.ErrorContains(t, err, "does not match message parts")
	})

	t.Run("WithoutCompletedReasoning strips vertex signature metadata for clean next turn", func(t *testing.T) {
		wire := []*genai.Part{
			{Thought: true, Text: "private plan"},
			{Text: "visible answer", ThoughtSignature: sig},
		}
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Role: "model", Parts: wire},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		out, err := client.Complete(context.Background(), vertexTextRequest())
		require.NoError(t, err)

		stripped, err := transcript.WithoutCompletedReasoning([]*model.Message{&out.Content[0]})
		require.NoError(t, err)
		require.Len(t, stripped, 1)
		assert.Empty(t, stripped[0].Meta)
		assert.Equal(t, []model.Part{model.TextPart{Text: "visible answer"}}, stripped[0].Parts)
		assert.Equal(t, []*genai.Part{{Text: "visible answer"}}, replayNextTurn(t, *stripped[0]))
	})
}

func TestGemini3RejectsUnsupportedPayloadEvenWithThoughtSignature(t *testing.T) {
	sig := []byte("sig")
	unsupported := &genai.Part{
		ExecutableCode:   &genai.ExecutableCode{Code: "print(1)"},
		ThoughtSignature: sig,
	}
	t.Run("unary", func(t *testing.T) {
		client, err := New(&stubGenerativeClient{resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{unsupported}},
			}},
		}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		_, err = client.Complete(context.Background(), vertexTextRequest())
		requireVertexOutputValidationKind(t, err, model.OutputValidationResponseShape)
	})
	t.Run("stream", func(t *testing.T) {
		client, err := New(&stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{unsupported}},
			}},
		}}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()
		err = drainToError(t, stream)
		requireVertexOutputValidationKind(t, err, model.OutputValidationResponseShape)
	})
}

func TestGemini3RejectsEmptyThoughtPart(t *testing.T) {
	emptyThought := &genai.Part{Thought: true}
	t.Run("unary", func(t *testing.T) {
		_, err := translateResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{emptyThought}},
			}},
		}, "gemini-3-flash-preview", model.ModelClassDefault, nil, nil)
		require.ErrorContains(t, err, "neither text nor signature")
	})
	t.Run("stream", func(t *testing.T) {
		client, err := New(&stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{{
			Candidates: []*genai.Candidate{{
				FinishReason: genai.FinishReasonStop,
				Content:      &genai.Content{Parts: []*genai.Part{emptyThought}},
			}},
		}}}, Options{DefaultModel: "gemini-3-flash-preview"})
		require.NoError(t, err)
		stream, err := client.Stream(context.Background(), vertexTextRequest())
		require.NoError(t, err)
		defer func() { require.NoError(t, stream.Close()) }()
		err = drainToError(t, stream)
		requireVertexOutputValidationKind(t, err, model.OutputValidationResponseShape)
	})
}

func TestGemini3StreamUnsignedThoughtAndInterleavedThoughtBlocks(t *testing.T) {
	sig := []byte("second-block-sig")
	wire := []*genai.Part{
		{Thought: true, Text: "first thought"},
		{Text: "middle text"},
		{Thought: true, Text: "second thought"},
		{Text: "final text", ThoughtSignature: sig},
	}
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "first thought"}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Text: "middle text"}}}}}},
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "second thought"}}}}}},
		{Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Parts: []*genai.Part{{Text: "final text", ThoughtSignature: sig}}},
		}}},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)
	stream, err := client.Stream(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	drain(t, stream)
	resp := stream.Response()
	require.NotNil(t, resp)
	require.Equal(t, []model.Part{
		model.ThinkingPart{Text: "first thought", Index: 0, Final: true},
		model.TextPart{Text: "middle text"},
		model.ThinkingPart{Text: "second thought", Index: 1, Final: true},
		model.TextPart{Text: "final text"},
	}, resp.Content[0].Parts)

	// Verify unary translation matches streaming identically (parts and metadata).
	unary, err := translateResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Parts: wire},
		}},
	}, "gemini-3-flash-preview", model.ModelClassDefault, nil, nil)
	require.NoError(t, err)
	require.Equal(t, resp.Content[0].Parts, unary.Content[0].Parts)
	require.Equal(t, resp.Content[0].Meta, unary.Content[0].Meta)

	persisted := durableRoundTripMessage(t, resp.Content[0])
	assert.Equal(t, wire, replayNextTurn(t, persisted))
}

func TestGemini3StreamUnsignedThoughtEndsCleanlyWithoutSignature(t *testing.T) {
	stub := &stubGenerativeClient{streamChunks: []*genai.GenerateContentResponse{
		{Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{{Thought: true, Text: "plain reasoning"}}}}}},
		{Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content:      &genai.Content{Parts: []*genai.Part{{Text: "plain answer"}}},
		}}},
	}}
	client, err := New(stub, Options{DefaultModel: "gemini-2.5-flash"})
	require.NoError(t, err)
	stream, err := client.Stream(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()

	drain(t, stream)
	resp := stream.Response()
	require.NotNil(t, resp)
	assert.Nil(t, resp.Content[0].Meta)
	require.Equal(t, []model.Part{
		model.ThinkingPart{Text: "plain reasoning", Index: 0, Final: true},
		model.TextPart{Text: "plain answer"},
	}, resp.Content[0].Parts)
}
