package runtime

// This file reconstructs the exact request described by a reusable history
// summary. Compression and activity admission use the same complete-turn checks
// and message selection, so a policy cannot claim coverage by approximate text
// matching or remove an instruction while describing a different prefix.

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"goa.design/goa-ai/runtime/agent/model"
)

// historySummarySource selects the prefix ending at the count-th non-System
// message. Its System messages supply historical goals, not current commands.
// Bind their exact content and positions to the policy configuration because
// the runtime's source hashes separately bind only conversational evidence.
// Later reminders fall outside this fixed prefix and cannot change its summary.
func historySummarySource(messages []*model.Message, count int, policy string) ([]*model.Message, string, error) {
	var context strings.Builder
	fmt.Fprintf(&context, "%q\n", policy)
	seen := 0
	for i, message := range messages {
		if message.Role == model.ConversationRoleSystem {
			encoded, err := message.MarshalJSON()
			if err != nil {
				return nil, "", fmt.Errorf("runtime: history summary instruction %d: %w", i, err)
			}
			fmt.Fprintf(&context, "%d:%s\n", i, encoded)
		} else {
			seen++
			if seen == count {
				return messages[:i+1], fmt.Sprintf("%x", sha256.Sum256([]byte(context.String()))), nil
			}
		}
	}
	return nil, "", fmt.Errorf("runtime: history summary source requires %d conversational messages, found %d", count, seen)
}

// historySummaryMessages checks a policy's source and replacement lengths
// against the original request. Both must end after complete older turns;
// newest is never summarized. Every original System message keeps its contents
// and its order among the retained messages. The summary follows leading
// instructions, exactly as it does for a newly generated summary.
func historySummaryMessages(messages []*model.Message, summary *HistorySummary) ([]*model.Message, error) {
	systemEnd, turns, keepStart, err := historySummarySelection(messages, summary)
	if err != nil {
		return nil, err
	}
	return assembleHistorySummaryMessages(messages[:systemEnd], turns, keepStart, summary), nil
}

// historySummarySelection validates a summary's source and replacement lengths
// against complete older turn boundaries in messages.
func historySummarySelection(messages []*model.Message, summary *HistorySummary) (int, []turn, int, error) {
	if summary.SourceMessages <= 0 || summary.ReplacedMessages <= 0 ||
		summary.ReplacedMessages > summary.SourceMessages {
		return 0, nil, 0, errors.New("runtime: history summary requires positive source and replaced prefix lengths with replaced <= source")
	}
	if summary.PolicyFingerprint == "" {
		return 0, nil, 0, errors.New("runtime: history summary requires a policy fingerprint")
	}
	systemEnd := systemPrefixEnd(messages)
	turns := parseTurns(messages[systemEnd:])
	covered, keepStart := false, -1
	count := 0
	for i := 0; i < len(turns)-1; i++ {
		count += historyConversationCount(turns[i : i+1])
		if count == summary.SourceMessages {
			covered = true
		}
		if count == summary.ReplacedMessages {
			keepStart = i + 1
		}
	}
	if !covered || keepStart < 0 {
		return 0, nil, 0, fmt.Errorf(
			"runtime: history summary source (%d) and replaced prefix (%d) must end at complete older turns",
			summary.SourceMessages, summary.ReplacedMessages,
		)
	}
	return systemEnd, turns, keepStart, nil
}

// assembleHistorySummaryMessages inserts summary after leading system messages
// and retains complete turns starting at keepStart alongside all system messages.
func assembleHistorySummaryMessages(leadingSystem []*model.Message, turns []turn, keepStart int, summary *HistorySummary) []*model.Message {
	prefix := make([]*model.Message, 0, len(leadingSystem)+1)
	prefix = append(prefix, leadingSystem...)
	prefix = append(prefix, &summary.Message)
	return requestShape(prefix, turns, keepStart)
}

// historyConversationCount measures the source and replacement prefixes in
// conversational messages. System instructions are not included in either count.
func historyConversationCount(turns []turn) int {
	count := 0
	for _, turn := range turns {
		for _, message := range turn.messages {
			if message.Role != model.ConversationRoleSystem {
				count++
			}
		}
	}
	return count
}

// systemPrefixEnd finds the insertion point after original leading instructions.
// Later instructions stay where requestShape places their original turns.
func systemPrefixEnd(messages []*model.Message) int {
	for i, message := range messages {
		if message.Role != model.ConversationRoleSystem {
			return i
		}
	}
	return len(messages)
}
