package run

// SelectTurnsBefore returns up to turnLimit complete conversation turns strictly
// before the given sequence (or the latest turnLimit turns when before == 0).
// Input items must be ordered chronologically by ascending Sequence.
// Returned items preserve chronological order, and hasMore reports whether at
// least one older message precedes the returned turns.
func SelectTurnsBefore(items []MessageView, before int64, turnLimit int) ([]MessageView, bool) {
	if turnLimit <= 0 || len(items) == 0 {
		return []MessageView{}, false
	}
	end := len(items)
	if before != 0 {
		for end > 0 && items[end-1].Sequence >= before {
			end--
		}
	}
	eligible := items[:end]
	if len(eligible) == 0 {
		return []MessageView{}, false
	}

	type turnSpan struct {
		start int
		runID string
	}
	spans := make([]turnSpan, 0, min(len(eligible), turnLimit+1))
	for i, m := range eligible {
		if len(spans) == 0 || m.Role == "user" || m.RunID == "" || spans[len(spans)-1].runID != m.RunID {
			spans = append(spans, turnSpan{start: i, runID: m.RunID})
		}
	}
	if len(spans) <= turnLimit {
		out := make([]MessageView, len(eligible))
		copy(out, eligible)
		return out, false
	}
	first := spans[len(spans)-turnLimit].start
	out := make([]MessageView, len(eligible)-first)
	copy(out, eligible[first:])
	return out, true
}
