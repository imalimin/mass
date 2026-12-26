package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/tests/fakes"
)

func TestRehydrateDerivesTitleFromFirstRunUserInput(t *testing.T) {
	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("truncates first run user input to 16 runes and ignores later runs", func(t *testing.T) {
		sessionID := storage.NewShortID()
		spaceID := storage.NewShortID()
		firstRun := storage.NewShortID()
		secondRun := storage.NewShortID()

		records := []json.RawMessage{
			encode(sessionlog.Created{
				Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
				SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID,
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: firstRun},
				Message: sessionlog.Message{Text: "\n  帮我整理一份完整的\n  Agent设计方案与发布清单  "},
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 3, Type: sessionlog.RunAccepted, Role: "user", RunID: secondRun},
				Message: sessionlog.Message{Text: "第二轮对话不应覆盖标题"},
			}),
		}

		restored := newConversation()
		if err := (&Runtime{}).rehydrate(restored, records); err != nil {
			t.Fatal(err)
		}
		want := "帮我整理一份完整的 Agent设"
		if restored.session.Title != want {
			t.Fatalf("title = %q (%d runes), want %q (%d runes)", restored.session.Title, len([]rune(restored.session.Title)), want, len([]rune(want)))
		}
	})

	t.Run("keeps short first run input intact", func(t *testing.T) {
		records := []json.RawMessage{
			encode(sessionlog.Created{
				Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
				SchemaVersion: 1, SessionID: storage.NewShortID(), SpaceID: storage.NewShortID(),
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: storage.NewShortID()},
				Message: sessionlog.Message{Text: "  你好，MASS！ "},
			}),
		}
		restored := newConversation()
		if err := (&Runtime{}).rehydrate(restored, records); err != nil {
			t.Fatal(err)
		}
		if restored.session.Title != "你好，MASS！" {
			t.Fatalf("short title = %q, want %q", restored.session.Title, "你好，MASS！")
		}
	})

	t.Run("does not backfill from second run when first run has no text", func(t *testing.T) {
		records := []json.RawMessage{
			encode(sessionlog.Created{
				Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
				SchemaVersion: 1, SessionID: storage.NewShortID(), SpaceID: storage.NewShortID(),
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: storage.NewShortID()},
				Message: sessionlog.Message{Text: "   "},
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 3, Type: sessionlog.RunAccepted, Role: "user", RunID: storage.NewShortID()},
				Message: sessionlog.Message{Text: "第二轮文字输入"},
			}),
		}
		restored := newConversation()
		if err := (&Runtime{}).rehydrate(restored, records); err != nil {
			t.Fatal(err)
		}
		if restored.session.Title != "" {
			t.Fatalf("expected empty title when first run has no text, got %q", restored.session.Title)
		}
	})

	t.Run("preserves explicit session title", func(t *testing.T) {
		records := []json.RawMessage{
			encode(sessionlog.Created{
				Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
				SchemaVersion: 1, SessionID: storage.NewShortID(), SpaceID: storage.NewShortID(), Title: "显式标题",
			}),
			encode(sessionlog.Accepted{
				Header:  sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: storage.NewShortID()},
				Message: sessionlog.Message{Text: "首轮用户输入不应覆盖显式标题"},
			}),
		}
		restored := newConversation()
		if err := (&Runtime{}).rehydrate(restored, records); err != nil {
			t.Fatal(err)
		}
		if restored.session.Title != "显式标题" {
			t.Fatalf("explicit title = %q, want %q", restored.session.Title, "显式标题")
		}
	})
}

func TestResponseCompletedDoesNotSetTitle(t *testing.T) {
	runID := storage.NewShortID()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	rt := &Runtime{}
	conv := newConversation()
	conv.loaded = true
	conv.session = run.Session{ID: sessionID, SpaceID: spaceID}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)

	attempt := "attempt-final"
	events := []journal.Proposed{
		journal.New("actor", "model.attempt.started", runID, journal.AttemptData{ID: attempt, Purpose: "task"}),
		journal.New("actor", "model.response.completed", runID, journal.ResponseData{
			AttemptID: attempt,
			Preview:   "模型回复不应再被用作会话标题",
		}),
	}
	if _, err := rt.appendEvents(t.Context(), journal.Batch{Request: journal.Request{SpaceID: spaceID, SessionID: sessionID, Events: events}}); err != nil {
		t.Fatal(err)
	}
	if conv.session.Title != "" {
		t.Fatalf("model.response.completed must not set title, got %q", conv.session.Title)
	}
}

type titleStubDB struct {
	*coordStubDB
}

func (s *titleStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *titleStubDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &listStubTx{}, nil
}

func TestAcceptFirstRunPersistsTitleToDB(t *testing.T) {
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	firstRunID := storage.NewShortID()
	secondRunID := storage.NewShortID()

	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "FROM spaces"):
				return &coordRows{cols: []string{"id"}, data: [][]driver.Value{{spaceID}}}, nil
			case strings.Contains(query, "FROM space_members"):
				return &coordRows{cols: []string{"is_owner"}, data: [][]driver.Value{{true}}}, nil
			case strings.Contains(query, "SELECT hide,log_seq,title,updated_at FROM sessions"):
				return &coordRows{cols: []string{"hide", "log_seq", "title", "updated_at"}, data: [][]driver.Value{{false, int64(1), nil, nil}}}, nil
			case strings.Contains(query, "SELECT hide,title FROM sessions"):
				return &coordRows{cols: []string{"hide", "title"}, data: [][]driver.Value{{false, nil}}}, nil
			case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
				return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(1), nil, nil}}}, nil
			default:
				return &coordRows{}, nil
			}
		},
	}

	db := sql.OpenDB(&titleStubDB{coordStubDB: stub})
	t.Cleanup(func() { _ = db.Close() })
	rt := &Runtime{
		DB:  &mariadb.Store{DB: db},
		Log: &sessionlog.Store{Root: t.TempDir(), Blobs: fakes.NewBlobs()},
	}
	conv := newConversation()
	conv.loaded = true
	conv.persisted = true
	conv.syncedSeq = 1
	conv.records = []json.RawMessage{json.RawMessage(`{"seq":1,"type":"session_created"}`)}
	conv.session = run.Session{ID: sessionID, SpaceID: spaceID, ActorID: actorID, CreatedAt: time.Now().UTC()}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)

	submitRun := func(runID, reqKey, text string) {
		t.Helper()
		contentID := uuid.NewString()
		rawInput := []byte(text)
		if err := rt.StoreInline(context.Background(), storage.Object{ID: contentID, SpaceID: spaceID, Size: int64(len(rawInput))}, rawInput); err != nil {
			t.Fatal(err)
		}
		msgEvent := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
			ID: uuid.NewString(), ContentID: contentID,
		})
		runEvent := journal.New(actorID, "run.created", runID, journal.RunData{
			Snapshot: &run.Snapshot{
				ID:            runID,
				SpaceID:       spaceID,
				SessionID:     sessionID,
				ActorID:       actorID,
				UserEventID:   msgEvent.EventID,
				Profile:       "mass-agui-v1",
				MapperVersion: 1,
				ParserVersion: 1,
				CreatedAt:     time.Now().UTC(),
			},
		})
		batch, err := journal.Prepare(actorID, journal.Request{
			SpaceID:   spaceID,
			SessionID: sessionID,
			AppendKey: uuid.NewString(),
			Events:    []journal.Proposed{msgEvent, runEvent},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, gotRun, err := rt.AcceptRuntimeRequest(context.Background(), actorID, spaceID, "run", reqKey, "digest-"+reqKey, batch); err != nil || gotRun != runID {
			t.Fatalf("AcceptRuntimeRequest(%s) failed: run=%q err=%v", reqKey, gotRun, err)
		}
	}

	submitRun(firstRunID, "req-first-run", "  排查线上超时问题并输出完整修复方案  ")

	wantTitle := "排查线上超时问题并输出完整修复方"
	if conv.session.Title != wantTitle {
		t.Fatalf("session title = %q, want %q", conv.session.Title, wantTitle)
	}

	// Mark first run inactive and submit a second run; title must stay unchanged and not issue a second title UPDATE.
	conv.active = ""
	submitRun(secondRunID, "req-second-run", "第二轮提问不应修改标题")
	if conv.session.Title != wantTitle {
		t.Fatalf("second run overwrote title: got %q, want %q", conv.session.Title, wantTitle)
	}

	var titleUpdates int
	stub.mu.Lock()
	for _, ex := range stub.execs {
		if strings.Contains(ex.query, "UPDATE sessions SET title=?") {
			titleUpdates++
			if len(ex.args) == 0 || ex.args[0].Value != wantTitle {
				t.Fatalf("updated title arg = %+v, want %q", ex.args, wantTitle)
			}
		}
	}
	stub.mu.Unlock()
	if titleUpdates != 1 {
		t.Fatalf("expected exactly 1 UPDATE sessions SET title=?, got %d", titleUpdates)
	}
}
