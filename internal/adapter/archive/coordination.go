package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func (r *Runtime) Check(ctx context.Context) error { return r.Lease.Check(ctx) }

func (r *Runtime) candidates(ctx context.Context, where string, limit int, whereArgs ...any) ([]run.Snapshot, error) {
	if err := r.Check(ctx); err != nil {
		return nil, err
	}
	args := append(append([]any{}, whereArgs...), limit)
	rows, err := r.DB.DB.QueryContext(ctx, "SELECT s.space_id,s.id,r.id FROM runs r JOIN sessions s ON s.id=r.session_id WHERE "+where+" ORDER BY s.created_at,r.id LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	type locator struct{ space, session, id string }
	var locations []locator
	for rows.Next() {
		var v locator
		if err = rows.Scan(&v.space, &v.session, &v.id); err != nil {
			rows.Close()
			return nil, err
		}
		locations = append(locations, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	items := []run.Snapshot{}
	for _, v := range locations {
		if value, ok := r.sessions.Load(v.space + "/" + v.session); ok {
			s := value.(*conversation)
			s.Lock()
			if s.loaded {
				if state := s.runs[v.id]; state != nil && state.view.Status == "queued" {
					snap := state.view.Snapshot
					s.Unlock()
					r.hydrateCompanionRunMeta(ctx, &snap)
					items = append(items, snap)
					continue
				}
			}
			s.Unlock()
		}
		s, err := r.lock(ctx, v.space, v.session)
		if err != nil {
			return nil, err
		}
		state := s.runs[v.id]
		if state == nil {
			s.Unlock()
			return nil, storage.ErrIntegrity
		}
		snap := state.view.Snapshot
		s.Unlock()
		r.hydrateCompanionRunMeta(ctx, &snap)
		items = append(items, snap)
	}
	return items, nil
}
func (r *Runtime) Candidates(ctx context.Context, limit int) ([]run.Snapshot, error) {
	if r.Lease != nil && r.Lease.ID != "" {
		livenessSec := max(15, int(r.Lease.LeaseDuration()/time.Second))
		return r.candidates(
			ctx,
			"r.status='queued' AND (r.owner_node_id=? OR r.owner_node_id IS NULL OR ((r.lease_expires_at IS NULL OR r.lease_expires_at < UTC_TIMESTAMP(6)) AND NOT EXISTS (SELECT 1 FROM runtime_nodes n WHERE n.node_id=r.owner_node_id AND n.heartbeat_at >= DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))))",
			limit,
			r.Lease.ID, livenessSec,
		)
	}
	return r.candidates(ctx, "r.status='queued'", limit)
}

// CandidatesByLane selects queued runs belonging to a specific scheduling lane
// ('interactive' or 'ambient') so foreground interactive chat never queues
// behind background ambient tasks, while respecting live affinity owners.
func (r *Runtime) CandidatesByLane(ctx context.Context, lane string, limit int) ([]run.Snapshot, error) {
	lane = run.NormalizeRunLane(lane)
	if r.Lease != nil && r.Lease.ID != "" {
		livenessSec := max(15, int(r.Lease.LeaseDuration()/time.Second))
		return r.candidates(
			ctx,
			"r.lane=? AND r.status='queued' AND (r.owner_node_id=? OR r.owner_node_id IS NULL OR ((r.lease_expires_at IS NULL OR r.lease_expires_at < UTC_TIMESTAMP(6)) AND NOT EXISTS (SELECT 1 FROM runtime_nodes n WHERE n.node_id=r.owner_node_id AND n.heartbeat_at >= DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))))",
			limit,
			lane, r.Lease.ID, livenessSec,
		)
	}
	return r.candidates(ctx, "r.lane=? AND r.status='queued'", limit, lane)
}
func (r *Runtime) RecoveryCandidates(ctx context.Context) ([]run.Snapshot, error) {
	if r.Lease != nil && r.Lease.ID != "" {
		return r.candidates(
			ctx,
			"r.status='running' AND (r.owner_node_id=? OR r.lease_expires_at IS NULL OR r.lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
			1<<31-1,
			r.Lease.ID, r.staleGraceSeconds(),
		)
	}
	return r.candidates(ctx, "r.status='running' AND (r.lease_expires_at IS NULL OR r.lease_expires_at < UTC_TIMESTAMP(6))", 1<<31-1)
}

// StaleRecoveryCandidates selects running runs owned by other nodes (or unowned)
// whose lease has expired past the stale grace window. It never selects runs
// owned by the current node, making it safe to poll periodically alongside active work.
func (r *Runtime) StaleRecoveryCandidates(ctx context.Context) ([]run.Snapshot, error) {
	if r.Lease == nil || r.Lease.ID == "" {
		return []run.Snapshot{}, nil
	}
	return r.candidates(
		ctx,
		"r.status='running' AND (r.owner_node_id IS NULL OR r.owner_node_id<>?) AND (r.lease_expires_at IS NULL OR r.lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
		50,
		r.Lease.ID, r.staleGraceSeconds(),
	)
}

func (r *Runtime) Recover(ctx context.Context, snapshot run.Snapshot) (bool, error) {
	return r.recoverRun(ctx, snapshot, true)
}

// RecoverStale atomically claims an abandoned running run from another node whose
// lease expired past the stale grace window so the caller can finalize it as interrupted.
func (r *Runtime) RecoverStale(ctx context.Context, snapshot run.Snapshot) (bool, error) {
	return r.recoverRun(ctx, snapshot, false)
}

func (r *Runtime) recoverRun(ctx context.Context, snapshot run.Snapshot, includeOwn bool) (bool, error) {
	if err := r.Check(ctx); err != nil {
		return false, err
	}
	leaseSec := 30
	if r.Lease != nil {
		leaseSec = max(1, int(r.Lease.LeaseDuration()/time.Second))
	}
	var res sql.Result
	var err error
	if r.Lease != nil && r.Lease.ID != "" {
		if includeOwn {
			res, err = r.DB.DB.ExecContext(ctx,
				"UPDATE runs SET owner_node_id=?,lease_expires_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND) WHERE id=? AND status='running' AND (owner_node_id=? OR lease_expires_at IS NULL OR lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
				r.Lease.ID, leaseSec, snapshot.ID, r.Lease.ID, r.staleGraceSeconds(),
			)
		} else {
			res, err = r.DB.DB.ExecContext(ctx,
				"UPDATE runs SET owner_node_id=?,lease_expires_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND) WHERE id=? AND status='running' AND (owner_node_id IS NULL OR owner_node_id<>?) AND (lease_expires_at IS NULL OR lease_expires_at < DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
				r.Lease.ID, leaseSec, snapshot.ID, r.Lease.ID, r.staleGraceSeconds(),
			)
		}
	} else {
		if !includeOwn {
			return true, nil
		}
		res, err = r.DB.DB.ExecContext(ctx,
			"UPDATE runs SET owner_node_id=?,lease_expires_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND) WHERE id=? AND status='running' AND (lease_expires_at IS NULL OR lease_expires_at < UTC_TIMESTAMP(6))",
			r.Lease.ID, leaseSec, snapshot.ID,
		)
	}
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return true, nil
	}
	var done bool
	err = r.withSessionLock(ctx, snapshot.SessionID, func(ctx context.Context) error {
		s, err := r.lock(ctx, snapshot.SpaceID, snapshot.SessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		state := s.runs[snapshot.ID]
		if state == nil {
			return identity.ErrNotFound
		}
		if run.Terminal(state.view.Status) {
			done = true
			return nil
		}
		if state.final != nil {
			done = true
			return r.publishSummary(ctx, s, state)
		}
		var start sql.NullTime
		var dirty bool
		if err := r.DB.DB.QueryRowContext(ctx, "SELECT started_at, workspace_dirty FROM runs WHERE id=?", snapshot.ID).Scan(&start, &dirty); err != nil {
			return err
		}
		if !start.Valid {
			diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, snapshot), "warn", "run.interrupted", "reason=recovery state=queued")
			event := journal.New(snapshot.ActorID, "run.finished", snapshot.ID, journal.FinishData{Status: "failed", Error: "interrupted"})
			if err := r.finish(ctx, s, state, event); err != nil {
				return err
			}
			done = true
			return nil
		}
		state.view.Status = "running"
		state.view.OwnerID = r.Lease.ID
		state.view.OwnedLocally = true
		state.view.OwnerStale = false
		state.view.StartedAt = &start.Time
		state.view.WorkspaceDirty = dirty || snapshot.WorkspaceCleanup
		return nil
	})
	return done, err
}

func (r *Runtime) Claim(ctx context.Context, snapshot run.Snapshot) (run.View, error) {
	if err := r.Check(ctx); err != nil {
		return run.View{}, err
	}
	var out run.View
	err := r.withSessionLock(ctx, snapshot.SessionID, func(ctx context.Context) error {
		s, err := r.lock(ctx, snapshot.SpaceID, snapshot.SessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		state := s.runs[snapshot.ID]
		if state == nil || state.final != nil || state.view.Status != "queued" || state.view.CancelRequested {
			return run.ErrState
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		leaseSec := 30
		if r.Lease != nil {
			leaseSec = max(1, int(r.Lease.LeaseDuration()/time.Second))
		}
		dirty := 0
		if snapshot.WorkspaceCleanup {
			dirty = 1
		}
		livenessSec := max(15, leaseSec)
		result, err := r.DB.DB.ExecContext(ctx,
			"UPDATE runs SET status='running',started_at=COALESCE(started_at,?),workspace_dirty=CASE WHEN ?=1 THEN 1 ELSE workspace_dirty END,owner_node_id=?,lease_expires_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND) WHERE id=? AND status='queued' AND (owner_node_id=? OR owner_node_id IS NULL OR ((lease_expires_at IS NULL OR lease_expires_at < UTC_TIMESTAMP(6)) AND NOT EXISTS (SELECT 1 FROM runtime_nodes n WHERE n.node_id=owner_node_id AND n.heartbeat_at >= DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND))))",
			now, dirty, r.Lease.ID, leaseSec, snapshot.ID, r.Lease.ID, livenessSec,
		)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return run.ErrState
		}
		state.view.Status, state.view.OwnerID = "running", r.Lease.ID
		state.view.OwnedLocally, state.view.OwnerStale = true, false
		state.view.WorkspaceDirty = state.view.WorkspaceDirty || snapshot.WorkspaceCleanup
		state.claimedAt = time.Now()
		if state.view.StartedAt == nil {
			state.view.StartedAt = &now
		}
		diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, snapshot), "info", "run.claimed",
			"queue_ms=%d node_id=%s pid=%d", now.Sub(snapshot.CreatedAt).Milliseconds(), r.Lease.ID, os.Getpid())
		event := journal.New(snapshot.ActorID, "run.started", snapshot.ID, journal.StartData{OwnerID: r.Lease.ID})
		event.OccurredAt = now
		s.append(event)
		out = state.view
		return nil
	})
	if err != nil {
		return run.View{}, err
	}
	r.hydrateCompanionRunMeta(ctx, &out.Snapshot)
	r.ScheduleStepProgress(snapshot.ActorID, snapshot.SpaceID, snapshot.SessionID, snapshot.ID)
	return out, nil
}

// MarkRunWorkspaceDirty durably records that a running run is about to mutate
// the local session workspace, so both local finalization and cross-node crash
// recovery know whether a missing snapshot must block subsequent submissions.
func (r *Runtime) MarkRunWorkspaceDirty(ctx context.Context, snapshot run.Snapshot) error {
	if r.DB != nil && r.DB.DB != nil {
		if _, err := r.DB.DB.ExecContext(ctx,
			"UPDATE runs SET workspace_dirty=1 WHERE id=? AND status='running'",
			snapshot.ID,
		); err != nil {
			return err
		}
	}
	if value, ok := r.sessions.Load(snapshot.SpaceID + "/" + snapshot.SessionID); ok {
		s := value.(*conversation)
		s.Lock()
		if state := s.runs[snapshot.ID]; state != nil {
			state.view.WorkspaceDirty = true
		}
		s.Unlock()
	}
	return nil
}

func (r *Runtime) claimFreshWindow() time.Duration {
	if r.Lease != nil {
		if d := r.Lease.LeaseDuration() / 2; d > 0 {
			return d
		}
	}
	return 15 * time.Second
}

// TakePrefetchedModel consumes the one-shot encrypted model secret prefetched
// during CheckRun so the run's first model attempt avoids a duplicate scoped
// DB transaction.
func (r *Runtime) TakePrefetchedModel(runID string) (identity.Model, bool) {
	if runID == "" {
		return identity.Model{}, false
	}
	v, ok := r.prefetchedModels.LoadAndDelete(runID)
	if !ok {
		return identity.Model{}, false
	}
	m, ok := v.(identity.Model)
	return m, ok
}

// ForgetPrefetchedModel removes any unused prefetched model entry for runID.
func (r *Runtime) ForgetPrefetchedModel(runID string) {
	if runID != "" {
		r.prefetchedModels.Delete(runID)
	}
}

func (r *Runtime) CheckRun(ctx context.Context, snapshot run.Snapshot) error {
	if err := r.Check(ctx); err != nil {
		return err
	}
	var v run.View
	var freshClaim bool
	loadedLocally := false
	if value, ok := r.sessions.Load(snapshot.SpaceID + "/" + snapshot.SessionID); ok {
		s := value.(*conversation)
		s.Lock()
		if s.loaded {
			if state := s.runs[snapshot.ID]; state != nil {
				v = state.view
				freshClaim = v.OwnedLocally && !state.claimedAt.IsZero() && time.Since(state.claimedAt) < r.claimFreshWindow()
				loadedLocally = true
			}
		}
		s.Unlock()
	}
	if !loadedLocally {
		s, err := r.lock(ctx, snapshot.SpaceID, snapshot.SessionID)
		if err != nil {
			return err
		}
		state := s.runs[snapshot.ID]
		if state == nil {
			s.Unlock()
			return run.ErrState
		}
		v = state.view
		s.Unlock()
	}
	if v.Status != "running" || v.OwnerID != r.Lease.ID {
		return run.ErrState
	}
	if v.CancelRequested {
		return run.ErrCancelled
	}
	if !freshClaim {
		var dbStatus, dbOwner string
		if err := r.DB.DB.QueryRowContext(ctx, "SELECT status,COALESCE(owner_node_id,'') FROM runs WHERE id=?", snapshot.ID).Scan(&dbStatus, &dbOwner); err != nil {
			return err
		}
		if dbStatus != "running" || dbOwner != r.Lease.ID {
			return run.ErrState
		}
	}
	var model identity.Model
	var err error
	if v.AgentSourceSpaceID == "" {
		model, err = r.DB.CheckModelSecret(ctx, v.ActorID, v.SpaceID, v.Definition.Model.ID)
	} else {
		model, err = r.DB.CheckSharedRunModel(ctx, v.ActorID, v.SpaceID, v.AgentSourceSpaceID, v.Definition.Model.ID)
	}
	if err != nil {
		return err
	}
	if !model.Enabled {
		return identity.ErrCapability
	}
	if len(model.Ciphertext) > 0 {
		r.prefetchedModels.Store(snapshot.ID, model)
	}
	return nil
}

func (r *Runtime) RejectQueued(ctx context.Context, snapshot run.Snapshot, code string) error {
	return r.withSessionLock(ctx, snapshot.SessionID, func(ctx context.Context) error {
		s, err := r.lock(ctx, snapshot.SpaceID, snapshot.SessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		state := s.runs[snapshot.ID]
		if state == nil || state.view.Status != "queued" {
			return run.ErrState
		}
		diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, snapshot), "warn", "run.start_failed", "stage=claim cause=%s", code)
		event := journal.New(snapshot.ActorID, "run.finished", snapshot.ID, journal.FinishData{Status: "failed", Error: code})
		return r.finish(ctx, s, state, event)
	})
}

func (r *Runtime) CancelRuntimeRun(ctx context.Context, actor, space, id string) (run.View, error) {
	return r.CancelRuntimeRunWithOptions(ctx, actor, space, id, false)
}

func (r *Runtime) CancelRuntimeRunWithOptions(ctx context.Context, actor, space, id string, forceStale bool) (run.View, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return run.View{}, err
	}
	actual, session, err := r.locateRun(ctx, id)
	if err != nil {
		return run.View{}, err
	}
	if actual != space {
		return run.View{}, identity.ErrNotFound
	}
	// Fast path for graceful cross-instance cancellation via run_progress control inbox.
	if !forceStale {
		if info, ok, qerr := r.queryRunOwnership(ctx, id); qerr == nil && ok && info.status == "running" && !info.ownedLocally {
			if _, err := r.DB.AppendRunCommand(ctx, id, "cancel", actor, nil); err != nil {
				return run.View{}, err
			}
			return r.RuntimeRun(ctx, actor, space, id)
		}
	}
	var out run.View
	err = r.withSessionLock(ctx, session, func(ctx context.Context) error {
		s, err := r.lock(ctx, space, session)
		if err != nil {
			return err
		}
		defer s.Unlock()
		state := s.runs[id]
		if state == nil {
			return identity.ErrNotFound
		}
		if run.Terminal(state.view.Status) || (state.view.CancelRequested && !forceStale) {
			out = state.view
			return nil
		}
		info, ok, err := r.queryRunOwnership(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			return identity.ErrNotFound
		}
		if run.Terminal(info.status) {
			out = state.view
			return nil
		}
		if info.status == "running" && !info.ownedLocally {
			if !forceStale {
				if _, err := r.DB.AppendRunCommand(ctx, id, "cancel", actor, nil); err != nil {
					return err
				}
				out = state.view
				out.Status = "running"
				if info.startedAt.Valid && out.StartedAt == nil {
					t := info.startedAt.Time
					out.StartedAt = &t
				}
				out.CancelRequested = true
				out.OwnedLocally = false
				out.OwnerStale = info.ownerStale
				return nil
			}
			if !info.ownerStale {
				return run.ErrState
			}
			if info.startedAt.Valid && state.view.StartedAt == nil {
				t := info.startedAt.Time
				state.view.StartedAt = &t
			}
			diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, state.view.Snapshot), "warn", "run.interrupted", "reason=force_stale_cancel owner=%s workspace_dirty=%t", info.ownerNodeID, info.workspaceDirty || state.view.WorkspaceCleanup)
			snapshotErr := ""
			if info.workspaceDirty || state.view.WorkspaceCleanup {
				snapshotErr = run.WorkspaceSnapshotFailedError
			}
			event := journal.New(actor, "run.finished", id, journal.FinishData{
				Status:        "failed",
				Error:         "interrupted",
				SnapshotError: snapshotErr,
			})
			if err := r.finish(ctx, s, state, event); err != nil {
				return err
			}
			out = state.view
			out.OwnedLocally = false
			out.OwnerStale = false
			return nil
		}
		state.view.CancelRequested = true
		s.append(journal.New(actor, "run.cancel.requested", id, struct{}{}))
		if info.status == "queued" || info.status == "waiting_input" {
			event := journal.New(actor, "run.finished", id, journal.FinishData{Status: "cancelled", Error: "run_cancelled"})
			if err := r.finish(ctx, s, state, event); err != nil {
				return err
			}
		}
		out = state.view
		return nil
	})
	if err == nil {
		r.enrichRunView(ctx, &out)
		if out.Status == "running" && out.OwnedLocally {
			r.ScheduleStepProgress(out.ActorID, space, session, id)
		}
	}
	return out, err
}

func (r *Runtime) AnswerRuntimeRun(ctx context.Context, actor, space, id, key, digest string, input run.AnswerInput) (run.View, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return run.View{}, err
	}
	actual, session, err := r.locateRun(ctx, id)
	if err != nil {
		return run.View{}, err
	}
	if actual != space {
		return run.View{}, identity.ErrNotFound
	}
	status := "answered"
	if input.Skipped {
		status = "skipped"
	}
	return r.resolveWaitingRun(ctx, space, session, id, actor, "user", key, digest, status, input.CallID, input.Answers, input.Note)
}

func (r *Runtime) ExpireWaitingRuns(ctx context.Context) (int, error) {
	if r.Lease != nil {
		if err := r.Check(ctx); err != nil {
			return 0, err
		}
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		"SELECT s.space_id,s.id,r.id FROM runs r JOIN sessions s ON s.id=r.session_id WHERE r.status='waiting_input' AND r.wait_expires_at IS NOT NULL AND r.wait_expires_at <= UTC_TIMESTAMP(6) ORDER BY r.wait_expires_at,r.id LIMIT 50",
	)
	if err != nil {
		return 0, err
	}
	type locator struct{ space, session, id string }
	var targets []locator
	for rows.Next() {
		var item locator
		if err = rows.Scan(&item.space, &item.session, &item.id); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	resumed := 0
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		_, err := r.resolveWaitingRun(ctx, target.space, target.session, target.id, "", "system", "", "", "timed_out", "", nil, "")
		if err != nil {
			if errors.Is(err, run.ErrState) || errors.Is(err, identity.ErrNotFound) {
				continue
			}
			return resumed, err
		}
		resumed++
	}
	return resumed, nil
}

func (r *Runtime) resolveWaitingRun(ctx context.Context, space, session, id, actor, role, key, digest, status, callID string, answers []run.InteractionAnswerItem, note string) (run.View, error) {
	var out run.View
	err := r.withSessionLock(ctx, session, func(ctx context.Context) error {
		s, err := r.lock(ctx, space, session)
		if err != nil {
			return err
		}
		defer s.Unlock()
		state := s.runs[id]
		if state == nil {
			return identity.ErrNotFound
		}
		if key != "" {
			if prev, exists := state.answered[key]; exists {
				if prev != digest {
					return storage.ErrConflict
				}
				out = state.view
				return nil
			}
		}
		if state.view.Status != "waiting_input" || state.view.PendingInteraction == nil || state.view.CancelRequested {
			return run.ErrState
		}
		pending := *state.view.PendingInteraction
		if callID != "" && callID != pending.CallID {
			return run.ErrState
		}
		cleanNote := strings.TrimSpace(note)
		if len(cleanNote) > 16384 {
			return storage.ErrInvalid
		}
		var cleanAnswers []run.InteractionAnswerItem
		switch status {
		case "answered":
			var valErr error
			cleanAnswers, valErr = validateInteractionAnswers(pending.Questions, answers, cleanNote)
			if valErr != nil {
				return valErr
			}
		case "skipped":
			cleanAnswers = nil
		case "timed_out":
			cleanAnswers = nil
			cleanNote = ""
		default:
			return storage.ErrInvalid
		}
		if actor == "" {
			actor = state.view.ActorID
		}
		tr := run.BuildInteractionToolResult(pending.CallID, status, cleanAnswers, cleanNote)
		rawResult, err := json.Marshal(tr)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		entry := sessionlog.Answered{
			Header:        sessionlog.Header{Seq: int64(len(s.records)) + 1, Type: sessionlog.InteractionAnswered, Role: role, RunID: id},
			EventID:       uuid.NewString(),
			AnsweredAt:    now,
			RequestKey:    key,
			RequestDigest: digest,
			ActorID:       actor,
			CallID:        pending.CallID,
			ToolCallID:    pending.ToolCallID,
			Status:        status,
			Answers:       cleanAnswers,
			Note:          cleanNote,
			Result:        rawResult,
		}
		if err := r.commit(ctx, s, id, entry); err != nil {
			return err
		}
		var res sql.Result
		if r.Lease != nil && r.Lease.ID != "" {
			leaseSec := max(1, int(r.Lease.LeaseDuration()/time.Second))
			res, err = r.DB.DB.ExecContext(ctx,
				"UPDATE runs SET status='queued',owner_node_id=?,lease_expires_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND),wait_expires_at=NULL WHERE id=? AND session_id=? AND status='waiting_input'",
				r.Lease.ID, leaseSec, id, session,
			)
		} else {
			res, err = r.DB.DB.ExecContext(ctx,
				"UPDATE runs SET status='queued',wait_expires_at=NULL WHERE id=? AND session_id=? AND status='waiting_input'",
				id, session,
			)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return run.ErrState
		}
		r.storeTool(s, id+"/"+pending.CallID, trace.Tool{
			CallID:       pending.CallID,
			NativeCallID: pending.ToolCallID,
			Name:         run.AskUserTool,
			Status:       "completed",
			Result:       rawResult,
		})
		if key != "" {
			if state.answered == nil {
				state.answered = map[string]string{}
			}
			state.answered[key] = digest
		}
		state.view.Status = "queued"
		state.view.PendingInteraction = nil
		state.plan = nil
		s.append(answeredEvent(state.view, entry))
		diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, state.view.Snapshot), "info", "interaction.resolved", "call_id=%s status=%s", pending.CallID, status)
		out = state.view
		return nil
	})
	return out, err
}

func validateInteractionAnswers(questions []run.Question, raw []run.InteractionAnswerItem, note string) ([]run.InteractionAnswerItem, error) {
	if len(raw) == 0 {
		if note == "" {
			return nil, storage.ErrInvalid
		}
		return []run.InteractionAnswerItem{}, nil
	}
	byID := make(map[string]run.Question, len(questions))
	for _, q := range questions {
		byID[q.ID] = q
	}
	seen := make(map[string]bool, len(raw))
	out := make([]run.InteractionAnswerItem, 0, len(raw))
	answered := make(map[string]bool, len(raw))
	for _, item := range raw {
		q, ok := byID[item.QuestionID]
		if !ok || seen[item.QuestionID] {
			return nil, storage.ErrInvalid
		}
		seen[item.QuestionID] = true
		clean := run.InteractionAnswerItem{
			QuestionID: item.QuestionID,
			CustomText: strings.TrimSpace(item.CustomText),
			Text:       strings.TrimSpace(item.Text),
		}
		if len(clean.CustomText) > 4096 || len(clean.Text) > 8192 {
			return nil, storage.ErrInvalid
		}
		switch q.Type {
		case "single_select", "multi_select":
			if len(item.Selected) > 0 {
				allowed := make([]string, len(q.Options))
				for i, opt := range q.Options {
					allowed[i] = opt.Label
				}
				seenSel := map[string]bool{}
				for _, sel := range item.Selected {
					if !slices.Contains(allowed, sel) || seenSel[sel] {
						return nil, storage.ErrInvalid
					}
					seenSel[sel] = true
					clean.Selected = append(clean.Selected, sel)
				}
			}
			if q.Type == "single_select" && len(clean.Selected) > 1 {
				return nil, storage.ErrInvalid
			}
			if clean.CustomText != "" && !q.AllowCustom {
				return nil, storage.ErrInvalid
			}
			if len(clean.Selected) > 0 || clean.CustomText != "" {
				answered[q.ID] = true
			}
		case "text":
			if len(item.Selected) > 0 {
				return nil, storage.ErrInvalid
			}
			if clean.Text == "" && clean.CustomText != "" {
				clean.Text = clean.CustomText
				clean.CustomText = ""
			}
			if clean.Text != "" {
				answered[q.ID] = true
			}
		}
		out = append(out, clean)
	}
	if note == "" {
		for _, q := range questions {
			if q.Required && !answered[q.ID] {
				return nil, storage.ErrInvalid
			}
		}
	}
	return out, nil
}

func (r *Runtime) BeginWorkspaceMaintenance(ctx context.Context, actor, space, session string) error {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return err
	}
	defer s.Unlock()
	if s.active != "" || s.maintenance {
		return storage.ErrActive
	}
	s.maintenance = true
	return nil
}
func (r *Runtime) EndWorkspaceMaintenance(ctx context.Context, _, space, session string) error {
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return err
	}
	defer s.Unlock()
	s.maintenance = false
	return nil
}

type cleanup struct {
	*Runtime
	snapshot run.Snapshot
}

func (c *cleanup) State(ctx context.Context) (run.View, *run.CleanupPlan, error) {
	s, err := c.lock(ctx, c.snapshot.SpaceID, c.snapshot.SessionID)
	if err != nil {
		return run.View{}, nil, err
	}
	defer s.Unlock()
	state := s.runs[c.snapshot.ID]
	if state == nil {
		return run.View{}, nil, identity.ErrNotFound
	}
	return state.view, state.plan, nil
}

func (c *cleanup) SavePlan(ctx context.Context, value run.CleanupPlan) error {
	s, err := c.lock(ctx, c.snapshot.SpaceID, c.snapshot.SessionID)
	if err != nil {
		return err
	}
	defer s.Unlock()
	state := s.runs[c.snapshot.ID]
	if state == nil {
		return identity.ErrNotFound
	}
	if state.plan == nil {
		state.plan = &value
	}
	return nil
}

func (c *cleanup) AppendEvents(ctx context.Context, _ string, batch journal.Batch) ([]journal.Event, error) {
	if batch.SessionID != c.snapshot.SessionID || batch.SpaceID != c.snapshot.SpaceID {
		return nil, storage.ErrInvalid
	}
	for _, e := range batch.Events {
		if e.RunID != c.snapshot.ID {
			return nil, storage.ErrInvalid
		}
	}
	return c.appendEvents(ctx, batch)
}
func (c *cleanup) ReadEvents(ctx context.Context, actor, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	return c.ReadRunEvents(ctx, actor, space, session, c.snapshot.ID, after, through, limit)
}
func (c *cleanup) ReadRunEvents(ctx context.Context, _, space, session, id string, after int64, through *int64, limit int) (journal.Page, error) {
	if space != c.snapshot.SpaceID || session != c.snapshot.SessionID || id != c.snapshot.ID {
		return journal.Page{}, storage.ErrInvalid
	}
	s, err := c.lock(ctx, space, session)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	return sequencePage(s.events, id, after, through, limit)
}
func (c *cleanup) SnapshotBase(ctx context.Context, _, space, session, id string) (string, error) {
	if space != c.snapshot.SpaceID || session != c.snapshot.SessionID || id != c.snapshot.ID {
		return "", storage.ErrInvalid
	}
	s, err := c.lock(ctx, space, session)
	if err != nil {
		return "", err
	}
	defer s.Unlock()
	if s.active != "" && s.active != id {
		return "", storage.ErrActive
	}
	return s.session.LatestSnapshotID, nil
}
func (c *cleanup) SnapshotEvent(ctx context.Context, _, space, session, eventID string) (storage.Snapshot, bool, error) {
	if space != c.snapshot.SpaceID || session != c.snapshot.SessionID {
		return storage.Snapshot{}, false, storage.ErrInvalid
	}
	s, err := c.lock(ctx, space, session)
	if err != nil {
		return storage.Snapshot{}, false, err
	}
	defer s.Unlock()
	return snapshotEvent(s, eventID)
}

func (c *cleanup) validScopedID(ctx context.Context, kind, id string) bool {
	if id == stable(c.snapshot.ID, kind) {
		return true
	}
	s, err := c.lock(ctx, c.snapshot.SpaceID, c.snapshot.SessionID)
	if err != nil {
		return false
	}
	defer s.Unlock()
	state := s.runs[c.snapshot.ID]
	if state == nil {
		return false
	}
	if state.plan != nil && state.plan.Outcome.PendingInteraction != nil {
		if id == stable(c.snapshot.ID, kind+":wait:"+state.plan.Outcome.PendingInteraction.CallID) {
			return true
		}
	}
	if state.view.PendingInteraction != nil {
		if id == stable(c.snapshot.ID, kind+":wait:"+state.view.PendingInteraction.CallID) {
			return true
		}
	}
	return false
}

func (c *cleanup) BeginObject(ctx context.Context, actor string, o storage.Object) (storage.Object, error) {
	if o.SpaceID != c.snapshot.SpaceID || !c.validScopedID(ctx, "archive", o.ID) {
		return o, storage.ErrInvalid
	}
	return c.Objects.BeginObject(ctx, actor, o)
}
func (c *cleanup) ReadyObject(ctx context.Context, actor string, o storage.Object) error {
	if o.SpaceID != c.snapshot.SpaceID || !c.validScopedID(ctx, "archive", o.ID) {
		return storage.ErrInvalid
	}
	return c.Objects.ReadyObject(ctx, actor, o)
}
func (c *cleanup) Object(ctx context.Context, _, space, id string, _ bool) (storage.Object, error) {
	if space != c.snapshot.SpaceID || !c.validScopedID(ctx, "archive", id) {
		return storage.Object{}, storage.ErrInvalid
	}
	if o, ok := c.Objects.get(space, id); ok {
		return o, nil
	}
	s, err := c.lock(ctx, space, c.snapshot.SessionID)
	if err != nil {
		return storage.Object{}, err
	}
	defer s.Unlock()
	if ref, ok := s.blobs[id]; ok {
		return ref.Metadata(), nil
	}
	return storage.Object{}, identity.ErrNotFound
}

func (c *cleanup) StoreInline(ctx context.Context, o storage.Object, r []byte) error {
	if o.SpaceID != c.snapshot.SpaceID || !c.validScopedID(ctx, "manifest", o.ID) {
		return storage.ErrInvalid
	}
	if err := c.Runtime.StoreInline(ctx, o, r); err != nil {
		return err
	}
	if value, ok := c.sessions.Load(o.SpaceID + "/" + c.snapshot.SessionID); ok {
		s := value.(*conversation)
		s.Lock()
		if !s.evicted && s.loaded {
			s.trackInline(o.SpaceID + "/" + o.ID)
		}
		s.Unlock()
	}
	return nil
}

func (c *cleanup) OpenInline(ctx context.Context, _, space, id string) (storage.Object, io.ReadCloser, error) {
	if space != c.snapshot.SpaceID || !c.validScopedID(ctx, "manifest", id) {
		return storage.Object{}, nil, storage.ErrInvalid
	}
	v, ok := c.inline.Load(space + "/" + id)
	if !ok {
		return storage.Object{}, nil, storage.ErrBlobNotFound
	}
	item := v.(inline)
	return item.object, io.NopCloser(bytes.NewReader(item.raw)), nil
}

func (r *Runtime) RetryUploads(ctx context.Context) error {
	type pending struct {
		sessionID string
		conv      *conversation
	}
	var targets []pending
	r.sessions.Range(func(_, value any) bool {
		s := value.(*conversation)
		s.Lock()
		if !s.evicted {
			for _, state := range s.runs {
				if state.needsPublish() {
					targets = append(targets, pending{sessionID: s.session.ID, conv: s})
					break
				}
			}
		}
		s.Unlock()
		return ctx.Err() == nil
	})
	var result error
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		err := r.withSessionLock(ctx, target.sessionID, func(ctx context.Context) error {
			s := target.conv
			s.Lock()
			defer s.Unlock()
			var sessionErr error
			for _, state := range s.runs {
				if state.needsPublish() {
					if err := r.publishSummary(ctx, s, state); err != nil {
						sessionErr = errors.Join(sessionErr, err)
					}
				}
			}
			return sessionErr
		})
		if err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}
