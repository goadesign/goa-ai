// These tests verify end-to-end persistence and history compression when a
// parallel tool batch or newest turn exceeds run-log, token, or byte budgets.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	genrunidentity "goa.design/goa-ai/registry/gen/runidentity"
	"goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/hooks"
	"goa.design/goa-ai/runtime/agent/internal/workflowcodec"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/agent/transcript"
)

func TestParallelToolBatchExceeding1MBSucceedsAndKeepsReceivedEventsUntrimmed(t *testing.T) {
	rt := New(newTestStore())
	toolName := tools.Ident("workspace.read_documents")
	seedTestToolSpecs(rt, tools.ToolSpec{
		Name: toolName,
		Result: tools.TypeSpec{
			Codec: tools.JSONCodec[any]{
				ToJSON: json.Marshal,
			},
		},
	})
	agentID := agent.Ident("workspace.assistant")
	runID := "run-parallel-batch-25x55kb"
	base := &workflowConversation{
		finalization: &workflowFinalizationState{},
		RunContext:   run.Context{RunID: runID, SessionID: "sess-batch"},
	}

	base.HistoryEndID = testToolHistory(t, rt, agentID, base.RunContext, []*model.Message{userMsg("Read all workspace documents")})

	// Build 25 parallel tool calls each returning ~55 KB (~1.375 MB total > 1,000,000 bytes).
	const batchCount = 25
	calls := make([]ToolCall, batchCount)
	results := make([]*planner.ToolResult, batchCount)
	records := make([]stepToolRecord, batchCount)
	publications := make([]pendingHookPublication, batchCount)
	expectedRawSizes := make([]int, batchCount)

	for i := range batchCount {
		items := make([]map[string]any, 45)
		for j := range items {
			items[j] = map[string]any{
				"doc_id": fmt.Sprintf("doc-%02d-%02d", i, j),
				"body":   strings.Repeat("w", 1210),
			}
		}
		call := ToolCall{
			Name:            toolName,
			ToolCallID:      fmt.Sprintf("tc-%02d", i),
			ModelToolCallID: fmt.Sprintf("call-%02d", i),
			Payload:         rawjson.Message(`{}`),
		}
		total := 100
		tr := &planner.ToolResult{
			Name:       toolName,
			ToolCallID: call.ToolCallID,
			Result: map[string]any{
				"region":  fmt.Sprintf("region-%02d", i),
				"status":  "complete",
				"summary": fmt.Sprintf("Fetched 44 items for region %02d", i),
				"items":   items,
			},
			Bounds: &agent.Bounds{
				Returned:  44,
				Total:     &total,
				Truncated: true,
			},
		}
		calls[i] = call
		results[i] = tr
		rec := materializedToolRecordForTest(t, rt, agentID, base, call, tr)
		require.Greater(t, len(rec.resultJSON), 54_000)
		require.LessOrEqual(t, len(rec.resultJSON), transcript.MaxToolResultContentBytes)
		expectedRawSizes[i] = len(rec.resultJSON)
		records[i] = rec
		publications[i] = pendingHookPublication{record: rec.resultRecord}
	}

	// 1. Persist scheduled + received hook events (chunked <= 1 MB per storage call).
	for _, call := range calls {
		sched := newToolCallScheduledEvent(runID, agentSubject(agentID), "sess-batch", call, "", "", 0)
		require.NoError(t, rt.publishHook(t.Context(), sched, "turn-1"))
	}
	require.NoError(t, rt.publishHookPublications(t.Context(), publications))

	// 2. Append assistant tool_use declarations followed by the 25 tool_result batch.
	assistantUses := make([]model.Part, batchCount)
	for i, call := range calls {
		assistantUses[i] = model.ToolUsePart{
			ID:    call.ModelToolCallID,
			Name:  string(call.Name),
			Input: rawjson.Message(`{}`),
		}
	}
	require.NoError(t, rt.appendSelectedModelResponse(
		t.Context(),
		agentID,
		base,
		"turn-1",
		"resp-1",
		&PlanResult{ToolCalls: calls},
		[]*model.Message{{Role: model.ConversationRoleAssistant, Parts: assistantUses}},
	))
	require.NoError(t, rt.appendUserToolRecordResults(t.Context(), agentID, base, records, "turn-1"))

	// 3. Replay transcript from run-log prefix and verify 1-to-1 pairing, compaction,
	// and preservation of the trailing bounds system reminder.
	replayed, err := transcript.BuildMessagesFromRunLogPrefix(t.Context(), rt.Store, runID, base.HistoryEndID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(replayed), 4)
	reminderMsg := replayed[len(replayed)-1]
	require.Equal(t, model.ConversationRoleSystem, reminderMsg.Role)
	assert.Contains(t, reminderMsg.Text(), "<system-reminder>")
	toolResultMsg := replayed[len(replayed)-2]
	require.Equal(t, model.ConversationRoleUser, toolResultMsg.Role)
	require.Len(t, toolResultMsg.Parts, batchCount)
	for i, p := range toolResultMsg.Parts {
		trPart, ok := p.(model.ToolResultPart)
		require.True(t, ok)
		assert.Equal(t, fmt.Sprintf("call-%02d", i), trPart.ToolUseID)
		assert.False(t, trPart.IsError)
		contentMap, ok := trPart.Content.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, true, contentMap["compacted"])
		assert.Equal(t, transcript.ToolResultCompactedReasonTurnInputBudget, contentMap["reason"])
		assert.Equal(t, "complete", contentMap["status"])
		assert.NotEmpty(t, contentMap["items"])
	}

	// 4. Verify runlog records: RunLogMessagesAppended <= 1,000,000 bytes, while
	// every ToolResultReceivedEvent in the runlog remains 100% untrimmed (~55 KB).
	var cursor string
	receivedCount := 0
	appendedCount := 0
	for {
		page, err := rt.Store.ListRunRecords(t.Context(), runID, cursor, 100)
		require.NoError(t, err)
		for _, evt := range page.Events {
			switch evt.Type {
			case transcript.RunLogMessagesAppended:
				appendedCount++
				assert.LessOrEqual(t, len(evt.Payload), workflowcodec.MaxRecordPayloadBytes)
				_, err := transcript.DecodeRunLogDelta(evt.Payload)
				require.NoError(t, err)
			case hooks.ToolResultReceived:
				var decoded struct {
					ResultBytes int             `json:"result_bytes"`
					ResultJSON  json.RawMessage `json:"result_json"`
				}
				require.NoError(t, json.Unmarshal(evt.Payload, &decoded))
				assert.Equal(t, expectedRawSizes[receivedCount], decoded.ResultBytes)
				assert.Len(t, decoded.ResultJSON, expectedRawSizes[receivedCount])
				receivedCount++
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Equal(t, batchCount, receivedCount)
	assert.GreaterOrEqual(t, appendedCount, 2)
}

type byteAndTokenBudgetProvider struct {
	*evidenceProvider
	maxRequestBytes int
	countCalls      int
}

func (p *byteAndTokenBudgetProvider) CountTokens(_ context.Context, req *model.Request) (model.TokenCount, error) {
	p.countCalls++
	encoded, err := json.Marshal(req.Messages)
	if err != nil {
		return model.TokenCount{}, err
	}
	if p.maxRequestBytes > 0 && len(encoded) > p.maxRequestBytes {
		return model.TokenCount{}, fmt.Errorf("local byte limit %d exceeded (%d): %w", p.maxRequestBytes, len(encoded), model.ErrRequestByteCapacity)
	}
	// Deterministic exact count: 1 token per 4 JSON bytes.
	return model.TokenCount{Model: "synthetic-counter", InputTokens: (len(encoded) + 3) / 4, Exact: true}, nil
}

func (p *byteAndTokenBudgetProvider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	encoded, err := json.Marshal(req.Messages)
	if err != nil {
		return nil, err
	}
	if p.maxRequestBytes > 0 && len(encoded) > p.maxRequestBytes {
		return nil, fmt.Errorf("summary request byte limit %d exceeded (%d): %w", p.maxRequestBytes, len(encoded), model.ErrRequestByteCapacity)
	}
	return p.evidenceProvider.Complete(ctx, req)
}

func makeToolExchangeTurn(promptPrefix string, count, itemBytes int) []*model.Message {
	uses := make([]model.Part, count)
	results := make([]model.Part, count)
	for i := range count {
		id := fmt.Sprintf("%s-call-%02d", promptPrefix, i)
		uses[i] = model.ToolUsePart{
			ID:    id,
			Name:  "workspace.list_items",
			Input: rawjson.Message(`{}`),
		}
		results[i] = model.ToolResultPart{
			ToolUseID: id,
			Content: map[string]any{
				"status": "ok",
				"group":  fmt.Sprintf("%s-%02d", promptPrefix, i),
				"items": []any{
					map[string]any{"id": "item-1", "detail": strings.Repeat("a", itemBytes/3)},
					map[string]any{"id": "item-2", "detail": strings.Repeat("b", itemBytes/3)},
					map[string]any{"id": "item-3", "detail": strings.Repeat("c", itemBytes/3)},
				},
			},
		}
	}
	return []*model.Message{
		userMsg(promptPrefix + " user request"),
		{Role: model.ConversationRoleAssistant, Parts: uses},
		{Role: model.ConversationRoleUser, Parts: results},
	}
}

func TestCompressNewestTurnToolResultsAndSummaryCarry(t *testing.T) {
	t.Run("single turn exceeding token and byte ceilings compacts in bounded probes", func(t *testing.T) {
		for _, byteLimited := range []bool{false, true} {
			name := map[bool]string{false: "token_ceiling", true: "byte_capacity_and_token_ceiling"}[byteLimited]
			t.Run(name, func(t *testing.T) {
				maxBytes := 0
				if byteLimited {
					maxBytes = 80_000
				}
				provider := &byteAndTokenBudgetProvider{
					evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "unused"}),
					maxRequestBytes:  maxBytes,
				}
				client := historyTestClient(t, provider)
				messages := append([]*model.Message{systemMsg()}, makeToolExchangeTurn("turn1", 10, 18_000)...)
				before := canonicalHistory(t, messages)

				policy := Compress(client, HistoryCompressionConfig{
					CompressAtMaxInputTokens: 12_000,
					KeepMaxTurns:             2,
				})
				ctx, prepared, err := prepareRequestHistory(t.Context(), &model.Request{Messages: messages}, client, policy, messages, nil)
				require.NoError(t, err)
				assert.Equal(t, before, canonicalHistory(t, messages), "caller messages must not be mutated")
				assert.Nil(t, extractPreparedHistoryForTest(ctx), "single-turn compaction emits no summary")

				// CountTokens probes must remain bounded (1 trigger + 1 baseline + <= 5 probes).
				assert.LessOrEqual(t, provider.countCalls, 7)
				assert.Zero(t, provider.completeCalls)

				finalCount, err := provider.CountTokens(t.Context(), &model.Request{Messages: prepared})
				require.NoError(t, err)
				assert.LessOrEqual(t, finalCount.InputTokens, 12_000)

				compacted, err := transcript.VerifyCompactedTurnMessages(messages[1:], prepared[1:])
				require.NoError(t, err)
				assert.True(t, compacted)
			})
		}
	})

	t.Run("multi-turn summarizes older turns compacts newest turn preserves HistoryContext and summarizes Turn T on Turn T+1", func(t *testing.T) {
		provider := &byteAndTokenBudgetProvider{
			evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "Summarized Turn 1 findings cleanly."}),
			maxRequestBytes:  90_000,
		}
		client := historyTestClient(t, provider)

		turn1 := makeToolExchangeTurn("turn1", 6, 18_000) // ~108 KB (> 90 KB maxRequestBytes!)
		turn2 := makeToolExchangeTurn("turn2", 8, 18_000) // ~144 KB (> 90 KB maxRequestBytes!)
		messages := append([]*model.Message{systemMsg()}, turn1...)
		messages = append(messages, turn2...)
		before := canonicalHistory(t, messages)

		policy := Compress(client, HistoryCompressionConfig{
			CompressAtMaxInputTokens: 12_000,
			KeepMaxTurns:             2,
		})

		// Turn 2: Turn 1 exceeds summaryClient's 90 KB byte limit on first quote,
		// compacts quoted evidence locally, summarizes Turn 1, AND compacts Turn 2's
		// ToolResultPart.Content so [system + summary + Turn 2] fits <= 12,000 tokens
		// and <= 90 KB, while promoting a reusable HistoryContext!
		ctx, prepared, err := prepareRequestHistory(t.Context(), &model.Request{Messages: messages}, client, policy, messages, nil)
		require.NoError(t, err)
		assert.Equal(t, before, canonicalHistory(t, messages))
		saved := extractPreparedHistoryForTest(ctx)
		require.NotNil(t, saved, "HistoryContext must remain valid and reusable when newest turn tool results are compacted")
		require.NoError(t, validateHistoryContext(messages, saved))
		summaryCallsAfterTurn2 := provider.completeCalls
		assert.GreaterOrEqual(t, summaryCallsAfterTurn2, 1)

		finalCount, err := provider.CountTokens(t.Context(), &model.Request{Messages: prepared})
		require.NoError(t, err)
		assert.LessOrEqual(t, finalCount.InputTokens, 12_000)

		// Repeating Turn 2 with saved HistoryContext reuses the summary without calling summaryClient again!
		provider.countCalls = 0
		ctxReuse, preparedReuse, err := prepareRequestHistory(t.Context(), &model.Request{Messages: messages}, client, policy, messages, saved)
		require.NoError(t, err)
		assert.Equal(t, summaryCallsAfterTurn2, provider.completeCalls, "saved summary must be reused without re-summarizing")
		assert.NotNil(t, extractPreparedHistoryForTest(ctxReuse))
		assert.LessOrEqual(t, provider.countCalls, 7)
		reuseCount, err := provider.CountTokens(t.Context(), &model.Request{Messages: preparedReuse})
		require.NoError(t, err)
		assert.LessOrEqual(t, reuseCount.InputTokens, 12_000)

		// Turn 3 (Turn T+1): Turn 2 (with its uncompacted ~144 KB tool results in history)
		// becomes an older turn and is summarized without failing ErrRequestByteCapacity!
		messagesTurn3 := append(append([]*model.Message(nil), messages...), assistantTextMsg("Turn 2 assistant response"), userMsg("Follow-up question on Turn 3"))
		ctx3, prepared3, err := prepareRequestHistory(t.Context(), &model.Request{Messages: messagesTurn3}, client, policy, messagesTurn3, saved)
		require.NoError(t, err)
		assert.NotNil(t, extractPreparedHistoryForTest(ctx3))
		assert.Equal(t, "Follow-up question on Turn 3", textPart(t, prepared3[len(prepared3)-1]))
	})

	t.Run("single-turn context-window recovery succeeds when newest turn has compactable tool results", func(t *testing.T) {
		provider := &byteAndTokenBudgetProvider{
			evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "unused"}),
		}
		client := historyTestClient(t, provider)
		messages := append([]*model.Message{systemMsg()}, makeToolExchangeTurn("recovery", 6, 12_000)...)
		policy := requireHistoryCompaction(Compress(client, HistoryCompressionConfig{
			CompressAtMaxInputTokens: 200_000,
			KeepMaxTurns:             4,
		}), nil)
		recovered, err := policy(t.Context(), &model.Request{Messages: messages}, client, nil)
		require.NoError(t, err)
		compacted, err := transcript.VerifyCompactedTurnMessages(messages[1:], recovered.Messages[1:])
		require.NoError(t, err)
		assert.True(t, compacted)
	})

	t.Run("oversized plain-text newest turn without tool results still fails loudly", func(t *testing.T) {
		provider := &byteAndTokenBudgetProvider{
			evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "unused"}),
		}
		client := historyTestClient(t, provider)
		messages := []*model.Message{systemMsg(), userMsg(strings.Repeat("plain text ", 8000))}
		policy := Compress(client, HistoryCompressionConfig{
			CompressAtMaxInputTokens: 1_000,
			KeepMaxTurns:             2,
		})
		_, err := policy(t.Context(), &model.Request{Messages: messages}, client, nil)
		require.ErrorContains(t, err, "newest history turn cannot fit within CompressAtMaxInputTokens")
	})
}

func agentSubject(id agent.Ident) genrunidentity.RunSubject {
	return genrunidentity.RunSubject{
		Executor: genrunidentity.NewRunExecutorAgent(genrunidentity.RunExecutorBranchAgent(id)),
	}
}

func extractPreparedHistoryForTest(ctx context.Context) *api.HistoryContext {
	saved, _ := ctx.Value(preparedHistoryKey{}).(*api.HistoryContext)
	return saved
}

type windowCappedSummaryProvider struct {
	maxEncodedBytes   int
	stopOnFirstCall   bool
	failByteCapFirst  bool
	completeCalls     int
	observedByteSizes []int
}

func (p *windowCappedSummaryProvider) CountTokens(_ context.Context, req *model.Request) (model.TokenCount, error) {
	encoded, err := json.Marshal(req.Messages)
	if err != nil {
		return model.TokenCount{}, err
	}
	return model.TokenCount{Model: "small-summary", InputTokens: (len(encoded) + 3) / 4, Exact: true}, nil
}

func (p *windowCappedSummaryProvider) Complete(_ context.Context, req *model.Request) (*model.Response, error) {
	p.completeCalls++
	encoded, err := json.Marshal(req.Messages)
	if err != nil {
		return nil, err
	}
	p.observedByteSizes = append(p.observedByteSizes, len(encoded))
	if p.failByteCapFirst && p.completeCalls == 1 {
		return nil, fmt.Errorf("summary call 1 hit byte cap: %w", model.ErrRequestByteCapacity)
	}
	if (p.stopOnFirstCall && p.completeCalls == 1) || (p.maxEncodedBytes > 0 && len(encoded) > p.maxEncodedBytes) {
		resp := testModelResponseWithUsage([]model.Message{*assistantTextMsg("partial summary")}, model.TokenUsage{InputTokens: 100, OutputTokens: 5, TotalTokens: 105})
		resp.StopReason = contextWindowStopReason
		resp.OutputLimited = true
		return resp, nil
	}
	return testModelResponseWithUsage([]model.Message{*assistantTextMsg("Summarized prior 900KB batch cleanly.")}, model.TokenUsage{InputTokens: 50, OutputTokens: 10, TotalTokens: 60}), nil
}

func (p *windowCappedSummaryProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return nil, errors.New("stream unused")
}

func TestSummaryCompactionFitsSmallModelWindowAndLeavesPlannerRecoveryClean(t *testing.T) {
	t.Run("900KB older turn quotes within 200k small-model context window on first summary call", func(t *testing.T) {
		summaryProvider := &windowCappedSummaryProvider{
			// ~500 KB encoded prompt (~125k-160k tokens) represents a 200k-token small model ceiling.
			maxEncodedBytes: 500_000,
		}
		destProvider := &byteAndTokenBudgetProvider{
			evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "unused"}),
		}
		summaryClient := historyTestClient(t, summaryProvider)
		destClient := historyTestClient(t, destProvider)

		turn1 := makeToolExchangeTurn("turn1", 18, 50_000) // ~900 KB RunLog turn
		messages := append([]*model.Message{systemMsg()}, turn1...)
		messages = append(messages, userMsg("Summarize what changed and continue"), assistantTextMsg("Working"))

		policy := Compress(summaryClient, HistoryCompressionConfig{
			CompressAtTurns:          2,
			CompressAtMaxInputTokens: 200_000,
			KeepMaxTurns:             1,
		})
		res, err := policy(t.Context(), &model.Request{Messages: messages}, destClient, nil)
		require.NoError(t, err)
		require.NotNil(t, res.Summary)
		assert.Equal(t, 1, summaryProvider.completeCalls, "256 KiB summary quote cap must fit 900 KB turn on first Complete call")
		assert.Less(t, summaryProvider.observedByteSizes[0], 500_000)
	})

	t.Run("summary step-down recovers from contextWindowStopReason", func(t *testing.T) {
		summaryProvider := &windowCappedSummaryProvider{stopOnFirstCall: true}
		destProvider := &byteAndTokenBudgetProvider{
			evidenceProvider: evidenceSummaryProvider(model.TextPart{Text: "unused"}),
		}
		policy := Compress(historyTestClient(t, summaryProvider), HistoryCompressionConfig{
			CompressAtTurns: 2,
			KeepMaxTurns:    1,
		})
		messages := append([]*model.Message{systemMsg()}, makeToolExchangeTurn("turn1", 4, 20_000)...)
		messages = append(messages, userMsg("Next question"))

		res, err := policy(t.Context(), &model.Request{Messages: messages}, historyTestClient(t, destProvider), nil)
		require.NoError(t, err)
		require.NotNil(t, res.Summary)
		assert.Equal(t, 2, summaryProvider.completeCalls)
		assert.Less(t, summaryProvider.observedByteSizes[1], summaryProvider.observedByteSizes[0])
	})

	t.Run("PlanResumeActivity allows planner recovery after summary step-down", func(t *testing.T) {
		for _, firstSummaryFailure := range []string{"byte_capacity", "context_window_stop"} {
			for _, plannerRecoveryKind := range []string{"tool_input", "context_window"} {
				t.Run(firstSummaryFailure+"->"+plannerRecoveryKind, func(t *testing.T) {
					summaryProvider := &windowCappedSummaryProvider{
						failByteCapFirst: firstSummaryFailure == "byte_capacity",
						stopOnFirstCall:  firstSummaryFailure == "context_window_stop",
					}
					lookupSpec := newAnyJSONSpec("catalog.strict_lookup")
					strictSchema := []byte(`{"type":"object","properties":{"query":{"type":"string","minLength":1}},"required":["query"],"additionalProperties":false}`)
					lookupSpec.Payload.Schema = strictSchema
					lookupSpec.ExecutionPayloadSchema = strictSchema
					lookupSpec.Payload.Fields = []tools.FieldMetadata{{
						Path:        []tools.FieldPathSegment{tools.FixedField("query")},
						JSONType:    "string",
						Description: "Non-empty query string.",
					}}
					plannerProvider := &contextWindowTestProvider{}
					h := newRecoveryHarness(t, "summary-stepdown-"+firstSummaryFailure+"-"+plannerRecoveryKind, []tools.ToolSpec{lookupSpec},
						func(_ context.Context, call *ToolCall) (*planner.ToolResult, error) {
							return successfulToolResult(call), nil
						},
						func(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
							client, ok := in.Agent.PlannerModelClient("context-test")
							require.True(t, ok)
							req := &model.Request{Messages: in.Messages, Tools: in.Agent.AdvertisedToolDefinitions(), Model: "context-test"}
							response, err := client.Complete(ctx, req)
							if err != nil {
								return nil, err
							}
							return &planner.PlanResult{FinalResponse: &planner.FinalResponse{Message: &response.Content[0]}}, nil
						},
					)
					if plannerRecoveryKind == "tool_input" {
						badToolProvider := &invalidToolInputTestProvider{toolName: lookupSpec.Name}
						h.runtime.models["context-test"] = historyTestClient(t, badToolProvider)
					} else {
						h.runtime.models["context-test"] = historyTestClient(t, plannerProvider)
					}
					h.registration.Policy.History = Compress(historyTestClient(t, summaryProvider), HistoryCompressionConfig{
						AllowEstimatedTokens: true,
						CompressAtTurns:      2,
						KeepMaxTurns:         1,
					})
					agentID := testSubjectAgent(t, h.input.Subject)
					h.runtime.agents[agentID] = h.registration

					history := append([]*model.Message{systemMsg()}, makeToolExchangeTurn("workspace.strict_lookup", 3, 15_000)...)
					for _, msg := range history {
						for i, p := range msg.Parts {
							if tu, ok := p.(model.ToolUsePart); ok {
								tu.Name = string(lookupSpec.Name)
								msg.Parts[i] = tu
							}
						}
					}
					history = append(history, userMsg("Run strict lookup"))
					endID := testToolHistory(t, h.runtime, agentID, h.base.RunContext, history)
					out, err := h.runtime.PlanResumeActivity(t.Context(), &PlanActivityInput{
						AgentID:      agentID,
						RunID:        h.input.RunID,
						HistoryEndID: endID,
						RunContext:   h.base.RunContext,
					})
					require.NoError(t, err)
					require.NotNil(t, out)
					assert.Equal(t, 2, summaryProvider.completeCalls)
					require.NotNil(t, out.ModelInvocationRecovery, "superseded summary attempt 1 must not poison planner ModelInvocationRecovery")
					if plannerRecoveryKind == "tool_input" {
						require.NotNil(t, out.ModelInvocationRecovery.ToolInput)
					} else {
						assert.True(t, out.ModelInvocationRecovery.ContextWindow)
					}
				})
			}
		}
	})
}

type invalidToolInputTestProvider struct {
	toolName tools.Ident
}

func (p *invalidToolInputTestProvider) CountTokens(ctx context.Context, req *model.Request) (model.TokenCount, error) {
	return (model.TokenEstimator{}).CountTokens(ctx, req)
}

func (p *invalidToolInputTestProvider) Complete(_ context.Context, _ *model.Request) (*model.Response, error) {
	msg := model.Message{
		Role: model.ConversationRoleAssistant,
		Parts: []model.Part{
			model.ToolUsePart{
				ID:    "bad-call-1",
				Name:  string(p.toolName),
				Input: rawjson.Message(`{"query":""}`),
			},
		},
	}
	resp := testModelResponseWithUsage([]model.Message{msg}, model.TokenUsage{InputTokens: 20, OutputTokens: 5, TotalTokens: 25})
	resp.StopReason = "tool_use"
	return resp, nil
}

func (p *invalidToolInputTestProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return nil, errors.New("stream unused")
}

func TestPagedToolResultCompactionSuppressesNextCursorWhileNormalBatchPreservesIt(t *testing.T) {
	buildPagedToolSpec := func(name tools.Ident, continueTool tools.Ident) tools.ToolSpec {
		return tools.ToolSpec{
			Name: name,
			Bounds: &tools.BoundsSpec{
				Paging: &tools.PagingSpec{
					CursorField:     "cursor",
					NextCursorField: "next_cursor",
					ContinueTool:    continueTool,
				},
			},
			Result: tools.TypeSpec{
				Codec: tools.JSONCodec[any]{
					ToJSON: json.Marshal,
				},
			},
		}
	}

	t.Run("compacted >1MB parallel batch records retained_items and suppresses next-page cursor and continue tool", func(t *testing.T) {
		for _, useContinueTool := range []bool{false, true} {
			mode := map[bool]string{false: "cursor_field", true: "continue_tool"}[useContinueTool]
			t.Run(mode, func(t *testing.T) {
				rt := New(newTestStore())
				toolName := tools.Ident("workspace.list_records")
				var contTool tools.Ident
				if useContinueTool {
					contTool = tools.Ident("workspace.continue_records")
				}
				seedTestToolSpecs(rt, buildPagedToolSpec(toolName, contTool))
				agentID := agent.Ident("workspace.assistant")
				runID := "run-paged-compacted-" + mode
				base := &workflowConversation{
					finalization: &workflowFinalizationState{},
					RunContext:   run.Context{RunID: runID, SessionID: "sess-paged"},
				}
				base.HistoryEndID = testToolHistory(t, rt, agentID, base.RunContext, []*model.Message{userMsg("List all records")})

				const batchCount = 25
				calls := make([]ToolCall, batchCount)
				records := make([]stepToolRecord, batchCount)
				assistantUses := make([]model.Part, batchCount)
				nextCursor := "cur-2"
				total := 120

				for i := range batchCount {
					items := make([]map[string]any, 44)
					for j := range items {
						items[j] = map[string]any{
							"id":   fmt.Sprintf("rec-%02d-%02d", i, j),
							"body": strings.Repeat("p", 1220),
						}
					}
					call := ToolCall{
						Name:            toolName,
						ToolCallID:      fmt.Sprintf("tc-%02d", i),
						ModelToolCallID: fmt.Sprintf("call-%02d", i),
						Payload:         rawjson.Message(`{}`),
					}
					tr := &planner.ToolResult{
						Name:       toolName,
						ToolCallID: call.ToolCallID,
						Result: map[string]any{
							"status": "ok",
							"items":  items,
						},
						Bounds: &agent.Bounds{
							Returned:   44,
							Total:      &total,
							Truncated:  true,
							NextCursor: &nextCursor,
						},
					}
					calls[i] = call
					records[i] = materializedToolRecordForTest(t, rt, agentID, base, call, tr)
					assistantUses[i] = model.ToolUsePart{
						ID:    call.ModelToolCallID,
						Name:  string(call.Name),
						Input: rawjson.Message(`{}`),
					}
				}

				require.NoError(t, rt.appendSelectedModelResponse(
					t.Context(),
					agentID,
					base,
					"turn-1",
					"resp-1",
					&PlanResult{ToolCalls: calls},
					[]*model.Message{{Role: model.ConversationRoleAssistant, Parts: assistantUses}},
				))
				require.NoError(t, rt.appendUserToolRecordResults(t.Context(), agentID, base, records, "turn-1"))

				replayed, err := transcript.BuildMessagesFromRunLogPrefix(t.Context(), rt.Store, runID, base.HistoryEndID)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(replayed), 4)

				// (a) Compacted Content includes retained_items with retained < 44 and total == 44.
				toolResultMsg := replayed[len(replayed)-2]
				require.Equal(t, model.ConversationRoleUser, toolResultMsg.Role)
				firstResult := toolResultMsg.Parts[0].(model.ToolResultPart)
				contentMap := firstResult.Content.(map[string]any)
				assert.Equal(t, true, contentMap["compacted"])
				keptItems := contentMap["items"].([]any)
				assert.Less(t, len(keptItems), 44)
				retainedItems, ok := contentMap["retained_items"].(map[string]any)
				require.True(t, ok, "compacted paged result must include retained_items counts")
				itemCounts := retainedItems["items"].(map[string]any)
				assert.Equal(t, json.Number(fmt.Sprintf("%d", len(keptItems))), itemCounts["retained"])
				assert.Equal(t, json.Number("44"), itemCounts["total"])

				// (b) Emitted reminder does NOT advertise cur-2 or next-page continuation.
				reminderMsg := replayed[len(replayed)-1]
				require.Equal(t, model.ConversationRoleSystem, reminderMsg.Role)
				remText := reminderMsg.Text()
				assert.NotContains(t, remText, "cur-2")
				assert.NotContains(t, remText, "Next cursor:")
				assert.NotContains(t, remText, "To see the next page, call")
				assert.NotContains(t, remText, "continue_records")
				assert.Contains(t, remText, "retained_items")
				assert.Contains(t, remText, "original_bytes")
				assert.Contains(t, remText, "Do not advance to the next page")
			})
		}
	})

	t.Run("uncompacted <=1MB paged batch preserves normal NextCursor continuation reminder", func(t *testing.T) {
		rt := New(newTestStore())
		toolName := tools.Ident("workspace.list_records")
		seedTestToolSpecs(rt, buildPagedToolSpec(toolName, ""))
		agentID := agent.Ident("workspace.assistant")
		runID := "run-paged-uncompacted"
		base := &workflowConversation{
			finalization: &workflowFinalizationState{},
			RunContext:   run.Context{RunID: runID, SessionID: "sess-paged-normal"},
		}
		base.HistoryEndID = testToolHistory(t, rt, agentID, base.RunContext, []*model.Message{userMsg("List first page")})

		items := make([]map[string]any, 44)
		for j := range items {
			items[j] = map[string]any{
				"id":   fmt.Sprintf("rec-%02d", j),
				"body": "short summary",
			}
		}
		nextCursor := "cur-2"
		total := 120
		call := ToolCall{
			Name:            toolName,
			ToolCallID:      "tc-normal",
			ModelToolCallID: "call-normal",
			Payload:         rawjson.Message(`{}`),
		}
		tr := &planner.ToolResult{
			Name:       toolName,
			ToolCallID: call.ToolCallID,
			Result:     map[string]any{"status": "ok", "items": items},
			Bounds: &agent.Bounds{
				Returned:   44,
				Total:      &total,
				Truncated:  true,
				NextCursor: &nextCursor,
			},
		}
		rec := materializedToolRecordForTest(t, rt, agentID, base, call, tr)
		require.NoError(t, rt.appendSelectedModelResponse(
			t.Context(),
			agentID,
			base,
			"turn-1",
			"resp-1",
			&PlanResult{ToolCalls: []ToolCall{call}},
			[]*model.Message{{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{model.ToolUsePart{
					ID:    call.ModelToolCallID,
					Name:  string(call.Name),
					Input: rawjson.Message(`{}`),
				}},
			}},
		))
		require.NoError(t, rt.appendUserToolRecordResults(t.Context(), agentID, base, []stepToolRecord{rec}, "turn-1"))

		replayed, err := transcript.BuildMessagesFromRunLogPrefix(t.Context(), rt.Store, runID, base.HistoryEndID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(replayed), 4)

		toolResultMsg := replayed[len(replayed)-2]
		firstResult := toolResultMsg.Parts[0].(model.ToolResultPart)
		contentMap := firstResult.Content.(map[string]any)
		assert.Nil(t, contentMap["compacted"])
		assert.Nil(t, contentMap["retained_items"])
		assert.Len(t, contentMap["items"].([]any), 44)

		reminderMsg := replayed[len(replayed)-1]
		remText := reminderMsg.Text()
		assert.Contains(t, remText, "Next cursor: cur-2")
		assert.Contains(t, remText, "To continue this result set, call the same tool again")
	})
}

type flakyAuthThenCleanSummaryProvider struct {
	calls int
}

func (p *flakyAuthThenCleanSummaryProvider) CountTokens(ctx context.Context, req *model.Request) (model.TokenCount, error) {
	return (model.TokenEstimator{}).CountTokens(ctx, req)
}

func (p *flakyAuthThenCleanSummaryProvider) Complete(_ context.Context, _ *model.Request) (*model.Response, error) {
	p.calls++
	if p.calls == 1 {
		return nil, model.NewProviderError(
			"bedrock",
			"converse",
			403,
			model.ProviderErrorKindAuth,
			"access_denied",
			"expired credentials",
			"req-auth-1",
			false,
			errors.New("expired credentials"),
		)
	}
	return testModelResponseWithUsage([]model.Message{*assistantTextMsg("Second summary succeeded")}, model.TokenUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}), nil
}

func (p *flakyAuthThenCleanSummaryProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return nil, errors.New("stream unused")
}

func TestUnrelatedEarlierSummaryErrorIsNeverTreatedAsSuperseded(t *testing.T) {
	summaryProvider := &flakyAuthThenCleanSummaryProvider{}
	rawSummaryClient := historyTestClient(t, summaryProvider)
	lookupSpec := newAnyJSONSpec("catalog.lookup")
	plannerProvider := &contextWindowTestProvider{}

	h := newRecoveryHarness(t, "summary-unrelated-error", []tools.ToolSpec{lookupSpec},
		func(_ context.Context, call *ToolCall) (*planner.ToolResult, error) {
			return successfulToolResult(call), nil
		},
		func(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
			client, ok := in.Agent.PlannerModelClient("context-test")
			require.True(t, ok)
			req := &model.Request{Messages: in.Messages, Tools: in.Agent.AdvertisedToolDefinitions(), Model: "context-test"}
			response, err := client.Complete(ctx, req)
			if err != nil {
				return nil, err
			}
			return &planner.PlanResult{FinalResponse: &planner.FinalResponse{Message: &response.Content[0]}}, nil
		},
	)
	h.runtime.models["context-test"] = historyTestClient(t, plannerProvider)
	// Custom policy swallows an auth failure on summary attempt 1 and retries summary attempt 2.
	// The invocation journal must NOT treat attempt 1's auth error as superseded!
	h.registration.Policy.History = func(ctx context.Context, req *model.Request, _ model.TokenCounter, _ *HistorySummary) (HistoryResult, error) {
		summaryClient := rawSummaryClient
		if decorate, ok := ctx.Value(historySummaryClientDecoratorKey{}).(historySummaryClientDecorator); ok {
			summaryClient = decorate(summaryClient)
		}
		_, firstErr := summaryClient.Complete(ctx, &model.Request{
			Messages:   []*model.Message{userMsg("summarize 1")},
			ModelClass: model.ModelClassSmall,
		})
		require.Error(t, firstErr)
		resp, secondErr := summaryClient.Complete(ctx, &model.Request{
			Messages:   []*model.Message{userMsg("summarize 2")},
			ModelClass: model.ModelClassSmall,
		})
		require.NoError(t, secondErr)
		summary := &HistorySummary{
			SourceMessages:    2,
			ReplacedMessages:  2,
			PolicyFingerprint: "custom",
			Message:           resp.Content[0],
		}
		msgs, err := historySummaryMessages(req.Messages, summary)
		return HistoryResult{Messages: msgs, Summary: summary}, err
	}
	agentID := testSubjectAgent(t, h.input.Subject)
	h.runtime.agents[agentID] = h.registration
	endID := testToolHistory(t, h.runtime, agentID, h.base.RunContext, []*model.Message{
		userMsg("old"),
		assistantTextMsg("old reply"),
		userMsg("new"),
	})
	out, err := h.runtime.PlanResumeActivity(t.Context(), &PlanActivityInput{
		AgentID:      agentID,
		RunID:        h.input.RunID,
		HistoryEndID: endID,
		RunContext:   h.base.RunContext,
	})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 2, summaryProvider.calls)
	assert.Nil(t, out.ModelInvocationRecovery, "auth failure on an earlier summary attempt must block planner recovery")
}

type recordingToolsProvider struct {
	observedTools [][]string
	emitToolName  tools.Ident
}

func (p *recordingToolsProvider) CountTokens(ctx context.Context, req *model.Request) (model.TokenCount, error) {
	return (model.TokenEstimator{}).CountTokens(ctx, req)
}

func (p *recordingToolsProvider) Complete(_ context.Context, req *model.Request) (*model.Response, error) {
	names := make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		if td != nil {
			names = append(names, td.Name)
		}
	}
	p.observedTools = append(p.observedTools, names)
	if p.emitToolName != "" {
		msg := model.Message{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ToolUsePart{
					ID:    "stale-cont-call",
					Name:  p.emitToolName.String(),
					Input: rawjson.Message(`{}`),
				},
			},
		}
		resp := testModelResponseWithUsage([]model.Message{msg}, model.TokenUsage{InputTokens: 30, OutputTokens: 5, TotalTokens: 35})
		resp.StopReason = "tool_use"
		return resp, nil
	}
	return testModelResponseWithUsage([]model.Message{*assistantTextMsg("Re-querying narrowed subset instead.")}, model.TokenUsage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40}), nil
}

func (p *recordingToolsProvider) Stream(context.Context, *model.Request) (model.Streamer, error) {
	return nil, errors.New("stream unused")
}

func TestWorkflowCompactionRemovesCompactedContinuationActions(t *testing.T) {
	search, continuation := continuationTestSpecs()
	provider := &recordingToolsProvider{}
	var advertisedInPlanner []string

	h := newRecoveryHarness(t, "workflow-compacted-continuations", []tools.ToolSpec{search, continuation},
		func(_ context.Context, call *ToolCall) (*planner.ToolResult, error) {
			return successfulToolResult(call), nil
		},
		func(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
			defs := in.Agent.AdvertisedToolDefinitions()
			advertisedInPlanner = make([]string, 0, len(defs))
			for _, d := range defs {
				advertisedInPlanner = append(advertisedInPlanner, d.Name)
			}
			client, ok := in.Agent.PlannerModelClient("cont-model")
			require.True(t, ok)
			resp, err := client.Complete(ctx, &model.Request{
				Messages: in.Messages,
				Tools:    defs,
				Model:    "cont-model",
			})
			if err != nil {
				return nil, err
			}
			return &planner.PlanResult{FinalResponse: &planner.FinalResponse{Message: &resp.Content[0]}}, nil
		},
	)
	h.runtime.models["cont-model"] = historyTestClient(t, provider)
	agentID := testSubjectAgent(t, h.input.Subject)
	h.runtime.agents[agentID] = h.registration
	h.base.HistoryEndID = testToolHistory(t, h.runtime, agentID, h.base.RunContext, []*model.Message{userMsg("Scan all pages")})

	const largeCount = 20
	totalCalls := largeCount + 1
	calls := make([]ToolCall, totalCalls)
	records := make([]stepToolRecord, totalCalls)
	publications := make([]pendingHookPublication, totalCalls)
	assistantUses := make([]model.Part, totalCalls)
	outputRefs := make([]*api.ToolOutputRef, totalCalls)
	total := 100

	for i := range totalCalls {
		isSmall := i == largeCount
		callID := fmt.Sprintf("tc-%02d", i)
		modelCallID := fmt.Sprintf("call-%02d", i)
		if isSmall {
			callID = "tc-small"
			modelCallID = "call-small"
		}
		payload := rawjson.Message(fmt.Sprintf(`{"query":"q-%02d","limit":44}`, i))
		itemBodyLen := 1250
		itemCount := 44
		if isSmall {
			itemBodyLen = 12
			itemCount = 5
		}
		items := make([]map[string]any, itemCount)
		for j := range items {
			items[j] = map[string]any{
				"id":   fmt.Sprintf("item-%02d-%02d", i, j),
				"body": strings.Repeat("x", itemBodyLen),
			}
		}
		nextCur := fmt.Sprintf("cur-next-%02d", i)
		call := ToolCall{
			Name:            search.Name,
			ToolCallID:      callID,
			ModelToolCallID: modelCallID,
			Payload:         payload,
		}
		tr := &planner.ToolResult{
			Name:       search.Name,
			ToolCallID: call.ToolCallID,
			Result:     map[string]any{"items": items},
			Bounds: &agent.Bounds{
				Returned:   itemCount,
				Total:      &total,
				Truncated:  true,
				NextCursor: &nextCur,
			},
		}
		rec := materializedToolRecordForTest(t, h.runtime, agentID, h.base, call, tr)
		calls[i] = call
		records[i] = rec
		publications[i] = pendingHookPublication{record: rec.resultRecord}
		outputRefs[i] = &api.ToolOutputRef{
			CallRunID:   rec.callRunID,
			ResultRunID: rec.resultRunID,
			ToolCallID:  call.ToolCallID,
		}
		assistantUses[i] = model.ToolUsePart{
			ID:    call.ModelToolCallID,
			Name:  string(call.Name),
			Input: payload,
		}
	}

	for _, call := range calls {
		sched := newToolCallScheduledEvent(h.input.RunID, h.input.Subject, h.base.RunContext.SessionID, call, "", "", 0)
		require.NoError(t, h.runtime.publishHook(t.Context(), sched, "turn-1"))
	}
	require.NoError(t, h.runtime.publishHookPublications(t.Context(), publications))
	require.NoError(t, h.runtime.appendSelectedModelResponse(
		t.Context(),
		agentID,
		h.base,
		"turn-1",
		"resp-1",
		&PlanResult{ToolCalls: calls},
		[]*model.Message{{Role: model.ConversationRoleAssistant, Parts: assistantUses}},
	))
	require.NoError(t, h.runtime.appendUserToolRecordResults(t.Context(), agentID, h.base, records, "turn-1"))

	out, err := h.runtime.PlanResumeActivity(t.Context(), &PlanActivityInput{
		AgentID:      agentID,
		RunID:        h.input.RunID,
		HistoryEndID: h.base.HistoryEndID,
		RunContext:   h.base.RunContext,
		ToolOutputs:  outputRefs,
	})
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Result)
	require.NotNil(t, out.Result.FinalResponse)
	require.Len(t, provider.observedTools, 1)

	smallCont := continuationActionName(continuation.Name, "tc-small").String()
	assert.Contains(t, advertisedInPlanner, smallCont, "uncompacted paged result must retain its continuation action")
	assert.Contains(t, provider.observedTools[0], smallCont)
	for i := range largeCount {
		compactedCont := continuationActionName(continuation.Name, fmt.Sprintf("tc-%02d", i)).String()
		assert.NotContains(t, advertisedInPlanner, compactedCont, "compacted paged result must not advertise a continuation action")
		assert.NotContains(t, provider.observedTools[0], compactedCont)
	}
}

func TestHistoryCompressionNewestTurnCompactionRemovesCompactedContinuationFromRequestTools(t *testing.T) {
	search, continuation := continuationTestSpecs()
	compactedCont := continuationActionName(continuation.Name, "tc-large-page")
	summaryClient := historyTestClient(t, evidenceSummaryProvider(model.TextPart{Text: "Earlier context summary."}))

	// Provider attempts to call the stale continuation mentioned in the pre-compression reminder.
	provider := &recordingToolsProvider{emitToolName: compactedCont}
	var advertisedBeforeCompress []string

	h := newRecoveryHarness(t, "compress-compacted-continuations", []tools.ToolSpec{search, continuation},
		func(_ context.Context, call *ToolCall) (*planner.ToolResult, error) {
			return successfulToolResult(call), nil
		},
		func(ctx context.Context, in *planner.PlanResumeInput) (*planner.PlanResult, error) {
			defs := in.Agent.AdvertisedToolDefinitions()
			advertisedBeforeCompress = make([]string, 0, len(defs))
			for _, d := range defs {
				advertisedBeforeCompress = append(advertisedBeforeCompress, d.Name)
			}
			client, ok := in.Agent.PlannerModelClient("cont-compress-model")
			require.True(t, ok)
			resp, err := client.Complete(ctx, &model.Request{
				Messages: in.Messages,
				Tools:    defs,
				Model:    "cont-compress-model",
			})
			if err != nil {
				return nil, err
			}
			return &planner.PlanResult{FinalResponse: &planner.FinalResponse{Message: &resp.Content[0]}}, nil
		},
	)
	h.runtime.models["cont-compress-model"] = historyTestClient(t, provider)
	// Set CompressAtMaxInputTokens=2500 so the ~48 KB single-turn paged result (~13,500 tokens)
	// enters PlanResumeActivity uncompacted (<= 1 MB), then gets compacted inside Compress!
	h.registration.Policy.History = Compress(summaryClient, HistoryCompressionConfig{
		AllowEstimatedTokens:     true,
		CompressAtMaxInputTokens: 2500,
		KeepMaxInputTokens:       1500,
		KeepMaxTurns:             4,
	})
	agentID := testSubjectAgent(t, h.input.Subject)
	h.runtime.agents[agentID] = h.registration
	h.base.HistoryEndID = testToolHistory(t, h.runtime, agentID, h.base.RunContext, []*model.Message{userMsg("Fetch page 1")})

	items := make([]map[string]any, 40)
	for j := range items {
		items[j] = map[string]any{
			"id":   fmt.Sprintf("item-%02d", j),
			"body": strings.Repeat("y", 1100),
		}
	}
	payload := rawjson.Message(`{"query":"alpha","limit":40}`)
	nextCur := "cur-page-2"
	total := 120
	call := ToolCall{
		Name:            search.Name,
		ToolCallID:      "tc-large-page",
		ModelToolCallID: "call-large-page",
		Payload:         payload,
	}
	tr := &planner.ToolResult{
		Name:       search.Name,
		ToolCallID: call.ToolCallID,
		Result:     map[string]any{"items": items},
		Bounds: &agent.Bounds{
			Returned:   40,
			Total:      &total,
			Truncated:  true,
			NextCursor: &nextCur,
		},
	}
	rec := materializedToolRecordForTest(t, h.runtime, agentID, h.base, call, tr)
	sched := newToolCallScheduledEvent(h.input.RunID, h.input.Subject, h.base.RunContext.SessionID, call, "", "", 0)
	require.NoError(t, h.runtime.publishHook(t.Context(), sched, "turn-1"))
	require.NoError(t, h.runtime.publishHookPublications(t.Context(), []pendingHookPublication{{record: rec.resultRecord}}))
	require.NoError(t, h.runtime.appendSelectedModelResponse(
		t.Context(),
		agentID,
		h.base,
		"turn-1",
		"resp-1",
		&PlanResult{ToolCalls: []ToolCall{call}},
		[]*model.Message{{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{model.ToolUsePart{
				ID:    call.ModelToolCallID,
				Name:  string(call.Name),
				Input: payload,
			}},
		}},
	))
	require.NoError(t, h.runtime.appendUserToolRecordResults(t.Context(), agentID, h.base, []stepToolRecord{rec}, "turn-1"))

	out, err := h.runtime.PlanResumeActivity(t.Context(), &PlanActivityInput{
		AgentID:      agentID,
		RunID:        h.input.RunID,
		HistoryEndID: h.base.HistoryEndID,
		RunContext:   h.base.RunContext,
		ToolOutputs: []*api.ToolOutputRef{{
			CallRunID:   rec.callRunID,
			ResultRunID: rec.resultRunID,
			ToolCallID:  call.ToolCallID,
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, out)

	// Before Compress ran, the uncompacted activity input advertised compactedCont;
	// after Compress compacted the newest turn, request preparation stripped compactedCont
	// from Request.Tools, and following the stale reminder failed loudly as unadvertised!
	assert.Contains(t, advertisedBeforeCompress, compactedCont.String())
	require.Len(t, provider.observedTools, 1)
	assert.NotContains(t, provider.observedTools[0], compactedCont.String(), "Request.Tools sent to the model must omit continuations whose latest page was compacted by Compress")
	assert.Contains(t, provider.observedTools[0], search.Name.String())
	require.NotNil(t, out.ModelInvocationRecovery, "attempting to call the stripped continuation from a stale reminder must fail loudly as an unadvertised tool")
	assert.Equal(t, compactedCont.String(), out.ModelInvocationRecovery.UnadvertisedToolName)
}

func TestCompactToolBatchMessagesConvergesPastTwoRebuildRounds(t *testing.T) {
	// Stagger three paged tool results by ~120 bytes each so each newly added
	// ~320-byte compactedToolResultReminder lowers the fair per-part byte cap
	// enough to push one additional result into compaction on the next round:
	//   initial pass (0 compacted reminders): compacts {call-1}
	//   round 1     (1 compacted reminder):   compacts {call-1, call-2}
	//   round 2     (2 compacted reminders):  compacts {call-1, call-2, call-3}
	//   round 3     (3 compacted reminders):  converges on {call-1, call-2, call-3}
	makeItems := func(bodyLen int) []any {
		out := make([]any, 10)
		for i := range out {
			out[i] = map[string]any{
				"id":   fmt.Sprintf("row-%02d", i),
				"text": strings.Repeat("z", bodyLen),
			}
		}
		return out
	}

	partLengths := []int{400, 380, 360, 40}
	parts := make([]model.Part, len(partLengths))
	specs := make([]toolBatchReminderSpec, len(partLengths))
	total := 100
	nextCur := "cur-2"

	for i, bodyLen := range partLengths {
		callID := fmt.Sprintf("call-%d", i+1)
		toolName := tools.Ident(fmt.Sprintf("records.list_tier_%d", i+1))
		contName := fmt.Sprintf("continue_tier_%d", i+1)
		parts[i] = model.ToolResultPart{
			ToolUseID: callID,
			Content: map[string]any{
				"items": makeItems(bodyLen),
			},
		}
		specs[i] = toolBatchReminderSpec{
			toolUseID:    callID,
			continueTool: contName,
			cursorField:  "cursor",
			result: &planner.ToolResult{
				Name:       toolName,
				ToolCallID: callID,
				Bounds: &agent.Bounds{
					Returned:   10,
					Total:      &total,
					Truncated:  true,
					NextCursor: &nextCur,
				},
			},
		}
	}

	userMessage := &model.Message{
		Role:  model.ConversationRoleUser,
		Parts: parts,
	}

	// Select a byte budget where pass 0 compacts only {call-1}, round 1 expands
	// to {call-1, call-2}, and round 2 expands to {call-1, call-2, call-3}.
	initialMsgs := buildToolBatchMessages(userMessage, specs, nil)
	initialEncoded, err := transcript.EncodeRunLogDelta(initialMsgs)
	require.NoError(t, err)
	round1Msgs := buildToolBatchMessages(userMessage, specs, map[string]struct{}{"call-1": {}})
	round2Msgs := buildToolBatchMessages(userMessage, specs, map[string]struct{}{"call-1": {}, "call-2": {}})

	maxBytes := 0
	for cut := 10; cut < 2000; cut += 10 {
		candidateBudget := len(initialEncoded) - cut
		_, p0, err0 := transcript.CompactToolResultsToByteBudget(initialMsgs, candidateBudget)
		require.NoError(t, err0)
		if len(p0) != 1 {
			continue
		}
		_, r1, err1 := transcript.CompactToolResultsToByteBudget(round1Msgs, candidateBudget)
		require.NoError(t, err1)
		if len(r1) != 2 {
			continue
		}
		_, r2, err2 := transcript.CompactToolResultsToByteBudget(round2Msgs, candidateBudget)
		require.NoError(t, err2)
		if len(r2) == 3 {
			maxBytes = candidateBudget
			break
		}
	}
	require.NotZero(t, maxBytes, "must find a deterministic budget requiring >= 3 rebuild rounds")

	converged, err := compactToolBatchMessages(userMessage, specs, maxBytes)
	require.NoError(t, err)
	encodedFinal, err := transcript.EncodeRunLogDelta(converged)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(encodedFinal), maxBytes)

	finalCompactedIDs := transcript.CompactedToolUseIDs(converged)
	assert.Contains(t, finalCompactedIDs, "call-1")
	assert.Contains(t, finalCompactedIDs, "call-2")
	assert.Contains(t, finalCompactedIDs, "call-3")
	assert.NotContains(t, finalCompactedIDs, "call-4")

	require.Len(t, converged, 2)
	remText := converged[1].Text()
	assert.NotContains(t, remText, "continue_tier_1")
	assert.NotContains(t, remText, "continue_tier_2")
	assert.NotContains(t, remText, "continue_tier_3", "call-3 compacted on round 2 must have its next-page reminder replaced on round 3")
	assert.Contains(t, remText, "continue_tier_4", "uncompacted call-4 must keep its next-page continuation reminder")
}
