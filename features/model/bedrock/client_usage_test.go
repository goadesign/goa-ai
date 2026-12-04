package bedrock

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
)

func TestBedrockOutputLimited(t *testing.T) {
	tests := []struct {
		name   string
		reason brtypes.StopReason
		want   bool
	}{
		{name: "maximum output tokens", reason: brtypes.StopReasonMaxTokens, want: true},
		{name: "model context exhausted", reason: brtypes.StopReasonModelContextWindowExceeded, want: true},
		{name: "natural end", reason: brtypes.StopReasonEndTurn},
		{name: "tool use", reason: brtypes.StopReasonToolUse},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, bedrockOutputLimited(test.reason))
		})
	}
}

// TestTranslateResponseReportsDisjointCountsAndReasoning verifies the Converse
// usage mapping. Converse already reports inputTokens without cached input, so
// the counts map one to one and add up to the provider's own total. The
// reasoning split comes from the model's native usage, which names it
// differently per vendor.
func TestTranslateResponseReportsDisjointCountsAndReasoning(t *testing.T) {
	var (
		inTokens   int32 = 31
		outTokens  int32 = 504
		cacheRead  int32 = 40
		cacheWrite int32 = 19687
		total      int32 = 31 + 504 + 40 + 19687
	)
	for _, tc := range []struct {
		name   string
		native map[string]any
		want   int
	}{
		{
			name:   "Claude",
			native: map[string]any{"usage": map[string]any{"output_tokens_details": map[string]any{"thinking_tokens": 363}}},
			want:   363,
		},
		{
			name:   "Ergo",
			native: map[string]any{"usage": map[string]any{"output_tokens_details": map[string]any{"reasoning_tokens": 122}}},
			want:   122,
		},
		{name: "model returned no split"},
		{name: "split has another shape", native: map[string]any{"usage": "unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := &bedrockruntime.ConverseOutput{
				StopReason: brtypes.StopReasonMaxTokens,
				Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
					Role:    brtypes.ConversationRoleAssistant,
					Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "done"}},
				}},
				Usage: &brtypes.TokenUsage{
					InputTokens:           &inTokens,
					OutputTokens:          &outTokens,
					TotalTokens:           &total,
					CacheReadInputTokens:  &cacheRead,
					CacheWriteInputTokens: &cacheWrite,
				},
			}
			if tc.native != nil {
				output.AdditionalModelResponseFields = document.NewLazyDocument(tc.native)
			}

			resp, err := translateResponse(output, map[string]string{}, "test-model", model.ModelClassDefault)

			require.NoError(t, err)
			require.Equal(t, model.TokenUsage{
				Model:            "test-model",
				ModelClass:       model.ModelClassDefault,
				InputTokens:      int(inTokens),
				OutputTokens:     int(outTokens),
				CacheReadTokens:  int(cacheRead),
				CacheWriteTokens: int(cacheWrite),
				ReasoningTokens:  tc.want,
			}, resp.Usage)
			// The model client derives the stored total; it matches Bedrock's.
			require.Equal(t, int(total), resp.Usage.BilledTokens())
			require.True(t, resp.OutputLimited)
		})
	}
}

// TestConverseRequestsNativeReasoningUsage verifies that unary and streaming
// requests ask Bedrock for the model's reasoning-token split, and that Nova,
// whose reasoning this adapter does not translate, is not asked.
func TestConverseRequestsNativeReasoningUsage(t *testing.T) {
	for _, tc := range []struct {
		modelID string
		want    []string
	}{
		{modelID: "us.anthropic.claude-opus-4-8", want: []string{"/usage/output_tokens_details"}},
		{modelID: "global.amazon.ergo-1.0", want: []string{"/usage/output_tokens_details"}},
		{modelID: "amazon.nova-2-lite-v1:0"},
	} {
		t.Run(tc.modelID, func(t *testing.T) {
			client := &provider{defaultModel: tc.modelID}
			req := &model.Request{Messages: []*model.Message{{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "hello"}},
			}}}
			parts, err := client.prepareRequest(req)
			require.NoError(t, err)

			unary, err := client.buildConverseInput(parts, req)
			require.NoError(t, err)
			stream, err := client.buildConverseStreamInput(parts, req)
			require.NoError(t, err)

			require.Equal(t, tc.want, unary.AdditionalModelResponseFieldPaths)
			require.Equal(t, tc.want, stream.AdditionalModelResponseFieldPaths)
		})
	}
}

func TestCompleteRejectsMissingToolCallIDWithUsage(t *testing.T) {
	inTokens := int32(7)
	outTokens := int32(2)
	totalTokens := int32(9)
	runtime := &recordingConverseRuntime{output: &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonToolUse,
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role: brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{
				&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
					Name:  strPtr("lookup"),
					Input: smithyDocumentFromJSON(t, `{"id":"a"}`),
				}},
			},
		}},
		Usage: &brtypes.TokenUsage{
			InputTokens:  &inTokens,
			OutputTokens: &outTokens,
			TotalTokens:  &totalTokens,
		},
	}}
	client := &provider{defaultModel: "amazon.nova-pro-v1:0", runtime: runtime}

	response, err := client.Complete(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "look up a"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "lookup",
			Description: "Look up a value.",
			Input:       mustBedrockToolInput(t, rawjson.Message(`{"type":"object"}`)),
		}},
	})

	require.Nil(t, response)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "response tool use block missing ID")
	require.Equal(t, &model.TokenUsage{
		Model:        "amazon.nova-pro-v1:0",
		InputTokens:  7,
		OutputTokens: 2,
		TotalTokens:  9,
	}, validationErr.Usage())
}
