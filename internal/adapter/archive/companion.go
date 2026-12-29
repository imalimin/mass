package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

const (
	maxProactiveDeliveryTextBytes = 32 << 10
	maxCapsuleTaskSummaryBytes    = 240
	maxCapsuleFactBytes           = 480
	coreMemoryReanchorTurns       = 20
	coreMemoryReanchorBytes       = 128 << 10
	knowledgeLockTimeoutSecs      = 5
)

// WithKnowledgeLock implements resource.KnowledgeLocker via an isolated MySQL
// advisory lock namespace so knowledge writes never collide or deadlock with
// session.jsonl locks.
func (r *Runtime) WithKnowledgeLock(ctx context.Context, rootSessionID, name string, fn func(context.Context) error) error {
	if r == nil || r.Lease == nil {
		return fn(ctx)
	}
	return r.Lease.WithNamedLock(ctx, "knowledge", rootSessionID+":"+name, knowledgeLockTimeoutSecs, fn)
}

// ReadKnowledgeFile authorizes access to sessionID and returns a read-only
// snapshot of MEMORY.md or KNOWLEDGE.md for its owning root session.
func (r *Runtime) ReadKnowledgeFile(ctx context.Context, actor, space, sessionID, name string) (run.KnowledgeFileView, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return run.KnowledgeFileView{}, err
	}
	if !storage.ValidShortID(sessionID) || !resource.ValidKnowledgeFileName(name) {
		return run.KnowledgeFileView{}, identity.ErrInvalid
	}
	if r.Knowledge == nil {
		return run.KnowledgeFileView{}, run.ErrUnavailable
	}
	var parentID sql.NullString
	var kind string
	err := r.DB.DB.QueryRowContext(ctx,
		"SELECT COALESCE(kind,'standard'), parent_session_id FROM sessions WHERE space_id=? AND id=?",
		space, sessionID,
	).Scan(&kind, &parentID)
	if err != nil {
		return run.KnowledgeFileView{}, notFound(err)
	}
	rootID := sessionID
	if kind == run.SessionKindBackgroundEpisode && parentID.Valid && parentID.String != "" {
		rootID = parentID.String
	}
	return r.Knowledge.Read(ctx, space, rootID, name)
}

// NoteMemoryUpdated handles post-write MEMORY.md synchronization strictly
// outside the knowledge lock to maintain acyclic lock ordering.
func (r *Runtime) NoteMemoryUpdated(ctx context.Context, space, rootSessionID, sourceSessionID, sourceRunID, sha, content string) {
	if r == nil || rootSessionID == "" {
		return
	}
	r.memoryDirty.Store(rootSessionID, sha)
	if sourceSessionID != "" && sourceSessionID != rootSessionID && content != "" {
		syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_, _ = r.DeliverCoreMemorySync(syncCtx, space, rootSessionID, sourceSessionID, sourceRunID, sha, content)
	}
}

func (r *Runtime) restoreCoreMemorySync(s *conversation, d sessionlog.MemorySync) {
	e := journal.New(s.session.ActorID, "core.memory.sync.recorded", d.RunID, journal.CoreMemorySyncData{
		Mode:    d.Mode,
		Path:    d.Path,
		SHA256:  d.SHA256,
		Content: d.Content,
	})
	e.EventID, e.OccurredAt = d.EventID, d.SyncedAt
	s.append(e)
}

// DeliverCoreMemorySync pushes an updated MEMORY.md delta to parentSessionID:
// when idle it appends directly to session.jsonl; when busy it buffers into
// companion_pending_deliveries for strict post-run_finished flush.
func (r *Runtime) DeliverCoreMemorySync(ctx context.Context, space, parentSessionID, sourceSessionID, sourceRunID, sha, content string) (bool, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(parentSessionID) || content == "" {
		return false, nil
	}
	shortSHA := sha
	if len(shortSHA) > 16 {
		shortSHA = shortSHA[:16]
	}
	idemKey := ""
	if sourceRunID != "" {
		idemKey = "memsync:" + sourceRunID + ":" + shortSHA
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	ms := sessionlog.MemorySync{
		Header:   sessionlog.Header{Type: sessionlog.CoreMemorySync, Role: "system"},
		EventID:  uuid.NewString(),
		SyncedAt: now,
		Mode:     "delta",
		Path:     run.KnowledgeMemoryFile,
		SHA256:   sha,
		Content:  content,
	}
	if sourceRunID != "" && shortSHA != "" {
		ms.EventID = stable(sourceRunID+":"+shortSHA, "core_memory_sync.event")
	}

	var flushed bool
	err := r.withSessionLock(ctx, parentSessionID, func(ctx context.Context) error {
		busy, err := r.hasActiveRunInDB(ctx, parentSessionID)
		if err != nil {
			return err
		}
		if busy {
			raw, err := json.Marshal(ms)
			if err != nil {
				return err
			}
			srcSess := sourceSessionID
			if !storage.ValidShortID(srcSess) {
				srcSess = parentSessionID
			}
			srcRun := sourceRunID
			if !storage.ValidShortID(srcRun) {
				srcRun = parentSessionID
			}
			_, err = r.DB.DB.ExecContext(ctx,
				`INSERT INTO companion_pending_deliveries
				 (id,parent_session_id,source_session_id,source_run_id,idempotency_key,payload_json,created_at)
				 VALUES(?,?,?,?,?,?,?)`,
				storage.NewShortID(), parentSessionID, srcSess, srcRun,
				nullableIdemKey(idemKey), string(raw), now,
			)
			if err != nil {
				var me *mysql.MySQLError
				if errors.As(err, &me) && me.Number == 1062 && idemKey != "" {
					return nil
				}
				return err
			}
			flushed = false
			return nil
		}

		s, err := r.lock(ctx, space, parentSessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()

		if err := r.flushPendingDeliveriesLocked(ctx, s); err != nil {
			return err
		}
		for i := len(s.events) - 1; i >= 0; i-- {
			ev := s.events[i]
			if ev.Type == "context.summary.created" {
				break
			}
			if ev.Type == "core.memory.sync.recorded" {
				existing := fromJSON[journal.CoreMemorySyncData](ev.Data)
				if existing.SHA256 == sha || ev.EventID == ms.EventID {
					flushed = true
					return nil
				}
				break
			}
		}
		ms.Header.Seq = int64(len(s.records)) + 1
		if err := r.commit(ctx, s, "", ms); err != nil {
			return err
		}
		r.restoreCoreMemorySync(s, ms)
		r.memoryDirty.Delete(parentSessionID)
		flushed = true
		return nil
	})
	return flushed, err
}

func (r *Runtime) maybeCoreMemorySyncForNextTurn(ctx context.Context, s *conversation, now time.Time) *sessionlog.MemorySync {
	if r == nil || r.Knowledge == nil || s == nil || s.session.Kind == run.SessionKindBackgroundEpisode {
		return nil
	}
	var lastSyncSHA string
	hasSyncInWindow := false
	turnsSinceSync := 0
	bytesSinceSync := 0
	totalTurnsInWindow := 0
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if ev.Type == "context.summary.created" {
			break
		}
		if ev.Type == "core.memory.sync.recorded" && !hasSyncInWindow {
			d := fromJSON[journal.CoreMemorySyncData](ev.Data)
			lastSyncSHA = d.SHA256
			hasSyncInWindow = true
		}
		if ev.Type == "user.message.accepted" {
			totalTurnsInWindow++
			if !hasSyncInWindow {
				turnsSinceSync++
			}
		}
		if !hasSyncInWindow {
			bytesSinceSync += len(ev.Data)
		}
	}
	// Avoid redundant TOS HEAD probes on ordinary sessions that never wrote MEMORY.md,
	// while never permanently caching absence (probe on cold/early turn, dirty write,
	// existing sync window, or periodic 20-turn self-heal boundary).
	_, dirty := r.memoryDirty.Load(s.session.ID)
	shouldProbe := hasSyncInWindow || dirty || totalTurnsInWindow <= 1 || (totalTurnsInWindow > 0 && totalTurnsInWindow%coreMemoryReanchorTurns == 0)
	if !shouldProbe {
		return nil
	}
	view, err := r.Knowledge.Read(ctx, s.session.SpaceID, s.session.ID, run.KnowledgeMemoryFile)
	if err != nil || !view.Exists || strings.TrimSpace(view.Content) == "" {
		if err == nil {
			r.memoryDirty.Delete(s.session.ID)
		}
		return nil
	}
	r.memoryDirty.Delete(s.session.ID)
	needSync := !hasSyncInWindow || view.SHA256 != lastSyncSHA || turnsSinceSync >= coreMemoryReanchorTurns || bytesSinceSync >= coreMemoryReanchorBytes
	if !needSync {
		return nil
	}
	return &sessionlog.MemorySync{
		Header:   sessionlog.Header{Type: sessionlog.CoreMemorySync, Role: "system"},
		EventID:  uuid.NewString(),
		SyncedAt: now,
		Mode:     "snapshot",
		Path:     run.KnowledgeMemoryFile,
		SHA256:   view.SHA256,
		Content:  view.Content,
	}
}

func (r *Runtime) resolveAffinityOwnerNode(ctx context.Context, sessionID, parentSessionID string) string {
	if r == nil || r.Lease == nil || r.Lease.ID == "" {
		return ""
	}
	if r.DB == nil || r.DB.DB == nil {
		return r.Lease.ID
	}
	rootID := sessionID
	if parentSessionID != "" {
		rootID = parentSessionID
	}
	if !storage.ValidShortID(rootID) {
		return r.Lease.ID
	}
	livenessSec := max(15, int(r.Lease.LeaseDuration()/time.Second))
	var owner string
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT r.owner_node_id
		 FROM runs r
		 JOIN sessions s ON s.id = r.session_id
		 JOIN runtime_nodes n ON n.node_id = r.owner_node_id
		 WHERE (s.id = ? OR s.parent_session_id = ?)
		   AND r.status IN ('queued','running')
		   AND r.owner_node_id IS NOT NULL
		   AND n.heartbeat_at >= DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND)
		 ORDER BY (r.status = 'running') DESC, r.id DESC
		 LIMIT 1`,
		rootID, rootID, livenessSec,
	).Scan(&owner)
	if err == nil && owner != "" {
		return owner
	}
	return r.Lease.ID
}

func nullableParentSession(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func nullablePrimaryActorSlot(kind, actorID string) any {
	if kind == run.SessionKindCompanionPrimary && actorID != "" {
		return actorID
	}
	return nil
}

func nullableIdemKey(key string) any {
	if key == "" {
		return nil
	}
	return key
}

// FindCompanionPrimarySession returns the unique companion_primary session ID
// for (space, actor, agentID) when it already exists.
func (r *Runtime) FindCompanionPrimarySession(ctx context.Context, actor, space, agentID string) (string, bool, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return "", false, err
	}
	if !storage.ValidShortID(agentID) {
		return "", false, identity.ErrInvalid
	}
	var id string
	err := r.DB.DB.QueryRowContext(ctx,
		"SELECT id FROM sessions WHERE space_id=? AND agent_id=? AND primary_actor_slot=? LIMIT 1",
		space, agentID, actor,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// ActiveEpisodeCount returns the number of queued/running/waiting_input
// background episodes spawned by parentSessionID.
func (r *Runtime) ActiveEpisodeCount(ctx context.Context, space, parentSessionID string) (int, error) {
	if r.DB == nil || r.DB.DB == nil {
		return 0, nil
	}
	var count int
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions s
		 JOIN runs r ON r.session_id = s.id
		 WHERE s.space_id=? AND s.parent_session_id=? AND s.kind=?
		   AND r.status IN ('queued','running','waiting_input')`,
		space, parentSessionID, run.SessionKindBackgroundEpisode,
	).Scan(&count)
	return count, err
}

// ListEpisodes returns background_episode runs associated with parentSessionID,
// ordered newest-first by updated_at.
func (r *Runtime) ListEpisodes(ctx context.Context, actor, space, parentSessionID string, limit int) ([]run.EpisodeView, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return nil, err
	}
	if !storage.ValidShortID(parentSessionID) {
		return nil, identity.ErrInvalid
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if _, err := r.authorizeSessionAccessByID(ctx, actor, space, parentSessionID); err != nil {
		return nil, err
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT s.id, COALESCE(s.parent_session_id,''), r.id, COALESCE(s.title,''),
		        r.status, r.error_code, COALESCE(r.delivery_disposition,''), COALESCE(r.schedule_id,''), COALESCE(cs.name,''),
		        s.created_at, r.started_at, r.finished_at, s.updated_at
		 FROM sessions s
		 JOIN runs r ON r.session_id = s.id
		 LEFT JOIN companion_schedules cs ON cs.id = r.schedule_id
		 WHERE s.space_id=? AND s.parent_session_id=? AND s.kind=?
		 ORDER BY s.updated_at DESC, s.id DESC
		 LIMIT ?`,
		space, parentSessionID, run.SessionKindBackgroundEpisode, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []run.EpisodeView{}
	for rows.Next() {
		var item run.EpisodeView
		var started, finished sql.NullTime
		if err := rows.Scan(
			&item.SessionID, &item.ParentSessionID, &item.RunID, &item.Title,
			&item.Status, &item.Error, &item.DeliveryDisposition, &item.ScheduleID, &item.ScheduleName,
			&item.CreatedAt, &started, &finished, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		item.CreatedAt = item.CreatedAt.UTC()
		item.UpdatedAt = item.UpdatedAt.UTC()
		if started.Valid {
			t := started.Time.UTC()
			item.StartedAt = &t
		}
		if finished.Valid {
			t := finished.Time.UTC()
			item.FinishedAt = &t
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// EpisodeParentSession verifies that episodeRunID belongs to a background_episode
// child of parentSessionID within space.
func (r *Runtime) EpisodeBelongsToParent(ctx context.Context, space, parentSessionID, episodeRunID string) (bool, error) {
	if !storage.ValidShortID(parentSessionID) || !storage.ValidShortID(episodeRunID) {
		return false, identity.ErrInvalid
	}
	var found string
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT r.id FROM runs r
		 JOIN sessions s ON s.id = r.session_id
		 WHERE s.space_id=? AND s.parent_session_id=? AND s.kind=? AND r.id=?`,
		space, parentSessionID, run.SessionKindBackgroundEpisode, episodeRunID,
	).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// EpisodesDelivered reports whether all non-cancelled terminal episodeRunIDs
// have been committed as proactive_delivery records on parentSessionID (flushing
// any buffered pending deliveries when parent is idle).
func (r *Runtime) EpisodesDelivered(ctx context.Context, space, parentSessionID string, episodeRunIDs []string) (bool, error) {
	if len(episodeRunIDs) == 0 {
		return true, nil
	}
	if !storage.ValidShortID(space) || !storage.ValidShortID(parentSessionID) {
		return false, identity.ErrInvalid
	}
	var settled bool
	err := r.withSessionLock(ctx, parentSessionID, func(ctx context.Context) error {
		s, err := r.lock(ctx, space, parentSessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()

		if s.active == "" {
			if err := r.flushPendingDeliveriesLocked(ctx, s); err != nil {
				return err
			}
		}
		if r.DB != nil && r.DB.DB != nil {
			var pendingCount int
			if err := r.DB.DB.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM companion_pending_deliveries WHERE parent_session_id=? AND flushed_at IS NULL",
				parentSessionID,
			).Scan(&pendingCount); err != nil {
				return err
			}
			if pendingCount > 0 {
				settled = false
				return nil
			}
		}
		delivered := make(map[string]bool, len(episodeRunIDs))
		for _, ev := range s.events {
			if ev.Type != "proactive.delivery.recorded" {
				continue
			}
			d := fromJSON[journal.ProactiveDeliveryData](ev.Data)
			if d.SourceRunID != "" {
				delivered[d.SourceRunID] = true
			}
		}
		for _, id := range episodeRunIDs {
			if !delivered[id] {
				settled = false
				return nil
			}
		}
		settled = true
		return nil
	})
	return settled, err
}

// restoreProactiveDelivery projects a committed proactive_delivery record into
// the in-memory event log and inline content store (formatted as run.Reply so
// GET /messages renders clean assistant text seamlessly).
func (r *Runtime) restoreProactiveDelivery(s *conversation, d sessionlog.Delivery) {
	reply := run.Reply{
		MessageID: d.MessageID,
		Message: run.Message{
			Role:    "assistant",
			Content: d.Text,
		},
		FinishReason:    "stop",
		ResponseEventID: d.EventID,
	}
	ref := r.rememberFor(s, s.session.SpaceID, stable(d.EventID, "delivery"), "proactive.delivery", reply)
	ref.Role = "content"
	e := journal.New(s.session.ActorID, "proactive.delivery.recorded", "", journal.ProactiveDeliveryData{
		MessageID:       d.MessageID,
		ContentID:       ref.ObjectID,
		SourceSessionID: d.SourceSessionID,
		SourceRunID:     d.SourceRunID,
		Priority:        d.Priority,
		Capsule:         d.Capsule,
	}, ref)
	e.EventID, e.OccurredAt = d.EventID, d.DeliveredAt
	s.append(e)
	if d.DeliveredAt.After(s.session.UpdatedAt) {
		s.session.UpdatedAt = d.DeliveredAt
	}
}

func (r *Runtime) hasActiveRunInDB(ctx context.Context, sessionID string) (bool, error) {
	if r.DB == nil || r.DB.DB == nil {
		return false, nil
	}
	var one int
	err := r.DB.DB.QueryRowContext(ctx,
		"SELECT 1 FROM runs WHERE session_id=? AND status IN ('queued','running','waiting_input') LIMIT 1",
		sessionID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeliverToParent appends a proactive_delivery record to parentSessionID when
// parent has no active run in MariaDB (across all nodes), or buffers it in
// companion_pending_deliveries for run-boundary flush when parent is busy.
func (r *Runtime) DeliverToParent(ctx context.Context, space, parentSessionID string, d sessionlog.Delivery, idempotencyKey string) (bool, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(parentSessionID) {
		return false, storage.ErrInvalid
	}
	if d.EventID == "" {
		d.EventID = uuid.NewString()
	}
	if d.MessageID == "" {
		d.MessageID = uuid.NewString()
	}
	if d.DeliveredAt.IsZero() {
		d.DeliveredAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	if d.Priority == "" {
		d.Priority = "normal"
	}
	d.Header = sessionlog.Header{Type: sessionlog.ProactiveDelivery, Role: "assistant"}

	var flushed bool
	err := r.withSessionLock(ctx, parentSessionID, func(ctx context.Context) error {
		busy, err := r.hasActiveRunInDB(ctx, parentSessionID)
		if err != nil {
			return err
		}
		if busy {
			raw, err := json.Marshal(d)
			if err != nil {
				return err
			}
			_, err = r.DB.DB.ExecContext(ctx,
				`INSERT INTO companion_pending_deliveries
				 (id,parent_session_id,source_session_id,source_run_id,idempotency_key,payload_json,created_at)
				 VALUES(?,?,?,?,?,?,?)`,
				storage.NewShortID(), parentSessionID, d.SourceSessionID, d.SourceRunID,
				nullableIdemKey(idempotencyKey), string(raw), d.DeliveredAt,
			)
			if err != nil {
				var me *mysql.MySQLError
				if errors.As(err, &me) && me.Number == 1062 && idempotencyKey != "" {
					return nil
				}
				return err
			}
			flushed = false
			return nil
		}

		s, err := r.lock(ctx, space, parentSessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()

		if err := r.flushPendingDeliveriesLocked(ctx, s); err != nil {
			return err
		}
		for _, ev := range s.events {
			if ev.Type != "proactive.delivery.recorded" {
				continue
			}
			existing := fromJSON[journal.ProactiveDeliveryData](ev.Data)
			if existing.SourceRunID == d.SourceRunID && (ev.EventID == d.EventID || existing.MessageID == d.MessageID) {
				flushed = true
				return nil
			}
		}
		d.Header.Seq = int64(len(s.records)) + 1
		if err := r.commit(ctx, s, "", d); err != nil {
			return err
		}
		r.restoreProactiveDelivery(s, d)
		flushed = true
		return nil
	})
	return flushed, err
}

// flushPendingDeliveriesLocked drains companion_pending_deliveries for s into
// s's session.jsonl in strict (created_at, id) order. Callers MUST hold both
// the distributed session lock for s.session.ID and s.Lock, with no active run.
func (r *Runtime) flushPendingDeliveriesLocked(ctx context.Context, s *conversation) error {
	if r.DB == nil || r.DB.DB == nil || s == nil || !s.persisted || s.active != "" {
		return nil
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, payload_json FROM companion_pending_deliveries
		 WHERE parent_session_id=? AND flushed_at IS NULL
		 ORDER BY created_at ASC, id ASC`,
		s.session.ID,
	)
	if err != nil {
		return err
	}
	type pendingRow struct {
		id         string
		kind       string
		delivery   sessionlog.Delivery
		memorySync sessionlog.MemorySync
	}
	var pending []pendingRow
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var hdr sessionlog.Header
		if err := json.Unmarshal([]byte(raw), &hdr); err != nil {
			rows.Close()
			return err
		}
		if hdr.Type == sessionlog.CoreMemorySync {
			var ms sessionlog.MemorySync
			if err := json.Unmarshal([]byte(raw), &ms); err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, pendingRow{id: id, kind: sessionlog.CoreMemorySync, memorySync: ms})
			continue
		}
		var d sessionlog.Delivery
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, pendingRow{id: id, kind: sessionlog.ProactiveDelivery, delivery: d})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(pending) == 0 {
		return nil
	}

	existingEvents := make(map[string]bool)
	for _, ev := range s.events {
		if ev.Type == "proactive.delivery.recorded" || ev.Type == "core.memory.sync.recorded" {
			existingEvents[ev.EventID] = true
		}
	}

	var batch []any
	type restoreItem struct {
		kind       string
		delivery   sessionlog.Delivery
		memorySync sessionlog.MemorySync
	}
	var toRestore []restoreItem
	nextSeq := int64(len(s.records)) + 1
	for _, item := range pending {
		if item.kind == sessionlog.CoreMemorySync {
			ms := item.memorySync
			if existingEvents[ms.EventID] {
				continue
			}
			ms.Header = sessionlog.Header{Seq: nextSeq, Type: sessionlog.CoreMemorySync, Role: "system"}
			nextSeq++
			batch = append(batch, ms)
			toRestore = append(toRestore, restoreItem{kind: sessionlog.CoreMemorySync, memorySync: ms})
			existingEvents[ms.EventID] = true
			continue
		}
		d := item.delivery
		if existingEvents[d.EventID] {
			continue
		}
		d.Header = sessionlog.Header{Seq: nextSeq, Type: sessionlog.ProactiveDelivery, Role: "assistant"}
		nextSeq++
		batch = append(batch, d)
		toRestore = append(toRestore, restoreItem{kind: sessionlog.ProactiveDelivery, delivery: d})
		existingEvents[d.EventID] = true
	}
	if len(batch) > 0 {
		if err := r.commit(ctx, s, "", batch...); err != nil {
			return err
		}
		for _, item := range toRestore {
			if item.kind == sessionlog.CoreMemorySync {
				r.restoreCoreMemorySync(s, item.memorySync)
			} else {
				r.restoreProactiveDelivery(s, item.delivery)
			}
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, item := range pending {
		if _, err := r.DB.DB.ExecContext(ctx,
			"UPDATE companion_pending_deliveries SET flushed_at=? WHERE id=? AND flushed_at IS NULL",
			now, item.id,
		); err != nil {
			return err
		}
	}
	return nil
}

// AutoDeliverEpisode runs deterministic Stage 1 completion delivery for a
// background_episode run. Explicit deliver_update calls take precedence;
// scheduled episodes (schedule_id != "") default to silent when deliver_update
// was not invoked; manual cancellation is always silent.
func (r *Runtime) AutoDeliverEpisode(ctx context.Context, snap run.Snapshot, status, errCode string) error {
	if snap.SessionKind != run.SessionKindBackgroundEpisode || snap.ParentSessionID == "" {
		return nil
	}
	if status == "cancelled" {
		return nil
	}
	disp, schedID, metaErr := r.runCompanionMeta(ctx, snap.ID)
	if metaErr == nil {
		if disp != "" {
			// Episode already explicitly decided its delivery via deliver_update.
			return nil
		}
		if schedID != "" || snap.ScheduleID != "" || snap.Autonomous || r.isAutonomousWatcherOrWebhookRun(ctx, snap.ID) {
			// Scheduled / watcher / webhook episodes stay silent by default if they never called deliver_update.
			_ = r.setRunDeliveryDisposition(ctx, snap.ID, run.DeliveryDispositionSilent, false)
			return nil
		}
	} else if snap.ScheduleID != "" || snap.Autonomous || r.isAutonomousWatcherOrWebhookRun(ctx, snap.ID) {
		return nil
	}

	s, err := r.lock(ctx, snap.SpaceID, snap.SessionID)
	if err != nil {
		return err
	}
	title := strings.TrimSpace(s.session.Title)
	var finalText string
	var artifactURIs []string
	for _, e := range s.events {
		if e.RunID != snap.ID {
			continue
		}
		if e.Type == "artifact.published" {
			a := fromJSON[run.Artifact](e.Data)
			if a.Path != "" {
				artifactURIs = append(artifactURIs, a.Path)
			} else if a.Name != "" {
				artifactURIs = append(artifactURIs, a.Name)
			}
		}
	}
	if state := s.runs[snap.ID]; state != nil && state.view.FinalResponseEventID != "" {
		for i := len(s.events) - 1; i >= 0; i-- {
			e := s.events[i]
			if e.EventID == state.view.FinalResponseEventID && e.Type == "model.response.completed" {
				d := fromJSON[journal.ResponseData](e.Data)
				if raw, ok := r.ReadInlineRaw(snap.SpaceID, d.ContentID); ok {
					finalText = strings.TrimSpace(fromJSON[run.Reply](raw).Message.Content)
				}
				break
			}
		}
	}
	// Fallback to last model response text if FinalResponseEventID was empty.
	if finalText == "" && status == "succeeded" {
		for i := len(s.events) - 1; i >= 0; i-- {
			e := s.events[i]
			if e.RunID == snap.ID && e.Type == "model.response.completed" {
				d := fromJSON[journal.ResponseData](e.Data)
				if raw, ok := r.ReadInlineRaw(snap.SpaceID, d.ContentID); ok {
					if content := strings.TrimSpace(fromJSON[run.Reply](raw).Message.Content); content != "" {
						finalText = content
						break
					}
				}
			}
		}
	}
	s.Unlock()

	if title == "" {
		title = "后台任务 " + snap.ID
	}

	var deliveryText string
	var keyFacts []string
	if status == "succeeded" {
		if finalText == "" {
			finalText = fmt.Sprintf("后台任务「%s」已完成，但未产生文本回复。", title)
		}
		deliveryText = truncateUTF8Bytes(finalText, maxProactiveDeliveryTextBytes, "\n\n...(内容较长已截断，请查看后台执行记录获取完整输出)")
		keyFacts = append(keyFacts, truncateUTF8Bytes(strings.ReplaceAll(finalText, "\n", " "), maxCapsuleFactBytes, "..."))
	} else {
		reason := errCode
		if reason == "" {
			reason = status
		}
		deliveryText = fmt.Sprintf("后台任务「%s」未能完成（状态：`%s`，错误：`%s`，Run ID：`%s`）。你可以查看后台执行记录排查详情或让我重新运行。", title, status, reason, snap.ID)
		keyFacts = append(keyFacts, fmt.Sprintf("status=%s error=%s", status, reason))
	}

	if len(artifactURIs) > 6 {
		artifactURIs = artifactURIs[:6]
	}

	delivery := sessionlog.Delivery{
		EventID:         stable(snap.ID, "auto_delivery.event"),
		MessageID:       stable(snap.ID, "auto_delivery.message"),
		DeliveredAt:     time.Now().UTC().Truncate(time.Microsecond),
		SourceSessionID: snap.SessionID,
		SourceRunID:     snap.ID,
		Priority:        "normal",
		Text:            deliveryText,
		Capsule: run.HandoffCapsule{
			TriggerKind:   "delegated_task",
			TaskSummary:   truncateUTF8Bytes(title, maxCapsuleTaskSummaryBytes, "..."),
			KeyFacts:      keyFacts,
			ReferenceURIs: artifactURIs,
		},
	}

	deliverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, err = r.DeliverToParent(deliverCtx, snap.SpaceID, snap.ParentSessionID, delivery, "episode:"+snap.ID)
	if err == nil {
		_ = r.setRunDeliveryDisposition(deliverCtx, snap.ID, run.DeliveryDispositionDelivered, false)
	}
	return err
}

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if len(s) <= maxBytes {
		return s
	}
	keep := maxBytes - len(suffix)
	if keep < 0 {
		keep = 0
	}
	out := s[:keep]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out + suffix
}
