package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	status       string
	startedAt    sql.NullTime
	ownerNodeID  string
	ownedLocally bool
	ownerStale   bool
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
		       CASE WHEN lease_expires_at IS NULL OR lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND) THEN 1 ELSE 0 END
		FROM runs
		WHERE id = ?`,
		r.staleGraceSeconds(), runID,
	).Scan(&out.status, &out.startedAt, &out.ownerNodeID, &stale)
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

// SyncStepProgress pushes live step/subagent state into run_progress for remote observers.
func (r *Runtime) SyncStepProgress(ctx context.Context, actor, space, runID string) {
	r.syncStepProgress(ctx, actor, space, runID)
}

// syncStepProgress projects the latest discrete step state and persists it to
// run_progress. Best-effort: failures never abort the running task.
func (r *Runtime) syncStepProgress(ctx context.Context, actor, space, runID string) {
	if r.DB == nil || r.DB.DB == nil || r.Live == nil || runID == "" || space == "" || actor == "" {
		return
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	p := &agui.Projector{Repo: r, Live: r.Live, ResponseText: r.ResponseText, ToolState: r.ToolState}
	cp, err := p.CatchUp(syncCtx, actor, space, runID)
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
	_ = r.DB.UpsertRunProgress(syncCtx, runID, raw)
}

func (r *Runtime) deleteRunProgress(ctx context.Context, runID string) {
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
	actual, _, err := r.locateRun(ctx, runID)
	if err != nil {
		return false, err
	}
	if actual != space {
		return false, identity.ErrNotFound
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
	r.syncStepProgress(ctx, runActor, space, runID)
}
