package claudecaps

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
)

// TestResolveThinking owns the Claude translation of the provider-neutral
// reasoning choice. Adapter tests only prove they encode its result.
func TestResolveThinking(t *testing.T) {
	const (
		opus48   = "us.anthropic.claude-opus-4-8"
		sonnet55 = "claude-sonnet-5-5"
		haiku45  = "claude-haiku-4-5-20251001"
		unknown  = "arn:aws:bedrock:us-west-2:111122223333:application-inference-profile/abc123"
	)
	tests := []struct {
		name    string
		modelID string
		options *model.ThinkingOptions
		want    Thinking
		wantErr string
	}{
		{name: "no choice", modelID: opus48},
		{
			name:    "default sends nothing",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
		},
		{
			name:    "default with summaries turns reasoning on without an effort",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			want:    Thinking{Mode: ThinkingModeAdaptive, Summarized: true},
		},
		{
			name:    "effort turns reasoning on",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortLow},
			want:    Thinking{Mode: ThinkingModeAdaptive, Effort: "low"},
		},
		{
			name:    "effort with summaries",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortXHigh, Summaries: true},
			want:    Thinking{Mode: ThinkingModeAdaptive, Summarized: true, Effort: "xhigh"},
		},
		{
			name:    "max",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortMax},
			want:    Thinking{Mode: ThinkingModeAdaptive, Effort: "max"},
		},
		{
			name:    "none disables",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			want:    Thinking{Mode: ThinkingModeDisabled},
		},
		{
			name:    "none on sonnet 5.5 uses its own off setting",
			modelID: sonnet55,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			want:    Thinking{Mode: ThinkingModeBetweenTools},
		},
		{
			name:    "minimal is not a Claude effort",
			modelID: opus48,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortMinimal},
			wantErr: `model "us.anthropic.claude-opus-4-8" does not support thinking effort "minimal"`,
		},
		{
			name:    "budget-only model keeps its default",
			modelID: haiku45,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
		},
		{
			name:    "budget-only model can be told not to reason",
			modelID: haiku45,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			want:    Thinking{Mode: ThinkingModeDisabled},
		},
		{
			name:    "budget-only model refuses an effort",
			modelID: haiku45,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
			wantErr: `model "claude-haiku-4-5-20251001" does not support thinking effort "high"`,
		},
		{
			name:    "budget-only model refuses summaries",
			modelID: haiku45,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			wantErr: `model "claude-haiku-4-5-20251001" does not support thinking summaries`,
		},
		{
			name:    "unknown model is sent the adaptive request",
			modelID: unknown,
			options: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
			want:    Thinking{Mode: ThinkingModeAdaptive, Summarized: true, Effort: "high"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveThinking(test.modelID, test.options)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorIs(t, err, model.ErrThinkingUnsupported)
				assert.Equal(t, Thinking{}, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
