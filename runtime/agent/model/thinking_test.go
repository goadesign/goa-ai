package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestThinkingOptionsValidate owns the reasoning-choice rule shared by request
// validation, agent configuration, and the DSL.
func TestThinkingOptionsValidate(t *testing.T) {
	tests := []struct {
		name    string
		options ThinkingOptions
		wantErr string
	}{
		{name: "default", options: ThinkingOptions{Effort: ThinkingEffortDefault}},
		{name: "default with summaries", options: ThinkingOptions{Effort: ThinkingEffortDefault, Summaries: true}},
		{name: "none", options: ThinkingOptions{Effort: ThinkingEffortNone}},
		{name: "minimal", options: ThinkingOptions{Effort: ThinkingEffortMinimal}},
		{name: "low", options: ThinkingOptions{Effort: ThinkingEffortLow}},
		{name: "medium", options: ThinkingOptions{Effort: ThinkingEffortMedium}},
		{name: "high with summaries", options: ThinkingOptions{Effort: ThinkingEffortHigh, Summaries: true}},
		{name: "xhigh", options: ThinkingOptions{Effort: ThinkingEffortXHigh}},
		{name: "max", options: ThinkingOptions{Effort: ThinkingEffortMax}},
		{
			name:    "empty struct",
			options: ThinkingOptions{},
			wantErr: `thinking effort is required; use "default"`,
		},
		{
			name:    "summaries without effort",
			options: ThinkingOptions{Summaries: true},
			wantErr: "thinking effort is required",
		},
		{
			name:    "none with summaries",
			options: ThinkingOptions{Effort: ThinkingEffortNone, Summaries: true},
			wantErr: `thinking summaries cannot be requested with effort "none"`,
		},
		{
			name:    "unknown effort",
			options: ThinkingOptions{Effort: "extreme"},
			wantErr: `unknown thinking effort "extreme"; use one of "default", "none", "minimal", "low", "medium", "high", "xhigh", "max"`,
		},
		{
			name:    "case differs",
			options: ThinkingOptions{Effort: "High"},
			wantErr: `unknown thinking effort "High"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.options.Validate()
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

// TestThinkingOptionsReasoningRequested fixes the one predicate adapters use
// for provider rules that depend on reasoning being on.
func TestThinkingOptionsReasoningRequested(t *testing.T) {
	tests := []struct {
		name    string
		options *ThinkingOptions
		want    bool
	}{
		{name: "nil", options: nil, want: false},
		{name: "default", options: &ThinkingOptions{Effort: ThinkingEffortDefault}, want: false},
		{name: "none", options: &ThinkingOptions{Effort: ThinkingEffortNone}, want: false},
		{name: "default with summaries", options: &ThinkingOptions{Effort: ThinkingEffortDefault, Summaries: true}, want: true},
		{name: "minimal", options: &ThinkingOptions{Effort: ThinkingEffortMinimal}, want: true},
		{name: "low", options: &ThinkingOptions{Effort: ThinkingEffortLow}, want: true},
		{name: "medium", options: &ThinkingOptions{Effort: ThinkingEffortMedium}, want: true},
		{name: "high", options: &ThinkingOptions{Effort: ThinkingEffortHigh}, want: true},
		{name: "xhigh", options: &ThinkingOptions{Effort: ThinkingEffortXHigh}, want: true},
		{name: "max", options: &ThinkingOptions{Effort: ThinkingEffortMax}, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, test.options.ReasoningRequested())
		})
	}
}

// TestNewRequestContractAppliesThinkingValidation proves the request boundary
// forwards to ThinkingOptions.Validate and bounds the effort string before any
// copy is made.
func TestNewRequestContractAppliesThinkingValidation(t *testing.T) {
	request := func(thinking *ThinkingOptions) *Request {
		return &Request{
			Messages: []*Message{{Role: ConversationRoleUser, Parts: []Part{TextPart{Text: "hello"}}}},
			Thinking: thinking,
		}
	}

	_, err := NewRequestContract(request(nil))
	require.NoError(t, err)
	_, err = NewRequestContract(request(&ThinkingOptions{Effort: ThinkingEffortLow, Summaries: true}))
	require.NoError(t, err)

	_, err = NewRequestContract(request(&ThinkingOptions{}))
	require.ErrorContains(t, err, "model request: thinking effort is required")

	oversized := ThinkingEffort(strings.Repeat("x", maxDynamicValueBytes+1))
	_, err = NewRequestContract(request(&ThinkingOptions{Effort: oversized}))
	require.ErrorContains(t, err, "model request thinking effort")
}
