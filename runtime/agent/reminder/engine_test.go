package reminder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/internal/modelmetadata"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
)

func TestEngineAddAndSnapshot(t *testing.T) {
	e := NewEngine()
	const runID = "run-1"

	e.AddReminder(runID, Reminder{
		ID:       "r1",
		Text:     "first",
		Priority: TierGuidance,
	})
	e.AddReminder(runID, Reminder{
		ID:       "r2",
		Text:     "second",
		Priority: TierSafety,
	})

	rems := e.Snapshot(runID)
	if len(rems) != 2 {
		t.Fatalf("expected 2 reminders, got %d", len(rems))
	}
	if rems[0].ID != "r2" || rems[1].ID != "r1" {
		t.Errorf("expected safety reminder first, got %q then %q", rems[0].ID, rems[1].ID)
	}
}

func TestEngineRateLimitingAndCaps(t *testing.T) {
	e := NewEngine()
	const runID = "run-2"

	e.AddReminder(runID, Reminder{
		ID:              "limited",
		Text:            "limited",
		Priority:        TierGuidance,
		MaxPerRun:       1,
		MinTurnsBetween: 2,
	})

	// First turn: reminder should emit.
	rems := e.Snapshot(runID)
	if len(rems) != 1 {
		t.Fatalf("expected 1 reminder on first turn, got %d", len(rems))
	}

	// Second turn: rate limit prevents emission.
	rems = e.Snapshot(runID)
	if len(rems) != 0 {
		t.Fatalf("expected 0 reminders on second turn, got %d", len(rems))
	}

	// Further turns should still respect MaxPerRun.
	_ = e.Snapshot(runID)
	rems = e.Snapshot(runID)
	if len(rems) != 0 {
		t.Fatalf("expected 0 reminders after cap, got %d", len(rems))
	}
}

func TestInjectMessages(t *testing.T) {
	msgs := []*model.Message{
		{
			Role: model.ConversationRoleSystem,
			Parts: []model.Part{
				model.TextPart{Text: "preamble"},
			},
		},
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.TextPart{Text: "user question"},
			},
		},
		{
			Role: model.ConversationRoleAssistant,
			Parts: []model.Part{
				model.ThinkingPart{Text: "thinking", Signature: "sig", Final: true},
				model.ToolUsePart{ID: "tu1", Name: "tool", Input: rawjson.Message(`{"q":"x"}`)},
			},
		},
		{
			Role: model.ConversationRoleUser,
			Parts: []model.Part{
				model.ToolResultPart{ToolUseID: "tu1", Content: map[string]any{"ok": true}},
			},
		},
	}
	rems := []Reminder{
		{
			ID:       "r1",
			Text:     "run-start",
			Priority: TierSafety,
			Attachment: Attachment{
				Kind: AttachmentRunStart,
			},
		},
		{
			ID:       "r2",
			Text:     "per-turn",
			Priority: TierGuidance,
			Attachment: Attachment{
				Kind: AttachmentUserTurn,
			},
		},
	}

	out, err := InjectMessages(msgs, rems)
	if err != nil {
		t.Fatalf("inject messages: %v", err)
	}
	if len(out) != 5 {
		t.Fatalf("expected 5 messages after injection, got %d", len(out))
	}
	if out[0].Role != model.ConversationRoleSystem {
		t.Fatalf("expected first message to be system, got %q", out[0].Role)
	}
	if out[1].Role != model.ConversationRoleUser {
		t.Fatalf("expected second message to be user, got %q", out[1].Role)
	}
	if out[2].Role != model.ConversationRoleAssistant {
		t.Fatalf("expected third message to be assistant, got %q", out[2].Role)
	}
	if out[3].Role != model.ConversationRoleUser {
		t.Fatalf("expected fourth message to be tool_result user message, got %q", out[3].Role)
	}
	if out[4].Role != model.ConversationRoleSystem {
		t.Fatalf("expected fifth message to be injected system, got %q", out[4].Role)
	}
}

// A recovery reminder marks the one grouped per-turn System message without
// changing its position or the message count, including when the request ends
// on assistant text a rejected response already published.
func TestInjectMessagesMarksRecoveryMessage(t *testing.T) {
	history := []*model.Message{
		{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "question"}}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{
			model.ToolUsePart{ID: "tu1", Name: "tool", Input: rawjson.Message(`{}`)},
		}},
		{Role: model.ConversationRoleUser, Parts: []model.Part{
			model.ToolResultPart{ToolUseID: "tu1", Content: map[string]any{"ok": true}},
		}},
		{Role: model.ConversationRoleAssistant, Parts: []model.Part{model.TextPart{Text: "published note"}}},
	}
	userTurn := Reminder{ID: "guidance", Text: "guidance", Attachment: Attachment{Kind: AttachmentUserTurn}}
	recovery := Reminder{ID: "recovery", Text: "replace it", Attachment: Attachment{Kind: AttachmentRecovery}}
	cases := []struct {
		name      string
		reminders []Reminder
		marked    bool
		text      string
	}{
		{name: "user turn only", reminders: []Reminder{userTurn}, text: "<system-reminder>guidance</system-reminder>"},
		{name: "recovery only", reminders: []Reminder{recovery}, marked: true, text: "<system-reminder>replace it</system-reminder>"},
		{
			name:      "recovery grouped with user turn",
			reminders: []Reminder{recovery, userTurn},
			marked:    true,
			text:      "<system-reminder>replace it</system-reminder>\n\n<system-reminder>guidance</system-reminder>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := InjectMessages(history, tc.reminders)
			require.NoError(t, err)
			require.Len(t, out, len(history)+1)
			injected := out[3]
			assert.Equal(t, model.ConversationRoleSystem, injected.Role)
			assert.Equal(t, []model.Part{model.TextPart{Text: tc.text}}, injected.Parts)
			requested, err := modelmetadata.Flag(injected.Meta, modelmetadata.RecoveryResume)
			require.NoError(t, err)
			assert.Equal(t, tc.marked, requested)
			assert.Equal(t, model.ConversationRoleAssistant, out[4].Role)
		})
	}
}
