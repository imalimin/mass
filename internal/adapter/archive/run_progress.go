package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/transport/agui"
)

const (
	maxProgressMessageBytes = 64 << 10
	maxProgressArgsBytes    = 8 << 10
	maxProgressResultBytes  = 4 << 10
	maxProgressSubagents    = 64
)

func remoteStreamID(runID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("mass:remote-stream:"+runID)).String()
}

type runOwnership struct {
	status         string
	startedAt      sql.NullTime
	ownerNodeID    string
	ownedLocally   bool
	ownerStale     bool
	workspaceDirty bool
}

func (r *Runtime) staleGraceSeconds() int {
	if r.Lease != nil {
		return max(1, r.Lease.StaleGraceSeconds())
	}
	return 60
}

func (r *Runtime) queryRunOwnership(ctx context.Context, runID string) (runOwnership, bool, error) {
	if r.DB == nil || r.DB.DB == nil || runID == "" {
		return runOwnership{}, false, nil
	}
	var out runOwnership
	var stale int
	err := r.DB.DB.QueryRowContext(ctx, `
		SELECT status, started_at, COALESCE(owner_node_id,''),
		       CASE WHEN lease_expires_at IS NULL OR lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND) THEN 1 ELSE 0 END,
		       workspace_dirty
		FROM runs
		WHERE id = ?`,
		r.staleGraceSeconds(), runID,
	).Scan(&out.status, &out.startedAt, &out.ownerNodeID, &stale, &out.workspaceDirty)
	if errors.Is(err, sql.ErrNoRows) {
		return runOwnership{}, false, nil
	}
	if err != nil {
		return runOwnership{}, false, err
	}
	if out.status == "queued" || out.status == "running" {
		if r.Lease == nil || r.Lease.ID == "" || out.ownerNodeID == "" || out.ownerNodeID == r.Lease.ID {
			out.ownedLocally = true
		} else {
			out.ownedLocally = false
			out.ownerStale = stale == 1
		}
	}
	return out, true, nil
}

func (r *Runtime) enrichRunView(ctx context.Context, v *run.View) {
	if v == nil || r.DB == nil || r.DB.DB == nil {
		return
	}
	if run.Terminal(v.Status) || v.Status == "waiting_input" {
		v.OwnedLocally = false
		v.OwnerStale = false
		return
	}
	info, ok, err := r.queryRunOwnership(ctx, v.ID)
	if err != nil || !ok {
		if r.Lease == nil && (v.Status == "queued" || v.Status == "running") {
			v.OwnedLocally = true
		}
		return
	}
	if info.status != "" && (v.Status == "queued" || info.status == "running" || info.status == "waiting_input") {
		v.Status = info.status
	}
	if info.startedAt.Valid && v.StartedAt == nil {
		t := info.startedAt.Time
		v.StartedAt = &t
	}
	v.OwnedLocally = info.ownedLocally
	v.OwnerStale = info.ownerStale
	if !v.OwnedLocally && (v.Status == "queued" || v.Status == "running") {
		if rec, found, err := r.DB.ReadRunProgress(ctx, v.ID); err == nil && found && rec.HasCancelCommand() {
			v.CancelRequested = true
		}
	}
}

func isStepProgressEvent(eventType string) bool {
	switch eventType {
	case "run.started",
		"model.response.completed",
		"model.attempt.failed",
		"tool.execution.started",
		"tool.execution.completed",
		"plan.updated",
		"artifact.published",
		"run.cancel.requested":
		return true
	default:
		return false
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	s = s[:maxBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func trimStepState(st agui.State) agui.State {
	out := agui.State{
		Plan:               st.Plan,
		PendingInteraction: st.PendingInteraction,
		Status:             st.Status,
		CancelRequested:    st.CancelRequested,
		Messages:           make([]agui.MessageState, len(st.Messages)),
		Tools:              make([]agui.ToolState, len(st.Tools)),
		Artifacts:          make([]run.Artifact, len(st.Artifacts)),
		Usage:              st.Usage,
		Error:              st.Error,
	}
	for i, m := range st.Messages {
		m.Text = truncateUTF8(m.Text, maxProgressMessageBytes)
		out.Messages[i] = m
	}
	for i, t := range st.Tools {
		t.Arguments = truncateUTF8(t.Arguments, maxProgressArgsBytes)
		t.Result = truncateUTF8(t.Result, maxProgressResultBytes)
		out.Tools[i] = t
	}
	if len(st.Subagents) > 0 {
		subs := st.Subagents
		if len(subs) > maxProgressSubagents {
			subs = subs[len(subs)-maxProgressSubagents:]
		}
		out.Subagents = make([]run.SubagentProgress, len(subs))
		for i, sub := range subs {
			sub.Role = truncateUTF8(sub.Role, 64)
			sub.Error = truncateUTF8(sub.Error, 128)
			out.Subagents[i] = sub
		}
	}
	copy(out.Artifacts, st.Artifacts)
	return out
}

type progressTask struct {
	actor   string
	space   string
	session string
	running bool
	dirty   bool
	closed  bool
	cancel  context.CancelFunc
}

type localProgressRepo struct {
	runtime   *Runtime
	spaceID   string
	sessionID string
	runID     string
}

func (l *localProgressRepo) LoadStream(_ context.Context, _, space, id string) (agui.Checkpoint, error) {
	cp := l.runtime.Live.Checkpoint(space + "/" + id)
	if cp.SessionID == "" {
		cp.SessionID, cp.Profile, cp.Mapper, cp.Parser = l.sessionID, agui.Profile, 1, 1
	}
	return cp, nil
}

func (l *localProgressRepo) CommitStream(_ context.Context, _, space, id string, old, next agui.Checkpoint, frames []agui.Frame) error {
	if !l.runtime.Live.Commit(space+"/"+id, old, next, frames) {
		return run.ErrState
	}
	return nil
}

func (l *localProgressRepo) ReadEvents(_ context.Context, _, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	return l.readLocal(space, session, "", after, through, limit)
}

func (l *localProgressRepo) ReadRunEvents(_ context.Context, _, space, session, id string, after int64, through *int64, limit int) (journal.Page, error) {
	return l.readLocal(space, session, id, after, through, limit)
}

func (l *localProgressRepo) readLocal(space, session, runID string, after int64, through *int64, limit int) (journal.Page, error) {
	value, ok := l.runtime.sessions.Load(space + "/" + session)
	if !ok {
		return journal.Page{}, run.ErrState
	}
	s := value.(*conversation)
	s.Lock()
	defer s.Unlock()
	if !s.loaded {
		return journal.Page{}, run.ErrState
	}
	if runID != "" {
		state := s.runs[runID]
		if state == nil || run.Terminal(state.view.Status) || state.view.Status == "waiting_input" {
			return journal.Page{}, run.ErrState
		}
	}
	return sequencePage(s.events, runID, after, through, limit)
}

func (l *localProgressRepo) ReadFrames(context.Context, string, string, string, int64, int) ([]agui.Frame, bool, error) {
	return nil, false, run.ErrState
}

func (r *Runtime) localResponseText(_ context.Context, _, space, id string) (string, error) {
	raw, err := r.inlineBytes(space, id)
	if err != nil {
		return "", err
	}
	return fromJSON[run.Reply](raw).Message.Content, nil
}

func (r *Runtime) findLoadedSessionForRun(space, runID string) string {
	var found string
	prefix := space + "/"
	r.sessions.Range(func(key, value any) bool {
		k, _ := key.(string)
		if !strings.HasPrefix(k, prefix) {
			return true
		}
		s := value.(*conversation)
		s.Lock()
		if s.loaded && s.runs[runID] != nil {
			found = s.session.ID
		}
		s.Unlock()
		return found == ""
	})
	return found
}

// SyncStepProgress pushes live step/subagent state into run_progress asynchronously
// for remote observers without blocking the executing run's critical path.
func (r *Runtime) SyncStepProgress(_ context.Context, actor, space, runID string) {
	r.ScheduleStepProgress(actor, space, "", runID)
}

// ScheduleStepProgress enqueues a coalesced, non-blocking step progress sync for runID.
func (r *Runtime) ScheduleStepProgress(actor, space, sessionID, runID string) {
	if r.DB == nil || r.DB.DB == nil || r.Live == nil || runID == "" || space == "" || actor == "" {
		return
	}
	r.progressMu.Lock()
	if r.progress == nil {
		r.progress = make(map[string]*progressTask)
	}
	task := r.progress[runID]
	if task == nil {
		task = &progressTask{
			actor:   actor,
			space:   space,
			session: sessionID,
			running: true,
		}
		r.progress[runID] = task
		r.progressMu.Unlock()
		go r.runStepProgress(runID, task)
		return
	}
	if task.closed {
		r.progressMu.Unlock()
		return
	}
	task.actor = actor
	task.space = space
	if sessionID != "" {
		task.session = sessionID
	}
	task.dirty = true
	if !task.running {
		task.running = true
		r.progressMu.Unlock()
		go r.runStepProgress(runID, task)
		return
	}
	r.progressMu.Unlock()
}

func (r *Runtime) stopStepProgress(runID string) {
	if runID == "" {
		return
	}
	r.progressMu.Lock()
	if task := r.progress[runID]; task != nil {
		task.closed = true
		task.dirty = false
		if task.cancel != nil {
			task.cancel()
		}
		delete(r.progress, runID)
	}
	r.progressMu.Unlock()
}

func (r *Runtime) runStepProgress(runID string, task *progressTask) {
	for {
		r.progressMu.Lock()
		if task.closed {
			task.running = false
			if r.progress[runID] == task {
				delete(r.progress, runID)
			}
			r.progressMu.Unlock()
			return
		}
		actor, space, sessionID := task.actor, task.space, task.session
		task.dirty = false
		syncCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		task.cancel = cancel
		r.progressMu.Unlock()

		r.syncStepProgressLocal(syncCtx, actor, space, sessionID, runID, task)
		cancel()

		r.progressMu.Lock()
		task.cancel = nil
		if task.closed || !task.dirty {
			task.running = false
			if r.progress[runID] == task {
				delete(r.progress, runID)
			}
			r.progressMu.Unlock()
			return
		}
		r.progressMu.Unlock()
	}
}

// syncStepProgressLocal projects the latest discrete step state directly from
// local in-memory session state (0 DB read RTTs) and persists it to run_progress
// (1 DB write RTT). Best-effort: failures never abort the running task.
func (r *Runtime) syncStepProgressLocal(ctx context.Context, actor, space, sessionID, runID string, task *progressTask) {
	if r.DB == nil || r.DB.DB == nil || r.Live == nil || runID == "" || space == "" || actor == "" {
		return
	}
	if sessionID == "" {
		sessionID = r.findLoadedSessionForRun(space, runID)
		if sessionID == "" {
			if actual, sess, err := r.locateRun(ctx, runID); err == nil && actual == space {
				sessionID = sess
			}
		}
		if sessionID == "" {
			return
		}
	}
	localRepo := &localProgressRepo{runtime: r, spaceID: space, sessionID: sessionID, runID: runID}
	p := &agui.Projector{Repo: localRepo, Live: r.Live, ResponseText: r.localResponseText, ToolState: r.ToolState}
	cp, err := p.CatchUp(ctx, actor, space, runID)
	if err != nil {
		return
	}
	if cp.Closed || run.Terminal(cp.State.Status) || cp.State.Status == "waiting_input" {
		return
	}
	raw, err := json.Marshal(trimStepState(cp.State))
	if err != nil {
		return
	}
	if task != nil {
		r.progressMu.Lock()
		closed := task.closed
		r.progressMu.Unlock()
		if closed {
			return
		}
	}
	_ = r.DB.UpsertRunProgress(ctx, runID, raw)
}

func (r *Runtime) deleteRunProgress(ctx context.Context, runID string) {
	r.stopStepProgress(runID)
	if r.DB == nil || r.DB.DB == nil || runID == "" {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = r.DB.DeleteRunProgress(delCtx, runID)
}

// IsRemoteActiveRun reports whether runID is currently queued or running on a
// different instance.
func (r *Runtime) IsRemoteActiveRun(ctx context.Context, actor, space, runID string) (bool, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return false, err
	}
	actual, session, err := r.locateRun(ctx, runID)
	if err != nil {
		return false, err
	}
	if actual != space {
		return false, identity.ErrNotFound
	}
	if _, err := r.authorizeSessionAccessByID(ctx, actor, space, session); err != nil {
		return false, err
	}
	info, ok, err := r.queryRunOwnership(ctx, runID)
	if err != nil || !ok {
		return false, err
	}
	return (info.status == "queued" || info.status == "running") && !info.ownedLocally, nil
}

// RemoteProgressCheckpoint returns a step-level agui.Checkpoint from run_progress
// when runID is active on a remote instance. The second return value is false
// when the run should be served by the local projector instead.
func (r *Runtime) RemoteProgressCheckpoint(ctx context.Context, actor, space, runID string) (agui.Checkpoint, bool, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return agui.Checkpoint{}, false, err
	}
	actual, session, err := r.locateRun(ctx, runID)
	if err != nil {
		return agui.Checkpoint{}, false, err
	}
	if actual != space {
		return agui.Checkpoint{}, false, identity.ErrNotFound
	}
	if _, err := r.authorizeSessionAccessByID(ctx, actor, space, session); err != nil {
		return agui.Checkpoint{}, false, err
	}
	info, ok, err := r.queryRunOwnership(ctx, runID)
	if err != nil || !ok {
		return agui.Checkpoint{}, false, err
	}
	if (info.status != "queued" && info.status != "running") || info.ownedLocally {
		return agui.Checkpoint{}, false, nil
	}
	cp := agui.Checkpoint{
		StreamID:  remoteStreamID(runID),
		SessionID: session,
		Profile:   agui.Profile,
		Mapper:    1,
		Parser:    1,
		Closed:    false,
		State: agui.State{
			Status:    info.status,
			Messages:  []agui.MessageState{},
			Tools:     []agui.ToolState{},
			Artifacts: []run.Artifact{},
		},
	}
	if rec, found, err := r.DB.ReadRunProgress(ctx, runID); err == nil && found {
		cp.Cursor = int64(rec.Revision)
		if len(rec.StateJSON) > 0 {
			var st agui.State
			if json.Unmarshal(rec.StateJSON, &st) == nil {
				if st.Messages == nil {
					st.Messages = []agui.MessageState{}
				}
				if st.Tools == nil {
					st.Tools = []agui.ToolState{}
				}
				if st.Artifacts == nil {
					st.Artifacts = []run.Artifact{}
				}
				if st.Status == "" {
					st.Status = info.status
				}
				cp.State = st
			}
		}
		if rec.HasCancelCommand() {
			cp.State.CancelRequested = true
		}
	}
	return cp, true, nil
}

// MarkLocalCancelRequested records a cancel command received from run_progress
// into the local conversation state so local SSE and Finisher reflect it.
func (r *Runtime) MarkLocalCancelRequested(ctx context.Context, runID, actor string) {
	if runID == "" {
		return
	}
	space, session, err := r.locateRun(ctx, runID)
	if err != nil {
		return
	}
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return
	}
	state := s.runs[runID]
	if state == nil || run.Terminal(state.view.Status) || state.view.CancelRequested {
		s.Unlock()
		return
	}
	if actor == "" {
		actor = state.view.ActorID
	}
	state.view.CancelRequested = true
	s.append(journal.New(actor, "run.cancel.requested", runID, struct{}{}))
	runActor := state.view.ActorID
	s.Unlock()
	r.ScheduleStepProgress(runActor, space, session, runID)
}
