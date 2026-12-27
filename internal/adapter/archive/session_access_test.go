package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

type accessMatrixStubDB struct {
	spaceID  string
	now      time.Time
	owners   map[string]bool // userID -> is_owner
	sessions map[string]sessionAccessRecord
	runs     map[string]string // runID -> sessionID
}

func (s *accessMatrixStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *accessMatrixStubDB) Driver() driver.Driver                        { return nil }
func (s *accessMatrixStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *accessMatrixStubDB) Close() error                                 { return nil }
func (s *accessMatrixStubDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }

func (s *accessMatrixStubDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM space_members"):
		userID := args[1].Value.(string)
		isOwner, ok := s.owners[userID]
		if !ok {
			return &stubRows{cols: []string{"is_owner"}}, nil
		}
		return &stubRows{cols: []string{"is_owner"}, rows: [][]driver.Value{{isOwner}}}, nil

	case strings.Contains(query, "SELECT hide,log_seq,title,updated_at FROM sessions"):
		id := args[1].Value.(string)
		rec, ok := s.sessions[id]
		if !ok {
			return &stubRows{cols: []string{"hide", "log_seq", "title", "updated_at"}}, nil
		}
		return &stubRows{
			cols: []string{"hide", "log_seq", "title", "updated_at"},
			rows: [][]driver.Value{{rec.hide, int64(1), "Title", s.now}},
		}, nil

	case strings.Contains(query, "SELECT actor_id, hide, kind, COALESCE(parent_session_id,'') FROM sessions"):
		id := args[1].Value.(string)
		rec, ok := s.sessions[id]
		if !ok {
			return &stubRows{cols: []string{"actor_id", "hide", "kind", "parent_session_id"}}, nil
		}
		return &stubRows{
			cols: []string{"actor_id", "hide", "kind", "parent_session_id"},
			rows: [][]driver.Value{{rec.actorID, rec.hide, rec.kind, rec.parentSessionID}},
		}, nil

	case strings.Contains(query, "SELECT hide, kind FROM sessions"):
		id := args[1].Value.(string)
		rec, ok := s.sessions[id]
		if !ok {
			return &stubRows{cols: []string{"hide", "kind"}}, nil
		}
		return &stubRows{
			cols: []string{"hide", "kind"},
			rows: [][]driver.Value{{rec.hide, rec.kind}},
		}, nil

	case strings.Contains(query, "SELECT space_id FROM sessions WHERE id=?"):
		id := args[0].Value.(string)
		if _, ok := s.sessions[id]; !ok {
			return &stubRows{cols: []string{"space_id"}}, nil
		}
		return &stubRows{cols: []string{"space_id"}, rows: [][]driver.Value{{s.spaceID}}}, nil

	case strings.Contains(query, "FROM runs r JOIN sessions s ON s.id=r.session_id"):
		runID := args[0].Value.(string)
		sessID, ok := s.runs[runID]
		if !ok {
			return &stubRows{cols: []string{"space_id", "session_id"}}, nil
		}
		return &stubRows{cols: []string{"space_id", "session_id"}, rows: [][]driver.Value{{s.spaceID, sessID}}}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}

func TestSessionPerActorIsolationEvalReadOnlyAndOwnerDiagnostics(t *testing.T) {
	ctx := context.Background()
	spaceID := "4lca4gankkuxip2p"
	ownerUser := "11111111-1111-1111-1111-111111111111"
	memberA := "22222222-2222-2222-2222-222222222222"
	memberB := "33333333-3333-3333-3333-333333333333"

	stdSess := "ss22222222222222"
	compSess := "cp22222222222222"
	userEpSess := "ue22222222222222"
	evalSess := "ev22222222222222"
	evalEpSess := "ee22222222222222"

	stdRun := "rs22222222222222"
	userEpRun := "ru22222222222222"
	evalRun := "re22222222222222"
	evalEpRun := "rx22222222222222"

	stub := &accessMatrixStubDB{
		spaceID: spaceID,
		now:     time.Now().UTC(),
		owners: map[string]bool{
			ownerUser: true,
			memberA:   false,
			memberB:   false,
		},
		sessions: map[string]sessionAccessRecord{
			stdSess:    {actorID: memberA, hide: false, kind: run.SessionKindStandard},
			compSess:   {actorID: memberA, hide: false, kind: run.SessionKindCompanionPrimary},
			userEpSess: {actorID: memberA, hide: true, kind: run.SessionKindBackgroundEpisode, parentSessionID: stdSess},
			evalSess:   {actorID: memberA, hide: true, kind: run.SessionKindStandard},
			evalEpSess: {actorID: memberA, hide: true, kind: run.SessionKindBackgroundEpisode, parentSessionID: evalSess},
		},
		runs: map[string]string{
			stdRun:    stdSess,
			userEpRun: userEpSess,
			evalRun:   evalSess,
			evalEpRun: evalEpSess,
		},
	}
	db := sql.OpenDB(stub)
	defer db.Close()

	rt := &Runtime{
		DB:  &mariadb.Store{DB: db},
		Log: &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: &failingBlobReader{}},
	}
	seedConv := func(id string, rec sessionAccessRecord) {
		conv := newConversation()
		conv.loaded = true
		conv.syncedSeq = 1
		conv.session = run.Session{
			ID:              id,
			SpaceID:         spaceID,
			ActorID:         rec.actorID,
			Hide:            rec.hide,
			Kind:            rec.kind,
			ParentSessionID: rec.parentSessionID,
		}
		rt.sessions.Store(spaceID+"/"+id, conv)
	}
	for id, rec := range stub.sessions {
		seedConv(id, rec)
	}

	// 1. Standard, companion, and user-spawned background_episode sessions are isolated per actor (even from space owner for regular runtime APIs).
	for _, sid := range []string{stdSess, compSess, userEpSess} {
		if _, err := rt.RuntimeSession(ctx, memberA, spaceID, sid); err != nil {
			t.Fatalf("owner memberA should read %s, got %v", sid, err)
		}
		if _, err := rt.RuntimeSession(ctx, memberB, spaceID, sid); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("memberB must get ErrNotFound for %s, got %v", sid, err)
		}
		if _, err := rt.RuntimeSession(ctx, ownerUser, spaceID, sid); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("space owner must get ErrNotFound on regular session API for %s, got %v", sid, err)
		}
	}

	// 2. Evaluation main session and evaluation-spawned background_episode are readable by all space members.
	for _, sid := range []string{evalSess, evalEpSess} {
		for _, actor := range []string{memberA, memberB, ownerUser} {
			if _, err := rt.RuntimeSession(ctx, actor, spaceID, sid); err != nil {
				t.Fatalf("actor %s should read evaluation session %s, got %v", actor, sid, err)
			}
		}
	}

	// 3. Evaluation sessions and eval episodes are strictly read-only on external write guards (403 Forbidden),
	// while owners can still write to their standard session and cancel their own non-eval background episode.
	if err := rt.EnsureSessionWritable(ctx, memberA, spaceID, stdSess); err != nil {
		t.Fatalf("memberA should write own standard session, got %v", err)
	}
	if err := rt.EnsureSessionWritable(ctx, memberB, spaceID, stdSess); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("memberB writing memberA standard session must get ErrNotFound, got %v", err)
	}
	for _, actor := range []string{memberA, memberB} {
		if err := rt.EnsureSessionWritable(ctx, actor, spaceID, evalSess); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("actor %s writing eval session must get ErrForbidden, got %v", actor, err)
		}
		if err := rt.EnsureRunCancellable(ctx, actor, spaceID, evalRun); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("actor %s cancelling eval run must get ErrForbidden, got %v", actor, err)
		}
		if err := rt.EnsureRunCancellable(ctx, actor, spaceID, evalEpRun); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("actor %s cancelling eval episode run must get ErrForbidden, got %v", actor, err)
		}
		if err := rt.EnsureRunAnswerable(ctx, actor, spaceID, evalRun); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("actor %s answering eval run must get ErrForbidden, got %v", actor, err)
		}
	}
	if err := rt.EnsureRunCancellable(ctx, memberA, spaceID, userEpRun); err != nil {
		t.Fatalf("memberA must still be able to cancel own non-eval background episode, got %v", err)
	}
	if err := rt.EnsureRunCancellable(ctx, memberB, spaceID, userEpRun); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("memberB cancelling memberA background episode must get ErrNotFound, got %v", err)
	}

	// 4. Diagnostics Option B: owner of session OK, space owner OK for troubleshooting, other regular member blocked on private sessions but allowed on eval sessions.
	if _, _, err := rt.DiagnosticScope(ctx, memberA, stdSess, ""); err != nil {
		t.Fatalf("memberA diagnostics on own session failed: %v", err)
	}
	if _, _, err := rt.DiagnosticScope(ctx, ownerUser, stdSess, ""); err != nil {
		t.Fatalf("space owner diagnostics on memberA session (Option B) failed: %v", err)
	}
	if _, _, err := rt.DiagnosticScope(ctx, memberB, stdSess, ""); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("memberB diagnostics on memberA private session must return ErrNotFound, got %v", err)
	}
	if _, _, err := rt.DiagnosticScope(ctx, memberB, userEpSess, ""); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("memberB diagnostics on memberA background episode must return ErrNotFound, got %v", err)
	}
	if _, _, err := rt.DiagnosticScope(ctx, memberB, evalSess, ""); err != nil {
		t.Fatalf("memberB diagnostics on evaluation session should succeed, got %v", err)
	}
	if _, _, err := rt.DiagnosticScope(ctx, memberB, evalEpSess, ""); err != nil {
		t.Fatalf("memberB diagnostics on evaluation episode should succeed, got %v", err)
	}
}
