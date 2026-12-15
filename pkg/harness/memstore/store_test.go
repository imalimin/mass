package memstore

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

func TestMemStoreHistorySubagentsAndBlobs(t *testing.T) {
	ctx := context.Background()
	parent := New()

	if err := parent.Append(ctx, "s1",
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "hello"}},
		core.Record{Kind: core.RecordSystemNotice, SystemNotice: &core.SystemNoticeRecord{Kind: "info", Text: "notice"}},
	); err != nil {
		t.Fatalf("append: %v", err)
	}
	hist, err := parent.LoadHistory(ctx, "s1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(hist) != 2 || hist[0].Sequence != 1 || hist[1].Sequence != 2 {
		t.Fatalf("unexpected history: %+v", hist)
	}

	ref, err := parent.PutBlob(ctx, core.BlobMeta{Kind: "image", MediaType: "image/png", Ext: ".png"}, []byte("png-bytes"))
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	if !core.ValidRelativeImagePath(ref.Path) {
		t.Fatalf("expected valid relative image path, got %q", ref.Path)
	}

	child := NewWithParent(parent)
	got, err := child.GetBlob(ctx, ref)
	if err != nil || !bytes.Equal(got, []byte("png-bytes")) {
		t.Fatalf("child fallback get blob failed: got=%q err=%v", got, err)
	}

	badRef := ref
	badRef.SHA256 = "0000"
	if _, err := parent.GetBlob(ctx, badRef); !errors.Is(err, core.ErrIntegrity) {
		t.Fatalf("expected ErrIntegrity on hash mismatch, got %v", err)
	}

	turn1 := core.SubagentTurn{
		SubagentID:   "sub1",
		ParentCallID: "call1",
		Role:         "researcher",
		Mode:         core.SubagentModeReadOnly,
		Tools:        []string{"read_file"},
		Task:         "first task",
		Status:       "succeeded",
	}
	turn2 := core.SubagentTurn{
		SubagentID:   "sub1",
		ParentCallID: "call2",
		ResumedFrom:  "sub1",
		Mode:         core.SubagentModeReadOnly,
		Task:         "follow up",
		Status:       "succeeded",
	}
	if err := parent.SaveSubagentTurn(ctx, "s1", turn1); err != nil {
		t.Fatalf("save turn1: %v", err)
	}
	if err := parent.SaveSubagentTurn(ctx, "s1", turn2); err != nil {
		t.Fatalf("save turn2: %v", err)
	}
	subHist, found, err := child.LoadSubagentHistory(ctx, "s1", "sub1")
	if err != nil || !found {
		t.Fatalf("load subagent history: found=%v err=%v", found, err)
	}
	if len(subHist.Turns) != 2 || subHist.Turns[0].Task != "first task" || subHist.Turns[1].Task != "follow up" {
		t.Fatalf("unexpected subagent history: %+v", subHist)
	}
}
