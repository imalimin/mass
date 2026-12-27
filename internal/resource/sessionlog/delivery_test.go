package sessionlog

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
)

func TestProactiveDeliveryRecordRoundTrip(t *testing.T) {
	store := &Store{Root: t.TempDir()}
	spaceID := "sp22222222222222"
	sessID := "ss22222222222222"
	now := time.Now().UTC().Truncate(time.Microsecond)

	created := Created{
		Header:        Header{Seq: 1, Type: SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:     sessID,
		SpaceID:       spaceID,
		AgentID:       "ag22222222222222",
		VersionID:     uuid.NewString(),
		Kind:          run.SessionKindCompanionPrimary,
		ActorID:       uuid.NewString(),
		EventID:       uuid.NewString(),
		CreatedAt:     now,
	}
	if err := store.Save(context.Background(), spaceID, sessID, nil, created); err != nil {
		t.Fatalf("save created: %v", err)
	}
	prev, err := store.Read(context.Background(), spaceID, sessID)
	if err != nil {
		t.Fatalf("read created: %v", err)
	}

	delivery := Delivery{
		Header:          Header{Seq: 2, Type: ProactiveDelivery, Role: "assistant"},
		EventID:         uuid.NewString(),
		MessageID:       uuid.NewString(),
		DeliveredAt:     now.Add(time.Second),
		SourceSessionID: "ep22222222222222",
		SourceRunID:     "rn22222222222222",
		Priority:        "normal",
		Text:            "Background task finished with verified result 42.",
		Capsule: run.HandoffCapsule{
			TriggerKind: "delegated_task",
			TaskSummary: "Compute answer",
			KeyFacts:    []string{"result=42"},
		},
	}
	if err := store.Save(context.Background(), spaceID, sessID, prev, delivery); err != nil {
		t.Fatalf("save delivery: %v", err)
	}
	records, err := store.Read(context.Background(), spaceID, sessID)
	if err != nil {
		t.Fatalf("read roundtrip: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}

	// Verify CoreMemorySync round-trips both without RunID (idle/boundary push)
	// and with a valid RunID (mid-run post-summary re-anchor).
	syncIdle := MemorySync{
		Header:   Header{Seq: 3, Type: CoreMemorySync, Role: "system"},
		EventID:  uuid.NewString(),
		SyncedAt: now.Add(2 * time.Second),
		Mode:     "delta",
		Path:     run.KnowledgeMemoryFile,
		SHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Content:  "## Prefs\n- concise",
	}
	syncMidRun := MemorySync{
		Header:   Header{Seq: 4, Type: CoreMemorySync, Role: "system", RunID: "rn22222222222222"},
		EventID:  uuid.NewString(),
		SyncedAt: now.Add(3 * time.Second),
		Mode:     "snapshot",
		Path:     run.KnowledgeMemoryFile,
		SHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Content:  "## Prefs\n- concise",
	}
	if err := store.Save(context.Background(), spaceID, sessID, records, syncIdle, syncMidRun); err != nil {
		t.Fatalf("save core_memory_sync: %v", err)
	}
	all, err := store.Read(context.Background(), spaceID, sessID)
	if err != nil || len(all) != 4 {
		t.Fatalf("expected 4 records after core_memory_sync, got len=%d err=%v", len(all), err)
	}
}
