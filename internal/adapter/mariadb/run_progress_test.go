package mariadb

import (
	"context"
	"testing"
	"time"
)

func TestRunProgressRecordCommandsAndEmptyPoll(t *testing.T) {
	now := time.Now().UTC()
	rec := RunProgressRecord{
		RunID:             "abcdefghijklmnop",
		ControlSeq:        2,
		ControlHandledSeq: 1,
		Commands: []RunControlCommand{
			{Seq: 1, Command: "pause", ActorID: "u1", At: now},
			{Seq: 2, Command: "cancel", ActorID: "u2", At: now},
		},
	}
	if !rec.HasCancelCommand() {
		t.Fatal("expected HasCancelCommand to be true")
	}
	pending := rec.PendingCommands()
	if len(pending) != 1 || pending[0].Seq != 2 || pending[0].Command != "cancel" {
		t.Fatalf("unexpected pending commands: %+v", pending)
	}
	rec.ControlHandledSeq = 2
	if got := rec.PendingCommands(); len(got) != 0 {
		t.Fatalf("expected no pending commands after ack, got %+v", got)
	}

	// Idle polling with no active runs must short-circuit without touching DB.
	var s Store
	if items, err := s.PollRunCommands(context.Background(), nil); err != nil || len(items) != 0 {
		t.Fatalf("empty PollRunCommands = (%+v, %v), want (nil, nil)", items, err)
	}
}
