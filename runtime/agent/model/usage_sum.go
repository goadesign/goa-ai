// Package model owns checked token arithmetic shared by provider adapters and
// runtime accounting. Attribution belongs to the caller because combined
// counts can represent several models.
package model

import (
	"fmt"
	"math"
)

// BilledTokens returns the number of tokens the usage was billed for:
// InputTokens + CacheReadTokens + CacheWriteTokens + OutputTokens. Callers
// below the model client, where TotalTokens is not yet set, use it instead of
// the field. The sum saturates at the largest int instead of wrapping.
func (u TokenUsage) BilledTokens() int {
	sum := u.InputTokens
	for _, count := range []int{u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens} {
		if count > math.MaxInt-sum {
			return math.MaxInt
		}
		sum += count
	}
	return sum
}

// AddTokenUsage adds validated counts without integer overflow. Totals are
// added as stored, so a sum over records written before TotalTokens had one
// meaning keeps what those records said. The returned value has no model
// attribution; callers attach an identity only when every count belongs to that
// model.
func AddTokenUsage(current, delta TokenUsage) (TokenUsage, error) {
	if err := validateTokenUsage(current); err != nil {
		return TokenUsage{}, err
	}
	if err := validateTokenUsage(delta); err != nil {
		return TokenUsage{}, err
	}
	sum := TokenUsage{
		InputTokens:      current.InputTokens + delta.InputTokens,
		OutputTokens:     current.OutputTokens + delta.OutputTokens,
		TotalTokens:      current.TotalTokens + delta.TotalTokens,
		CacheReadTokens:  current.CacheReadTokens + delta.CacheReadTokens,
		CacheWriteTokens: current.CacheWriteTokens + delta.CacheWriteTokens,
		ReasoningTokens:  current.ReasoningTokens + delta.ReasoningTokens,
	}
	var overflow string
	switch {
	case sum.InputTokens < current.InputTokens:
		overflow = "input"
	case sum.OutputTokens < current.OutputTokens:
		overflow = "output"
	case sum.TotalTokens < current.TotalTokens:
		overflow = "total"
	case sum.CacheReadTokens < current.CacheReadTokens:
		overflow = "cache read"
	case sum.CacheWriteTokens < current.CacheWriteTokens:
		overflow = "cache write"
	case sum.ReasoningTokens < current.ReasoningTokens:
		overflow = "reasoning"
	}
	if overflow != "" {
		return TokenUsage{}, fmt.Errorf("%s token usage exceeds the supported integer range", overflow)
	}
	return sum, nil
}

// canonicalTotal sums the disjoint billing counts when a breakdown is
// available. Providers may instead supply only the measured total.
func (u TokenUsage) canonicalTotal() int {
	if total := u.BilledTokens(); total > 0 {
		return total
	}
	return u.TotalTokens
}
