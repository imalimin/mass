package archive

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"hash/crc64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/tests/fakes"
)

type checksumTestBlobs struct {
	*fakes.Blobs
	gets int
}

func (b *checksumTestBlobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	b.gets++
	return b.Blobs.Open(ctx, key, version)
}

func (b *checksumTestBlobs) ObjectChecksum(ctx context.Context, key string) (int64, uint64, bool, error) {
	f, err := b.Blobs.Open(ctx, key, "")
	if err != nil {
		return 0, 0, false, err
	}
	defer f.Close()
	h := crc64.New(crc64.MakeTable(crc64.ECMA))
	n, err := io.Copy(h, f)
	return n, h.Sum64(), err == nil, err
}

func TestRemoteSessionCacheRefreshAndIdleReload(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	space, id, runID := storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	actor := uuid.NewString()
	blobs := &checksumTestBlobs{Blobs: fakes.NewBlobs()}
	writer := &sessionlog.Store{Root: t.TempDir(), Blobs: blobs}
	reader := &sessionlog.Store{Root: t.TempDir(), Blobs: blobs}
	key := sessionlog.Key("", space, id)
	path := filepath.Join(reader.Root, filepath.FromSlash(key))
	var published int64 = 2
	sqlStub := &coordStubDB{queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "SELECT log_seq,title,updated_at") {
			return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{published, nil, nil}}}, nil
		}
		t.Fatalf("unexpected query: %s", query)
		return nil, nil
	}}
	db := sql.OpenDB(sqlStub)
	defer db.Close()
	newReader := func() *Runtime { return &Runtime{DB: &mariadb.Store{DB: db}, Log: reader} }
	rt := newReader()
	load := func(rt *Runtime) *conversation {
		t.Helper()
		s, err := rt.lock(ctx, space, id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	checkCopy := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("cache differs from expected log: %v", err)
		}
	}
	if err := writer.Save(ctx, space, id, nil,
		sessionlog.Created{Header: sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SpaceID: space, SessionID: id, ActorID: actor, EventID: uuid.NewString(), CreatedAt: now},
		sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			ActorID: actor, EventID: uuid.NewString(), UserEventID: uuid.NewString(), MessageID: uuid.NewString(), AcceptedAt: now},
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.Upload(ctx, space, id); err != nil {
		t.Fatal(err)
	}

	conv := load(rt)
	first := conv.records
	err := rt.uploadLocal(ctx, conv)
	conv.Unlock()
	if err != nil || len(sqlStub.execs) != 0 {
		t.Fatalf("read-only cache triggered a commit: %v, SQL calls: %v", err, sqlStub.execs)
	}
	checkCopy(blobs.Data[key])
	rt.SweepIdleSessions(now.Add(time.Hour))
	if !conv.loaded {
		t.Fatal("running session was evicted")
	}
	// Complete the Run on the writer. TOS may have the new bytes before the SQL update.
	if err := writer.Save(ctx, space, id, first,
		sessionlog.Finished{Header: sessionlog.Header{Seq: 3, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
			Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Upload(ctx, space, id); err != nil {
		t.Fatal(err)
	}
	published = 3
	conv = load(rt)
	status := conv.runs[runID].view.Status
	conv.Unlock()
	if status != "succeeded" || blobs.gets != 2 {
		t.Fatalf("refreshed run = %q, GETs = %d", status, blobs.gets)
	}
	checkCopy(blobs.Data[key])
	rt.SweepIdleSessions(now.Add(time.Hour))
	if conv.loaded || len(conv.records) != 0 || len(conv.events) != 0 {
		t.Fatal("finished idle history was retained")
	}
	for _, instance := range []*Runtime{rt, newReader()} {
		s := load(instance)
		status := s.runs[runID].view.Status
		s.Unlock()
		if status != "succeeded" || blobs.gets != 2 {
			t.Fatalf("cold replay from disk: run = %q, GETs = %d", status, blobs.gets)
		}
	}

	remote := blobs.Data[key]
	next := sessionlog.Restored{
		Header:  sessionlog.Header{Seq: 4, Type: sessionlog.WorkspaceRestored, Role: "system"},
		EventID: uuid.NewString(), OccurredAt: now, Reason: "test",
	}
	tail, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	for i, local := range [][]byte{
		bytes.Replace(remote, []byte(`"succeeded"`), []byte(`"cancelled"`), 1),
		append(append(bytes.Clone(remote), tail...), '\n'),
	} {
		if err := os.WriteFile(path, local, 0600); err != nil {
			t.Fatal(err)
		}
		s := load(newReader())
		status, conflict := s.runs[runID].view.Status, s.cacheConflict
		s.Unlock()
		if status != "succeeded" || !conflict || blobs.gets != i+3 {
			t.Fatalf("divergent cache: run = %q, conflict = %v, GETs = %d", status, conflict, blobs.gets)
		}
		checkCopy(local)
	}
	// A cold read during an incomplete append must leave the prior disk cache in place.
	if err := os.WriteFile(path, remote, 0600); err != nil {
		t.Fatal(err)
	}
	blobs.Data[key] = append(bytes.Clone(remote), tail...)
	if _, err := newReader().lock(ctx, space, id); !errors.Is(err, storage.ErrIntegrity) {
		t.Fatalf("incomplete append read = %v, want integrity error", err)
	}
	checkCopy(remote)

	blobs.Data[key] = remote
	takeover := newReader()
	s := load(takeover)
	err = takeover.commit(ctx, s, "", next)
	s.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(bytes.Clone(remote), tail...), '\n')
	if !bytes.Equal(blobs.Data[key], want) {
		t.Fatal("taking over did not append just the new record")
	}
	checkCopy(want)
}

func TestPendingSessionCommitPinsIdleHistory(t *testing.T) {
	ctx := t.Context()
	space, id := storage.NewShortID(), storage.NewShortID()
	blobs := fakes.NewBlobs()
	rt := &Runtime{Log: &sessionlog.Store{Root: t.TempDir(), Blobs: blobs}}
	conv := newConversation()
	conv.session.SpaceID, conv.session.ID = space, id
	conv.loaded, conv.persisted, conv.cacheReady = true, true, true
	rt.sessions.Store(space+"/"+id, conv)
	blobs.SetFailure(true)
	err := rt.commit(ctx, conv, "", sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1, SpaceID: space, SessionID: id, EventID: uuid.NewString(),
	})
	if err == nil {
		t.Fatal("expected upload failure")
	}
	rt.SweepIdleSessions(time.Now())
	if !conv.loaded || len(conv.records) != 1 {
		t.Fatal("idle sweep lost pending commit")
	}
	blobs.SetFailure(false)
	if err := rt.uploadLocal(ctx, conv); err != nil {
		t.Fatal(err)
	}
	rt.SweepIdleSessions(time.Now())
	if conv.loaded {
		t.Fatal("uploaded history remained pinned")
	}
}

func TestSweepIdleSessionsEvictsSessionsInlineAndTools(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	space, id, runID, actor := storage.NewShortID(), storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	blobs := &checksumTestBlobs{Blobs: fakes.NewBlobs()}
	logRoot := t.TempDir()
	writer := &sessionlog.Store{Root: logRoot, Blobs: blobs}
	callID := uuid.NewString()
	projEventID := uuid.NewString()
	if err := writer.Save(ctx, space, id, nil,
		sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SpaceID: space, SessionID: id, ActorID: actor, EventID: uuid.NewString(), CreatedAt: now,
		},
		sessionlog.Accepted{
			Header:  sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			ActorID: actor, EventID: uuid.NewString(), UserEventID: uuid.NewString(), MessageID: uuid.NewString(),
			Message: sessionlog.Message{Text: "hello"}, AcceptedAt: now,
		},
		sessionlog.Step{
			Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: uuid.NewString(), MessageID: uuid.NewString(),
			ProjectionEventID: projEventID,
			Context:           &run.Prepared{ID: uuid.NewString(), EventID: projEventID},
			Model: trace.Model{
				Status: "succeeded", Text: "done", FinishReason: "stop",
				ToolCalls: []run.NativeToolCall{{ID: "native-1", Type: "function", Function: run.NativeFunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`}}},
			},
			Tools: []sessionlog.Tool{{
				Role: "tool", ToolCallID: "native-1", CallID: callID, Name: "read_file",
				Status: "completed", Result: json.RawMessage(`{"status":"completed"}`),
			}},
		},
		sessionlog.Finished{
			Header: sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
			Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now,
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.Upload(ctx, space, id); err != nil {
		t.Fatal(err)
	}

	rt := &Runtime{
		SessionIdleTTL: 2 * time.Minute,
		Log:            &sessionlog.Store{Root: t.TempDir(), Blobs: blobs},
	}
	s, err := rt.lock(ctx, space, id)
	if err != nil {
		t.Fatal(err)
	}
	s.lastAccess = now
	s.Unlock()

	countSyncMap := func(m *sync.Map) int {
		n := 0
		m.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	if countSyncMap(&rt.sessions) != 1 || countSyncMap(&rt.inline) == 0 || countSyncMap(&rt.tools) != 1 {
		t.Fatalf("expected populated maps before sweep: sessions=%d inline=%d tools=%d",
			countSyncMap(&rt.sessions), countSyncMap(&rt.inline), countSyncMap(&rt.tools))
	}

	// Within the 2-minute idle TTL, everything must stay resident.
	rt.SweepIdleSessions(now.Add(time.Minute))
	if countSyncMap(&rt.sessions) != 1 || countSyncMap(&rt.inline) == 0 || countSyncMap(&rt.tools) != 1 {
		t.Fatalf("session evicted before idle TTL: sessions=%d inline=%d tools=%d",
			countSyncMap(&rt.sessions), countSyncMap(&rt.inline), countSyncMap(&rt.tools))
	}

	// Past the 2-minute TTL, sessions shell, inline payloads, and tools must all be deleted.
	rt.SweepIdleSessions(now.Add(2*time.Minute + time.Second))
	if countSyncMap(&rt.sessions) != 0 || countSyncMap(&rt.inline) != 0 || countSyncMap(&rt.tools) != 0 {
		t.Fatalf("expected all maps empty after eviction: sessions=%d inline=%d tools=%d",
			countSyncMap(&rt.sessions), countSyncMap(&rt.inline), countSyncMap(&rt.tools))
	}

	// Subsequent access must cleanly reload from disk cache without extra TOS GETs.
	getsBefore := blobs.gets
	reloaded, err := rt.lock(ctx, space, id)
	if err != nil {
		t.Fatalf("reload after eviction failed: %v", err)
	}
	status := reloaded.runs[runID].view.Status
	reloaded.Unlock()
	if status != "succeeded" || blobs.gets != getsBefore {
		t.Fatalf("reload mismatch: status=%q getsBefore=%d getsAfter=%d", status, getsBefore, blobs.gets)
	}
	if countSyncMap(&rt.sessions) != 1 || countSyncMap(&rt.inline) == 0 || countSyncMap(&rt.tools) != 1 {
		t.Fatalf("expected maps repopulated after reload: sessions=%d inline=%d tools=%d",
			countSyncMap(&rt.sessions), countSyncMap(&rt.inline), countSyncMap(&rt.tools))
	}
}
