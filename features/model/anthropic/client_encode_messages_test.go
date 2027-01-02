package anthropic

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/features/model/toolname"
	"goa.design/goa-ai/internal/modelmetadata"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
)

func TestEncodeMessagesProjectsHistoryOnlyToolName(t *testing.T) {
	messages, _, err := encodeMessages([]*model.Message{
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					ID:    "tu1",
					Name:  "catalog.read.count_events",
					Input: rawjson.Message(`{"from":"2026-02-06T00:00:00Z"}`),
				},
			},
		},
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.ToolResultPart{
					ToolUseID: "tu1",
					Content:   map[string]any{"error": "unknown tool"},
					IsError:   true,
				},
			},
		},
	}, nil, false)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[0].Content, 1)
	use := messages[0].Content[0].OfToolUse
	require.NotNil(t, use)
	require.Equal(t, toolname.Sanitize("catalog.read.count_events"), use.Name)
	input, err := json.Marshal(use.Input)
	require.NoError(t, err)
	require.JSONEq(t, `{"from":"2026-02-06T00:00:00Z"}`, string(input))
}

func TestEncodeMessagesMapsToolUseIDsBijectively(t *testing.T) {
	messages, _, err := encodeMessages([]*model.Message{
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{ID: "run/turn/call", Name: "lookup", Input: rawjson.Message(`{}`)},
				model.ToolUsePart{ID: "t1", Name: "lookup", Input: rawjson.Message(`{}`)},
			},
		},
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.ToolResultPart{ToolUseID: "run/turn/call", Content: "first"},
				model.ToolResultPart{ToolUseID: "t1", Content: "second"},
			},
		},
		{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "next question"}},
		},
	}, nil, false)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	require.Len(t, messages[0].Content, 2)
	require.Len(t, messages[1].Content, 2)
	// A later user message stays after the tool results it follows, so the
	// results still lead the user turn when the provider joins the two.
	require.Equal(t, sdk.MessageParamRoleUser, messages[2].Role)
	require.Len(t, messages[2].Content, 1)
	require.Equal(t, "next question", messages[2].Content[0].OfText.Text)

	require.Equal(t, "t2", messages[0].Content[0].OfToolUse.ID)
	require.Equal(t, "t1", messages[0].Content[1].OfToolUse.ID)
	require.Equal(t, "t2", messages[1].Content[0].OfToolResult.ToolUseID)
	require.Equal(t, "t1", messages[1].Content[1].OfToolResult.ToolUseID)
}

func TestEncodeMessagesImages(t *testing.T) {
	imageBytes := []byte("image bytes")
	tests := []struct {
		name      string
		format    model.ImageFormat
		mediaType sdk.Base64ImageSourceMediaType
	}{
		{
			name:      "PNG",
			format:    model.ImageFormatPNG,
			mediaType: sdk.Base64ImageSourceMediaTypeImagePNG,
		},
		{
			name:      "JPEG",
			format:    model.ImageFormatJPEG,
			mediaType: sdk.Base64ImageSourceMediaTypeImageJPEG,
		},
		{
			name:      "GIF",
			format:    model.ImageFormatGIF,
			mediaType: sdk.Base64ImageSourceMediaTypeImageGIF,
		},
		{
			name:      "WebP",
			format:    model.ImageFormatWEBP,
			mediaType: sdk.Base64ImageSourceMediaTypeImageWebP,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			messages, _, err := encodeMessages([]*model.Message{{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{model.ImagePart{
					Format: test.format,
					Bytes:  imageBytes,
				}},
			}}, nil, false)

			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].Content, 1)
			image := messages[0].Content[0].OfImage
			require.NotNil(t, image)
			source := image.Source.OfBase64
			require.NotNil(t, source)
			require.Equal(t, test.mediaType, source.MediaType)
			require.Equal(t, base64.StdEncoding.EncodeToString(imageBytes), source.Data)
		})
	}
}

func TestEncodeMessagesPreservesMixedTextImageOrder(t *testing.T) {
	messages, _, err := encodeMessages([]*model.Message{{
		Role: model.ConversationRoleUser,
		Parts: []model.Part{
			model.TextPart{Text: "front view"},
			model.ImagePart{Format: model.ImageFormatPNG, Bytes: []byte("front")},
			model.TextPart{Text: "side view"},
			model.ImagePart{Format: model.ImageFormatJPEG, Bytes: []byte("side")},
		},
	}}, nil, false)

	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].Content, 4)
	require.NotNil(t, messages[0].Content[0].OfText)
	require.NotNil(t, messages[0].Content[1].OfImage)
	require.NotNil(t, messages[0].Content[1].OfImage.Source.OfBase64)
	require.NotNil(t, messages[0].Content[2].OfText)
	require.NotNil(t, messages[0].Content[3].OfImage)
	require.NotNil(t, messages[0].Content[3].OfImage.Source.OfBase64)
	require.Equal(t, "front view", messages[0].Content[0].OfText.Text)
	require.Equal(
		t,
		base64.StdEncoding.EncodeToString([]byte("front")),
		messages[0].Content[1].OfImage.Source.OfBase64.Data,
	)
	require.Equal(t, "side view", messages[0].Content[2].OfText.Text)
	require.Equal(
		t,
		base64.StdEncoding.EncodeToString([]byte("side")),
		messages[0].Content[3].OfImage.Source.OfBase64.Data,
	)
}

func TestEncodeMessagesRejectsInvalidImages(t *testing.T) {
	tests := []struct {
		name    string
		role    model.ConversationRole
		format  model.ImageFormat
		wantErr string
	}{
		{
			name:    "system role",
			role:    model.ConversationRoleSystem,
			format:  model.ImageFormatPNG,
			wantErr: "anthropic: image parts are only supported in user messages (role=system)",
		},
		{
			name:    "assistant role",
			role:    model.ConversationRoleAssistant,
			format:  model.ImageFormatPNG,
			wantErr: "anthropic: image parts are only supported in user messages (role=assistant)",
		},
		{
			name:    "unsupported format",
			role:    model.ConversationRoleUser,
			format:  model.ImageFormat("bmp"),
			wantErr: `anthropic: unsupported image format "bmp"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := encodeMessages([]*model.Message{{
				Role: test.role,
				Parts: []model.Part{model.ImagePart{
					Format: test.format,
					Bytes:  []byte("image bytes"),
				}},
			}}, nil, false)

			require.EqualError(t, err, test.wantErr)
		})
	}
}

func TestEncodeMessagesThinkingVariants(t *testing.T) {
	tests := []struct {
		name    string
		part    model.ThinkingPart
		wantErr string
	}{
		{
			name: "signed plaintext",
			part: model.ThinkingPart{Text: "reasoning", Signature: "sig", Final: true},
		},
		{
			name: "redacted",
			part: model.ThinkingPart{Redacted: []byte("opaque"), Final: true},
		},
		{
			name:    "missing signature",
			part:    model.ThinkingPart{Text: "reasoning", Final: true},
			wantErr: "anthropic: thinking part must contain exactly signed content or redacted content",
		},
		{
			name: "mixed variants",
			part: model.ThinkingPart{
				Text:      "reasoning",
				Signature: "sig",
				Redacted:  []byte("opaque"),
				Final:     true,
			},
			wantErr: "anthropic: thinking part must contain exactly signed content or redacted content",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := encodeMessages([]*model.Message{{
				Role:  model.ConversationRoleAssistant,
				Parts: []model.Part{test.part},
			}}, nil, false)

			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// A recovery request that would end on replayed assistant text gains one fixed
// user turn. Without the marker, or when the request already ends in user
// input, the encoded conversation is unchanged.
// TestRecoveryContinuationReplay owns the recovery continuation contract. A
// marked recovery request that would end on assistant text gains one fixed user
// turn; the accepted response records it; later requests replay that turn so
// the messages before the accepted response match the retry exactly.
func TestRecoveryContinuationReplay(t *testing.T) {
	raw, err := NewProvider(&stubMessagesClient{}, Options{DefaultModel: "claude-opus-5"})
	require.NoError(t, err)
	provider := raw.(*provider)
	lookup := &model.ToolDefinition{
		Name: "lookup", Description: "Look up a record.",
		Input: mustAnthropicToolInput(t, rawjson.Message(`{"type":"object","additionalProperties":false}`)),
	}
	question := &model.Message{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "question"}}}
	call := &model.Message{Role: model.ConversationRoleAssistant, Parts: []model.Part{
		model.ToolUsePart{ID: "tu1", Name: "lookup", Input: rawjson.Message(`{}`)},
	}}
	result := &model.Message{Role: model.ConversationRoleUser, Parts: []model.Part{
		model.ToolResultPart{ToolUseID: "tu1", Content: "found"},
	}}
	published := &model.Message{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.TextPart{Text: "published note"}}}
	instruction := func(meta map[string]any) *model.Message {
		return &model.Message{
			Role:  model.ConversationRoleSystem,
			Parts: []model.Part{model.TextPart{Text: "<system-reminder>correction</system-reminder>"}},
			Meta:  meta,
		}
	}
	marked := map[string]any{modelmetadata.RecoveryResume: true}
	encode := func(messages ...*model.Message) (*encodedRequest, error) {
		return provider.encodeRequest(t.Context(), &model.Request{
			MaxTokens: 128, Messages: messages, Tools: []*model.ToolDefinition{lookup},
		})
	}
	user, assistant := sdk.MessageParamRoleUser, sdk.MessageParamRoleAssistant
	tests := []struct {
		name      string
		messages  []*model.Message
		roles     []sdk.MessageParamRole
		continued bool
		wantErr   string
	}{
		{
			name:      "recovery after published text",
			messages:  []*model.Message{question, call, result, instruction(marked), published},
			roles:     []sdk.MessageParamRole{user, assistant, user, assistant, user},
			continued: true,
		},
		{
			name:      "finalization instruction after published text",
			messages:  []*model.Message{question, call, result, published, instruction(marked)},
			roles:     []sdk.MessageParamRole{user, assistant, user, assistant, user},
			continued: true,
		},
		{
			name:     "recovery ending in tool result",
			messages: []*model.Message{question, call, result, instruction(marked)},
			roles:    []sdk.MessageParamRole{user, assistant, user},
		},
		{
			name:     "assistant turn without recovery",
			messages: []*model.Message{question, call, result, instruction(nil), published},
			roles:    []sdk.MessageParamRole{user, assistant, user, assistant},
		},
		{
			name:     "malformed marker",
			messages: []*model.Message{question, instruction(map[string]any{modelmetadata.RecoveryResume: "yes"}), published},
			wantErr:  "anthropic: recovery_resume_v1 must be true",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			enc, err := encode(test.messages...)
			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			roles := make([]sdk.MessageParamRole, len(enc.messages))
			for i, message := range enc.messages {
				roles[i] = message.Role
			}
			require.Equal(t, test.roles, roles)
			require.Len(t, enc.system, 1)
			require.Equal(t, "<system-reminder>correction</system-reminder>", enc.system[0].Text)
			require.Equal(t, test.continued, enc.continued)
			if test.continued {
				last := enc.messages[len(enc.messages)-1]
				require.Len(t, last.Content, 1)
				require.NotNil(t, last.Content[0].OfText)
				require.Equal(t, recoveryContinuation, last.Content[0].OfText.Text)
			}
		})
	}

	// Reject, retry, accept thinking with a tool call, then send its result.
	retry, err := encode(question, call, result, instruction(marked), published)
	require.NoError(t, err)
	acceptedTurn := &sdk.Message{
		StopReason: sdk.StopReasonToolUse,
		Content: []sdk.ContentBlockUnion{
			{Type: "thinking", Signature: "sig"},
			{Type: "tool_use", ID: "tu2", Name: "lookup", Input: json.RawMessage(`{}`)},
		},
	}
	accepted, err := translateSearchResponse(acceptedTurn, retry)
	require.NoError(t, err)
	require.Len(t, accepted.Content, 1)
	saved, err := json.Marshal(accepted.Content[0])
	require.NoError(t, err)
	var stored model.Message
	require.NoError(t, json.Unmarshal(saved, &stored))
	answered := &model.Message{Role: model.ConversationRoleUser, Parts: []model.Part{
		model.ToolResultPart{ToolUseID: "tu2", Content: "found again"},
	}}
	next, err := encode(question, call, result, published, &stored, answered)
	require.NoError(t, err)
	require.False(t, next.continued)
	require.Len(t, next.messages, len(retry.messages)+2)
	want, err := json.Marshal(retry.messages)
	require.NoError(t, err)
	got, err := json.Marshal(next.messages[:len(retry.messages)])
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))
	require.NotNil(t, next.messages[len(retry.messages)].Content[0].OfThinking)

	// Only a response to a continued request records the turn.
	plain, err := translateSearchResponse(acceptedTurn, next)
	require.NoError(t, err)
	require.NotContains(t, plain.Content[0].Meta, recoveryContinuationKey)
	stored.Meta[recoveryContinuationKey] = "yes"
	_, err = encode(question, call, result, published, &stored, answered)
	require.EqualError(t, err, "anthropic: "+recoveryContinuationKey+" must be true")
}

func TestEncodeMessagesUserDocuments(t *testing.T) {
	t.Parallel()
	stub := &stubMessagesClient{
		countResp: &sdk.MessageTokensCount{InputTokens: 10},
		resp: &sdk.Message{
			Content:    []sdk.ContentBlockUnion{{Type: "text", Text: "done"}},
			StopReason: sdk.StopReasonEndTurn,
			Usage:      mustAnthropicUsage(t, `{"input_tokens":10,"output_tokens":5}`),
		},
	}
	client, err := New(stub, Options{DefaultModel: "anthropic.claude-sonnet-5", MaxTokens: 128})
	require.NoError(t, err)
	req := &model.Request{ModelClass: model.ModelClassDefault, Messages: []*model.Message{{
		Role: model.ConversationRoleUser,
		Parts: []model.Part{
			model.TextPart{Text: "Compare"},
			model.DocumentPart{Name: "manual", Format: model.DocumentFormatPDF, Bytes: []byte{1, 2}},
			model.ImagePart{Format: model.ImageFormatPNG, Bytes: []byte("photo")},
			model.DocumentPart{Name: "notes", Format: model.DocumentFormatTXT, Bytes: []byte("notes")},
			model.CacheCheckpointPart{},
			model.TextPart{Text: "Question"},
		},
	}}}
	_, err = client.CountTokens(t.Context(), req)
	require.NoError(t, err)
	messages := stub.lastCountParams.Messages
	require.Len(t, messages, 1)
	_, err = client.Complete(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, messages, stub.lastParams.Messages)
	stub.lastParams = sdk.MessageNewParams{}
	stream, err := client.Stream(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Equal(t, messages, stub.lastParams.Messages)
	blocks := messages[0].Content
	require.Len(t, blocks, 5)
	for i, block := range blocks {
		// Only the document before the checkpoint ends the cached prefix.
		require.Equal(t, i == 3, block.GetCacheControl().Type == "ephemeral", "block %d", i)
	}
	require.Equal(t, "Compare", blocks[0].OfText.Text)
	require.Equal(t, "Question", blocks[4].OfText.Text)
	require.Equal(t, "manual", blocks[1].OfDocument.Title.Value)
	require.Equal(t, "notes", blocks[3].OfDocument.Title.Value)
	require.Equal(t, "AQI=", blocks[1].OfDocument.Source.OfBase64.Data)
	require.NotNil(t, blocks[2].OfImage)
	require.Equal(t, "notes", blocks[3].OfDocument.Source.OfText.Data)
}

func TestEncodeMessagesCacheCheckpointPlacement(t *testing.T) {
	t.Parallel()
	text := model.TextPart{Text: "Read"}
	for _, test := range []struct {
		name    string
		role    model.ConversationRole
		before  []model.Part
		wantErr string
	}{
		{"text", model.ConversationRoleUser, []model.Part{text}, ""},
		{"PDF", model.ConversationRoleUser, []model.Part{model.DocumentPart{Format: model.DocumentFormatPDF, Bytes: []byte{1}}}, ""},
		{"image", model.ConversationRoleUser, []model.Part{model.ImagePart{Format: model.ImageFormatPNG, Bytes: []byte{1}}}, ""},
		{"tool result", model.ConversationRoleUser, []model.Part{model.ToolResultPart{ToolUseID: "t1", Content: "found"}}, ""},
		{"nothing before", model.ConversationRoleUser, nil, "anthropic: cache checkpoint must follow content in the same user message"},
		{"assistant", model.ConversationRoleAssistant, []model.Part{text}, "anthropic: unsupported assistant message part model.CacheCheckpointPart"},
		{"system", model.ConversationRoleSystem, []model.Part{text}, "anthropic: unsupported system message part model.CacheCheckpointPart"},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages, _, err := encodeMessages([]*model.Message{{
				Role:  test.role,
				Parts: append(test.before, model.CacheCheckpointPart{}),
			}}, nil, false)
			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, messages[0].Content, 1)
			require.Equal(t, sdk.NewCacheControlEphemeralParam(), *messages[0].Content[0].GetCacheControl())
		})
	}
}

func TestEncodeMessagesRejectsUnsupportedDocuments(t *testing.T) {
	t.Parallel()
	const source = "anthropic: document requires uploaded bytes as its only source"
	const citations = "anthropic: document citation options are unsupported"
	for _, test := range []struct {
		part model.DocumentPart
		want string
	}{
		{model.DocumentPart{Format: model.DocumentFormatPDF}, source},
		{model.DocumentPart{Format: model.DocumentFormatCSV, Bytes: []byte("a,b")}, "anthropic: unsupported document format \"csv\""},
		{model.DocumentPart{Format: model.DocumentFormatTXT, Bytes: []byte{0xff}}, "anthropic: document text must be valid UTF-8"},
		{model.DocumentPart{Bytes: []byte{1}, URI: "https://example.org/file"}, source},
		{model.DocumentPart{Bytes: []byte{1}, Text: "alternate"}, source},
		{model.DocumentPart{Bytes: []byte{1}, Chunks: []string{"alternate"}}, source},
		{model.DocumentPart{Bytes: []byte{1}, Cite: true}, citations},
		{model.DocumentPart{Bytes: []byte{1}, Context: "detail"}, citations},
	} {
		messages, _, err := encodeMessages([]*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "Read"}, test.part},
		}}, nil, false)
		require.EqualError(t, err, test.want)
		require.Empty(t, messages)
	}
	_, _, err := encodeMessages([]*model.Message{{
		Role:  model.ConversationRoleAssistant,
		Parts: []model.Part{model.DocumentPart{Format: model.DocumentFormatPDF, Bytes: []byte{1}}},
	}}, nil, false)
	require.EqualError(t, err, "anthropic: documents require a user message")
}
