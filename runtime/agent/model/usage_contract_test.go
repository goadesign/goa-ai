// These tests own the TokenUsage contract at the model boundary: adapters
// report disjoint billing counts, the boundary derives the stored total, and
// reasoning is a part of output.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBilledTokensAddsTheFourDisjointCounts verifies the one definition of a
// usage total and that it saturates instead of wrapping.
func TestBilledTokensAddsTheFourDisjointCounts(t *testing.T) {
	usage := TokenUsage{
		InputTokens:      31,
		CacheReadTokens:  19687,
		CacheWriteTokens: 5,
		OutputTokens:     504,
		// Reasoning is already inside OutputTokens and a stale stored total is
		// ignored: neither changes the sum.
		ReasoningTokens: 363,
		TotalTokens:     1,
	}

	assert.Equal(t, 31+19687+5+504, usage.BilledTokens())
	assert.Equal(t, math.MaxInt, TokenUsage{InputTokens: math.MaxInt, OutputTokens: 1}.BilledTokens())
	require.ErrorContains(
		t,
		validateTokenUsage(TokenUsage{InputTokens: math.MaxInt - 1, CacheReadTokens: 2}),
		"exceeds the supported integer range",
	)
}

// TestModelBoundarySetsUsageTotal verifies that every path on which an adapter
// hands usage to the model boundary returns it with the derived total,
// whatever the adapter put in the field.
func TestModelBoundarySetsUsageTotal(t *testing.T) {
	reported := TokenUsage{
		InputTokens:      31,
		CacheReadTokens:  19687,
		CacheWriteTokens: 5,
		OutputTokens:     504,
		ReasoningTokens:  363,
		TotalTokens:      535, // input + output only, as one adapter used to report
	}
	const want = 31 + 19687 + 5 + 504
	contract, err := NewRequestContract(&Request{})
	require.NoError(t, err)

	t.Run("accepted response", func(t *testing.T) {
		response := canonicalTextResponse()
		response.Usage = reported

		owned, err := contract.ValidateResponse(response)

		require.NoError(t, err)
		assert.Equal(t, want, owned.Usage.TotalTokens)
		assert.Equal(t, 363, owned.Usage.ReasoningTokens)
		assert.Equal(t, 535, response.Usage.TotalTokens, "the adapter's value is not modified")
	})
	t.Run("rejected provider output", func(t *testing.T) {
		rejected := contract.RejectProviderOutput(OutputValidationResponseShape, &reported, errors.New("untranslatable"))
		require.Equal(t, &reported, rejected.Usage())
		client, err := NewClient(&observerTestProvider{completeErr: rejected})
		require.NoError(t, err)

		_, err = client.Complete(t.Context(), &Request{})

		require.ErrorIs(t, err, rejected)
		usage := UsageFromError(err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalTokens)
		assert.Equal(t, 363, usage.ReasoningTokens)
		assert.Equal(t, &reported, rejected.Usage())
	})
	t.Run("failed invocation", func(t *testing.T) {
		raw := RetainUsage(context.DeadlineExceeded, reported)
		require.Equal(t, &reported, UsageFromError(raw))
		client, err := NewClient(&observerTestProvider{completeErr: raw})
		require.NoError(t, err)

		_, err = client.Complete(t.Context(), &Request{})

		require.ErrorIs(t, err, context.DeadlineExceeded)
		usage := UsageFromError(err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalTokens)
	})
	t.Run("stream", func(t *testing.T) {
		final := canonicalTextResponse()
		final.Usage = reported
		first := TokenUsage{InputTokens: 31, CacheReadTokens: 19687, CacheWriteTokens: 5, OutputTokens: 1}
		// The reasoning split can arrive after the output it belongs to, so one
		// delta may hold more reasoning than output.
		second := TokenUsage{OutputTokens: 503, ReasoningTokens: 363}
		raw := &validatedStreamFixture{
			chunks: []Chunk{
				UsageChunk{Usage: first},
				TextChunk{Message: final.Content[0]},
				UsageChunk{Usage: second},
				StopChunk{Reason: final.StopReason},
			},
			response: final,
		}
		stream := mustValidateStream(t, raw, &Request{})
		var deltas []TokenUsage
		for {
			chunk, err := stream.Recv()
			if err != nil {
				break
			}
			if usage, ok := chunk.(UsageChunk); ok {
				deltas = append(deltas, usage.Usage)
			}
		}

		require.Len(t, deltas, 2)
		assert.Equal(t, first.BilledTokens(), deltas[0].TotalTokens)
		assert.Equal(t, second.BilledTokens(), deltas[1].TotalTokens)
		require.NotNil(t, stream.Response())
		assert.Equal(t, want, stream.Response().Usage.TotalTokens)
		assert.Equal(t, 363, stream.Response().Usage.ReasoningTokens)
	})
}

func TestModelBoundaryPreservesReportedTotalWithoutBreakdown(t *testing.T) {
	t.Parallel()

	reported := TokenUsage{TotalTokens: 17}
	contract, err := NewRequestContract(&Request{})
	require.NoError(t, err)

	response := canonicalTextResponse()
	response.Usage = reported
	owned, err := contract.ValidateResponse(response)
	require.NoError(t, err)
	assert.Equal(t, reported, owned.Usage)

	rejected := contract.RejectProviderOutput(
		OutputValidationResponseShape, &reported, errors.New("untranslatable"),
	)
	assert.Equal(t, &reported, rejected.Usage())
	assert.Equal(t, &reported, UsageFromError(RetainUsage(context.DeadlineExceeded, reported)))

	raw := &validatedStreamFixture{
		chunks: []Chunk{
			UsageChunk{Usage: reported},
			TextChunk{Message: response.Content[0]},
			StopChunk{Reason: response.StopReason},
		},
		response: response,
	}
	stream := mustValidateStream(t, raw, &Request{})
	chunk, err := stream.Recv()
	require.NoError(t, err)
	assert.Equal(t, UsageChunk{Usage: reported}, chunk)
	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.NotNil(t, stream.Response())
	assert.Equal(t, reported, stream.Response().Usage)
}

// TestModelBoundaryRejectsReasoningAboveOutput verifies that a complete
// invocation cannot report more reasoning than it generated.
func TestModelBoundaryRejectsReasoningAboveOutput(t *testing.T) {
	contract, err := NewRequestContract(&Request{})
	require.NoError(t, err)
	invalid := TokenUsage{InputTokens: 4, OutputTokens: 10, ReasoningTokens: 11}

	t.Run("response", func(t *testing.T) {
		response := canonicalTextResponse()
		response.Usage = invalid

		_, err := contract.ValidateResponse(response)

		requireOutputValidationKind(t, err, OutputValidationUsage)
		require.ErrorContains(t, outputValidationCause(t, err), "11 reasoning tokens but only 10 output tokens")
	})
	t.Run("stream total", func(t *testing.T) {
		final := canonicalTextResponse()
		final.Usage = invalid
		raw := &validatedStreamFixture{
			chunks: []Chunk{
				TextChunk{Message: final.Content[0]},
				UsageChunk{Usage: invalid},
				StopChunk{Reason: final.StopReason},
			},
			response: final,
		}
		stream := mustValidateStream(t, raw, &Request{})
		var recvErr error
		for recvErr == nil {
			_, recvErr = stream.Recv()
		}

		requireOutputValidationKind(t, recvErr, OutputValidationUsage)
		require.ErrorContains(t, outputValidationCause(t, recvErr), "11 reasoning tokens but only 10 output tokens")
	})
}

// TestAddTokenUsageAddsReasoning verifies that sums carry the reasoning count
// and keep stored totals as written, so records from before the contract was
// unified still add up to what they said.
func TestAddTokenUsageAddsReasoning(t *testing.T) {
	legacy := TokenUsage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 100, TotalTokens: 15}
	current := TokenUsage{InputTokens: 3, OutputTokens: 7, ReasoningTokens: 6, TotalTokens: 10}

	sum, err := AddTokenUsage(legacy, current)

	require.NoError(t, err)
	assert.Equal(t, TokenUsage{
		InputTokens:     13,
		OutputTokens:    12,
		CacheReadTokens: 100,
		ReasoningTokens: 6,
		TotalTokens:     25,
	}, sum)
	_, err = AddTokenUsage(TokenUsage{}, TokenUsage{ReasoningTokens: -1})
	require.ErrorContains(t, err, "negative")
}

// TestTokenUsageJSONKeepsDurableShape verifies that usage without a reasoning
// split encodes exactly as it did before the field existed, so durable records
// written by either version of this type decode strictly in the other when no
// reasoning was reported.
func TestTokenUsageJSONKeepsDurableShape(t *testing.T) {
	encoded, err := json.Marshal(TokenUsage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3})
	require.NoError(t, err)
	assert.JSONEq(
		t,
		`{"Model":"","ModelClass":"","InputTokens":1,"OutputTokens":2,"TotalTokens":3,"CacheReadTokens":0,"CacheWriteTokens":0}`,
		string(encoded),
	)

	encoded, err = json.Marshal(TokenUsage{OutputTokens: 2, ReasoningTokens: 1, TotalTokens: 2})
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"ReasoningTokens":1`)
}
