package sessionlog

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/trace"
)

func TestWriteDiagnosticJSONMatchesDiagnostic(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	spaceID, sessionID, actorID := storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	run1, run2 := storage.NewShortID(), storage.NewShortID()
	snap0, snap1 := "snap-0", "snap-1"

	lines := []any{
		Created{
			Header:             Header{Seq: 1, Type: SessionCreated, Role: "system"},
			SchemaVersion:      1,
			SpaceID:            spaceID,
			SessionID:          sessionID,
			ActorID:            actorID,
			EventID:            "ev-1",
			CreatedAt:          now,
			DraftSkillPackages: []run.DraftSkillPackage{{Object: storage.Object{ID: "pkg-1"}}},
		},
		Accepted{
			Header:         Header{Seq: 2, Type: RunAccepted, Role: "user", RunID: run1},
			ActorID:        actorID,
			EventID:        "ev-2",
			UserEventID:    "uev-2",
			MessageID:      "msg-2",
			RequestKey:     "secret-key",
			RequestDigest:  "secret-digest",
			BaseSnapshotID: &snap0,
			AcceptedAt:     now,
		},
		Step{
			Header:            Header{Seq: 3, Type: ModelStep, Role: "assistant", RunID: run1},
			Step:              1,
			AttemptID:         "att-1",
			Purpose:           "task",
			StartedAt:         now,
			StartID:           "st-1",
			EventID:           "ev-3",
			MessageID:         "msg-3",
			ProjectionEventID: "pev-1",
			NativeMessage:     json.RawMessage(`{"role":"assistant","content":"hi"}`),
			Model:             trace.Model{Status: "succeeded", Text: "hi"},
		},
		Finished{
			Header:            Header{Seq: 4, Type: RunFinished, Role: "system", RunID: run1},
			Status:            "succeeded",
			EventID:           "ev-4",
			FinishedAt:        now,
			WorkspaceSnapshot: &WorkspaceSnapshot{ID: "snap-1", ArchiveSHA256: "abc", ArchiveSize: 42},
		},
		Accepted{
			Header:         Header{Seq: 5, Type: RunAccepted, Role: "user", RunID: run2},
			ActorID:        actorID,
			EventID:        "ev-5",
			UserEventID:    "uev-5",
			MessageID:      "msg-5",
			RequestKey:     "secret-key-2",
			RequestDigest:  "secret-digest-2",
			BaseSnapshotID: &snap1,
			AcceptedAt:     now,
		},
	}

	var buf bytes.Buffer
	var rawRecords []json.RawMessage
	for _, entry := range lines {
		b, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		rawRecords = append(rawRecords, b)
		buf.Write(b)
		buf.WriteByte('\n')
	}

	for _, filterRunID := range []string{"", run1, run2} {
		wantItems, err := Diagnostic(rawRecords, filterRunID)
		if err != nil {
			t.Fatalf("Diagnostic(%q): %v", filterRunID, err)
		}
		var out bytes.Buffer
		started := false
		wrote, err := WriteDiagnosticJSON(ctx, &out, bytes.NewReader(buf.Bytes()), filterRunID, func() { started = true })
		if err != nil || !wrote || !started {
			t.Fatalf("WriteDiagnosticJSON(%q) wrote=%v started=%v err=%v", filterRunID, wrote, started, err)
		}
		var got struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal streamed output (%q): %v\nbody=%s", filterRunID, err, out.String())
		}
		if len(got.Items) != len(wantItems) {
			t.Fatalf("filter %q: got %d items, want %d", filterRunID, len(got.Items), len(wantItems))
		}
		for i := range wantItems {
			if !bytes.Equal(got.Items[i], wantItems[i]) {
				t.Fatalf("filter %q item %d mismatch:\ngot:  %s\nwant: %s", filterRunID, i, got.Items[i], wantItems[i])
			}
		}
	}

	// Corrupt first line must fail before onStart writes HTTP 200 headers.
	started := false
	wrote, err := WriteDiagnosticJSON(ctx, &bytes.Buffer{}, bytes.NewReader([]byte("not-json\n")), "", func() { started = true })
	if err != storage.ErrIntegrity || wrote || started {
		t.Fatalf("expected ErrIntegrity before start, got wrote=%v started=%v err=%v", wrote, started, err)
	}
}
