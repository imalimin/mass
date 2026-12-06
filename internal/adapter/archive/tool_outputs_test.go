package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/tests/fakes"
)

func TestCopySessionMigratesSpilledToolOutputsAndRehydratesIndex(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()
	callID := uuid.NewString()
	actorID := uuid.NewString()

	srcBlobs := fakes.NewBlobs()
	dstBlobs := fakes.NewBlobs()
	relPath := "tool-outputs/" + callID + ".stdout.txt"
	spillKey := "src/" + spaceID + "/sessions/" + sessionID + "/" + relPath
	payload := []byte("full spilled log line 1\nfull spilled log line 2\n")
	if _, err := srcBlobs.Overwrite(ctx, spillKey, bytes.NewReader(payload), int64(len(payload)), "text/plain; charset=utf-8"); err != nil {
		t.Fatal(err)
	}

	trRaw, _ := json.Marshal(run.ToolResult{
		CallID:     callID,
		Status:     "completed",
		SideEffect: "committed",
		Complete:   false,
		Truncated:  true,
		Data:       json.RawMessage(`{"exit_code":0,"stdout":"preview","stderr":""}`),
		SpilledOutputs: []run.SpilledOutput{{
			Field: "stdout",
			Path:  relPath,
			Bytes: int64(len(payload)),
			Lines: 2,
		}},
		SourceRefs: []storage.Ref{},
	})

	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	records := []json.RawMessage{
		encode(sessionlog.Created{
			Header:     sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SessionID:  sessionID,
			SpaceID:    spaceID,
			ActorID:    actorID,
			EventID:    uuid.NewString(),
			CreatedAt:  now,
			Definition: sessionlog.Definition{ModelConfigID: uuid.NewString(), Platform: "p", PlatformVersion: "v2"},
		}),
		encode(sessionlog.Accepted{
			Header:      sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			EventID:     uuid.NewString(),
			UserEventID: uuid.NewString(),
			MessageID:   uuid.NewString(),
			ActorID:     actorID,
			AcceptedAt:  now,
			Message:     sessionlog.Message{Text: "run tests"},
			Execution:   sessionlog.Execution{Build: "test", ModelAttempts: 1},
		}),
		encode(sessionlog.Step{
			Header:            sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			Step:              1,
			AttemptID:         uuid.NewString(),
			Purpose:           "task",
			StartedAt:         now,
			StartID:           uuid.NewString(),
			EventID:           uuid.NewString(),
			MessageID:         uuid.NewString(),
			ProjectionEventID: uuid.NewString(),
			Model: trace.Model{
				Status:       "succeeded",
				FinishReason: "tool_calls",
				ToolCalls: []run.NativeToolCall{{
					ID: "native-1", Type: "function",
					Function: run.NativeFunctionCall{Name: "run_command", Arguments: `{"command":"go test"}`},
				}},
			},
			Tools: []sessionlog.Tool{{
				Role: "tool", ToolCallID: "native-1", CallID: callID, Name: "run_command", Status: "completed", Result: trRaw,
			}},
		}),
		encode(sessionlog.Finished{
			Header:     sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
			EventID:    uuid.NewString(),
			Status:     "succeeded",
			FinishedAt: now,
		}),
	}

	logStore := &sessionlog.Store{Root: t.TempDir(), Prefix: "src", Blobs: srcBlobs}
	if err := logStore.Save(ctx, spaceID, sessionID, nil,
		fromJSON[sessionlog.Created](records[0]),
		fromJSON[sessionlog.Accepted](records[1]),
		fromJSON[sessionlog.Step](records[2]),
		fromJSON[sessionlog.Finished](records[3]),
	); err != nil {
		t.Fatal(err)
	}
	if err := logStore.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}

	rt := &Runtime{Log: logStore}
	copiedKeys := []string{}
	_, err := rt.CopySession(ctx, dstBlobs, "dst", spaceID, sessionID, func(_ context.Context, obj storage.Object) (storage.Object, error) {
		copiedKeys = append(copiedKeys, obj.Key)
		return obj, nil
	})
	if err != nil {
		t.Fatalf("CopySession failed: %v", err)
	}
	found := false
	for _, k := range copiedKeys {
		if k == spillKey {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected CopySession to copy spilled output key %q, copied=%v", spillKey, copiedKeys)
	}

	// Verify rehydrate populates conversation spilledOutputs index.
	s := newConversation()
	if err := rt.rehydrate(s, records); err != nil {
		t.Fatal(err)
	}
	rt.sessions.Store(spaceID+"/"+sessionID, s)
	got := rt.SpilledOutputs(spaceID, sessionID)
	if len(got) != 1 || got[0].Path != relPath {
		t.Fatalf("SpilledOutputs() = %+v, want [%s]", got, relPath)
	}
}
