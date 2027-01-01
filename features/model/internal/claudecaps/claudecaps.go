// Package claudecaps is the single source of truth for Claude model and
// endpoint capability rules used by the Anthropic, Vertex, and Bedrock
// adapters. Model-language features such as thinking follow the model across
// providers. Endpoint features are named explicitly: for example, AWS exposes
// CountTokens for some Claude models through Bedrock Runtime and for others
// through Bedrock Mantle. Predicates match the stable
// "claude-<family>-<generation>" segment in bare aliases, dated snapshots,
// Vertex "@" IDs, and Bedrock inference-profile IDs.
//
// Default direction for TemperatureSupported: a KNOWN family with a
// parseable NEWER generation is treated as rejecting temperature — this
// matches Anthropic's published direction of travel (sampling parameters are
// removed from every generation after the deprecation boundary, never
// reintroduced) and avoids sending requests guaranteed to 400. Unknown
// families and unparseable IDs are treated as supporting temperature: a
// wrong send fails loudly with a provider 400 the caller can see, while a
// wrong omit silently drops the caller's sampling configuration.
package claudecaps

import (
	"strconv"
	"strings"
)

// TemperatureSupported reports whether modelID accepts the `temperature`
// sampling parameter. Anthropic removed temperature/top_p/top_k from newer
// Claude generations: a request carrying a non-default value gets a 400
// invalid_request_error ("temperature is deprecated for this model").
// Adapters must omit the parameter for those models instead of forwarding a
// value that is guaranteed to fail; the model then runs at its own default
// sampling behavior.
//
// The rule, per Anthropic's published deprecation boundary:
//
//   - Claude Opus 4.7 and later (generation 4 with minor >= 7, or any Opus
//     generation >= 5) reject temperature. Opus <= 4.6 — including the
//     dated 4.0 ID "claude-opus-4-20250514", whose 8-digit date segment is
//     not a minor version — still accepts it.
//   - Claude Sonnet 5 and later (numeric generation >= 5) reject
//     temperature. Sonnet 4.x (4.5, 4.6, ...) and the legacy
//     "claude-3-5-sonnet-*" naming (generation before the family word, so
//     unparseable here) still accept it.
//   - Claude Haiku 5 and later reject temperature per the same
//     newer-generation default; Haiku 4.5 and older still accept it.
//   - The Fable/Mythos ("Claude 5") generation rejects temperature
//     unconditionally — thinking is always on and sampling parameters were
//     removed entirely. "claude-mythos-preview" predates the removal and
//     still accepts it.
//   - Unknown families and unparseable IDs accept temperature (see the
//     package doc for why the failure directions differ).
func TemperatureSupported(modelID string) bool {
	if IsFableGeneration(modelID) {
		return false
	}
	if gen, minor, hasMinor, ok := familyVersion(modelID, "claude-opus-"); ok {
		if gen >= 5 {
			return false
		}
		return gen != 4 || !hasMinor || minor < 7
	}
	if gen, _, _, ok := familyVersion(modelID, "claude-sonnet-"); ok {
		return gen < 5
	}
	if gen, _, _, ok := familyVersion(modelID, "claude-haiku-"); ok {
		return gen < 5
	}
	return true
}

// BudgetOnlyThinking reports whether modelID is a known Claude model whose
// reasoning can only be switched on with a manual token budget: Opus and
// Sonnet before 4.6, Haiku before 5, and the "claude-3-*" generation. The
// provider-neutral request contract carries effort levels and no budgets, so
// adapters refuse to request reasoning from these models.
//
// Every other ID reports false, including unknown families and unparseable
// IDs such as application inference-profile ARNs. Adapters send those the
// adaptive-thinking request: a wrong send fails with the provider's own error,
// while a wrong refusal would hide a model that works.
func BudgetOnlyThinking(modelID string) bool {
	if IsFableGeneration(modelID) {
		return false
	}
	for _, family := range []string{"claude-sonnet-", "claude-opus-"} {
		if gen, minor, hasMinor, ok := familyVersion(modelID, family); ok {
			return gen < 4 || (gen == 4 && (!hasMinor || minor < 6))
		}
	}
	if gen, _, _, ok := familyVersion(modelID, "claude-haiku-"); ok {
		return gen < 5
	}
	return strings.Contains(modelID, "claude-3-")
}

// ThinkingOffUsesBetweenTools reports whether modelID turns reasoning off
// with thinking type "between_tools" instead of "disabled". Claude Sonnet 5.5
// rejects "disabled" and names "between_tools" as its off setting; no other
// model accepts that type.
func ThinkingOffUsesBetweenTools(modelID string) bool {
	gen, minor, hasMinor, ok := familyVersion(modelID, "claude-sonnet-")
	return ok && gen == 5 && hasMinor && minor == 5
}

// StructuredOutputSupported reports whether the Claude Messages API accepts
// output_config.format for modelID.
func StructuredOutputSupported(modelID string) bool {
	if IsFableGeneration(modelID) || strings.Contains(modelID, "claude-mythos-preview") {
		return true
	}
	if gen, minor, hasMinor, ok := familyVersion(modelID, "claude-sonnet-"); ok {
		return gen >= 5 || (gen == 4 && hasMinor && minor >= 5)
	}
	if gen, minor, hasMinor, ok := familyVersion(modelID, "claude-opus-"); ok {
		return gen >= 5 || (gen == 4 && hasMinor && minor >= 5)
	}
	gen, minor, hasMinor, ok := familyVersion(modelID, "claude-haiku-")
	return ok && (gen >= 5 || (gen == 4 && hasMinor && minor >= 5))
}

// BedrockNativeStructuredOutputSupported reports whether Bedrock Converse
// accepts OutputConfig for the named Claude model.
func BedrockNativeStructuredOutputSupported(modelID string) bool {
	for _, family := range []string{"claude-sonnet-", "claude-opus-"} {
		if gen, minor, hasMinor, ok := familyVersion(modelID, family); ok {
			return gen == 4 && hasMinor && (minor == 5 || minor == 6)
		}
	}
	gen, minor, hasMinor, ok := familyVersion(modelID, "claude-haiku-")
	return ok && gen == 4 && hasMinor && minor == 5
}

// BedrockMessagesStructuredOutputSupported reports whether Anthropic Messages
// on Bedrock accepts output_config.format for the named Claude model.
func BedrockMessagesStructuredOutputSupported(modelID string) bool {
	if BedrockNativeStructuredOutputSupported(modelID) {
		return true
	}
	for _, family := range []string{"claude-sonnet-", "claude-opus-"} {
		if gen, _, hasMinor, ok := familyVersion(modelID, family); ok {
			return gen == 5 && !hasMinor
		}
	}
	return false
}

// BedrockRuntimeTokenCountSupported reports whether AWS lists CountTokens on
// the Bedrock Runtime endpoint for the named Claude model. Opus 4.7, Opus 4.8,
// Opus 5, Sonnet 5, and Mythos 5 count through Bedrock Mantle instead. Opus
// 4.6, Haiku 4.5, and Fable 5 retain Runtime counting.
func BedrockRuntimeTokenCountSupported(modelID string) bool {
	if gen, minor, hasMinor, ok := familyVersion(modelID, "claude-opus-"); ok {
		if gen >= 5 {
			return false
		}
		return gen != 4 || !hasMinor || minor < 7
	}
	if gen, _, _, ok := familyVersion(modelID, "claude-sonnet-"); ok {
		return gen != 5
	}
	if gen, _, _, ok := familyVersion(modelID, "claude-mythos-"); ok {
		return gen != 5
	}
	return true
}

// ForcedToolChoiceUnsupported identifies models that reject tool_choice "any"
// and "tool" across Claude adapters. Endpoint-specific restrictions are checked
// separately by the adapter that sends the request.
func ForcedToolChoiceUnsupported(modelID string) bool {
	return strings.Contains(modelID, "claude-mythos-preview")
}

// BedrockForcedToolChoiceUnsupported identifies models that reject forced tool
// choice on Bedrock. AWS documents this restriction for Fable 5.1 on native
// Messages, Converse, and counting. Other Fable versions are not inferred from
// that contract.
func BedrockForcedToolChoiceUnsupported(modelID string) bool {
	if ForcedToolChoiceUnsupported(modelID) {
		return true
	}
	gen, minor, hasMinor, ok := familyVersion(modelID, "claude-fable-")
	return ok && gen == 5 && hasMinor && minor == 1
}

// ToolChangesSupported identifies the Claude generation documented to support
// tool availability changes inside Messages history. Endpoint adapters can impose
// narrower restrictions when their host has not exposed the same capability.
func ToolChangesSupported(modelID string) bool {
	gen, _, _, ok := familyVersion(modelID, "claude-opus-")
	if ok && gen == 5 {
		return true
	}
	return IsFableGeneration(modelID)
}

// BedrockToolChangesSupported identifies the model AWS currently documents for
// tool_addition and tool_removal on InvokeModel.
func BedrockToolChangesSupported(modelID string) bool {
	gen, _, _, ok := familyVersion(modelID, "claude-opus-")
	return ok && gen == 5
}

// IsFableGeneration reports whether modelID belongs to the Claude 5
// generation (Fable and its Mythos sibling), across every published naming
// shape: bare, dated snapshot, Vertex "@" dated, and Bedrock in-region, geo,
// and global scopes. The match requires a digit after the family word so
// "claude-mythos-preview" — which predates the generation and keeps the old
// capability surface — does not classify as Claude 5.
func IsFableGeneration(modelID string) bool {
	_, _, _, fable := familyVersion(modelID, "claude-fable-")
	_, _, _, mythos := familyVersion(modelID, "claude-mythos-")
	return fable || mythos
}

// familyVersion extracts the generation (and optional minor version) that
// follows marker in modelID, e.g. ("claude-opus-", "us.anthropic.claude-opus-4-7")
// yields (4, 7, true, true) and ("claude-sonnet-", "claude-sonnet-5@20260201")
// yields (5, 0, false, true). Version segments are at most two digits: a
// longer digit run is a date ("claude-opus-4-20250514" is dated Opus 4.0, not
// Opus 4.20250514) and terminates parsing, so the segment before it stands
// alone. ok is false when marker is absent or not followed by a version
// segment (legacy pre-generation naming such as "claude-3-5-sonnet-20241022"
// or "claude-mythos-preview").
func familyVersion(modelID, marker string) (gen, minor int, hasMinor, ok bool) {
	start := strings.Index(modelID, marker)
	if start < 0 {
		return 0, 0, false, false
	}
	rest := modelID[start+len(marker):]
	gen, rest, ok = takeVersionSegment(rest)
	if !ok {
		return 0, 0, false, false
	}
	if strings.HasPrefix(rest, "-") {
		if m, _, mok := takeVersionSegment(rest[1:]); mok {
			return gen, m, true, true
		}
	}
	return gen, 0, false, true
}

// takeVersionSegment parses a leading run of at most two digits as a version
// number and returns the remainder of the string after it. Runs longer than
// two digits are dates or snapshot stamps, not versions, so they do not
// parse.
func takeVersionSegment(s string) (n int, rest string, ok bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 || end > 2 {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, s, false
	}
	return n, s[end:], true
}
