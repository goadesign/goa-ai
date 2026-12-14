// Package transcript compacts oversized successful ToolResultPart.Content values
// across a message batch or turn without mutating caller messages or altering
// durable ToolResultReceivedEvent records.
//
// Deterministic workflow execution contract:
//   - CompactToolResultsToByteBudget executes directly on deterministic workflow
//     threads (for example Temporal workflow tasks enforcing strict 1-second
//     deadlock detection).
//   - All object key traversals sort keys lexicographically; the implementation
//     performs no wall-clock reads, no random sampling, and no I/O.
//   - Compaction tracks exact JSON byte lengths incrementally in O(N) linear
//     time without repeated full-object JSON re-marshaling or per-attempt
//     deep message cloning.
//
// Transcript contract:
//   - Caller *model.Message pointers, Part slices, and Content maps/slices are
//     never mutated in place.
//   - Every ToolResultPart preserves its exact ToolUseID, IsError flag, and
//     Blocks so provider tool_use/tool_result pairing invariants always hold.
//   - Failed tool results (IsError=true) and non-ToolResultPart parts are never
//     modified.
//   - Water-filling fair byte shares leave smaller tool results untouched and
//     preserve bounds, preview, scalar summary/count/status fields, leading
//     collection elements, and retained_items truncation counts on compacted
//     results.
package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"unicode/utf8"

	"goa.design/goa-ai/runtime/agent/model"
)

type (
	compactablePart struct {
		msgIdx        int
		partIdx       int
		toolUseID     string
		raw           []byte
		originalBytes int
		minStubBytes  int
		decoded       any
		hasDecoded    bool
	}

	partReplacement struct {
		msgIdx    int
		partIdx   int
		toolUseID string
		content   any
		bytes     int
	}

	jsonFieldEntry struct {
		keyLen int
		valLen int
		value  any
	}

	// jsonObjectBuilder tracks the exact encoding/json byte length of a
	// map[string]any incrementally so object compaction never re-marshals the
	// growing map as fields and collection prefixes are added.
	jsonObjectBuilder struct {
		fields map[string]jsonFieldEntry
		values map[string]any
		bytes  int
	}
)

const (
	// ToolResultCompactedReasonTurnInputBudget identifies a successful
	// ToolResultPart.Content value that was compacted to satisfy a turn or
	// run-log delta input budget.
	ToolResultCompactedReasonTurnInputBudget = "turn_input_budget"

	shortScalarStringLimit = 256
)

var nullJSONPlaceholder = json.RawMessage("null")

// CanCompactToolResults reports whether messages contains at least one
// successful ToolResultPart whose JSON-encoded Content can be reduced in size.
func CanCompactToolResults(messages []*model.Message) bool {
	parts, err := collectCompactableParts(messages)
	if err != nil {
		return false
	}
	for i := range parts {
		if len(parts[i].raw) > parts[i].minStubBytes {
			return true
		}
	}
	return false
}

// CompactableToolResultBytes returns the combined JSON-encoded byte size of all
// successful, non-nil ToolResultPart.Content values in messages.
func CompactableToolResultBytes(messages []*model.Message) int {
	parts, err := collectCompactableParts(messages)
	if err != nil {
		return 0
	}
	total := 0
	for i := range parts {
		total += len(parts[i].raw)
	}
	return total
}

// CompactToolResultsToByteBudget compacts successful ToolResultPart.Content
// values in messages until EncodeRunLogDelta(result) is at most maxDeltaBytes
// or every compactable result has reached its minimal compaction stub.
//
// It returns the compacted message slice alongside the set of ToolUseIDs whose
// ToolResultPart.Content was compacted. When messages already encodes within
// maxDeltaBytes or contains no shrinkable tool results, it returns
// (messages, nil, nil). Caller messages and nested Content values are never
// mutated.
func CompactToolResultsToByteBudget(messages []*model.Message, maxDeltaBytes int) ([]*model.Message, map[string]struct{}, error) {
	if len(messages) == 0 || maxDeltaBytes < 0 {
		return messages, nil, nil
	}
	parts, err := collectCompactableParts(messages)
	if err != nil {
		return nil, nil, err
	}
	if len(parts) == 0 {
		if _, err := EncodeRunLogDelta(messages); err != nil {
			return nil, nil, err
		}
		return messages, nil, nil
	}

	overhead, err := measureRunLogDeltaOverhead(messages, parts)
	if err != nil {
		return nil, nil, err
	}
	shrinkable := false
	sumContent := 0
	for i := range parts {
		sumContent += len(parts[i].raw)
		if len(parts[i].raw) > parts[i].minStubBytes {
			shrinkable = true
		}
	}
	if overhead+sumContent <= maxDeltaBytes || !shrinkable {
		return messages, nil, nil
	}

	contentBudget := max(0, maxDeltaBytes-overhead)
	var winningUpdates []partReplacement
	for attempt := range 5 {
		updates, compactedSum, err := planPartCompactions(parts, contentBudget)
		if err != nil {
			return nil, nil, err
		}
		if len(updates) > 0 {
			winningUpdates = updates
		}
		deltaBytes := overhead + compactedSum
		if deltaBytes <= maxDeltaBytes || contentBudget == 0 {
			break
		}
		if attempt == 3 {
			contentBudget = 0
			continue
		}
		excess := deltaBytes - maxDeltaBytes
		if excess >= contentBudget {
			contentBudget = 0
		} else {
			contentBudget = max(0, contentBudget-excess-max(64, excess/4))
		}
	}
	if len(winningUpdates) == 0 {
		return messages, nil, nil
	}
	return materializeCompactedMessages(messages, winningUpdates)
}

// CompactToolResultsToContentBudget compacts successful ToolResultPart.Content
// values in messages so their combined JSON-encoded Content size is bounded by
// maxContentBytes (or minimal compaction stubs when maxContentBytes <= 0).
//
// Water-filling fair shares leave smaller tool results intact while compacting
// larger tool results down to the fair per-part cap. It returns the compacted
// message slice alongside the set of compacted ToolUseIDs (nil when no part
// needed compaction). Caller messages and nested Content values are never
// mutated.
func CompactToolResultsToContentBudget(messages []*model.Message, maxContentBytes int) ([]*model.Message, map[string]struct{}, error) {
	if len(messages) == 0 {
		return messages, nil, nil
	}
	parts, err := collectCompactableParts(messages)
	if err != nil {
		return nil, nil, err
	}
	if len(parts) == 0 {
		return messages, nil, nil
	}
	updates, _, err := planPartCompactions(parts, max(0, maxContentBytes))
	if err != nil {
		return nil, nil, err
	}
	if len(updates) == 0 {
		return messages, nil, nil
	}
	return materializeCompactedMessages(messages, updates)
}

// IsCompactedToolResultContent reports whether content is a successful
// ToolResultPart.Content payload compacted under ToolResultCompactedReasonTurnInputBudget.
func IsCompactedToolResultContent(content any) bool {
	if isTurnBudgetCompactedMap(content) {
		return true
	}
	switch raw := content.(type) {
	case json.RawMessage:
		decoded, err := decodeToolResultJSONValue(raw)
		return err == nil && isTurnBudgetCompactedMap(decoded)
	case []byte:
		decoded, err := decodeToolResultJSONValue(json.RawMessage(raw))
		return err == nil && isTurnBudgetCompactedMap(decoded)
	default:
		return false
	}
}

// CompactedToolUseIDs returns the set of non-empty ToolUseIDs in messages whose
// successful ToolResultPart.Content payloads carry a turn-input-budget
// compaction marker. It returns nil when no compacted tool results are present.
func CompactedToolUseIDs(messages []*model.Message) map[string]struct{} {
	var ids map[string]struct{}
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		for _, part := range msg.Parts {
			tr, ok := part.(model.ToolResultPart)
			if !ok || tr.IsError || tr.ToolUseID == "" {
				continue
			}
			if IsCompactedToolResultContent(tr.Content) {
				if ids == nil {
					ids = make(map[string]struct{})
				}
				ids[tr.ToolUseID] = struct{}{}
			}
		}
	}
	return ids
}

// VerifyCompactedTurnMessages checks that candidate preserves every message
// role, metadata map, part order, non-ToolResultPart value, error tool result,
// ToolUseID, IsError flag, and Blocks slice from original, while allowing
// successful ToolResultPart.Content values to be replaced with valid
// turn_input_budget compactions that reduce JSON byte size (or newly introduce
// a compaction stub without growing byte size).
func VerifyCompactedTurnMessages(original, candidate []*model.Message) (bool, error) {
	if len(original) != len(candidate) {
		return false, fmt.Errorf("transcript: compacted turn message count %d does not match original %d", len(candidate), len(original))
	}
	compactedAny := false
	for i := range original {
		origMsg, candMsg := original[i], candidate[i]
		if origMsg == nil || candMsg == nil {
			if origMsg != candMsg {
				return false, fmt.Errorf("transcript: message %d nil mismatch", i)
			}
			continue
		}
		if origMsg.Role != candMsg.Role {
			return false, fmt.Errorf("transcript: message %d role %q does not match original %q", i, candMsg.Role, origMsg.Role)
		}
		if !equalJSONValues(origMsg.Meta, candMsg.Meta) {
			return false, fmt.Errorf("transcript: message %d metadata changed", i)
		}
		if len(origMsg.Parts) != len(candMsg.Parts) {
			return false, fmt.Errorf("transcript: message %d part count %d does not match original %d", i, len(candMsg.Parts), len(origMsg.Parts))
		}
		for j := range origMsg.Parts {
			origTR, origIsTR := origMsg.Parts[j].(model.ToolResultPart)
			if !origIsTR || origTR.IsError {
				if !equalMessagePart(origMsg.Role, origMsg.Parts[j], candMsg.Parts[j]) {
					return false, fmt.Errorf("transcript: message %d part %d changed outside successful ToolResultPart.Content", i, j)
				}
				continue
			}
			candTR, candIsTR := candMsg.Parts[j].(model.ToolResultPart)
			if !candIsTR {
				return false, fmt.Errorf("transcript: message %d part %d replaced ToolResultPart with %T", i, j, candMsg.Parts[j])
			}
			if candTR.ToolUseID != origTR.ToolUseID || candTR.IsError != origTR.IsError {
				return false, fmt.Errorf("transcript: message %d part %d altered ToolResultPart identity or error flag", i, j)
			}
			if !equalJSONValues(origTR.Blocks, candTR.Blocks) {
				return false, fmt.Errorf("transcript: message %d part %d altered ToolResultPart.Blocks", i, j)
			}
			if equalJSONValues(origTR.Content, candTR.Content) {
				continue
			}
			if err := verifyCompactedContent(origTR.Content, candTR.Content); err != nil {
				return false, fmt.Errorf("transcript: message %d part %d: %w", i, j, err)
			}
			compactedAny = true
		}
	}
	return compactedAny, nil
}

// collectCompactableParts inspects messages without mutating them and marshals
// each successful, non-nil ToolResultPart.Content once. Full JSON decoding is
// deferred until a part actually requires compaction unless the payload may
// already carry prior compaction metadata.
func collectCompactableParts(messages []*model.Message) ([]compactablePart, error) {
	var parts []compactablePart
	for i, msg := range messages {
		if msg == nil {
			continue
		}
		for j, part := range msg.Parts {
			tr, ok := part.(model.ToolResultPart)
			if !ok || tr.IsError || tr.Content == nil {
				continue
			}
			raw, err := json.Marshal(tr.Content)
			if err != nil {
				return nil, fmt.Errorf("transcript: marshal tool_result %q content: %w", tr.ToolUseID, err)
			}
			if !hasNonNullToolResultJSON(raw) {
				continue
			}
			origBytes := len(raw)
			var (
				decoded    any
				hasDecoded bool
			)
			if len(raw) <= 128 || bytes.Contains(raw, []byte(`"compacted"`)) {
				decoded, err = decodeToolResultJSONValue(raw)
				if err != nil {
					return nil, err
				}
				hasDecoded = true
				origBytes = originalContentBytes(decoded, len(raw))
			}
			parts = append(parts, compactablePart{
				msgIdx:        i,
				partIdx:       j,
				toolUseID:     tr.ToolUseID,
				raw:           raw,
				originalBytes: origBytes,
				minStubBytes:  stubEncodedBytes(origBytes),
				decoded:       decoded,
				hasDecoded:    hasDecoded,
			})
		}
	}
	return parts, nil
}

// ensureDecoded unmarshals p.raw into canonical JSON-compatible Go values at
// most once across all budget attempts.
func (p *compactablePart) ensureDecoded() (any, error) {
	if p.hasDecoded {
		return p.decoded, nil
	}
	decoded, err := decodeToolResultJSONValue(p.raw)
	if err != nil {
		return nil, err
	}
	p.decoded = decoded
	p.hasDecoded = true
	return decoded, nil
}

// measureRunLogDeltaOverhead measures the exact JSON framing size of messages
// excluding the compactable ToolResultPart.Content byte slices so the caller
// never marshals megabyte-scale Content values twice.
func measureRunLogDeltaOverhead(messages []*model.Message, parts []compactablePart) (int, error) {
	shell := slices.Clone(messages)
	copiedMsgs := make(map[int]bool, len(parts))
	for i := range parts {
		p := parts[i]
		if !copiedMsgs[p.msgIdx] {
			msgCopy := *shell[p.msgIdx]
			msgCopy.Parts = slices.Clone(msgCopy.Parts)
			shell[p.msgIdx] = &msgCopy
			copiedMsgs[p.msgIdx] = true
		}
		tr := shell[p.msgIdx].Parts[p.partIdx].(model.ToolResultPart)
		tr.Content = nullJSONPlaceholder
		shell[p.msgIdx].Parts[p.partIdx] = tr
	}
	encodedShell, err := EncodeRunLogDelta(shell)
	if err != nil {
		return 0, err
	}
	return len(encodedShell) - len(parts)*len(nullJSONPlaceholder), nil
}

// planPartCompactions computes compacted Content replacements in memory for
// parts exceeding the water-filling per-part byte cap and returns the resulting
// total Content byte length across all compactable parts.
func planPartCompactions(parts []compactablePart, contentBudget int) ([]partReplacement, int, error) {
	sumBytes := 0
	shrinkable := false
	for i := range parts {
		sumBytes += len(parts[i].raw)
		if len(parts[i].raw) > parts[i].minStubBytes {
			shrinkable = true
		}
	}
	if !shrinkable || sumBytes <= contentBudget {
		return nil, sumBytes, nil
	}

	perPartCap := waterFillingCap(parts, contentBudget)
	var updates []partReplacement
	compactedSum := 0
	for i := range parts {
		p := &parts[i]
		if len(p.raw) <= perPartCap || len(p.raw) <= p.minStubBytes {
			compactedSum += len(p.raw)
			continue
		}
		decoded, err := p.ensureDecoded()
		if err != nil {
			return nil, 0, err
		}
		compacted, compactedBytes, changed := compactValueToBudget(decoded, p.raw, p.originalBytes, perPartCap)
		if !changed {
			compactedSum += len(p.raw)
			continue
		}
		compactedSum += compactedBytes
		updates = append(updates, partReplacement{
			msgIdx:    p.msgIdx,
			partIdx:   p.partIdx,
			toolUseID: p.toolUseID,
			content:   compacted,
			bytes:     compactedBytes,
		})
	}
	return updates, compactedSum, nil
}

// materializeCompactedMessages deep-clones messages once (omitting replaced
// Content maps from reflection cloning because each replacement was freshly
// decoded from isolated JSON bytes) and installs updates.
func materializeCompactedMessages(messages []*model.Message, updates []partReplacement) ([]*model.Message, map[string]struct{}, error) {
	shell := slices.Clone(messages)
	copiedMsgs := make(map[int]bool, len(updates))
	for _, u := range updates {
		if shell[u.msgIdx] == nil {
			continue
		}
		if !copiedMsgs[u.msgIdx] {
			msgCopy := *shell[u.msgIdx]
			msgCopy.Parts = slices.Clone(msgCopy.Parts)
			shell[u.msgIdx] = &msgCopy
			copiedMsgs[u.msgIdx] = true
		}
		tr := shell[u.msgIdx].Parts[u.partIdx].(model.ToolResultPart)
		tr.Content = nil
		shell[u.msgIdx].Parts[u.partIdx] = tr
	}
	cloned, err := model.CloneMessages(shell)
	if err != nil {
		return nil, nil, fmt.Errorf("transcript: clone messages for compaction: %w", err)
	}
	compactedIDs := make(map[string]struct{}, len(updates))
	for _, u := range updates {
		part := cloned[u.msgIdx].Parts[u.partIdx].(model.ToolResultPart)
		part.Content = u.content
		cloned[u.msgIdx].Parts[u.partIdx] = part
		if u.toolUseID != "" {
			compactedIDs[u.toolUseID] = struct{}{}
		}
	}
	return cloned, compactedIDs, nil
}

// waterFillingCap computes the max-min fair per-part byte cap across parts so
// that parts smaller than the cap remain untouched and larger parts share the
// remaining budget equally.
func waterFillingCap(parts []compactablePart, budget int) int {
	if budget <= 0 || len(parts) == 0 {
		return 0
	}
	sizes := make([]int, len(parts))
	for i := range parts {
		sizes[i] = len(parts[i].raw)
	}
	slices.Sort(sizes)
	remaining := budget
	for i, sz := range sizes {
		left := len(sizes) - i
		fair := remaining / left
		if sz <= fair {
			remaining -= sz
			continue
		}
		return fair
	}
	return sizes[len(sizes)-1]
}

// compactValueToBudget builds a fresh compacted map[string]any representation of
// decoded whose JSON encoding fits within max(partBudget, minimalStubBytes).
func compactValueToBudget(decoded any, raw []byte, originalBytes, partBudget int) (any, int, bool) {
	currentBytes := len(raw)
	stubBytes := stubEncodedBytes(originalBytes)
	if currentBytes <= stubBytes || currentBytes <= partBudget {
		return decoded, currentBytes, false
	}
	if partBudget <= stubBytes {
		return minimalCompactedStub(originalBytes), stubBytes, true
	}

	b := newStubObjectBuilder(originalBytes)
	switch val := decoded.(type) {
	case map[string]any:
		compactObjectInto(b, val, raw, partBudget)
	case string:
		fitPreviewString(b, val, partBudget)
	case []any:
		compactRootArrayInto(b, val, raw, partBudget)
	default:
		fitPreviewString(b, string(raw), partBudget)
	}

	if b.bytes > partBudget || b.bytes >= currentBytes {
		fb := newStubObjectBuilder(originalBytes)
		if m, ok := decoded.(map[string]any); ok {
			if boundsVal, exists := m["bounds"]; exists && boundsVal != nil {
				fb.trySet("bounds", boundsVal, partBudget)
			}
			if p, ok := m["preview"].(string); ok && p != "" {
				fitPreviewString(fb, p, partBudget)
			}
		}
		if !fb.has("preview") {
			fitPreviewString(fb, string(raw), partBudget)
		}
		if fb.bytes > partBudget || fb.bytes >= currentBytes {
			return minimalCompactedStub(originalBytes), stubBytes, true
		}
		return fb.toMap(), fb.bytes, true
	}
	return b.toMap(), b.bytes, true
}

// compactObjectInto populates b with bounds, preview, top-level scalar fields,
// leading slice/map elements, and retained_items truncation metadata from src
// within partBudget. Whenever fields or collection elements are dropped and no
// explicit preview exists on b, it populates preview from the raw JSON payload
// up to partBudget.
func compactObjectInto(b *jsonObjectBuilder, src map[string]any, raw []byte, partBudget int) {
	priorTotals := priorRetainedTotals(src)

	if boundsVal, exists := src["bounds"]; exists && boundsVal != nil {
		b.trySet("bounds", boundsVal, partBudget)
	}
	explicitPreview, _ := src["preview"].(string)
	if explicitPreview != "" && len(explicitPreview) <= shortScalarStringLimit {
		fitPreviewString(b, explicitPreview, partBudget)
	}

	keys := make([]string, 0, len(src))
	for k := range src {
		switch k {
		case "compacted", "reason", "original_bytes", "retained_items", "bounds", "preview":
			continue
		default:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	scalarKeys := make([]string, 0, len(keys))
	complexKeys := make([]string, 0, len(keys))
	for _, k := range keys {
		if isCompactScalar(src[k]) {
			scalarKeys = append(scalarKeys, k)
		} else {
			complexKeys = append(complexKeys, k)
		}
	}

	dropped := false
	for _, k := range scalarKeys {
		if !b.trySet(k, src[k], partBudget) {
			dropped = true
		}
	}

	retained := newJSONObjectBuilder()
	retainedKeyLen := len(`"retained_items"`)
	if len(priorTotals) > 0 {
		priorKeys := make([]string, 0, len(priorTotals))
		for fk := range priorTotals {
			if _, stillPresent := src[fk]; !stillPresent {
				priorKeys = append(priorKeys, fk)
			}
		}
		sort.Strings(priorKeys)
		for _, fk := range priorKeys {
			tot := priorTotals[fk]
			if tot <= 0 {
				continue
			}
			setRetainedItemsEntry(b, retained, retainedKeyLen, fk, 0, tot, partBudget)
			dropped = true
		}
	}

	// Precompute the retained_items metadata footprint for each collection key so
	// an earlier large collection leaves room (~35 bytes) for later truncated
	// sibling collections to record their retained_items counts when budget allows.
	collectionMetaCosts := make([]int, len(complexKeys))
	remainingMetaReserve := 0
	for i, k := range complexKeys {
		tot := collectionTotalForField(src[k], priorTotals[k])
		if tot <= 0 {
			continue
		}
		cost := encodedJSONStringLen(k) + 2 + retainedCountObjectBytes(tot, tot)
		collectionMetaCosts[i] = cost
		remainingMetaReserve += cost
	}

	for i, k := range complexKeys {
		remainingMetaReserve -= collectionMetaCosts[i]
		reserve := remainingMetaReserve
		if reserve > 0 && !b.has("retained_items") {
			// Account for ,"retained_items":{} outer wrapper when not yet present.
			reserve += retainedKeyLen + 4
		}
		effectiveBudget := partBudget
		if reserve > 0 && b.bytes+reserve+16 < partBudget {
			effectiveBudget = partBudget - reserve
		}

		switch v := src[k].(type) {
		case string:
			if partBudget-b.bytes <= 8 {
				dropped = true
				continue
			}
			if fitStringField(b, k, v, effectiveBudget) {
				dropped = true
			}
		case []any:
			origTotal := max(len(v), priorTotals[k])
			if fitSliceField(b, retained, retainedKeyLen, k, v, origTotal, effectiveBudget, partBudget) {
				dropped = true
			}
		case map[string]any:
			origTotal := max(len(v), priorTotals[k])
			if fitMapField(b, retained, retainedKeyLen, k, v, origTotal, effectiveBudget, partBudget) {
				dropped = true
			}
		default:
			dropped = true
		}
	}

	if !b.has("preview") && explicitPreview != "" {
		fitPreviewString(b, explicitPreview, partBudget)
	}
	if !b.has("preview") && dropped {
		fitPreviewString(b, string(raw), partBudget)
	}
}

// fitSliceField retains either the full slice v (when untruncated and fitting)
// or the longest non-empty leading prefix of v alongside retained_items[key]
// truncation counts, in a single linear pass over the fitting prefix.
func fitSliceField(
	b, retained *jsonObjectBuilder,
	retainedKeyLen int,
	key string,
	items []any,
	origTotal, effectiveBudget, hardBudget int,
) bool {
	keyLen := encodedJSONStringLen(key)
	if len(items) == 0 && origTotal == 0 {
		if b.maxValueBytes(key, keyLen, effectiveBudget) < 2 {
			return true
		}
		b.set(key, keyLen, 2, []any{})
		return false
	}
	if len(items) == 0 {
		setRetainedItemsEntry(b, retained, retainedKeyLen, key, 0, origTotal, hardBudget)
		return true
	}

	maxFullVal := b.maxValueBytes(key, keyLen, effectiveBudget)
	var prefixArrayBytes []int
	running := 1
	fitAll := true
	for idx := range items {
		if maxFullVal < 2 {
			fitAll = false
			break
		}
		elemLen := encodedJSONValueLen(items[idx])
		next := running + elemLen + 1
		if next > maxFullVal {
			fitAll = false
			break
		}
		running = next
		prefixArrayBytes = append(prefixArrayBytes, running)
	}
	if fitAll && len(items) == origTotal {
		b.set(key, keyLen, running, slices.Clone(items))
		return false
	}

	// Reserve worst-case digit width for retained_items[key] first so adding the
	// slice prefix cannot push b past effectiveBudget/hardBudget.
	metaRecorded := setRetainedItemsEntry(b, retained, retainedKeyLen, key, origTotal, origTotal, hardBudget)
	avail := b.maxValueBytes(key, keyLen, effectiveBudget)
	kept := len(prefixArrayBytes)
	for kept > 0 && prefixArrayBytes[kept-1] > avail {
		kept--
	}
	if kept > 0 {
		b.set(key, keyLen, prefixArrayBytes[kept-1], slices.Clone(items[:kept]))
	} else {
		b.delete(key)
	}
	if metaRecorded {
		setRetainedItemsEntry(b, retained, retainedKeyLen, key, kept, origTotal, hardBudget)
	}
	return true
}

// fitMapField retains either the full map m (when untruncated and fitting) or
// sorted key-value pairs of m that fit within budget (skipping oversized keys
// so smaller alphabetically later sibling keys still fit) alongside
// retained_items[key] truncation counts.
func fitMapField(
	b, retained *jsonObjectBuilder,
	retainedKeyLen int,
	key string,
	m map[string]any,
	origTotal, effectiveBudget, hardBudget int,
) bool {
	keyLen := encodedJSONStringLen(key)
	if len(m) == 0 && origTotal == 0 {
		if b.maxValueBytes(key, keyLen, effectiveBudget) < 2 {
			return true
		}
		b.set(key, keyLen, 2, map[string]any{})
		return false
	}
	if len(m) == 0 {
		setRetainedItemsEntry(b, retained, retainedKeyLen, key, 0, origTotal, hardBudget)
		return true
	}

	subKeys := make([]string, 0, len(m))
	for k := range m {
		subKeys = append(subKeys, k)
	}
	sort.Strings(subKeys)

	maxFullVal := b.maxValueBytes(key, keyLen, effectiveBudget)
	sub := newJSONObjectBuilder()
	var addedOrder []string
	if maxFullVal >= 2 {
		for _, sk := range subKeys {
			if maxFullVal-sub.bytes <= 4 {
				break
			}
			skLen := encodedJSONStringLen(sk)
			maxSubVal := sub.maxValueBytes(sk, skLen, maxFullVal)
			if maxSubVal < 1 {
				continue
			}
			svLen := encodedJSONValueLen(m[sk])
			if svLen <= maxSubVal {
				sub.set(sk, skLen, svLen, m[sk])
				addedOrder = append(addedOrder, sk)
			}
		}
	}
	if len(addedOrder) == len(m) && len(m) == origTotal {
		b.set(key, keyLen, sub.bytes, sub.toMap())
		return false
	}

	metaRecorded := setRetainedItemsEntry(b, retained, retainedKeyLen, key, origTotal, origTotal, hardBudget)
	avail := b.maxValueBytes(key, keyLen, effectiveBudget)
	for len(addedOrder) > 0 && sub.bytes > avail {
		last := addedOrder[len(addedOrder)-1]
		addedOrder = addedOrder[:len(addedOrder)-1]
		sub.delete(last)
	}
	kept := len(addedOrder)
	if kept > 0 {
		b.set(key, keyLen, sub.bytes, sub.toMap())
	} else {
		b.delete(key)
	}
	if metaRecorded {
		setRetainedItemsEntry(b, retained, retainedKeyLen, key, kept, origTotal, hardBudget)
	}
	return true
}

// setRetainedItemsEntry inserts or updates retained_items[field] =
// {"retained": kept, "total": total} on b if doing so fits within budget.
func setRetainedItemsEntry(
	b, retained *jsonObjectBuilder,
	retainedKeyLen int,
	field string,
	kept, total, budget int,
) bool {
	fieldKeyLen := encodedJSONStringLen(field)
	prevEntry, hadPrev := retained.fields[field]
	entryObj := map[string]any{
		"retained": json.Number(strconv.Itoa(kept)),
		"total":    json.Number(strconv.Itoa(total)),
	}
	entryBytes := retainedCountObjectBytes(kept, total)
	retained.set(field, fieldKeyLen, entryBytes, entryObj)

	if retained.bytes <= b.maxValueBytes("retained_items", retainedKeyLen, budget) {
		b.set("retained_items", retainedKeyLen, retained.bytes, retained.toMap())
		return true
	}

	if hadPrev {
		retained.set(field, prevEntry.keyLen, prevEntry.valLen, prevEntry.value)
	} else {
		retained.delete(field)
	}
	if len(retained.fields) == 0 {
		b.delete("retained_items")
	} else {
		b.set("retained_items", retainedKeyLen, retained.bytes, retained.toMap())
	}
	return false
}

// compactRootArrayInto preserves total count and leading items of a top-level
// array tool result within partBudget, falling back to a UTF-8 JSON preview when
// elements were omitted.
func compactRootArrayInto(b *jsonObjectBuilder, items []any, raw []byte, partBudget int) {
	if !b.trySet("total_items", json.Number(strconv.Itoa(len(items))), partBudget) {
		fitPreviewString(b, string(raw), partBudget)
		return
	}
	itemsKeyLen := len(`"items"`)
	avail := b.maxValueBytes("items", itemsKeyLen, partBudget)
	if len(items) == 0 {
		if avail >= 2 {
			b.set("items", itemsKeyLen, 2, []any{})
			return
		}
		fitPreviewString(b, string(raw), partBudget)
		return
	}
	kept := 0
	running := 1
	keptBytes := 0
	if avail >= 2 {
		for i := range items {
			elemLen := encodedJSONValueLen(items[i])
			next := running + elemLen + 1
			if next > avail {
				break
			}
			running = next
			kept = i + 1
			keptBytes = running
		}
	}
	if kept > 0 {
		b.set("items", itemsKeyLen, keptBytes, slices.Clone(items[:kept]))
	}
	if kept < len(items) {
		fitPreviewString(b, string(raw), partBudget)
	}
}

// fitPreviewString stores s (or its longest fitting UTF-8 prefix with an
// ellipsis) under b["preview"] without exceeding partBudget.
func fitPreviewString(b *jsonObjectBuilder, s string, partBudget int) {
	fitStringField(b, "preview", s, partBudget)
}

// fitStringField stores s or its longest fitting UTF-8 prefix under b[key]
// when at least one rune fits within partBudget, and reports whether s was
// truncated or omitted.
func fitStringField(b *jsonObjectBuilder, key, s string, partBudget int) bool {
	if s == "" {
		return false
	}
	keyLen := encodedJSONStringLen(key)
	maxVal := b.maxValueBytes(key, keyLen, partBudget)
	fullLen := encodedJSONStringLen(s)
	if fullLen <= maxVal {
		b.set(key, keyLen, fullLen, s)
		return false
	}
	// Minimum truncated JSON string is `"<1-byte rune>…"` = 6 bytes.
	if maxVal < 6 {
		b.delete(key)
		return true
	}

	used := 5 // opening quote (1) + 3-byte UTF-8 "…" (3) + closing quote (1)
	endPos := 0
	for pos := 0; pos < len(s); {
		r, width := utf8.DecodeRuneInString(s[pos:])
		cost := encodedJSONRuneLen(r, width)
		if used+cost > maxVal {
			break
		}
		used += cost
		pos += width
		endPos = pos
	}
	if endPos == 0 {
		b.delete(key)
		return true
	}
	candidate := s[:endPos] + "…"
	candLen := encodedJSONStringLen(candidate)
	for candLen > maxVal && endPos > 0 {
		_, width := utf8.DecodeLastRuneInString(s[:endPos])
		endPos -= width
		if endPos == 0 {
			break
		}
		candidate = s[:endPos] + "…"
		candLen = encodedJSONStringLen(candidate)
	}
	if endPos == 0 {
		b.delete(key)
		return true
	}
	b.set(key, keyLen, candLen, candidate)
	return true
}

func newJSONObjectBuilder() *jsonObjectBuilder {
	return &jsonObjectBuilder{
		fields: make(map[string]jsonFieldEntry, 8),
		values: make(map[string]any, 8),
		bytes:  2, // "{}"
	}
}

func newStubObjectBuilder(originalBytes int) *jsonObjectBuilder {
	origNum := json.Number(strconv.Itoa(originalBytes))
	b := &jsonObjectBuilder{
		fields: make(map[string]jsonFieldEntry, 16),
		values: make(map[string]any, 16),
		bytes:  2,
	}
	b.set("compacted", len(`"compacted"`), 4, true)
	b.set("reason", len(`"reason"`), len(`"`)+len(ToolResultCompactedReasonTurnInputBudget)+len(`"`), ToolResultCompactedReasonTurnInputBudget)
	b.set("original_bytes", len(`"original_bytes"`), len(origNum), origNum)
	return b
}

func (b *jsonObjectBuilder) has(key string) bool {
	_, ok := b.fields[key]
	return ok
}

// maxValueBytes returns the maximum JSON-encoded value byte length that can be
// stored at key without pushing b.bytes past budget.
func (b *jsonObjectBuilder) maxValueBytes(key string, keyLen, budget int) int {
	if old, exists := b.fields[key]; exists {
		return budget - (b.bytes - old.valLen)
	}
	if len(b.fields) == 0 {
		return budget - (2 + keyLen + 1)
	}
	return budget - (b.bytes + keyLen + 2)
}

func (b *jsonObjectBuilder) set(key string, keyLen, valLen int, value any) {
	b.values[key] = value
	if old, exists := b.fields[key]; exists {
		b.bytes += valLen - old.valLen
		b.fields[key] = jsonFieldEntry{keyLen: keyLen, valLen: valLen, value: value}
		return
	}
	if len(b.fields) == 0 {
		b.bytes = 2 + keyLen + 1 + valLen
	} else {
		b.bytes += 1 + keyLen + 1 + valLen
	}
	b.fields[key] = jsonFieldEntry{keyLen: keyLen, valLen: valLen, value: value}
}

func (b *jsonObjectBuilder) trySet(key string, value any, budget int) bool {
	keyLen := encodedJSONStringLen(key)
	maxVal := b.maxValueBytes(key, keyLen, budget)
	if maxVal < 1 {
		return false
	}
	valLen := encodedJSONValueLen(value)
	if valLen > maxVal {
		return false
	}
	b.set(key, keyLen, valLen, value)
	return true
}

func (b *jsonObjectBuilder) delete(key string) {
	old, exists := b.fields[key]
	if !exists {
		return
	}
	delete(b.fields, key)
	delete(b.values, key)
	if len(b.fields) == 0 {
		b.bytes = 2
		return
	}
	b.bytes -= 1 + old.keyLen + 1 + old.valLen
}

func (b *jsonObjectBuilder) toMap() map[string]any {
	return b.values
}

// encodedJSONValueLen returns the exact byte length produced by json.Marshal(v)
// for canonical decoded JSON values without allocating temporary byte slices on
// simple ASCII scalars, slices, and maps.
func encodedJSONValueLen(v any) int {
	switch val := v.(type) {
	case nil:
		return 4
	case bool:
		if val {
			return 4
		}
		return 5
	case json.Number:
		return len(val)
	case string:
		return encodedJSONStringLen(val)
	case []any:
		if val == nil {
			return 4
		}
		if len(val) == 0 {
			return 2
		}
		n := 1
		for i := range val {
			n += encodedJSONValueLen(val[i]) + 1
		}
		return n
	case map[string]any:
		if val == nil {
			return 4
		}
		if len(val) == 0 {
			return 2
		}
		n := 1
		for k, sub := range val {
			n += encodedJSONStringLen(k) + 1 + encodedJSONValueLen(sub) + 1
		}
		return n
	default:
		return len(mustMarshalToolResultJSON(v))
	}
}

func encodedJSONStringLen(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return len(mustMarshalToolResultJSON(s))
		}
	}
	return len(s) + 2
}

func encodedJSONRuneLen(r rune, width int) int {
	if r == utf8.RuneError && width == 1 {
		return 6
	}
	if r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t' {
		return 2
	}
	if r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029' {
		return 6
	}
	return width
}

func stubEncodedBytes(originalBytes int) int {
	// {"compacted":true,"original_bytes":<N>,"reason":"turn_input_budget"}
	return 65 + decimalIntLen(originalBytes)
}

func retainedCountObjectBytes(kept, total int) int {
	// {"retained":<kept>,"total":<total>}
	return 22 + decimalIntLen(kept) + decimalIntLen(total)
}

func decimalIntLen(n int) int {
	return len(strconv.Itoa(n))
}

func minimalCompactedStub(originalBytes int) map[string]any {
	return map[string]any{
		"compacted":      true,
		"reason":         ToolResultCompactedReasonTurnInputBudget,
		"original_bytes": json.Number(strconv.Itoa(originalBytes)),
	}
}

func isCompactScalar(v any) bool {
	switch s := v.(type) {
	case nil, bool, json.Number, float64, float32, int, int64, int32, uint, uint64, uint32:
		return true
	case string:
		return len(s) <= shortScalarStringLimit
	default:
		return false
	}
}

func isTurnBudgetCompactedMap(decoded any) bool {
	m, ok := decoded.(map[string]any)
	if !ok {
		return false
	}
	compacted, _ := m["compacted"].(bool)
	reason, _ := m["reason"].(string)
	return compacted && reason == ToolResultCompactedReasonTurnInputBudget
}

func originalContentBytes(decoded any, fallback int) int {
	if !isTurnBudgetCompactedMap(decoded) {
		return fallback
	}
	m := decoded.(map[string]any)
	if n, ok := jsonInt(m["original_bytes"]); ok && n >= fallback {
		return n
	}
	return fallback
}

func priorRetainedTotals(src map[string]any) map[string]int {
	if !isTurnBudgetCompactedMap(src) {
		return nil
	}
	ri, ok := src["retained_items"].(map[string]any)
	if !ok || len(ri) == 0 {
		return nil
	}
	out := make(map[string]int, len(ri))
	for k, v := range ri {
		entry, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if tot, ok := jsonInt(entry["total"]); ok && tot > 0 {
			out[k] = tot
		}
	}
	return out
}

func collectionTotalForField(v any, priorTotal int) int {
	switch c := v.(type) {
	case []any:
		return max(len(c), priorTotal)
	case map[string]any:
		return max(len(c), priorTotal)
	default:
		return 0
	}
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		parsed, err := strconv.Atoi(n.String())
		return parsed, err == nil
	case float64:
		return int(n), float64(int(n)) == n
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func equalMessagePart(role model.ConversationRole, a, b model.Part) bool {
	left, err := (model.Message{Role: role, Parts: []model.Part{a}}).MarshalJSON()
	if err != nil {
		return false
	}
	right, err := (model.Message{Role: role, Parts: []model.Part{b}}).MarshalJSON()
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

func equalJSONValues(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(left, right)
}

func verifyCompactedContent(orig, cand any) error {
	if orig == nil || cand == nil {
		return errors.New("compacted ToolResultPart.Content cannot be nil")
	}
	origRaw, err := json.Marshal(orig)
	if err != nil {
		return err
	}
	candRaw, err := json.Marshal(cand)
	if err != nil {
		return err
	}
	if len(candRaw) > len(origRaw) {
		return fmt.Errorf("compacted ToolResultPart.Content grew from %d to %d bytes", len(origRaw), len(candRaw))
	}
	origDecoded, err := decodeToolResultJSONValue(origRaw)
	if err != nil {
		return err
	}
	candDecoded, err := decodeToolResultJSONValue(candRaw)
	if err != nil {
		return err
	}
	if len(candRaw) == len(origRaw) && isTurnBudgetCompactedMap(origDecoded) {
		return errors.New("compacted ToolResultPart.Content did not reduce byte size relative to prior compaction")
	}
	candMap, ok := candDecoded.(map[string]any)
	if !ok {
		return errors.New("compacted ToolResultPart.Content must be a JSON object")
	}
	if compacted, _ := candMap["compacted"].(bool); !compacted {
		return errors.New("compacted ToolResultPart.Content must set compacted=true")
	}
	if reason, _ := candMap["reason"].(string); reason != ToolResultCompactedReasonTurnInputBudget {
		return fmt.Errorf("compacted ToolResultPart.Content has unexpected reason %q", reason)
	}
	wantOriginal := originalContentBytes(origDecoded, len(origRaw))
	gotOriginal, ok := jsonInt(candMap["original_bytes"])
	if !ok || gotOriginal != wantOriginal {
		return fmt.Errorf("compacted ToolResultPart.Content original_bytes=%v does not match %d", candMap["original_bytes"], wantOriginal)
	}
	return nil
}
