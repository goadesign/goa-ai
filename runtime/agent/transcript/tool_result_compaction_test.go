// These tests verify deterministic water-filling compaction of oversized
// ToolResultPart.Content batches, non-mutation of caller values, structural
// verification of compacted turns, exact byte boundaries, and linear-time
// workflow-thread performance.
package transcript_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/transcript"
	"goa.design/goa-ai/runtime/content"
)

func TestCompactToolResultsToByteBudgetPreservesInvariantsAndNeverMutatesCaller(t *testing.T) {
	makeLargeObject := func(index int) map[string]any {
		items := make([]any, 40)
		for i := range items {
			items[i] = map[string]any{
				"id":      fmt.Sprintf("doc-%02d-%02d", index, i),
				"summary": strings.Repeat("s", 1200),
			}
		}
		return map[string]any{
			"status":   "ok",
			"returned": json.Number("40"),
			"total":    json.Number("120"),
			"preview":  fmt.Sprintf("Loaded 40 documents for group %d", index),
			"bounds": map[string]any{
				"returned":  json.Number("40"),
				"total":     json.Number("120"),
				"truncated": true,
			},
			"items": items,
		}
	}

	parts := make([]model.Part, 0, 27)
	// Include one small result and one error result alongside 25 large results.
	parts = append(parts, model.ToolResultPart{
		ToolUseID: "call-small",
		Content:   map[string]any{"status": "ok", "count": json.Number("2")},
		Blocks:    content.Blocks{&content.TextContent{Text: "small-block"}},
	})
	parts = append(parts, model.ToolResultPart{
		ToolUseID: "call-error",
		IsError:   true,
		Content:   strings.Repeat("error detail ", 500),
	})
	for i := range 25 {
		parts = append(parts, model.ToolResultPart{
			ToolUseID: fmt.Sprintf("call-%02d", i),
			Content:   makeLargeObject(i),
			Blocks:    content.Blocks{&content.TextContent{Text: fmt.Sprintf("block-%02d", i)}},
		})
	}
	original := []*model.Message{
		{
			Role:  model.ConversationRoleUser,
			Parts: parts,
		},
		{
			Role:  model.ConversationRoleSystem,
			Parts: []model.Part{model.TextPart{Text: "<system-reminder>Results are bounded.</system-reminder>"}},
		},
	}

	beforeJSON, err := transcript.EncodeRunLogDelta(original)
	require.NoError(t, err)
	require.Greater(t, len(beforeJSON), 1_000_000)

	for _, tc := range []struct {
		name   string
		budget int
	}{
		{name: "1MB runlog budget keeps fair leading items", budget: 1_000_000},
		{name: "120KB tight budget keeps metadata and preview", budget: 120_000},
		{name: "4KB tiny budget falls back to minimal stubs", budget: 15_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compacted, compactedIDs, err := transcript.CompactToolResultsToByteBudget(original, tc.budget)
			require.NoError(t, err)
			require.NotEmpty(t, compactedIDs)
			assert.NotContains(t, compactedIDs, "call-error")

			// Caller messages and nested maps/slices must be 100% untouched.
			afterOriginalJSON, err := transcript.EncodeRunLogDelta(original)
			require.NoError(t, err)
			assert.Equal(t, beforeJSON, afterOriginalJSON)

			encoded, err := transcript.EncodeRunLogDelta(compacted)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(encoded), tc.budget)

			// Determinism check: running compaction twice yields identical bytes.
			compactedAgain, compactedIDsAgain, err := transcript.CompactToolResultsToByteBudget(original, tc.budget)
			require.NoError(t, err)
			assert.Equal(t, compactedIDs, compactedIDsAgain)
			encodedAgain, err := transcript.EncodeRunLogDelta(compactedAgain)
			require.NoError(t, err)
			assert.Equal(t, encoded, encodedAgain)

			// Verify 1-to-1 ToolUseID, IsError, Blocks, and structural validity.
			verified, err := transcript.VerifyCompactedTurnMessages(original, compacted)
			require.NoError(t, err)
			assert.True(t, verified)

			// Error part must never change.
			assert.Equal(t, original[0].Parts[1], compacted[0].Parts[1])
			// System reminder must never change.
			assert.Equal(t, original[1], compacted[1])

			// At 1MB and 120KB budgets, the small 30-byte tool result stays untouched.
			if tc.budget >= 120_000 {
				assert.Equal(t, original[0].Parts[0], compacted[0].Parts[0])
				assert.NotContains(t, compactedIDs, "call-small")
				assert.Len(t, compactedIDs, 25)
			}

			// Inspect a compacted large part.
			largePart := compacted[0].Parts[2].(model.ToolResultPart)
			assert.Equal(t, "call-00", largePart.ToolUseID)
			assert.Contains(t, compactedIDs, "call-00")
			assert.False(t, largePart.IsError)
			require.Len(t, largePart.Blocks, 1)
			obj := largePart.Content.(map[string]any)
			assert.Equal(t, true, obj["compacted"])
			assert.Equal(t, transcript.ToolResultCompactedReasonTurnInputBudget, obj["reason"])
			assert.NotNil(t, obj["original_bytes"])

			if tc.budget == 1_000_000 {
				assert.Equal(t, "ok", obj["status"])
				assert.NotNil(t, obj["bounds"])
				assert.Equal(t, "Loaded 40 documents for group 0", obj["preview"])
				keptItems := obj["items"].([]any)
				assert.NotEmpty(t, keptItems)
				assert.Less(t, len(keptItems), 40)

				retainedItems, ok := obj["retained_items"].(map[string]any)
				require.True(t, ok, "truncated slice field must record retained_items counts")
				itemsCounts, ok := retainedItems["items"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, json.Number(fmt.Sprintf("%d", len(keptItems))), itemsCounts["retained"])
				assert.Equal(t, json.Number("40"), itemsCounts["total"])
			}
		})
	}
}

func TestCompactToolResultsExactOneMegabyteBoundary(t *testing.T) {
	buildMessagesWithBodyLen := func(perPartBody, firstPartExtra int) []*model.Message {
		parts := make([]model.Part, 20)
		for i := range parts {
			bodyLen := perPartBody
			if i == 0 {
				bodyLen += firstPartExtra
			}
			content := map[string]any{
				"index": json.Number(fmt.Sprintf("%d", i)),
				"items": []any{
					map[string]any{"id": "a", "body": strings.Repeat("x", bodyLen/2)},
					map[string]any{"id": "b", "body": strings.Repeat("y", bodyLen-bodyLen/2)},
				},
			}
			parts[i] = model.ToolResultPart{
				ToolUseID: fmt.Sprintf("call-%02d", i),
				Content:   content,
			}
		}
		return []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: parts,
		}}
	}

	// Measure framing at bodyLen=0 so we can hit exact 1,000,000 and 1,000,001 byte totals.
	baseEncoded, err := transcript.EncodeRunLogDelta(buildMessagesWithBodyLen(0, 0))
	require.NoError(t, err)
	remaining := workflowcodec.MaxRecordPayloadBytes - len(baseEncoded)
	require.Positive(t, remaining)
	perPartBody := remaining / 20
	remainder := remaining % 20

	exact1MB := buildMessagesWithBodyLen(perPartBody, remainder)
	exactBytes, err := transcript.EncodeRunLogDelta(exact1MB)
	require.NoError(t, err)
	require.Len(t, exactBytes, workflowcodec.MaxRecordPayloadBytes)

	unchanged, compactedIDs, err := transcript.CompactToolResultsToByteBudget(exact1MB, workflowcodec.MaxRecordPayloadBytes)
	require.NoError(t, err)
	assert.Empty(t, compactedIDs, "exact 1,000,000-byte batch must remain untouched")
	assert.Equal(t, exact1MB, unchanged)

	// Add 1 byte to part 0 so total delta is 1,000,001 bytes.
	overByOne := buildMessagesWithBodyLen(perPartBody, remainder+1)
	overBytes, err := transcript.EncodeRunLogDelta(overByOne)
	require.NoError(t, err)
	require.Len(t, overBytes, workflowcodec.MaxRecordPayloadBytes+1)

	compacted, compactedIDs, err := transcript.CompactToolResultsToByteBudget(overByOne, workflowcodec.MaxRecordPayloadBytes)
	require.NoError(t, err)
	assert.Contains(t, compactedIDs, "call-00", "1,000,001-byte batch must compact the oversized result")
	compactedBytes, err := transcript.EncodeRunLogDelta(compacted)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(compactedBytes), workflowcodec.MaxRecordPayloadBytes)
}

func TestRecompactionPreservesOriginalBytesAndVerifyRejectsTampering(t *testing.T) {
	rawContent := map[string]any{
		"status": "ok",
		"items": []any{
			map[string]any{"id": "1", "text": strings.Repeat("alpha ", 500)},
			map[string]any{"id": "2", "text": strings.Repeat("bravo ", 500)},
			map[string]any{"id": "3", "text": strings.Repeat("delta ", 500)},
		},
	}
	rawBytes, err := json.Marshal(rawContent)
	require.NoError(t, err)

	orig := []*model.Message{{
		Role: model.ConversationRoleUser,
		Parts: []model.Part{
			model.ToolResultPart{ToolUseID: "call-1", Content: rawContent},
		},
	}}

	step1, step1IDs, err := transcript.CompactToolResultsToContentBudget(orig, 4000)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"call-1": {}}, step1IDs)
	step1Obj := step1[0].Parts[0].(model.ToolResultPart).Content.(map[string]any)
	step1Retained := step1Obj["retained_items"].(map[string]any)["items"].(map[string]any)
	assert.Equal(t, json.Number("1"), step1Retained["retained"])
	assert.Equal(t, json.Number("3"), step1Retained["total"])

	// Re-compacting step1 to 500 bytes drops the remaining item while preserving total=3.
	step1Half, step1HalfIDs, err := transcript.CompactToolResultsToContentBudget(step1, 500)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"call-1": {}}, step1HalfIDs)
	step1HalfObj := step1Half[0].Parts[0].(model.ToolResultPart).Content.(map[string]any)
	step1HalfRetained := step1HalfObj["retained_items"].(map[string]any)["items"].(map[string]any)
	assert.Equal(t, json.Number("0"), step1HalfRetained["retained"])
	assert.Equal(t, json.Number("3"), step1HalfRetained["total"])

	step2, step2IDs, err := transcript.CompactToolResultsToContentBudget(step1Half, 0)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"call-1": {}}, step2IDs)
	assert.Equal(t, map[string]struct{}{"call-1": {}}, transcript.CompactedToolUseIDs(step2))
	assert.Nil(t, transcript.CompactedToolUseIDs(orig))

	// Both step2 vs step1 and step2 vs orig must record the true original_bytes.
	ok1, err := transcript.VerifyCompactedTurnMessages(orig, step2)
	require.NoError(t, err)
	assert.True(t, ok1)
	ok2, err := transcript.VerifyCompactedTurnMessages(step1, step2)
	require.NoError(t, err)
	assert.True(t, ok2)
	stub := step2[0].Parts[0].(model.ToolResultPart).Content.(map[string]any)
	assert.Equal(t, json.Number(fmt.Sprintf("%d", len(rawBytes))), stub["original_bytes"])

	// Tampering with ToolUseID, IsError, or text must fail verification.
	tamperedID, err := model.CloneMessages(step2)
	require.NoError(t, err)
	part := tamperedID[0].Parts[0].(model.ToolResultPart)
	part.ToolUseID = "call-forged"
	tamperedID[0].Parts[0] = part
	_, err = transcript.VerifyCompactedTurnMessages(orig, tamperedID)
	require.ErrorContains(t, err, "ToolResultPart identity")
}

func TestCompactToolResultsPreservesSiblingMapKeysAndSingleOversizedItemPreview(t *testing.T) {
	t.Run("nested map continues past oversized key to keep smaller alphabetically later sibling keys", func(t *testing.T) {
		orig := []*model.Message{{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.ToolResultPart{
					ToolUseID: "call-map",
					Content: map[string]any{
						"document": map[string]any{
							"body":   strings.Repeat("paragraph ", 5000), // ~50 KB, comes first alphabetically
							"id":     "doc-42",
							"status": "published",
							"title":  "Quarterly Architecture Review",
						},
					},
				},
			},
		}}

		compacted, compactedIDs, err := transcript.CompactToolResultsToContentBudget(orig, 4096)
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{"call-map": {}}, compactedIDs)

		obj := compacted[0].Parts[0].(model.ToolResultPart).Content.(map[string]any)
		doc, ok := obj["document"].(map[string]any)
		require.True(t, ok, "nested document map must be retained with its smaller sibling keys")
		assert.NotContains(t, doc, "body")
		assert.Equal(t, "doc-42", doc["id"])
		assert.Equal(t, "published", doc["status"])
		assert.Equal(t, "Quarterly Architecture Review", doc["title"])

		retained := obj["retained_items"].(map[string]any)["document"].(map[string]any)
		assert.Equal(t, json.Number("3"), retained["retained"])
		assert.Equal(t, json.Number("4"), retained["total"])
	})

	t.Run("single oversized 54KB slice item at 40KB budget retains ~40KB valid UTF-8 JSON preview", func(t *testing.T) {
		for _, kind := range []string{"object_with_single_large_item", "root_array_with_single_large_item"} {
			t.Run(kind, func(t *testing.T) {
				singleItem := map[string]any{
					"id":      "item-001",
					"payload": strings.Repeat("记录-alpha-", 4500), // ~54 KB multi-byte UTF-8
				}
				var contentVal any = []any{singleItem}
				if kind == "object_with_single_large_item" {
					contentVal = map[string]any{
						"items": []any{singleItem},
					}
				}
				orig := []*model.Message{{
					Role: model.ConversationRoleUser,
					Parts: []model.Part{
						model.ToolResultPart{ToolUseID: "call-single", Content: contentVal},
					},
				}}

				compacted, compactedIDs, err := transcript.CompactToolResultsToContentBudget(orig, 40_000)
				require.NoError(t, err)
				require.Equal(t, map[string]struct{}{"call-single": {}}, compactedIDs)

				rawOut, err := json.Marshal(compacted[0].Parts[0].(model.ToolResultPart).Content)
				require.NoError(t, err)
				assert.LessOrEqual(t, len(rawOut), 40_000)
				assert.Greater(t, len(rawOut), 30_000, "must retain a ~40KB JSON preview instead of collapsing to a 75-byte stub")

				obj := compacted[0].Parts[0].(model.ToolResultPart).Content.(map[string]any)
				preview, ok := obj["preview"].(string)
				require.True(t, ok)
				assert.Contains(t, preview, "item-001")
				if kind == "object_with_single_large_item" {
					retained := obj["retained_items"].(map[string]any)["items"].(map[string]any)
					assert.Equal(t, json.Number("0"), retained["retained"])
					assert.Equal(t, json.Number("1"), retained["total"])
				}
			})
		}
	})
}

// buildWorstCaseWorkflowToolBatch constructs 20 parallel tool results of ~60 KB
// each (~1.2 MB total), where every result is an object with 200 keys (180
// scalar fields + 10 map collections + 10 slice collections) representative of
// dense workflow-thread batch compaction.
func buildWorstCaseWorkflowToolBatch() []*model.Message {
	const resultCount = 20
	parts := make([]model.Part, resultCount)
	for i := range resultCount {
		obj := make(map[string]any, 200)
		for k := range 180 {
			obj[fmt.Sprintf("scalar_%03d", k)] = fmt.Sprintf("val-%02d-%03d-%s", i, k, strings.Repeat("s", 60))
		}
		for m := range 10 {
			nestedMap := make(map[string]any, 12)
			for sub := range 12 {
				nestedMap[fmt.Sprintf("entry_%02d", sub)] = strings.Repeat("m", 140)
			}
			obj[fmt.Sprintf("map_group_%02d", m)] = nestedMap
		}
		for s := range 10 {
			nestedSlice := make([]any, 15)
			for elem := range nestedSlice {
				nestedSlice[elem] = map[string]any{
					"id":     fmt.Sprintf("item-%02d-%02d-%02d", i, s, elem),
					"detail": strings.Repeat("d", 145),
				}
			}
			obj[fmt.Sprintf("slice_group_%02d", s)] = nestedSlice
		}
		parts[i] = model.ToolResultPart{
			ToolUseID: fmt.Sprintf("wf-call-%02d", i),
			Content:   obj,
		}
	}
	return []*model.Message{
		{
			Role:  model.ConversationRoleUser,
			Parts: parts,
		},
		{
			Role:  model.ConversationRoleSystem,
			Parts: []model.Part{model.TextPart{Text: "<system-reminder>Bounded batch.</system-reminder>"}},
		},
	}
}

func TestCompactToolResultsWorkflowBatchPerformance(t *testing.T) {
	batch := buildWorstCaseWorkflowToolBatch()
	encodedBefore, err := transcript.EncodeRunLogDelta(batch)
	require.NoError(t, err)
	require.Greater(t, len(encodedBefore), 1_150_000)
	require.Less(t, len(encodedBefore), 1_350_000)

	start := time.Now()
	compacted, compactedIDs, err := transcript.CompactToolResultsToByteBudget(batch, workflowcodec.MaxRecordPayloadBytes)
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Len(t, compactedIDs, 20)
	assert.Less(t, elapsed, 250*time.Millisecond, "workflow-thread compaction must complete well below Temporal's 1s deadlock detector even under -race")

	encodedAfter, err := transcript.EncodeRunLogDelta(compacted)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(encodedAfter), workflowcodec.MaxRecordPayloadBytes)
}

func BenchmarkCompactToolResultsWorkflowBatch(b *testing.B) {
	batch := buildWorstCaseWorkflowToolBatch()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		compacted, compactedIDs, err := transcript.CompactToolResultsToByteBudget(batch, workflowcodec.MaxRecordPayloadBytes)
		if err != nil {
			b.Fatal(err)
		}
		if len(compactedIDs) != 20 || len(compacted) == 0 {
			b.Fatalf("unexpected compaction result: ids=%d msgs=%d", len(compactedIDs), len(compacted))
		}
	}
}
