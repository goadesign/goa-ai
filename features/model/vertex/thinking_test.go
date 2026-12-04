// These tests verify the provider-neutral ThinkingOptions translation, local
// ErrThinkingUnsupported rejections, provider error passthrough, and omission
// of thinking effort during CountTokens on Gemini-on-Vertex.
package vertex

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/runtime/agent/model"
)

func TestGeminiThinkingTranslation(t *testing.T) {
	tests := []struct {
		name     string
		modelID  string
		thinking *model.ThinkingOptions
		want     *genai.ThinkingConfig
	}{
		{
			name:     "nil",
			modelID:  "gemini-3.5-flash",
			thinking: nil,
			want:     nil,
		},
		{
			name:     "default_no_summaries",
			modelID:  "gemini-3.5-flash",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
			want:     nil,
		},
		{
			name:     "default_with_summaries",
			modelID:  "gemini-3.1-pro-preview",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			want:     &genai.ThinkingConfig{IncludeThoughts: true},
		},
		{
			name:     "minimal_no_summaries",
			modelID:  "gemini-3.5-flash",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
		},
		{
			name:     "minimal_with_summaries",
			modelID:  "gemini-3-flash-preview",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal, Summaries: true},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal, IncludeThoughts: true},
		},
		{
			name:     "low_no_summaries",
			modelID:  "projects/p/locations/global/publishers/google/models/gemini-3.1-pro-preview",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
		},
		{
			name:     "low_with_summaries",
			modelID:  "gemini-3.8-flash",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow, Summaries: true},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow, IncludeThoughts: true},
		},
		{
			name:     "medium_no_summaries",
			modelID:  "gemini-3.8-flash",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMedium},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMedium},
		},
		{
			name:     "medium_with_summaries",
			modelID:  "gemini-4-argon",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMedium, Summaries: true},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMedium, IncludeThoughts: true},
		},
		{
			name:     "high_no_summaries",
			modelID:  "gemini-4-argon",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh},
		},
		{
			name:     "high_with_summaries",
			modelID:  "gemini-4-argon",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
			want:     &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh, IncludeThoughts: true},
		},
	}

	for _, streaming := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("stream_%t/%s", streaming, tt.name), func(t *testing.T) {
				stub := &stubGenerativeClient{
					resp:         textResp("ok"),
					streamChunks: []*genai.GenerateContentResponse{textResp("ok")},
				}
				client, err := New(stub, Options{DefaultModel: tt.modelID})
				require.NoError(t, err)
				req := &model.Request{
					Messages: []*model.Message{{
						Role:  model.ConversationRoleUser,
						Parts: []model.Part{model.TextPart{Text: "hello"}},
					}},
					Thinking: tt.thinking,
				}
				if !streaming {
					_, err = client.Complete(t.Context(), req)
					require.NoError(t, err)
				} else {
					st, streamErr := client.Stream(t.Context(), req)
					require.NoError(t, streamErr)
					defer func() { assert.NoError(t, st.Close()) }()
					for {
						_, recvErr := st.Recv()
						if errors.Is(recvErr, io.EOF) {
							break
						}
						require.NoError(t, recvErr)
					}
				}
				assert.Equal(t, tt.modelID, stub.lastModel)
				require.NotNil(t, stub.lastConfig)
				assert.Equal(t, tt.want, stub.lastConfig.ThinkingConfig)
				if stub.lastConfig.ThinkingConfig != nil {
					assert.Nil(t, stub.lastConfig.ThinkingConfig.ThinkingBudget)
				}
			})
		}
	}
}

func TestGeminiThinkingLocalRejections(t *testing.T) {
	tests := []struct {
		name    string
		modelID string
		effort  model.ThinkingEffort
	}{
		{name: "none", modelID: "gemini-3.5-flash", effort: model.ThinkingEffortNone},
		{name: "xhigh", modelID: "gemini-3.1-pro-preview", effort: model.ThinkingEffortXHigh},
		{name: "max", modelID: "gemini-4-argon", effort: model.ThinkingEffortMax},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubGenerativeClient{
				resp:         textResp("ok"),
				streamChunks: []*genai.GenerateContentResponse{textResp("ok")},
				countResp:    &genai.CountTokensResponse{TotalTokens: 10},
			}
			client, err := New(stub, Options{DefaultModel: tt.modelID})
			require.NoError(t, err)
			req := &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
				Thinking: &model.ThinkingOptions{Effort: tt.effort},
			}
			wantPrefix := fmt.Sprintf("vertex: model %q does not support thinking effort %q", tt.modelID, tt.effort)

			_, err = client.Complete(t.Context(), req)
			require.ErrorIs(t, err, model.ErrThinkingUnsupported)
			assert.Contains(t, err.Error(), wantPrefix)

			_, err = client.Stream(t.Context(), req)
			require.ErrorIs(t, err, model.ErrThinkingUnsupported)
			assert.Contains(t, err.Error(), wantPrefix)

			_, err = client.CountTokens(t.Context(), req)
			require.ErrorIs(t, err, model.ErrThinkingUnsupported)
			assert.Contains(t, err.Error(), wantPrefix)

			assert.Empty(t, stub.lastModel)
			assert.Zero(t, stub.countCalls)
		})
	}
}

func TestEncodeThinkingRejectsUnknownEffort(t *testing.T) {
	_, err := encodeThinking(&model.ThinkingOptions{Effort: model.ThinkingEffort("turbo")}, "gemini-4-argon")
	require.ErrorIs(t, err, model.ErrThinkingUnsupported)
	assert.Contains(t, err.Error(), `vertex: model "gemini-4-argon" does not support thinking effort "turbo"`)
}

func TestGeminiThinkingPreservesProviderError(t *testing.T) {
	apiErr := genai.APIError{
		Code:    http.StatusBadRequest,
		Status:  "INVALID_ARGUMENT",
		Message: "Thinking level is unsupported: THINKING_LEVEL_MINIMAL",
	}
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_%t", streaming), func(t *testing.T) {
			stub := &stubGenerativeClient{
				err:       apiErr,
				streamErr: apiErr,
			}
			client, err := New(stub, Options{DefaultModel: "gemini-3.8-flash"})
			require.NoError(t, err)
			req := &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
				Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal},
			}
			if !streaming {
				_, err = client.Complete(t.Context(), req)
			} else {
				var st *model.ValidatedStream
				st, err = client.Stream(t.Context(), req)
				if err == nil {
					defer func() { assert.NoError(t, st.Close()) }()
					for {
						_, recvErr := st.Recv()
						if recvErr != nil {
							err = recvErr
							break
						}
					}
				}
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, model.ErrThinkingUnsupported)
			providerErr, ok := model.AsProviderError(err)
			require.True(t, ok)
			assert.Equal(t, http.StatusBadRequest, providerErr.HTTPStatus())
			assert.Contains(t, providerErr.Error(), "Thinking level is unsupported: THINKING_LEVEL_MINIMAL")
			require.NotNil(t, stub.lastConfig)
			require.NotNil(t, stub.lastConfig.ThinkingConfig)
			assert.Equal(t, genai.ThinkingLevelMinimal, stub.lastConfig.ThinkingConfig.ThinkingLevel)
		})
	}
}

func TestCountTokensOmitsThinkingEffort(t *testing.T) {
	tests := []struct {
		name     string
		thinking *model.ThinkingOptions
		want     *genai.ThinkingConfig
	}{
		{
			name:     "nil",
			thinking: nil,
			want:     nil,
		},
		{
			name:     "high_without_summaries",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
			want:     nil,
		},
		{
			name:     "high_with_summaries",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
			want:     &genai.ThinkingConfig{IncludeThoughts: true},
		},
		{
			name:     "default_with_summaries",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			want:     &genai.ThinkingConfig{IncludeThoughts: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubGenerativeClient{countResp: &genai.CountTokensResponse{TotalTokens: 42}}
			client, err := New(stub, Options{DefaultModel: "gemini-4-argon"})
			require.NoError(t, err)
			_, err = client.CountTokens(t.Context(), &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
				Thinking: tt.thinking,
			})
			require.NoError(t, err)
			require.NotNil(t, stub.lastCountConfig)
			require.NotNil(t, stub.lastCountConfig.GenerationConfig)
			assert.Equal(t, tt.want, stub.lastCountConfig.GenerationConfig.ThinkingConfig)
		})
	}
}
