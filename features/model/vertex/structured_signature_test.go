package vertex

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/runtime/agent/model"
)

// TestGemini3StructuredOutputPreservesExactSignatureOwnership verifies that
// unary and streaming structured-output responses preserve exact wire
// ThoughtSignature ownership and ordering across durable round-trips and
// next-call replay without merging signed parts with unsigned ones.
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
