package bedrock

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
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
// the counts map one to one. The raw response preserves the reported total.
// The reasoning split comes from the model's native usage.
func TestTranslateResponseReportsDisjointCountsAndReasoning(t *testing.T) {
	var (
		inTokens   int32 = 31
		outTokens  int32 = 504
		cacheRead  int32 = 40
		cacheWrite int32 = 19687
		total      int32 = 31 + 504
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
				TotalTokens:      int(total),
				CacheReadTokens:  int(cacheRead),
				CacheWriteTokens: int(cacheWrite),
				ReasoningTokens:  tc.want,
			}, resp.Usage)
			require.Equal(t, int(total+cacheRead+cacheWrite), resp.Usage.BilledTokens())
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

// TestIncompleteConverseUsagePreservesMeasuredTotal verifies that incomplete
// Bedrock Converse usage keeps measured TotalTokens by recording the
// total-(input+output) remainder as UnclassifiedTokens. Complete reports never
// invent unclassified tokens from an inflated total. Unary Complete and
// streaming ConverseStream both go through model.NewClient so UsageChunk and
// Response.Usage stay identical after the client rewrites TotalTokens.
func TestIncompleteConverseUsagePreservesMeasuredTotal(t *testing.T) {
	modelID := "amazon.nova-pro-v1:0"
	tests := []struct {
		name       string
		usage      *brtypes.TokenUsage
		want       model.TokenUsage
		incomplete bool
	}{
		{
			name: "missing input with output only",
			usage: &brtypes.TokenUsage{
				OutputTokens: int32Ptr(10),
				TotalTokens:  int32Ptr(250),
			},
			want: model.TokenUsage{
				Model:              modelID,
				ModelClass:         model.ModelClassDefault,
				OutputTokens:       10,
				UnclassifiedTokens: 240,
				TotalTokens:        250,
			},
			incomplete: true,
		},
		{
			name: "missing input with cache read",
			usage: &brtypes.TokenUsage{
				CacheReadInputTokens: int32Ptr(20),
				OutputTokens:         int32Ptr(10),
				TotalTokens:          int32Ptr(250),
			},
			want: model.TokenUsage{
				Model:              modelID,
				ModelClass:         model.ModelClassDefault,
				OutputTokens:       10,
				CacheReadTokens:    20,
				UnclassifiedTokens: 240,
				TotalTokens:        270,
			},
			incomplete: true,
		},
		{
			name: "missing output",
			usage: &brtypes.TokenUsage{
				InputTokens: int32Ptr(40),
				TotalTokens: int32Ptr(100),
			},
			want: model.TokenUsage{
				Model:              modelID,
				ModelClass:         model.ModelClassDefault,
				InputTokens:        40,
				UnclassifiedTokens: 60,
				TotalTokens:        100,
			},
			incomplete: true,
		},
		{
			name: "total only",
			usage: &brtypes.TokenUsage{
				TotalTokens: int32Ptr(50),
			},
			want: model.TokenUsage{
				Model:              modelID,
				ModelClass:         model.ModelClassDefault,
				UnclassifiedTokens: 50,
				TotalTokens:        50,
			},
			incomplete: true,
		},
		{
			name: "complete with inflated total",
			usage: &brtypes.TokenUsage{
				InputTokens:  int32Ptr(10),
				OutputTokens: int32Ptr(5),
				TotalTokens:  int32Ptr(100),
			},
			want: model.TokenUsage{
				Model:        modelID,
				ModelClass:   model.ModelClassDefault,
				InputTokens:  10,
				OutputTokens: 5,
				TotalTokens:  15,
			},
		},
	}

	req := &model.Request{
		ModelClass: model.ModelClassDefault,
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/unary", func(t *testing.T) {
			runtime := &recordingConverseRuntime{output: textConverseOutput(tc.usage)}
			client, err := model.NewClient(&provider{defaultModel: modelID, runtime: runtime})
			require.NoError(t, err)

			resp, err := client.Complete(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.Usage)
			assert.Equal(t, !tc.incomplete, resp.UsageReported)
			assert.Equal(t, tc.incomplete, resp.UsageIncomplete)
		})

		t.Run(tc.name+"/stream", func(t *testing.T) {
			client, err := model.NewClient(&incompleteUsageStreamProvider{
				modelID: modelID,
				usage:   tc.usage,
			})
			require.NoError(t, err)

			stream, err := client.Stream(t.Context(), req)
			require.NoError(t, err)
			defer func() { require.NoError(t, stream.Close()) }()

			var usageChunk *model.TokenUsage
			for {
				chunk, recvErr := stream.Recv()
				if errors.Is(recvErr, io.EOF) {
					break
				}
				require.NoError(t, recvErr)
				if uc, ok := chunk.(model.UsageChunk); ok {
					copied := uc.Usage
					usageChunk = &copied
				}
			}
			require.NotNil(t, usageChunk)
			assert.Equal(t, tc.want, *usageChunk)
			require.NotNil(t, stream.Response())
			assert.Equal(t, tc.want, stream.Response().Usage)
			assert.Equal(t, *usageChunk, stream.Response().Usage)
			assert.Equal(t, !tc.incomplete, stream.Response().UsageReported)
			assert.Equal(t, tc.incomplete, stream.Response().UsageIncomplete)
		})
	}
}

// TestBedrockUnclassifiedTokensRejectsNegativeCounts verifies that malformed
// negative provider counts never invent unclassified remainders or overflow
// math.MaxInt-in before model.NewClient rejects the snapshot.
func TestBedrockUnclassifiedTokensRejectsNegativeCounts(t *testing.T) {
	incomplete := &brtypes.TokenUsage{TotalTokens: int32Ptr(10)}
	tests := []struct {
		name         string
		usage        *brtypes.TokenUsage
		in, out, tot int
	}{
		{name: "negative output", usage: incomplete, out: -5, tot: 10},
		{name: "negative input", usage: incomplete, in: -1, tot: 10},
		{name: "non-positive total", usage: incomplete, out: 3, tot: 0},
		{name: "negative total", usage: incomplete, out: 3, tot: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Zero(t, bedrockUnclassifiedTokens(tc.usage, tc.in, tc.out, tc.tot))
		})
	}
}

func int32Ptr(v int32) *int32 { return &v }

func textConverseOutput(usage *brtypes.TokenUsage) *bedrockruntime.ConverseOutput {
	return &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role:    brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "ok"}},
		}},
		Usage: usage,
	}
}

// incompleteUsageStreamProvider feeds model.NewClient a Bedrock streamer with
// fixed metadata usage. Complete is unused by the stream cases.
type incompleteUsageStreamProvider struct {
	modelID string
	usage   *brtypes.TokenUsage
}

func (p *incompleteUsageStreamProvider) Complete(
	context.Context,
	*model.Request,
) (*model.Response, error) {
	return nil, errors.New("complete is not used by incomplete usage stream tests")
}

func (p *incompleteUsageStreamProvider) Stream(
	ctx context.Context,
	req *model.Request,
) (model.Streamer, error) {
	contract, err := model.NewRequestContract(req)
	if err != nil {
		return nil, err
	}
	index := int32(0)
	events := make(chan brtypes.ConverseStreamOutput, 5)
	events <- &brtypes.ConverseStreamOutputMemberMessageStart{}
	events <- &brtypes.ConverseStreamOutputMemberContentBlockDelta{
		Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: &index,
			Delta:             &brtypes.ContentBlockDeltaMemberText{Value: "ok"},
		},
	}
	events <- &brtypes.ConverseStreamOutputMemberContentBlockStop{
		Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: &index},
	}
	events <- &brtypes.ConverseStreamOutputMemberMessageStop{
		Value: brtypes.MessageStopEvent{StopReason: brtypes.StopReasonEndTurn},
	}
	events <- &brtypes.ConverseStreamOutputMemberMetadata{
		Value: brtypes.ConverseStreamMetadataEvent{Usage: p.usage},
	}
	close(events)
	providerStream := bedrockruntime.NewConverseStreamEventStream(
		func(stream *bedrockruntime.ConverseStreamEventStream) {
			stream.Reader = &nonIdempotentBedrockReader{events: events}
		},
	)
	return newBedrockStreamer(
		ctx,
		providerStream,
		nil,
		p.modelID,
		req.ModelClass,
		nil,
		"",
		nil,
		nil,
		contract,
	), nil
}
