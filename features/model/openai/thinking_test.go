// These tests verify the provider-neutral ThinkingOptions contract on both
// direct OpenAI Responses and Bedrock Responses transports across unary,
// streaming, and local token-counting paths.
package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
)

func TestResponsesSDKThinkingTranslation(t *testing.T) {
	tests := []struct {
		name               string
		thinking           *model.ThinkingOptions
		wantReasoning      string
		reasoningRequested bool
	}{
		{
			name:               "nil",
			thinking:           nil,
			wantReasoning:      "",
			reasoningRequested: false,
		},
		{
			name:               "default_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
			wantReasoning:      "",
			reasoningRequested: false,
		},
		{
			name:               "default_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			wantReasoning:      `{"summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "none",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			wantReasoning:      `{"effort":"none"}`,
			reasoningRequested: false,
		},
		{
			name:               "minimal_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal},
			wantReasoning:      `{"effort":"minimal"}`,
			reasoningRequested: true,
		},
		{
			name:               "minimal_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal, Summaries: true},
			wantReasoning:      `{"effort":"minimal","summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "low_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortLow},
			wantReasoning:      `{"effort":"low"}`,
			reasoningRequested: true,
		},
		{
			name:               "low_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortLow, Summaries: true},
			wantReasoning:      `{"effort":"low","summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "medium_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMedium},
			wantReasoning:      `{"effort":"medium"}`,
			reasoningRequested: true,
		},
		{
			name:               "medium_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMedium, Summaries: true},
			wantReasoning:      `{"effort":"medium","summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "high_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
			wantReasoning:      `{"effort":"high"}`,
			reasoningRequested: true,
		},
		{
			name:               "high_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
			wantReasoning:      `{"effort":"high","summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "xhigh_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortXHigh},
			wantReasoning:      `{"effort":"xhigh"}`,
			reasoningRequested: true,
		},
		{
			name:               "xhigh_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortXHigh, Summaries: true},
			wantReasoning:      `{"effort":"xhigh","summary":"auto"}`,
			reasoningRequested: true,
		},
		{
			name:               "max_no_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMax},
			wantReasoning:      `{"effort":"max"}`,
			reasoningRequested: true,
		},
		{
			name:               "max_with_summaries",
			thinking:           &model.ThinkingOptions{Effort: model.ThinkingEffortMax, Summaries: true},
			wantReasoning:      `{"effort":"max","summary":"auto"}`,
			reasoningRequested: true,
		},
	}

	for _, bedrock := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			for _, tt := range tests {
				t.Run(fmt.Sprintf("bedrock_%t/stream_%t/%s", bedrock, streaming, tt.name), func(t *testing.T) {
					var body []byte
					client := newReplayTestClient(t, bedrock, Options{Temperature: 0.4}, bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						var err error
						body, err = io.ReadAll(req.Body)
						if err != nil {
							return nil, err
						}
						return replayTestResponse(bedrockReasoning, streaming), nil
					}))
					request := &model.Request{
						Messages:  []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Answer briefly."}}}},
						MaxTokens: 100,
						Thinking:  tt.thinking,
					}
					_, err := completeReplayTest(t, client, request, streaming)
					require.NoError(t, err)

					var wire struct {
						Reasoning       json.RawMessage `json:"reasoning"`
						Temperature     *float64        `json:"temperature"`
						MaxOutputTokens int             `json:"max_output_tokens"`
						Include         []string        `json:"include"`
					}
					require.NoError(t, json.Unmarshal(body, &wire))
					if tt.wantReasoning == "" {
						assert.Empty(t, wire.Reasoning)
					} else {
						assert.JSONEq(t, tt.wantReasoning, string(wire.Reasoning))
					}
					assert.Equal(t, 100, wire.MaxOutputTokens)
					assert.Equal(t, []string{"reasoning.encrypted_content"}, wire.Include)
					if tt.reasoningRequested {
						assert.Nil(t, wire.Temperature)
					} else {
						require.NotNil(t, wire.Temperature)
						assert.Equal(t, float64(float32(0.4)), *wire.Temperature) //nolint:testifylint // Exact float32-to-float64 conversion must match SDK encoding.
					}
				})
			}
		}
	}
}

func TestResponsesSDKThinkingTemperatureRules(t *testing.T) {
	tests := []struct {
		name     string
		thinking *model.ThinkingOptions
		wantErr  bool
	}{
		{name: "nil", thinking: nil, wantErr: false},
		{name: "default_no_summaries", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault}, wantErr: false},
		{name: "none", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone}, wantErr: false},
		{name: "default_with_summaries", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true}, wantErr: true},
		{name: "minimal", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal}, wantErr: true},
		{name: "high", thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body []byte
			calls := 0
			client := newReplayTestClient(t, false, Options{}, bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var err error
				body, err = io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				return replayTestResponse(bedrockReasoning, false), nil
			}))
			req := &model.Request{
				Messages:    []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Answer briefly."}}}},
				Temperature: 0.2,
				Thinking:    tt.thinking,
			}
			_, err := client.Complete(t.Context(), req)
			if tt.wantErr {
				require.ErrorContains(t, err, "temperature is not supported when reasoning is requested")
				assert.Zero(t, calls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			var wire struct {
				Temperature *float64 `json:"temperature"`
			}
			require.NoError(t, json.Unmarshal(body, &wire))
			require.NotNil(t, wire.Temperature)
			assert.Equal(t, float64(float32(0.2)), *wire.Temperature) //nolint:testifylint // Exact float32-to-float64 conversion must match SDK encoding.
		})
	}
}

func TestResponsesSDKThinkingPreservesProviderError(t *testing.T) {
	for _, bedrock := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("bedrock_%t/stream_%t", bedrock, streaming), func(t *testing.T) {
				calls := 0
				client := newReplayTestClient(t, bedrock, Options{}, bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					assert.Contains(t, string(body), `"model":"us.amazon.ergo-1.0"`)
					assert.Contains(t, string(body), `"effort":"none"`)
					response := bedrockJSONResponse(`{"error":{"code":"unsupported_value","message":"Model us.amazon.ergo-1.0 does not support reasoning effort none."}}`)
					response.StatusCode = http.StatusBadRequest
					return response, nil
				}))
				request := &model.Request{
					Model:    "us.amazon.ergo-1.0",
					Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Answer briefly."}}}},
					Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
				}
				_, err := completeReplayTest(t, client, request, streaming)
				require.Error(t, err)
				require.NotErrorIs(t, err, model.ErrThinkingUnsupported)
				providerError, ok := model.AsProviderError(err)
				require.True(t, ok)
				assert.Contains(t, providerError.Error(), "Model us.amazon.ergo-1.0 does not support reasoning effort none.")
				assert.Equal(t, 1, calls)
			})
		}
	}
}

func TestEncodeThinkingRejectsUnsupportedEffort(t *testing.T) {
	_, err := encodeThinking(&model.ThinkingOptions{Effort: model.ThinkingEffort("turbo")}, "gpt-5")
	require.ErrorIs(t, err, model.ErrThinkingUnsupported)
	assert.Contains(t, err.Error(), `openai: model "gpt-5" does not support thinking effort "turbo"`)
}

func TestBedrockCountTokensOmitsThinkingEffort(t *testing.T) {
	client := newBedrockTestClient(t, bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("counting must not call HTTP")
	}))
	baseReq := bedrockTestRequest()
	baseReq.Thinking = &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true}
	baseCount, err := client.CountTokens(t.Context(), baseReq)
	require.NoError(t, err)

	for _, effort := range []model.ThinkingEffort{
		model.ThinkingEffortMinimal,
		model.ThinkingEffortLow,
		model.ThinkingEffortMedium,
		model.ThinkingEffortHigh,
		model.ThinkingEffortXHigh,
		model.ThinkingEffortMax,
	} {
		t.Run(string(effort), func(t *testing.T) {
			req := bedrockTestRequest()
			req.Thinking = &model.ThinkingOptions{Effort: effort, Summaries: true}
			got, err := client.CountTokens(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, baseCount.InputTokens, got.InputTokens)
		})
	}
}
