package telemetry_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/telemetry"
)

func TestGenAIInputMessagesAttrEmpty(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIInputMessagesAttr(nil)

	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, attribute.KeyValue{}, attr)
}

func TestGenAIOutputMessagesAttrEmpty(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIOutputMessagesAttr(nil, "stop")

	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, attribute.KeyValue{}, attr)
}

func TestGenAIInputMessagesAttrSerializesOrderedTranscript(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIInputMessagesAttr([]*model.Message{
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.TextPart{Text: "find reports"},
			},
		},
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					ID:    "call-1",
					Name:  "reports.search",
					Input: rawjson.Message(`{"query":"status","limit":2}`),
				},
			},
		},
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.ToolResultPart{
					ToolUseID: "call-1",
					Content:   rawjson.Message(`{"hits":[{"id":"r1"}]}`),
				},
			},
		},
	})

	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, telemetry.AttrGenAIInputMessages, attr.Key)
	require.JSONEq(t, `[
		{
			"role": "user",
			"parts": [
				{"type": "text", "content": "find reports"}
			]
		},
		{
			"role": "assistant",
			"parts": [
				{
					"type": "tool_call",
					"id": "call-1",
					"name": "reports.search",
					"arguments": {"query": "status", "limit": 2}
				}
			]
		},
		{
			"role": "user",
			"parts": [
				{
					"type": "tool_call_response",
					"id": "call-1",
					"response": {"hits": [{"id": "r1"}]}
				}
			]
		}
	]`, attr.Value.AsString())
}

func TestGenAIOutputMessagesAttrIncludesFinishReason(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIOutputMessagesAttr([]model.Message{
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.TextPart{Text: "done"},
			},
		},
	}, "end_turn")

	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, telemetry.AttrGenAIOutputMessages, attr.Key)
	require.JSONEq(t, `[
		{
			"role": "assistant",
			"finish_reason": "end_turn",
			"parts": [
				{"type": "text", "content": "done"}
			]
		}
	]`, attr.Value.AsString())
}

func TestGenAIMessageAttrsExcludeReasoning(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIOutputMessagesAttr([]model.Message{
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ThinkingPart{Text: "thinking in plaintext"},
				model.ThinkingPart{Redacted: []byte{0x01, 0x02}, Signature: "signed", Final: true},
				model.TextPart{Text: "done"},
			},
		},
	}, "stop")

	require.NoError(t, err)
	require.True(t, ok)
	require.JSONEq(t, `[
		{
			"role": "assistant",
			"finish_reason": "stop",
			"parts": [
				{"type": "text", "content": "done"}
			]
		}
	]`, attr.Value.AsString())
	require.NotContains(t, attr.Value.AsString(), "thinking in plaintext")
	require.NotContains(t, attr.Value.AsString(), "AQI=")
}

func TestGenAIOutputMessagesAttrOmitsEmptyFinishReason(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIOutputMessagesAttr([]model.Message{
		{
			Role:  model.ConversationRoleAssistant,
			Parts: []model.Part{model.TextPart{Text: "done"}},
		},
	}, "")

	require.NoError(t, err)
	require.True(t, ok)
	require.NotContains(t, attr.Value.AsString(), "finish_reason")
}

func TestGenAIMessageAttrsSkipReasoningOnlyMessages(t *testing.T) {
	t.Parallel()

	_, ok, err := telemetry.GenAIOutputMessagesAttr([]model.Message{
		{
			Role:  model.ConversationRoleAssistant,
			Parts: []model.Part{model.ThinkingPart{Text: "only thinking"}},
		},
	}, "stop")

	require.NoError(t, err)
	require.False(t, ok)
}

func TestGenAIInputMessagesAttrEmbedsRawJSONValues(t *testing.T) {
	t.Parallel()

	attr, ok, err := telemetry.GenAIInputMessagesAttr([]*model.Message{
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					Name:  "reports.search",
					Input: rawjson.Message(`{"filters":{"state":"open"}}`),
				},
			},
		},
	})

	require.NoError(t, err)
	require.True(t, ok)

	var messages []map[string]any
	require.NoError(t, json.Unmarshal([]byte(attr.Value.AsString()), &messages))
	parts := messages[0]["parts"].([]any)
	toolCall := parts[0].(map[string]any)
	require.Equal(t, map[string]any{"filters": map[string]any{"state": "open"}}, toolCall["arguments"])
	require.NotEqual(t, `{"filters":{"state":"open"}}`, toolCall["arguments"])
}

func TestGenAIMessageAttrsSummarizeMedia(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		part model.Part
		want string
	}{
		{
			name: "image",
			part: model.ImagePart{Format: model.ImageFormatPNG, Bytes: []byte("private-image")},
			want: `{"type":"blob","modality":"image","mime_type":"image/png","size_bytes":13}`,
		},
		{
			name: "document bytes",
			part: model.DocumentPart{
				Name: "private-name", Context: "private-context", Cite: true,
				Format: model.DocumentFormatPDF, Bytes: []byte("private-binary"),
			},
			want: `{"type":"blob","modality":"document","mime_type":"application/pdf","size_bytes":14}`,
		},
		{
			name: "document text",
			part: model.DocumentPart{
				Name: "private-name", Context: "private-context", Cite: true,
				Format: model.DocumentFormatTXT, Text: "private-text-λ",
			},
			want: `{"type":"text","modality":"document","mime_type":"text/plain","size_bytes":15}`,
		},
		{
			name: "document chunks",
			part: model.DocumentPart{
				Name: "private-name", Context: "private-context", Cite: true,
				Format: model.DocumentFormatMD, Chunks: []string{"private-first", "private-second"},
			},
			want: `{"type":"text","modality":"document","mime_type":"text/markdown","size_bytes":27,"chunk_count":2}`,
		},
		{
			name: "document uri",
			part: model.DocumentPart{
				Name: "private-name", Context: "private-context", Cite: true,
				Format: model.DocumentFormatPDF, URI: "s3://private-bucket/private-key.pdf",
			},
			want: `{"type":"uri","modality":"document","mime_type":"application/pdf"}`,
		},
		{
			name: "document signed uri",
			part: model.DocumentPart{
				Name: "private-name", Format: model.DocumentFormatPDF,
				URI: "https://example.invalid/private-key.pdf?token=private-token",
			},
			want: `{"type":"uri","modality":"document","mime_type":"application/pdf"}`,
		},
		{
			name: "citations",
			part: model.CitationsPart{
				Text: "generated answer",
				Citations: []model.Citation{
					{Title: "private-title", Source: "s3://private-bucket/private-key.pdf", SourceContent: []string{"private-excerpt"}},
					{Title: "private-title", SourceContent: []string{"private-excerpt"}},
				},
			},
			want: `{"type":"citations","content":"generated answer","citation_count":2}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			message := model.Message{Role: model.ConversationRoleUser, Parts: []model.Part{
				model.TextPart{Text: "ordinary text"}, test.part,
				model.ImagePart{Format: model.ImageFormatJPEG, Bytes: []byte("private-followup")},
				model.CacheCheckpointPart{},
			}}
			captures := []struct {
				name string
				attr attribute.KeyValue
				ok   bool
				err  error
			}{
				{name: "input"}, {name: "output"},
			}
			captures[0].attr, captures[0].ok, captures[0].err = telemetry.GenAIInputMessagesAttr([]*model.Message{&message})
			captures[1].attr, captures[1].ok, captures[1].err = telemetry.GenAIOutputMessagesAttr([]model.Message{message}, "")
			for _, capture := range captures {
				t.Run(capture.name, func(t *testing.T) {
					require.NoError(t, capture.err)
					require.True(t, capture.ok)
					value := capture.attr.Value.AsString()
					assert.JSONEq(t, fmt.Sprintf(`[{"role":"user","parts":[
						{"type":"text","content":"ordinary text"},%s,
						{"type":"blob","modality":"image","mime_type":"image/jpeg","size_bytes":16},
						{"type":"cache_checkpoint"}
					]}]`, test.want), value)
					for _, secret := range []string{
						"private-image", "private-binary", "private-text-λ", "private-first", "private-second",
						"private-name", "private-context", "private-bucket", "private-key", "private-token",
						"private-title", "private-excerpt", "private-followup",
					} {
						assert.NotContains(t, value, secret)
						assert.NotContains(t, value, base64.StdEncoding.EncodeToString([]byte(secret)))
					}
				})
			}
		})
	}
}
