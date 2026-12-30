package archive

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

const sessionStorageCleanupTimeout = 5 * time.Minute

type prefixDeleter interface {
	DeletePrefix(context.Context, string) error
}

// DeleteRuntimeSession atomically deletes a user-visible session (standard or
// companion_primary), its child background_episode sessions, all dependent DB
// rows (and companion governance state for companion_primary), evicts local
// caches/files, and deletes all remote TOS objects under each deleted session's
// prefix. Returns all deleted session IDs (target first, then child episodes).
func (r *Runtime) DeleteRuntimeSession(ctx context.Context, actor, space, sessionID string) ([]string, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(sessionID) {
		return nil, storage.ErrInvalid
	}
	if err := r.access(ctx, actor, space); err != nil {
		return nil, err
	}
	rec, err := r.authorizeSessionAccessByID(ctx, actor, space, sessionID)
	if err != nil {
		return nil, err
	}
	if rec.hide {
		return nil, identity.ErrForbidden
	}

	var deletedIDs []string
	err = r.withSessionLock(ctx, sessionID, func(ctx context.Context) error {
		tx, err := r.DB.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		var ownerActor, agentID, kind string
		var hide bool
		err = tx.QueryRowContext(ctx,
			"SELECT actor_id, agent_id, kind, hide FROM sessions WHERE space_id=? AND id=? FOR UPDATE",
			space, sessionID,
		).Scan(&ownerActor, &agentID, &kind, &hide)
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrNotFound
		}
		if err != nil {
			return err
		}
		if ownerActor != "" && ownerActor != actor {
			return identity.ErrNotFound
		}
		if hide {
			return identity.ErrForbidden
		}

		rows, err := tx.QueryContext(ctx,
			"SELECT id FROM sessions WHERE space_id=? AND parent_session_id=? ORDER BY id FOR UPDATE",
			space, sessionID,
		)
		if err != nil {
			return err
		}
		var childIDs []string
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				rows.Close()
				return err
			}
			childIDs = append(childIDs, cid)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		allIDs := make([]string, 0, 1+len(childIDs))
		allIDs = append(allIDs, sessionID)
		allIDs = append(allIDs, childIDs...)

		activeArgs := make([]any, 0, len(allIDs))
		placeholders := make([]string, 0, len(allIDs))
		for _, id := range allIDs {
			activeArgs = append(activeArgs, id)
			placeholders = append(placeholders, "?")
		}
		var activeMarker int
		err = tx.QueryRowContext(ctx,
			"SELECT 1 FROM runs WHERE session_id IN ("+strings.Join(placeholders, ",")+") AND status IN ('queued','running') LIMIT 1 FOR UPDATE",
			activeArgs...,
		).Scan(&activeMarker)
		if err == nil {
			return storage.ErrActive
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		if len(childIDs) > 0 {
			childArgs := make([]any, 0, len(childIDs))
			childPlaceholders := make([]string, 0, len(childIDs))
			for _, id := range childIDs {
				childArgs = append(childArgs, id)
				childPlaceholders = append(childPlaceholders, "?")
			}
			inClause := strings.Join(childPlaceholders, ",")
			if _, err := tx.ExecContext(ctx, "DELETE FROM runs WHERE session_id IN ("+inClause+")", childArgs...); err != nil {
				return err
			}
			childSessionArgs := append([]any{space}, childArgs...)
			if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE space_id=? AND id IN ("+inClause+")", childSessionArgs...); err != nil {
				return err
			}
		}

		for _, stmt := range []string{
			"DELETE FROM companion_pending_deliveries WHERE parent_session_id=?",
			"DELETE FROM companion_schedules WHERE primary_session_id=?",
			"DELETE FROM companion_watchers WHERE primary_session_id=?",
			"DELETE FROM companion_webhooks WHERE primary_session_id=?",
			"DELETE FROM runs WHERE session_id=?",
		} {
			if _, err := tx.ExecContext(ctx, stmt, sessionID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE space_id=? AND id=?", space, sessionID); err != nil {
			return err
		}

		if run.NormalizeSessionKind(kind) == run.SessionKindCompanionPrimary && ownerActor != "" && agentID != "" {
			for _, stmt := range []string{
				"DELETE FROM companion_digest_items WHERE space_id=? AND actor_id=? AND agent_id=?",
				"DELETE FROM companion_topic_cooldowns WHERE space_id=? AND actor_id=? AND agent_id=?",
				"DELETE FROM companion_policies WHERE space_id=? AND actor_id=? AND agent_id=?",
			} {
				if _, err := tx.ExecContext(ctx, stmt, space, ownerActor, agentID); err != nil {
					return err
				}
			}
		}

		if err := tx.Commit(); err != nil {
			return err
		}
		deletedIDs = allIDs
		return nil
	})
	if err != nil {
		return nil, err
	}

	r.cleanupDeletedSessions(ctx, space, deletedIDs)
	return deletedIDs, nil
}

func (r *Runtime) evictSessionCache(space, sessionID string) {
	key := space + "/" + sessionID
	value, ok := r.sessions.Load(key)
	if !ok {
		return
	}
	s := value.(*conversation)
	s.Lock()
	defer s.Unlock()
	if !s.evicted {
		r.deleteOwnedLocked(s)
		s.conversationState = conversationState{}
		s.evicted = true
	}
	r.sessions.CompareAndDelete(key, value)
}

func (r *Runtime) cleanupDeletedSessions(ctx context.Context, space string, sessionIDs []string) {
	for _, sid := range sessionIDs {
		r.evictSessionCache(space, sid)
		r.memoryDirty.Delete(sid)
		if r.Knowledge != nil {
			r.Knowledge.ForgetSession(space, sid)
		}
		if r.DiagnosticLog != nil {
			r.DiagnosticLog.Forget(space, sid)
		}
		if r.Log != nil {
			_ = r.Log.DeleteLocal(space, sid)
		}
	}

	if r.Log == nil || r.Log.Blobs == nil {
		return
	}
	deleter, ok := r.Log.Blobs.(prefixDeleter)
	if !ok {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionStorageCleanupTimeout)
	defer cancel()
	for _, sid := range sessionIDs {
		prefix, err := sessionlog.SessionPrefix(r.Log.Prefix, space, sid)
		if err != nil {
			continue
		}
		if err := deleter.DeletePrefix(cleanupCtx, prefix); err != nil {
			slog.Warn("session TOS prefix cleanup incomplete",
				"space_id", space, "session_id", sid, "prefix", prefix, "error", err)
		}
	}
}
