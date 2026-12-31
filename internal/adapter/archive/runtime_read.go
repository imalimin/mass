package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/transport/agui"
)

func (r *Runtime) RuntimeSession(ctx context.Context, actor, space, id string) (run.Session, error) {
	s, err := r.memberSession(ctx, actor, space, id)
	if err != nil {
		return run.Session{}, err
	}
	defer s.Unlock()
	return s.session, nil
}

func parseSessionListCursor(raw string) (time.Time, string, bool, error) {
	if raw == "" {
		return time.Time{}, "", false, nil
	}
	tsPart, id, ok := strings.Cut(raw, "|")
	if !ok || !storage.ValidShortID(id) {
		return time.Time{}, "", false, identity.ErrInvalid
	}
	micros, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil {
		return time.Time{}, "", false, identity.ErrInvalid
	}
	return time.UnixMicro(micros).UTC(), id, true, nil
}

func (r *Runtime) RuntimeSessions(ctx context.Context, actor, space, agent string, q identity.Query) ([]run.Session, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return nil, err
	}
	afterTime, afterID, hasAfter, err := parseSessionListCursor(q.After)
	if err != nil {
		return nil, err
	}
	query := "SELECT id,space_id,agent_id,actor_id,created_at,updated_at,hide,title,kind,COALESCE(parent_session_id,'') FROM sessions WHERE space_id=? AND hide=FALSE AND actor_id=?"
	args := []any{space, actor}
	if agent != "" {
		query += " AND agent_id=?"
		args = append(args, agent)
	}
	if hasAfter {
		query += " AND (updated_at<? OR (updated_at=? AND id<?))"
		args = append(args, afterTime, afterTime, afterID)
	}
	rows, err := r.DB.DB.QueryContext(ctx, query+" ORDER BY updated_at DESC, id DESC LIMIT ?", append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	type sessionRow struct {
		id              string
		spaceID         string
		agentID         string
		actorID         string
		createdAt       time.Time
		updatedAt       time.Time
		hide            bool
		title           sql.NullString
		kind            string
		parentSessionID string
	}
	listed := []sessionRow{}
	for rows.Next() {
		var row sessionRow
		if err = rows.Scan(&row.id, &row.spaceID, &row.agentID, &row.actorID, &row.createdAt, &row.updatedAt, &row.hide, &row.title, &row.kind, &row.parentSessionID); err != nil {
			rows.Close()
			return nil, err
		}
		listed = append(listed, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	items := make([]run.Session, 0, len(listed))
	for _, row := range listed {
		updatedAt := row.updatedAt.UTC()
		if updatedAt.IsZero() {
			updatedAt = row.createdAt.UTC()
		}
		// Reuse already-loaded in-memory session metadata when available without
		// triggering N+1 SQL queries or full TOS session.jsonl downloads on list.
		if value, ok := r.sessions.Load(space + "/" + row.id); ok {
			s := value.(*conversation)
			s.Lock()
			if s.loaded {
				sess := s.session
				sess.UpdatedAt = updatedAt
				if row.title.Valid {
					sess.Title = row.title.String
				}
				s.Unlock()
				items = append(items, sess)
				continue
			}
			s.Unlock()
		}
		sess := run.Session{
			ID:              row.id,
			SpaceID:         row.spaceID,
			ActorID:         row.actorID,
			DefinitionID:    row.agentID,
			Hide:            row.hide,
			Kind:            run.NormalizeSessionKind(row.kind),
			ParentSessionID: row.parentSessionID,
			CreatedAt:       row.createdAt.UTC(),
			UpdatedAt:       updatedAt,
		}
		if row.title.Valid {
			sess.Title = row.title.String
		}
		items = append(items, sess)
	}
	return items, nil
}

func (r *Runtime) RuntimeRun(ctx context.Context, actor, space, id string) (run.View, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return run.View{}, err
	}
	v, err := view(s, id)
	s.Unlock()
	if err != nil {
		return run.View{}, err
	}
	r.enrichRunView(ctx, &v)
	return v, nil
}

// AcceptedRunStatus is an internal read for the experiment worker. The
// worker supplies the Session and Run IDs returned by Create and Submit.
func (r *Runtime) AcceptedRunStatus(ctx context.Context, space, session, id string) (run.View, error) {
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return run.View{}, err
	}
	defer s.Unlock()
	state := s.runs[id]
	if state == nil {
		return run.View{}, identity.ErrNotFound
	}
	v := state.view
	if !run.Terminal(v.Status) && r.DB != nil && r.DB.DB != nil {
		var status string
		var started sql.NullTime
		if err := r.DB.DB.QueryRowContext(ctx, "SELECT status,started_at FROM runs WHERE id=?", id).Scan(&status, &started); err == nil {
			if (status == "running" || status == "waiting_input") && v.Status == "queued" {
				v.Status = status
				if started.Valid {
					v.StartedAt = &started.Time
				}
			}
		}
	}
	return v, nil
}

func view(s *conversation, id string) (run.View, error) {
	state := s.runs[id]
	if state == nil {
		return run.View{}, identity.ErrNotFound
	}
	v := state.view
	var calls int
	var totals [4]int64
	var missing [4]bool
	for _, e := range s.events {
		if e.RunID != id {
			continue
		}
		var use run.Usage
		switch e.Type {
		case "model.response.completed":
			use = fromJSON[journal.ResponseData](e.Data).Usage
		case "model.attempt.failed":
			use = fromJSON[journal.AttemptFailedData](e.Data).Usage
		default:
			continue
		}
		calls++
		for i, n := range []*int64{use.Input, use.Output, use.CacheRead, use.CacheWrite} {
			if n == nil {
				missing[i] = true
			} else {
				totals[i] += *n
			}
		}
	}
	for _, use := range state.subagentUsage {
		calls++
		for i, n := range []*int64{use.Input, use.Output, use.CacheRead, use.CacheWrite} {
			if n == nil {
				missing[i] = true
			} else {
				totals[i] += *n
			}
		}
	}
	if calls > 0 {
		for i, p := range []**int64{&v.Usage.Input, &v.Usage.Output, &v.Usage.CacheRead, &v.Usage.CacheWrite} {
			if !missing[i] {
				*p = &totals[i]
			}
		}
	}
	return v, nil
}

func (r *Runtime) RuntimeRuns(ctx context.Context, actor, space, session string, q identity.Query) ([]run.View, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	items := []run.View{}
	for id := range s.runs {
		if id <= q.After {
			continue
		}
		v, err := view(s, id)
		if err != nil {
			return nil, err
		}
		r.enrichRunView(ctx, &v)
		items = append(items, v)
	}
	return catalogPage(items, q.Limit, func(v run.View) string { return v.ID }), nil
}

func (r *Runtime) RuntimeLastRun(ctx context.Context, actor, space, session string) (run.View, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return run.View{}, err
	}
	defer s.Unlock()
	var id string
	var latest time.Time
	for _, v := range s.runs {
		if v.view.CreatedAt.After(latest) || v.view.CreatedAt.Equal(latest) && v.view.ID > id {
			id, latest = v.view.ID, v.view.CreatedAt
		}
	}
	return view(s, id)
}

func (r *Runtime) RuntimePlan(ctx context.Context, actor, space, id string) (run.Plan, error) {
	if cp, remote, err := r.RemoteProgressCheckpoint(ctx, actor, space, id); err != nil {
		return run.Plan{}, err
	} else if remote {
		if cp.State.Plan != nil {
			return *cp.State.Plan, nil
		}
		return run.Plan{Steps: []run.PlanStep{}}, nil
	}
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return run.Plan{}, err
	}
	defer s.Unlock()
	for i := len(s.events) - 1; i >= 0; i-- {
		e := s.events[i]
		if e.RunID == id && e.Type == "plan.updated" {
			return fromJSON[run.Plan](e.Data), nil
		}
	}
	return run.Plan{Steps: []run.PlanStep{}}, nil
}

func (r *Runtime) RuntimeArtifacts(ctx context.Context, actor, space, id string) ([]run.Artifact, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	items := []run.Artifact{}
	for _, e := range s.events {
		if e.RunID == id && e.Type == "artifact.published" {
			items = append(items, fromJSON[run.Artifact](e.Data))
		}
	}
	return items, nil
}

func (r *Runtime) SessionArtifact(ctx context.Context, actor, space, sessionID, id string) (run.Artifact, error) {
	s, err := r.memberSession(ctx, actor, space, sessionID)
	if err != nil {
		return run.Artifact{}, err
	}
	defer s.Unlock()
	for _, e := range s.events {
		if e.Type == "artifact.published" {
			a := fromJSON[run.Artifact](e.Data)
			if a.ID == id {
				return a, nil
			}
		}
	}
	return run.Artifact{}, identity.ErrNotFound
}

func (r *Runtime) RuntimeArtifact(ctx context.Context, actor, space, id string) (run.Artifact, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return run.Artifact{}, err
	}
	prefix := space + "/"
	var found run.Artifact
	var ok bool
	r.sessions.Range(func(key, value any) bool {
		if !strings.HasPrefix(key.(string), prefix) {
			return true
		}
		s := value.(*conversation)
		s.Lock()
		if !s.loaded {
			s.Unlock()
			return true
		}
		owner, kind, parentID, hide := s.session.ActorID, s.session.Kind, s.session.ParentSessionID, s.session.Hide
		var candidate run.Artifact
		var matched bool
		for _, e := range s.events {
			if e.Type == "artifact.published" {
				a := fromJSON[run.Artifact](e.Data)
				if a.ID == id {
					candidate, matched = a, true
					break
				}
			}
		}
		s.Unlock()
		if !matched {
			return true
		}
		allowed, err := r.canAccessSession(ctx, actor, space, owner, kind, parentID, hide)
		if err == nil && allowed {
			found, ok = candidate, true
			return false
		}
		return true
	})
	if ok {
		return found, nil
	}
	return run.Artifact{}, identity.ErrNotFound
}

func (r *Runtime) RuntimeTrace(ctx context.Context, actor, space, id string, after int64, through *int64, limit int) (journal.Page, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	return sequencePage(s.events, id, after, through, limit)
}

func (r *Runtime) Diagnostics(ctx context.Context, actor, session, id string) ([]json.RawMessage, error) {
	space, session, err := r.DiagnosticScope(ctx, actor, session, id)
	if err != nil {
		return nil, err
	}
	records, err := r.readDiagnosticRecords(ctx, space, session)
	if err != nil {
		return nil, err
	}
	return sessionlog.Diagnostic(records, id)
}

// OpenRemoteDiagnostics opens the remote session.jsonl stream for line-by-line
// diagnostic redaction and HTTP streaming without buffering the full log in RAM.
func (r *Runtime) OpenRemoteDiagnostics(ctx context.Context, actor, session, id string) (io.ReadCloser, string, error) {
	space, session, err := r.DiagnosticScope(ctx, actor, session, id)
	if err != nil {
		return nil, "", err
	}
	rc, err := r.Log.OpenRemote(ctx, space, session)
	if err != nil {
		return nil, "", notFound(err)
	}
	return rc, id, nil
}

// AcceptedRunDiagnostics exposes only the accepted Runs of the current case.
func (r *Runtime) AcceptedRunDiagnostics(ctx context.Context, space, session string, ids []string) ([]json.RawMessage, error) {
	if len(ids) == 0 {
		return []json.RawMessage{}, nil
	}
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if s.runs[id] == nil {
			s.Unlock()
			return nil, identity.ErrNotFound
		}
	}
	s.Unlock()
	records, err := r.readDiagnosticRecords(ctx, space, session)
	if err != nil {
		return nil, err
	}
	return sessionlog.DiagnosticForRuns(records, ids)
}

// StreamAcceptedRunRecords validates accepted Run IDs and streams remote
// session.jsonl records for those runs one line at a time without loading the
// full file or redacting unused fields.
func (r *Runtime) StreamAcceptedRunRecords(ctx context.Context, space, session string, ids []string, fn func(json.RawMessage) error) error {
	if len(ids) == 0 {
		return nil
	}
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if s.runs[id] == nil {
			s.Unlock()
			return identity.ErrNotFound
		}
	}
	s.Unlock()
	rc, err := r.Log.OpenRemote(ctx, space, session)
	if err != nil {
		return notFound(err)
	}
	defer rc.Close()
	return sessionlog.Scan(ctx, rc, func(h sessionlog.Header, raw json.RawMessage) error {
		if !slices.Contains(ids, h.RunID) {
			return nil
		}
		return fn(raw)
	})
}

func (r *Runtime) readDiagnosticRecords(ctx context.Context, space, session string) ([]json.RawMessage, error) {
	records, err := r.Log.ReadRemote(ctx, space, session)
	return records, notFound(err)
}

func (r *Runtime) DiagnosticScope(ctx context.Context, actor, session, id string) (string, string, error) {
	var space string
	var err error
	if id != "" {
		space, session, err = r.locateRun(ctx, id)
	} else {
		err = r.DB.DB.QueryRowContext(ctx, "SELECT space_id FROM sessions WHERE id=?", session).Scan(&space)
	}
	if err != nil {
		return "", "", notFound(err)
	}
	if err := r.access(ctx, actor, space); err != nil {
		if errors.Is(err, identity.ErrForbidden) {
			return "", "", identity.ErrNotFound
		}
		return "", "", err
	}
	if err := r.authorizeDiagnosticSession(ctx, actor, space, session); err != nil {
		return "", "", err
	}
	return space, session, nil
}

func (r *Runtime) RuntimeDiagnosticSpace(ctx context.Context, actor, id, session string) (string, error) {
	var space string
	var err error
	if id != "" {
		space, session, err = r.locateRun(ctx, id)
	} else {
		err = r.DB.DB.QueryRowContext(ctx, "SELECT space_id FROM sessions WHERE id=?", session).Scan(&space)
	}
	if err != nil {
		return "", notFound(err)
	}
	if err := r.access(ctx, actor, space); err != nil {
		return "", err
	}
	if err := r.authorizeDiagnosticSession(ctx, actor, space, session); err != nil {
		return "", err
	}
	return space, nil
}

func (r *Runtime) RuntimeSnapshots(ctx context.Context, actor, space, id string) ([]storage.Snapshot, error) {
	s, err := r.memberSession(ctx, actor, space, id)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	items := []storage.Snapshot{}
	for _, v := range s.snapshots {
		items = append(items, v)
	}
	slices.SortFunc(items, func(a, b storage.Snapshot) int {
		return s.runs[b.SourceRunID].view.CreatedAt.Compare(s.runs[a.SourceRunID].view.CreatedAt)
	})
	return items, nil
}

func (r *Runtime) SessionSnapshot(ctx context.Context, actor, space, sessionID, id string) (storage.Snapshot, error) {
	s, err := r.memberSession(ctx, actor, space, sessionID)
	if err != nil {
		return storage.Snapshot{}, err
	}
	v, ok := s.snapshots[id]
	s.Unlock()
	if !ok {
		return storage.Snapshot{}, identity.ErrNotFound
	}
	return v, nil
}

// LatestSessionSnapshot returns the latest committed workspace snapshot for
// sessionID, or a zero storage.Snapshot when the session has no snapshot yet.
func (r *Runtime) LatestSessionSnapshot(ctx context.Context, actor, space, sessionID string) (storage.Snapshot, error) {
	s, err := r.memberSession(ctx, actor, space, sessionID)
	if err != nil {
		return storage.Snapshot{}, err
	}
	latestID := s.session.LatestSnapshotID
	if latestID == "" {
		s.Unlock()
		return storage.Snapshot{}, nil
	}
	v, ok := s.snapshots[latestID]
	s.Unlock()
	if !ok {
		return storage.Snapshot{}, identity.ErrNotFound
	}
	return v, nil
}

func (r *Runtime) Snapshot(ctx context.Context, actor, space, id string) (storage.Snapshot, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return storage.Snapshot{}, err
	}
	prefix := space + "/"
	var found storage.Snapshot
	var ok bool
	r.sessions.Range(func(key, value any) bool {
		if !strings.HasPrefix(key.(string), prefix) {
			return true
		}
		s := value.(*conversation)
		s.Lock()
		if s.loaded {
			if v, hit := s.snapshots[id]; hit {
				found, ok = v, true
			}
		}
		s.Unlock()
		return !ok
	})
	if ok {
		return found, nil
	}
	return storage.Snapshot{}, identity.ErrNotFound
}

// LoadedSessionCreativity returns cached creativity metadata when the session is
// already resident in memory, avoiding redundant DB round-trips during workspace
// initialization on the hot path.
func (r *Runtime) LoadedSessionCreativity(space, id string) (*run.Creativity, string, bool) {
	value, ok := r.sessions.Load(space + "/" + id)
	if !ok {
		return nil, "", false
	}
	s := value.(*conversation)
	s.Lock()
	defer s.Unlock()
	if !s.loaded {
		return nil, "", false
	}
	return s.session.Creativity, s.session.LatestSnapshotID, true
}

func (r *Runtime) RunBaseSnapshot(ctx context.Context, snap run.Snapshot) (storage.Snapshot, error) {
	if value, ok := r.sessions.Load(snap.SpaceID + "/" + snap.SessionID); ok {
		s := value.(*conversation)
		s.Lock()
		if s.loaded {
			baseID := snap.BaseSnapshotID
			if state := s.runs[snap.ID]; state != nil && state.view.WorkspaceSnapshotID != "" {
				baseID = state.view.WorkspaceSnapshotID
			}
			if baseID == "" {
				s.Unlock()
				return storage.Snapshot{}, nil
			}
			snapshot, found := s.snapshots[baseID]
			s.Unlock()
			if found {
				return snapshot, nil
			}
			if snap.SessionKind == run.SessionKindBackgroundEpisode && snap.ParentSessionID != "" {
				return r.SessionSnapshot(ctx, snap.ActorID, snap.SpaceID, snap.ParentSessionID, baseID)
			}
			return storage.Snapshot{}, identity.ErrNotFound
		}
		s.Unlock()
	}
	session, err := r.memberSession(ctx, snap.ActorID, snap.SpaceID, snap.SessionID)
	if err != nil {
		return storage.Snapshot{}, err
	}
	baseID := snap.BaseSnapshotID
	if state := session.runs[snap.ID]; state != nil && state.view.WorkspaceSnapshotID != "" {
		baseID = state.view.WorkspaceSnapshotID
	}
	if baseID == "" {
		session.Unlock()
		return storage.Snapshot{}, nil
	}
	snapshot, found := session.snapshots[baseID]
	session.Unlock()
	if found {
		return snapshot, nil
	}
	if snap.SessionKind == run.SessionKindBackgroundEpisode && snap.ParentSessionID != "" {
		return r.SessionSnapshot(ctx, snap.ActorID, snap.SpaceID, snap.ParentSessionID, baseID)
	}
	return storage.Snapshot{}, identity.ErrNotFound
}

func (r *Runtime) SnapshotBase(ctx context.Context, actor, space, session, id string) (string, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return "", err
	}
	defer s.Unlock()
	if s.active != "" && s.active != id {
		return "", storage.ErrActive
	}
	return s.session.LatestSnapshotID, nil
}

func (r *Runtime) SnapshotEvent(ctx context.Context, actor, space, session, eventID string) (storage.Snapshot, bool, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return storage.Snapshot{}, false, err
	}
	defer s.Unlock()
	return snapshotEvent(s, eventID)
}

func snapshotEvent(s *conversation, eventID string) (storage.Snapshot, bool, error) {
	for i := len(s.events) - 1; i >= 0; i-- {
		e := s.events[i]
		if e.EventID == eventID && e.Type == "workspace.snapshot.created" {
			return fromJSON[storage.Snapshot](e.Data), true, nil
		}
	}
	for _, snapshot := range s.snapshots {
		if snapshot.ID == stable(snapshot.SourceRunID, "snapshot") && stable(snapshot.SourceRunID, "snapshot.event") == eventID {
			return snapshot, true, nil
		}
	}
	return storage.Snapshot{}, false, nil
}

func (r *Runtime) RuntimeCleanupPlan(ctx context.Context, actor, space, id string) (run.CleanupPlan, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return run.CleanupPlan{}, err
	}
	defer s.Unlock()
	state := s.runs[id]
	if state == nil {
		return run.CleanupPlan{}, identity.ErrNotFound
	}
	if state.plan != nil {
		return *state.plan, nil
	}
	if state.final == nil {
		return run.CleanupPlan{}, run.ErrState
	}
	return run.CleanupPlan{At: state.final.FinishedAt,
		Outcome: run.Outcome{Status: state.view.Status, Error: state.view.Error}, WorkspaceReady: state.view.WorkspaceSnapshotID != ""}, nil
}

func (r *Runtime) LoadStream(ctx context.Context, actor, space, id string) (agui.Checkpoint, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return agui.Checkpoint{}, err
	}
	defer s.Unlock()
	cp := r.Live.Checkpoint(space + "/" + id)
	if cp.SessionID == "" {
		cp.SessionID, cp.Profile, cp.Mapper, cp.Parser = s.session.ID, agui.Profile, 1, 1
	}
	return cp, nil
}

func (r *Runtime) CommitStream(_ context.Context, _, space, id string, old, next agui.Checkpoint, frames []agui.Frame) error {
	if !r.Live.Commit(space+"/"+id, old, next, frames) {
		return run.ErrState
	}
	return nil
}

func (r *Runtime) ReadFrames(ctx context.Context, actor, space, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	p := &agui.Projector{Repo: r, Live: r.Live, ResponseText: r.localResponseText, ToolState: r.ToolState}
	if _, err := p.CatchUp(ctx, actor, space, id); err != nil {
		return nil, false, err
	}
	frames, closed, ok := r.Live.Frames(space+"/"+id, after, limit)
	if !ok {
		return nil, false, run.ErrCursor
	}
	return frames, closed, nil
}

// OpenAuthorizedStream authorizes access to the run once and returns a
// session-scoped stream repository so CatchUp paginates across 100-event
// batches without repeating space-membership checks or DB lookups per page.
func (r *Runtime) OpenAuthorizedStream(ctx context.Context, actor, space, id string) (agui.Repository, error) {
	s, err := r.runSession(ctx, actor, space, id)
	if err != nil {
		return nil, err
	}
	sessionID := s.session.ID
	s.Unlock()
	return authorizedStreamRepo{r: r, session: sessionID}, nil
}

// ReadAuthorizedFrames serves frames for an already-authorized SSE stream
// without re-querying space membership or DB metadata on every poll tick.
func (r *Runtime) ReadAuthorizedFrames(ctx context.Context, actor, space, session, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	repo := authorizedStreamRepo{r: r, session: session}
	p := &agui.Projector{Repo: repo, Live: r.Live, ResponseText: r.localResponseText, ToolState: r.ToolState}
	if _, err := p.CatchUp(ctx, actor, space, id); err != nil {
		return nil, false, err
	}
	frames, closed, ok := r.Live.Frames(space+"/"+id, after, limit)
	if !ok {
		return nil, false, run.ErrCursor
	}
	return frames, closed, nil
}

type authorizedStreamRepo struct {
	r       *Runtime
	session string
}

func (w authorizedStreamRepo) LoadStream(_ context.Context, _, space, id string) (agui.Checkpoint, error) {
	cp := w.r.Live.Checkpoint(space + "/" + id)
	if cp.SessionID == "" {
		cp.SessionID, cp.Profile, cp.Mapper, cp.Parser = w.session, agui.Profile, 1, 1
	}
	return cp, nil
}

func (w authorizedStreamRepo) CommitStream(ctx context.Context, actor, space, id string, old, next agui.Checkpoint, frames []agui.Frame) error {
	return w.r.CommitStream(ctx, actor, space, id, old, next, frames)
}

func (w authorizedStreamRepo) lockLoaded(ctx context.Context, space, session string) (*conversation, error) {
	if value, ok := w.r.sessions.Load(space + "/" + session); ok {
		s := value.(*conversation)
		s.Lock()
		if !s.evicted && s.loaded {
			s.lastAccess = time.Now()
			return s, nil
		}
		s.Unlock()
	}
	return w.r.lock(ctx, space, session)
}

func (w authorizedStreamRepo) ReadEvents(ctx context.Context, _, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	s, err := w.lockLoaded(ctx, space, session)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	return sequencePage(s.events, "", after, through, limit)
}

func (w authorizedStreamRepo) ReadRunEvents(ctx context.Context, _, space, session, id string, after int64, through *int64, limit int) (journal.Page, error) {
	s, err := w.lockLoaded(ctx, space, session)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	if s.runs[id] == nil {
		return journal.Page{}, identity.ErrNotFound
	}
	return sequencePage(s.events, id, after, through, limit)
}

func (w authorizedStreamRepo) ReadFrames(ctx context.Context, actor, space, id string, after int64, limit int) ([]agui.Frame, bool, error) {
	return w.r.ReadAuthorizedFrames(ctx, actor, space, w.session, id, after, limit)
}

func (r *Runtime) ToolState(id, call string) trace.Tool {
	if v, ok := r.tools.Load(id + "/" + call); ok {
		return v.(trace.Tool)
	}
	return r.Recorder.ToolState(id, call)
}

func (r *Runtime) ToolResult(id, call string) json.RawMessage {
	return r.ToolState(id, call).Result
}

func (r *Runtime) ResponseText(ctx context.Context, actor, space, id string) (string, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return "", err
	}
	raw, err := r.inlineBytes(space, id)
	if err != nil {
		return "", err
	}
	return fromJSON[run.Reply](raw).Message.Content, nil
}
