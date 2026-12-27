package archive

import (
	"context"
	"database/sql"
	"errors"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
)

type sessionAccessRecord struct {
	actorID         string
	hide            bool
	kind            string
	parentSessionID string
}

func (r *Runtime) loadSessionAccessRecord(ctx context.Context, space, sessionID string) (sessionAccessRecord, error) {
	if r.DB == nil || r.DB.DB == nil {
		return sessionAccessRecord{}, identity.ErrNotFound
	}
	var rec sessionAccessRecord
	err := r.DB.DB.QueryRowContext(ctx,
		"SELECT actor_id, hide, kind, COALESCE(parent_session_id,'') FROM sessions WHERE space_id=? AND id=?",
		space, sessionID,
	).Scan(&rec.actorID, &rec.hide, &rec.kind, &rec.parentSessionID)
	if err != nil {
		return sessionAccessRecord{}, notFound(err)
	}
	rec.kind = run.NormalizeSessionKind(rec.kind)
	return rec, nil
}

// isEvaluationSession reports whether a session belongs to an evaluation
// experiment: either a hidden standard session (evaluation case session) or a
// background_episode spawned by an evaluation case session.
//
// Fast path: non-hidden sessions return (false, nil) with zero extra queries;
// hidden standard sessions return (true, nil) with zero extra queries. Only
// hidden background_episode sessions perform a single primary-key lookup on
// their parent session.
func (r *Runtime) isEvaluationSession(ctx context.Context, space, kind, parentSessionID string, hide bool) (bool, error) {
	if !hide {
		return false, nil
	}
	normalized := run.NormalizeSessionKind(kind)
	if normalized == run.SessionKindStandard {
		return true, nil
	}
	if normalized != run.SessionKindBackgroundEpisode || parentSessionID == "" {
		return false, nil
	}
	if r.DB == nil || r.DB.DB == nil {
		return false, nil
	}
	var parentHide bool
	var parentKind string
	err := r.DB.DB.QueryRowContext(ctx,
		"SELECT hide, kind FROM sessions WHERE space_id=? AND id=?",
		space, parentSessionID,
	).Scan(&parentHide, &parentKind)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return parentHide && run.NormalizeSessionKind(parentKind) == run.SessionKindStandard, nil
}

// canAccessSession enforces per-actor isolation for all non-evaluation sessions.
// Fast path: the session owner returns (true, nil) with zero extra queries.
func (r *Runtime) canAccessSession(ctx context.Context, actor, space, ownerActor, kind, parentSessionID string, hide bool) (bool, error) {
	if ownerActor == "" || ownerActor == actor {
		return true, nil
	}
	return r.isEvaluationSession(ctx, space, kind, parentSessionID, hide)
}

func (r *Runtime) authorizeSessionAccessByID(ctx context.Context, actor, space, sessionID string) (sessionAccessRecord, error) {
	rec, err := r.loadSessionAccessRecord(ctx, space, sessionID)
	if err != nil {
		return sessionAccessRecord{}, err
	}
	allowed, err := r.canAccessSession(ctx, actor, space, rec.actorID, rec.kind, rec.parentSessionID, rec.hide)
	if err != nil {
		return sessionAccessRecord{}, err
	}
	if !allowed {
		return sessionAccessRecord{}, identity.ErrNotFound
	}
	return rec, nil
}

// authorizeDiagnosticSession enforces Option B for diagnostics:
// - Session owner can always access their own session;
// - Any space member can access evaluation sessions (including eval episodes);
// - Space owners can also access other members' sessions for troubleshooting.
func (r *Runtime) authorizeDiagnosticSession(ctx context.Context, actor, space, sessionID string) error {
	rec, err := r.loadSessionAccessRecord(ctx, space, sessionID)
	if err != nil {
		return err
	}
	allowed, err := r.canAccessSession(ctx, actor, space, rec.actorID, rec.kind, rec.parentSessionID, rec.hide)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	if r.DB != nil && r.DB.CheckAccess(ctx, actor, space, true) == nil {
		return nil
	}
	return identity.ErrNotFound
}

// EnsureSessionWritable validates per-actor access and blocks external HTTP
// writes to hidden sessions (evaluation sessions and background episodes).
func (r *Runtime) EnsureSessionWritable(ctx context.Context, actor, space, sessionID string) error {
	if err := r.access(ctx, actor, space); err != nil {
		return err
	}
	rec, err := r.authorizeSessionAccessByID(ctx, actor, space, sessionID)
	if err != nil {
		return err
	}
	if rec.hide {
		return identity.ErrForbidden
	}
	return nil
}

// EnsureRunAnswerable validates per-actor access and blocks external answers
// targeting hidden sessions (evaluation sessions and background episodes).
func (r *Runtime) EnsureRunAnswerable(ctx context.Context, actor, space, runID string) error {
	if err := r.access(ctx, actor, space); err != nil {
		return err
	}
	actual, sessionID, err := r.locateRun(ctx, runID)
	if err != nil {
		return err
	}
	if actual != space {
		return identity.ErrNotFound
	}
	return r.EnsureSessionWritable(ctx, actor, space, sessionID)
}

// EnsureRunCancellable validates per-actor access and blocks external
// cancellation of evaluation runs (including evaluation-spawned episodes),
// while still allowing owners to cancel their own standard, companion, and
// non-evaluation background episode runs.
func (r *Runtime) EnsureRunCancellable(ctx context.Context, actor, space, runID string) error {
	if err := r.access(ctx, actor, space); err != nil {
		return err
	}
	actual, sessionID, err := r.locateRun(ctx, runID)
	if err != nil {
		return err
	}
	if actual != space {
		return identity.ErrNotFound
	}
	rec, err := r.authorizeSessionAccessByID(ctx, actor, space, sessionID)
	if err != nil {
		return err
	}
	isEval, err := r.isEvaluationSession(ctx, space, rec.kind, rec.parentSessionID, rec.hide)
	if err != nil {
		return err
	}
	if isEval {
		return identity.ErrForbidden
	}
	return nil
}
