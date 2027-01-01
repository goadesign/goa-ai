package claudecaps

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TemperatureSupported must classify every published Claude model ID shape
// (bare first-party, dated snapshot, Vertex "@" dated, Bedrock in-region /
// geo / global scopes) correctly for the generations Anthropic deprecated
// temperature on. A false positive sends a guaranteed-400 request; a false
// negative silently drops a caller's sampling configuration on a model that
// still honors it.
func TestTemperatureSupported(t *testing.T) {
	cases := []struct {
		name    string
		modelID string
		want    bool
	}{
		// Opus 4.x boundary: minor >= 7 rejects.
		{"opus-4-6 supports sampling", "claude-opus-4-6", true},
		{"opus-4-6 dated snapshot supports sampling", "claude-opus-4-6-20260201", true},
		{"opus-4-6 bedrock geo supports sampling", "global.anthropic.claude-opus-4-6-v1", true},
		{"opus-4-7 omits sampling", "claude-opus-4-7", false},
		{"opus-4-7 dated snapshot omits sampling", "claude-opus-4-7-20260315", false},
		{"opus-4-7 vertex dated omits sampling", "claude-opus-4-7@20260315", false},
		{"opus-4-7 bedrock geo omits sampling", "us.anthropic.claude-opus-4-7", false},
		{"opus-4-8 omits sampling", "claude-opus-4-8", false},
		{"future opus-4-9 omits sampling", "global.anthropic.claude-opus-4-9", false},
		{"future opus-4-10 omits sampling", "claude-opus-4-10", false},
		// Opus generation jump: a future "claude-opus-5" ID scheme omits.
		{"future opus-5 omits sampling", "claude-opus-5", false},
		{"future opus-5 dated omits sampling", "claude-opus-5@20270101", false},
		// Opus <= 4.6 legacy shapes keep sampling.
		{"opus-4-1 supports sampling", "claude-opus-4-1-20250805", true},
		{"opus-4-0 supports sampling", "claude-opus-4-0", true},
		{"opus-4-0 dated (date is not a minor) supports sampling", "claude-opus-4-20250514", true},
		{"legacy claude-3-opus supports sampling", "claude-3-opus-20240229", true},
		// Sonnet generation boundary: >= 5 rejects, 4.x keeps.
		{"sonnet-4-5 supports sampling", "claude-sonnet-4-5-20250929", true},
		{"sonnet-4-5 bedrock supports sampling", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{"sonnet-4-6 supports sampling", "claude-sonnet-4-6", true},
		{"sonnet-5 omits sampling", "claude-sonnet-5", false},
		{"sonnet-5 vertex dated omits sampling", "claude-sonnet-5@20260201", false},
		{"sonnet-5 dated snapshot omits sampling", "claude-sonnet-5-20260201", false},
		{"sonnet-5 bedrock geo omits sampling", "us.anthropic.claude-sonnet-5", false},
		{"future sonnet-6 omits sampling", "claude-sonnet-6", false},
		{"legacy 3.5 sonnet supports sampling", "claude-3-5-sonnet-20241022", true},
		// Haiku: same newer-generation default; 4.5 and older keep sampling.
		{"haiku-4-5 supports sampling", "claude-haiku-4-5-20251001", true},
		{"haiku-4-5 bedrock supports sampling", "global.anthropic.claude-haiku-4-5-20251001-v1:0", true},
		{"future haiku-5 omits sampling", "claude-haiku-5", false},
		{"legacy haiku-3 supports sampling", "claude-3-haiku-20240307", true},
		// Fable/Mythos generation rejects unconditionally.
		{"fable-5 omits sampling", "claude-fable-5", false},
		{"fable-5 dated snapshot omits sampling", "claude-fable-5-20260315", false},
		{"fable-5 bedrock suffixed omits sampling", "global.anthropic.claude-fable-5-v1:0", false},
		{"mythos-5 omits sampling", "us.anthropic.claude-mythos-5", false},
		{"mythos-preview supports sampling", "claude-mythos-preview", true},
		// Unknown families and unparseable IDs keep sampling.
		{"non-claude model supports sampling", "amazon.nova-pro-v1:0", true},
		{"empty model id supports sampling", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, TemperatureSupported(tc.modelID))
		})
	}
}

// BudgetOnlyThinking must name only models known to need a manual budget, in
// every provider model ID shape. Unknown IDs must report false so adapters
// send them the adaptive request and surface the provider's own answer.
func TestBudgetOnlyThinking(t *testing.T) {
	cases := []struct {
		name    string
		modelID string
		want    bool
	}{
		{"opus-4-6 in-region", "anthropic.claude-opus-4-6-v1", false},
		{"opus-4-6 us geo", "us.anthropic.claude-opus-4-6-v1", false},
		{"opus-4-6 eu geo", "eu.anthropic.claude-opus-4-6-v1", false},
		{"opus-4-6 global", "global.anthropic.claude-opus-4-6-v1", false},
		{"opus-4-7 in-region", "anthropic.claude-opus-4-7", false},
		{"opus-4-8", "us.anthropic.claude-opus-4-8", false},
		{"opus-5", "claude-opus-5", false},
		{"opus-5-5", "us.anthropic.claude-opus-5-5", false},
		{"sonnet-4-6", "global.anthropic.claude-sonnet-4-6", false},
		{"sonnet-5 suffixed", "global.anthropic.claude-sonnet-5-v1:0", false},
		{"sonnet-5-5", "us.anthropic.claude-sonnet-5-5", false},
		{"future sonnet-6", "claude-sonnet-6", false},
		{"haiku-5-5", "us.anthropic.claude-haiku-5-5", false},
		{"fable-5 in-region", "anthropic.claude-fable-5", false},
		{"fable-5-2 us geo", "us.anthropic.claude-fable-5-2", false},
		{"mythos-5", "us.anthropic.claude-mythos-5", false},
		{"mythos-preview", "claude-mythos-preview", false},
		{"opus-4-5", "anthropic.claude-opus-4-5-20251101-v1", true},
		{"opus-4-1", "us.anthropic.claude-opus-4-1-20250805-v1:0", true},
		{"opus-4-0 dated (date is not a minor)", "claude-opus-4-20250514", true},
		{"sonnet-4-5", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{"sonnet-4-0 dated", "global.anthropic.claude-sonnet-4-20250514-v1:0", true},
		{"haiku-4-5", "global.anthropic.claude-haiku-4-5-20251001-v1:0", true},
		{"claude-3-7 sonnet legacy naming", "claude-3-7-sonnet-20250219", true},
		{"claude-3 haiku on bedrock", "us.anthropic.claude-3-haiku-20240307-v1:0", true},
		{"application inference profile ARN", "arn:aws:bedrock:us-west-2:111122223333:application-inference-profile/abc123", false},
		{"unknown family", "claude-nova-9", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, BudgetOnlyThinking(tc.modelID))
		})
	}
}

func TestThinkingOffUsesBetweenTools(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "claude-sonnet-5-5", want: true},
		{modelID: "us.anthropic.claude-sonnet-5-5", want: true},
		{modelID: "claude-sonnet-5-5@20260929", want: true},
		{modelID: "claude-sonnet-5"},
		{modelID: "claude-sonnet-4-6"},
		{modelID: "claude-sonnet-6"},
		{modelID: "claude-opus-5-5"},
		{modelID: "claude-haiku-5-5"},
		{modelID: "claude-fable-5-2"},
		{modelID: ""},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, ThinkingOffUsesBetweenTools(test.modelID))
		})
	}
}

func TestForcedToolChoiceUnsupported(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "claude-mythos-preview", want: true},
		{modelID: "us.anthropic.claude-mythos-preview-v1:0", want: true},
		{modelID: "claude-mythos-5"},
		{modelID: "claude-fable-5"},
		{modelID: "claude-fable-5-1"},
		{modelID: "claude-opus-5"},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, ForcedToolChoiceUnsupported(test.modelID))
		})
	}
}

func TestBedrockForcedToolChoiceUnsupported(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "anthropic.claude-fable-5-1", want: true},
		{modelID: "us.anthropic.claude-fable-5-1", want: true},
		{modelID: "eu.anthropic.claude-fable-5-1", want: true},
		{modelID: "global.anthropic.claude-fable-5-1-v1:0", want: true},
		{modelID: "claude-fable-5-1-20260901", want: true},
		{modelID: "claude-mythos-preview", want: true},
		{modelID: "us.anthropic.claude-mythos-preview-v1:0", want: true},
		{modelID: "claude-fable-5"},
		{modelID: "claude-fable-5-20260901"},
		{modelID: "claude-fable-5-0"},
		{modelID: "claude-fable-5-2"},
		{modelID: "claude-fable-5-10"},
		{modelID: "claude-fable-6-1"},
		{modelID: "claude-fable-preview"},
		{modelID: "claude-opus-5"},
		{modelID: "claude-mythos-5-1"},
		{modelID: "amazon.nova-pro-v1:0"},
		{modelID: ""},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, BedrockForcedToolChoiceUnsupported(test.modelID))
		})
	}
}

func TestStructuredOutputSupported(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "claude-sonnet-4-5", want: true},
		{modelID: "claude-opus-4-7", want: true},
		{modelID: "claude-haiku-5", want: true},
		{modelID: "claude-fable-5", want: true},
		{modelID: "claude-mythos-preview", want: true},
		{modelID: "claude-sonnet-4-0"},
		{modelID: "claude-3-5-sonnet-20241022"},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, StructuredOutputSupported(test.modelID))
		})
	}
}

func TestBedrockNativeStructuredOutputSupported(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "us.anthropic.claude-sonnet-4-5-20250929-v1:0", want: true},
		{modelID: "global.anthropic.claude-opus-4-6-v1:0", want: true},
		{modelID: "global.anthropic.claude-haiku-4-5-v1:0", want: true},
		{modelID: "us.anthropic.claude-opus-5"},
		{modelID: "global.anthropic.claude-sonnet-5"},
		{modelID: "anthropic.claude-sonnet-6"},
		{modelID: "unknown-model"},
		{modelID: "us.anthropic.claude-opus-4-7"},
		{modelID: "us.anthropic.claude-sonnet-4-0"},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, BedrockNativeStructuredOutputSupported(test.modelID))
		})
	}
}

func TestBedrockMessagesStructuredOutputSupported(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		modelID string
		want    bool
	}{
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{"global.anthropic.claude-opus-4-6-v1:0", true},
		{"global.anthropic.claude-haiku-4-5-v1:0", true},
		{"anthropic.claude-sonnet-5", true},
		{"global.anthropic.claude-sonnet-5", true},
		{"us.anthropic.claude-opus-5", true},
		{"eu.anthropic.claude-opus-5-v1:0", true},
		{"claude-sonnet-5-20260901", true},
		{"global.anthropic.claude-sonnet-5-0", false},
		{"global.anthropic.claude-sonnet-5-5", false},
		{"us.anthropic.claude-opus-5-5", false},
		{"us.anthropic.claude-opus-4-7", false},
		{"anthropic.claude-sonnet-50", false},
		{"anthropic.claude-sonnet-6", false},
		{"anthropic.claude-opus-6", false},
		{"anthropic.claude-haiku-5", false},
		{"anthropic.claude-fable-5", false},
		{"anthropic.claude-mythos-5", false},
		{"anthropic.claude-unknown-5", false},
		{"unknown-model", false},
		{"", false},
	} {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, BedrockMessagesStructuredOutputSupported(test.modelID))
		})
	}
}

func TestBedrockRuntimeTokenCountSupported(t *testing.T) {
	tests := []struct {
		modelID string
		want    bool
	}{
		{modelID: "global.anthropic.claude-opus-4-6", want: true},
		{modelID: "us.anthropic.claude-opus-4-7"},
		{modelID: "us.anthropic.claude-opus-4-8"},
		{modelID: "us.anthropic.claude-opus-5"},
		{modelID: "global.anthropic.claude-sonnet-5"},
		{modelID: "anthropic.claude-mythos-5"},
		{modelID: "global.anthropic.claude-sonnet-6", want: true},
		{modelID: "anthropic.claude-mythos-6", want: true},
		{modelID: "global.anthropic.claude-fable-5", want: true},
		{modelID: "global.anthropic.claude-haiku-4-5", want: true},
		{modelID: "amazon.nova-pro-v1:0", want: true},
	}
	for _, test := range tests {
		t.Run(test.modelID, func(t *testing.T) {
			assert.Equal(t, test.want, BedrockRuntimeTokenCountSupported(test.modelID))
		})
	}
}

func TestIsFableGeneration(t *testing.T) {
	cases := []struct {
		name    string
		modelID string
		want    bool
	}{
		{"fable-5 bare", "claude-fable-5", true},
		{"fable-5 bedrock suffixed", "global.anthropic.claude-fable-5-v1:0", true},
		{"mythos-5", "claude-mythos-5", true},
		{"future fable-6", "claude-fable-6", true},
		{"mythos-preview is not claude 5", "claude-mythos-preview", false},
		{"opus", "claude-opus-4-8", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsFableGeneration(tc.modelID))
		})
	}
}

func TestFamilyVersion(t *testing.T) {
	cases := []struct {
		name       string
		modelID    string
		marker     string
		wantGen    int
		wantMinor  int
		wantHasMin bool
		wantOK     bool
	}{
		{"bare gen+minor", "claude-opus-4-7", "claude-opus-", 4, 7, true, true},
		{"dated snapshot after minor", "claude-opus-4-7-20260315", "claude-opus-", 4, 7, true, true},
		{"vertex dated", "claude-opus-4-7@20260315", "claude-opus-", 4, 7, true, true},
		{"date segment is not a minor", "claude-opus-4-20250514", "claude-opus-", 4, 0, false, true},
		{"double digit minor", "claude-opus-4-10", "claude-opus-", 4, 10, true, true},
		{"generation only", "claude-sonnet-5", "claude-sonnet-", 5, 0, false, true},
		{"bedrock scoped", "us.anthropic.claude-sonnet-5", "claude-sonnet-", 5, 0, false, true},
		{"marker absent", "claude-3-5-sonnet-20241022", "claude-sonnet-", 0, 0, false, false},
		{"no version after marker", "claude-mythos-preview", "claude-mythos-", 0, 0, false, false},
		{"empty", "", "claude-opus-", 0, 0, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gen, minor, hasMinor, ok := familyVersion(tc.modelID, tc.marker)
			assert.Equal(t, tc.wantOK, ok)
			if !tc.wantOK {
				return
			}
			assert.Equal(t, tc.wantGen, gen)
			assert.Equal(t, tc.wantHasMin, hasMinor)
			if tc.wantHasMin {
				assert.Equal(t, tc.wantMinor, minor)
			}
		})
	}
}
