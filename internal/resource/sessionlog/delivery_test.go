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
}
