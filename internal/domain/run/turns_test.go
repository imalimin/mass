package run

import "testing"

func TestSelectTurnsBefore(t *testing.T) {
	// Build 7 turns where turn 7 has 25 assistant steps, turn 6 has 10 steps,
	// turn 5 has only a user message, and turns 1..4 have 1 user + 1 assistant.
	var items []MessageView
	var seq int64
	add := func(runID, role string) {
		seq++
		items = append(items, MessageView{
			ID:       role + "-" + runID,
			RunID:    runID,
			Role:     role,
			Sequence: seq,
			Complete: true,
		})
	}
	for _, r := range []string{"r1", "r2", "r3", "r4"} {
		add(r, "user")
		add(r, "assistant")
	}
	add("r5", "user")
	add("r6", "user")
	for range 10 {
		add("r6", "assistant")
	}
	add("r7", "user")
	for range 25 {
		add("r7", "assistant")
	}

	// Page 1: latest 5 turns => r3, r4, r5, r6, r7
	page1, more1 := SelectTurnsBefore(items, 0, 5)
	if !more1 {
		t.Fatal("expected hasMore=true for page 1")
	}
	if got := page1[0]; got.RunID != "r3" || got.Role != "user" {
		t.Fatalf("page 1 should start at r3 user, got %+v", got)
	}
	if got := page1[len(page1)-1]; got.RunID != "r7" || got.Sequence != seq {
		t.Fatalf("page 1 should end at last r7 assistant, got %+v", got)
	}
	// Total items in r3(2) + r4(2) + r5(1) + r6(11) + r7(26) = 42
	if len(page1) != 42 {
		t.Fatalf("expected 42 messages across 5 turns, got %d", len(page1))
	}

	// Page 2: before r3's sequence => r1, r2
	page2, more2 := SelectTurnsBefore(page1[:0], 0, 5)
	if more2 || len(page2) != 0 {
		t.Fatalf("empty input should return empty, false")
	}
	page2, more2 = SelectTurnsBefore(items, page1[0].Sequence, 5)
	if more2 {
		t.Fatal("expected hasMore=false for page 2")
	}
	if len(page2) != 4 || page2[0].RunID != "r1" || page2[3].RunID != "r2" {
		t.Fatalf("expected r1+r2 (4 messages), got %+v", page2)
	}

	// Single huge turn (> 20 steps) should never be split even with turnLimit=1.
	onlyLast, moreLast := SelectTurnsBefore(items, 0, 1)
	if !moreLast {
		t.Fatal("expected hasMore=true for turnLimit=1")
	}
	if len(onlyLast) != 26 || onlyLast[0].RunID != "r7" || onlyLast[0].Role != "user" {
		t.Fatalf("expected complete r7 turn (26 messages), got len=%d first=%+v", len(onlyLast), onlyLast[0])
	}
}
