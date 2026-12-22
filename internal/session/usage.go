package session

import (
	"fmt"
)

// UsageTotals is the sum of provider-reported usage records in a transcript.
// The session never estimates tokens from text: a transcript with no usage
// events reports zero, and a provider that omits usage changes nothing.
type UsageTotals struct {
	Calls            int
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// TotalTokens is the sum of every provider-reported token field.
func (u UsageTotals) TotalTokens() int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// Usage folds all provider usage events in the transcript. Cost is derived by
// the caller from these counts and the resolved provider price; this package
// has no tokenizer and no price table.
func (s *Session) Usage() (UsageTotals, error) {
	records, err := s.Snapshot()
	if err != nil {
		return UsageTotals{}, fmt.Errorf("session: usage: %w", err)
	}
	var totals UsageTotals
	for _, rec := range records {
		// Only canonical usage events count. A done event may echo the same
		// provider numbers; summing both would double the turn's tokens.
		if rec.Type != "event" || rec.Event == nil || rec.Event.Type != "usage" || rec.Event.Usage == nil {
			continue
		}
		u := rec.Event.Usage
		totals.Calls++
		totals.InputTokens += int64(u.InputTokens)
		totals.OutputTokens += int64(u.OutputTokens)
		totals.CacheReadTokens += int64(u.CacheReadTokens)
		totals.CacheWriteTokens += int64(u.CacheWriteTokens)
	}
	return totals, nil
}
