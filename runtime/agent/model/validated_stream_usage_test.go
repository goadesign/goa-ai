package model

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidatedStreamRejectsNegativeProviderTotal rejects a malformed raw
// total before the billed calculation can replace it.
func TestValidatedStreamRejectsNegativeProviderTotal(t *testing.T) {
	for _, phase := range []string{"delta", "terminal"} {
		t.Run(phase, func(t *testing.T) {
			final := canonicalTextResponse()
			final.Usage = TokenUsage{InputTokens: 2, TotalTokens: 2}
			delta := final.Usage
			if phase == "delta" {
				delta.TotalTokens = -1
			} else {
				final.Usage.TotalTokens = -1
			}
			stream := mustValidateStream(t, &validatedStreamFixture{
				chunks: []Chunk{
					UsageChunk{Usage: delta},
					TextChunk{Message: final.Content[0]},
					StopChunk{Reason: final.StopReason},
				},
				response: final,
			}, &Request{})
			defer func() { assert.NoError(t, stream.Close()) }()

			if phase == "terminal" {
				for range 3 {
					_, err := stream.Recv()
					require.NoError(t, err)
				}
			}
			chunk, err := stream.Recv()
			require.Nil(t, chunk)
			requireOutputValidationKind(t, err, OutputValidationUsage)
			require.ErrorContains(t, outputValidationCause(t, err), "usage cannot be negative")
			assert.Nil(t, stream.Response())
		})
	}
}

// TestValidatedStreamReconcilesMeasuredAndCategorizedUsage checks that an
// unclassified delta survives reconciliation and that the terminal breakdown
// still agrees with the categorized deltas.
func TestValidatedStreamReconcilesMeasuredAndCategorizedUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cache int
	}{
		{name: "terminal matches categorized deltas", cache: 10},
		{name: "terminal cache count differs", cache: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uncategorized := UsageChunk{Usage: TokenUsage{TotalTokens: 17}}
			categorized := UsageChunk{Usage: TokenUsage{
				InputTokens: 2, OutputTokens: 3, CacheReadTokens: 10, TotalTokens: 5,
			}}
			final := canonicalTextResponse()
			final.Usage = categorized.Usage
			final.Usage.CacheReadTokens = tc.cache
			final.Usage.TotalTokens = 22 // Provider load, before counting the cached tokens.
			stream := mustValidateStream(t, &validatedStreamFixture{
				chunks: []Chunk{
					uncategorized, categorized,
					TextChunk{Message: final.Content[0]}, StopChunk{Reason: final.StopReason},
				},
				response: final,
			}, &Request{})
			defer func() { assert.NoError(t, stream.Close()) }()

			first, err := stream.Recv()
			require.NoError(t, err)
			assert.Equal(t, uncategorized, first)
			second, err := stream.Recv()
			require.NoError(t, err)
			categorized.Usage.TotalTokens = 15
			assert.Equal(t, categorized, second)
			for range 2 {
				_, err := stream.Recv()
				require.NoError(t, err)
			}

			_, err = stream.Recv()
			if tc.cache != 10 {
				requireOutputValidationKind(t, err, OutputValidationUsage)
				require.ErrorContains(t, outputValidationCause(t, err), "deltas do not match")
				retained := UsageFromError(err)
				require.NotNil(t, retained)
				assert.Equal(t, 33, retained.TotalTokens)
				assert.Nil(t, stream.Response())
				return
			}
			require.ErrorIs(t, err, io.EOF)
			require.NotNil(t, stream.Response())
			want := categorized.Usage
			want.TotalTokens = 32
			assert.Equal(t, want, stream.Response().Usage)
			assert.Equal(t, 22, final.Usage.TotalTokens)
		})
	}
}
