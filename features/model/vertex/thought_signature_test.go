package vertex

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/runtime/agent/model"
)

// These tests reduce live Gemini 3 unary and streaming captures (text,
// structured output, single/parallel tool calls, IncludeThoughts true/false,
// and grounding) to synthetic fixtures and verify both canonical decoding and
// wire-faithful replay through encodeContents.

func TestGemini3UnaryTextWithThoughtsAndSignature(t *testing.T) {
	sig := []byte("gemini-3-unary-text-sig")
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{Thought: true, Text: "Compute 37 * 43 via difference of squares."},
					{Text: "1591", ThoughtSignature: sig},
				},
			},
		}},
	}
	client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	out, err := client.Complete(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.Equal(t, []model.Part{
		model.ThinkingPart{
			Text:      "Compute 37 * 43 via difference of squares.",
			Signature: base64.StdEncoding.EncodeToString(sig),
			Index:     0,
			Final:     true,
		},
		model.TextPart{Text: "1591"},
	}, out.Content[0].Parts)

	_, contents, err := encodeContents([]*model.Message{&out.Content[0]}, nil)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Len(t, contents[0].Parts, 2)
	assert.True(t, contents[0].Parts[0].Thought)
	assert.Equal(t, "Compute 37 * 43 via difference of squares.", contents[0].Parts[0].Text)
	assert.Empty(t, contents[0].Parts[0].ThoughtSignature)
	assert.False(t, contents[0].Parts[1].Thought)
	assert.Equal(t, "1591", contents[0].Parts[1].Text)
	assert.Equal(t, sig, contents[0].Parts[1].ThoughtSignature)
}

func TestGemini3UnaryTextWithoutThoughtsPreservesSignature(t *testing.T) {
	sig := []byte("gemini-3-hidden-thoughts-text-sig")
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{Text: "1591", ThoughtSignature: sig},
				},
			},
		}},
	}
	client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
	require.NoError(t, err)

	out, err := client.Complete(context.Background(), vertexTextRequest())
	require.NoError(t, err)
	require.Len(t, out.Content, 1)
	require.Equal(t, []model.Part{
		model.TextPart{Text: "1591"},
		model.ThinkingPart{
			Signature: base64.StdEncoding.EncodeToString(sig),
			Index:     0,
			Final:     true,
		},
	}, out.Content[0].Parts)

	_, contents, err := encodeContents([]*model.Message{&out.Content[0]}, nil)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Len(t, contents[0].Parts, 1)
	assert.False(t, contents[0].Parts[0].Thought)
	assert.Equal(t, "1591", contents[0].Parts[0].Text)
	assert.Equal(t, sig, contents[0].Parts[0].ThoughtSignature)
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
			resp := &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Role:  "model",
						Parts: tc.wire,
					},
				}},
			}
			client, err := New(&stubGenerativeClient{resp: resp}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)

			out, err := client.Complete(context.Background(), vertexTextRequest())
			require.NoError(t, err)
			require.Len(t, out.Content, 1)

			_, contents, err := encodeContents([]*model.Message{&out.Content[0]}, nil)
			require.NoError(t, err)
			require.Len(t, contents, 1)
			assert.Equal(t, tc.wire, contents[0].Parts)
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
	require.Len(t, out.Content[0].Parts, 2)
	cit, ok := out.Content[0].Parts[0].(model.CitationsPart)
	require.True(t, ok)
	assert.Equal(t, "grounded answer", cit.Text)
	tp, ok := out.Content[0].Parts[1].(model.ThinkingPart)
	require.True(t, ok)
	assert.Empty(t, tp.Text)
	assert.Equal(t, base64.StdEncoding.EncodeToString(sig), tp.Signature)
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

	canonToProv, _, err := buildToolNameMaps(req.Tools)
	require.NoError(t, err)
	_, contents, err := encodeContents([]*model.Message{&out.Content[0]}, canonToProv)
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
	assert.Equal(t, base64.StdEncoding.EncodeToString(sig), finalThinking[0].Signature)
	assert.Equal(t, 0, finalThinking[0].Index)

	resp := stream.Response()
	require.NotNil(t, resp)
	require.Equal(t, []model.Part{
		model.ThinkingPart{
			Text:      "Step 1. Step 2.",
			Signature: base64.StdEncoding.EncodeToString(sig),
			Index:     0,
			Final:     true,
		},
		model.TextPart{Text: "Hello "},
		model.TextPart{Text: "world."},
	}, resp.Content[0].Parts)

	_, contents, err := encodeContents([]*model.Message{&resp.Content[0]}, nil)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Len(t, contents[0].Parts, 3)
	assert.True(t, contents[0].Parts[0].Thought)
	assert.Empty(t, contents[0].Parts[0].ThoughtSignature)
	assert.Equal(t, "Hello ", contents[0].Parts[1].Text)
	assert.Empty(t, contents[0].Parts[1].ThoughtSignature)
	assert.Equal(t, "world.", contents[0].Parts[2].Text)
	assert.Equal(t, sig, contents[0].Parts[2].ThoughtSignature)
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

	drain(t, stream)
	resp := stream.Response()
	require.NotNil(t, resp)
	require.Equal(t, []model.Part{
		model.TextPart{Text: "Hi "},
		model.TextPart{Text: "there."},
		model.ThinkingPart{
			Signature: base64.StdEncoding.EncodeToString(sig),
			Index:     0,
			Final:     true,
		},
	}, resp.Content[0].Parts)

	_, contents, err := encodeContents([]*model.Message{&resp.Content[0]}, nil)
	require.NoError(t, err)
	require.Len(t, contents, 1)
	require.Len(t, contents[0].Parts, 2)
	assert.Equal(t, "Hi ", contents[0].Parts[0].Text)
	assert.Empty(t, contents[0].Parts[0].ThoughtSignature)
	assert.Equal(t, "there.", contents[0].Parts[1].Text)
	assert.Equal(t, sig, contents[0].Parts[1].ThoughtSignature)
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

func TestGemini3StreamStructuredOutputWithTrailingSignature(t *testing.T) {
	sig := []byte("gemini-3-stream-structured-sig")
	for _, includeThoughts := range []bool{true, false} {
		name := "without_thoughts"
		var frames []*genai.GenerateContentResponse
		if includeThoughts {
			name = "with_thoughts"
			frames = append(frames, &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{
					{Thought: true, Text: "Compute 19 * 23 = 437."},
				}}}},
			})
		}
		frames = append(frames,
			&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Parts: []*genai.Part{
					{Text: `{"answer":437}`},
				}}}},
			},
			&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content:      &genai.Content{Parts: []*genai.Part{{ThoughtSignature: sig}}},
				}},
			},
		)
		t.Run(name, func(t *testing.T) {
			client, err := New(&stubGenerativeClient{streamChunks: frames}, Options{DefaultModel: "gemini-3-flash-preview"})
			require.NoError(t, err)
			stream, err := client.Stream(context.Background(), vertexStructuredOutputRequest(t))
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			drain(t, stream)
			resp := stream.Response()
			require.NotNil(t, resp)
			if includeThoughts {
				require.Equal(t, []model.Part{
					model.ThinkingPart{
						Text:      "Compute 19 * 23 = 437.",
						Signature: base64.StdEncoding.EncodeToString(sig),
						Index:     0,
						Final:     true,
					},
					model.TextPart{Text: `{"answer":437}`},
				}, resp.Content[0].Parts)
			} else {
				require.Equal(t, []model.Part{
					model.TextPart{Text: `{"answer":437}`},
					model.ThinkingPart{
						Signature: base64.StdEncoding.EncodeToString(sig),
						Index:     0,
						Final:     true,
					},
				}, resp.Content[0].Parts)
			}
		})
	}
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
		model.ThinkingPart{Text: "second thought", Signature: base64.StdEncoding.EncodeToString(sig), Index: 1, Final: true},
		model.TextPart{Text: "final text"},
	}, resp.Content[0].Parts)

	// Verify unary translation matches streaming identically.
	unary, err := translateResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{Parts: []*genai.Part{
				{Thought: true, Text: "first thought"},
				{Text: "middle text"},
				{Thought: true, Text: "second thought"},
				{Text: "final text", ThoughtSignature: sig},
			}},
		}},
	}, "gemini-3-flash-preview", model.ModelClassDefault, nil, nil)
	require.NoError(t, err)
	require.Equal(t, resp.Content[0].Parts, unary.Content[0].Parts)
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
	require.Equal(t, []model.Part{
		model.ThinkingPart{Text: "plain reasoning", Index: 0, Final: true},
		model.TextPart{Text: "plain answer"},
	}, resp.Content[0].Parts)
}
