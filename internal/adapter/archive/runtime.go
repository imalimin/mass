package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/transport/agui"
)

type Runtime struct {
	DB                 *mariadb.Store
	Lease              *mariadb.RuntimeLease
	Cipher             identity.Cipher
	Objects            *Objects
	Log                *sessionlog.Store
	Knowledge          *resource.KnowledgeStore
	DiagnosticLog      *diagnostic.Store
	Recorder           *trace.Recorder
	Live               *agui.Live
	CatalogObject      ObjectLookup
	LatestBuiltinSkill func(skillID string) (run.Skill, bool)
	SessionIdleTTL     time.Duration
	sessions           sync.Map
	inline             sync.Map
	tools              sync.Map
	prefetchedModels   sync.Map
	memoryDirty        sync.Map // rootSessionID -> latest sha256 written locally
	create             sync.Mutex
	progressMu         sync.Mutex
	progress           map[string]*progressTask
}

const DefaultSessionIdleTTL = 2 * time.Minute

type conversation struct {
	sync.Mutex
	lastAccess time.Time
	logPending bool
	evicted    bool
	conversationState
}

type builtinSkillState struct {
	Version string
	SHA256  string
}

type conversationState struct {
	loaded                 bool
	persisted              bool
	syncedSeq              int64
	cacheReady             bool
	cacheConflict          bool
	records                []json.RawMessage
	session                run.Session
	definition             run.Definition
	effectiveBuiltinSkills map[string]builtinSkillState
	runs                   map[string]*runState
	events                 []journal.Event
	attachments            map[string]run.Attachment
	blobs                  map[string]Ref
	spilledOutputs         []run.SpilledOutput
	snapshots              map[string]storage.Snapshot
	draftPackages          map[string]Ref
	publishPlans           map[string]run.CreativityPublishPlan
	publications           []run.CreativityPublication
	lastDebugPlan          run.CreativityPublishPlan
	inlineKeys             map[string]struct{}
	toolKeys               map[string]struct{}
	maintenance            bool
	active                 string
}

type runState struct {
	uploadFailure        bool
	summaryFailure       bool
	view                 run.View
	key                  string
	digest               string
	finished             bool
	claimedAt            time.Time
	plan                 *run.CleanupPlan
	final                *sessionlog.Finished
	pendingSnapshotEvent *journal.Proposed
	answered             map[string]string
	subagentUsage        []run.Usage
}

func (s *runState) needsPublish() bool {
	return s != nil && s.final != nil && (!s.finished || s.uploadFailure || s.summaryFailure)
}

type inline struct {
	object storage.Object
	raw    []byte
}

func (r *Runtime) access(ctx context.Context, actor, space string) error {
	return r.DB.CheckAccess(ctx, actor, space, false)
}

func (r *Runtime) StoreInline(_ context.Context, o storage.Object, raw []byte) error {
	r.inline.Store(o.SpaceID+"/"+o.ID, inline{object: o, raw: raw})
	return nil
}

// ReadInlineRaw returns the raw bytes of an already-loaded inline object
// without re-checking space membership. Callers must authorize access to the
// space/session once before reading a batch of objects.
func (r *Runtime) ReadInlineRaw(space, id string) ([]byte, bool) {
	raw, err := r.inlineBytes(space, id)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// LocalResponseText reads a model reply's text directly from already-loaded
// inline memory without issuing an extra DB access check. Intended for
// agui.Projector.CatchUp, which already authorizes via LoadStream/ReadEvents.
func (r *Runtime) LocalResponseText(ctx context.Context, actor, space, id string) (string, error) {
	return r.localResponseText(ctx, actor, space, id)
}

func (r *Runtime) OpenInline(ctx context.Context, actor, space, id string) (storage.Object, io.ReadCloser, error) {
	if value, ok := r.inline.Load(space + "/" + id); ok {
		if err := r.access(ctx, actor, space); err != nil {
			return storage.Object{}, nil, err
		}
		item := value.(inline)
		return item.object, io.NopCloser(bytes.NewReader(item.raw)), nil
	}
	return storage.Object{}, nil, storage.ErrBlobNotFound
}

func (r *Runtime) OpenInlineInSession(ctx context.Context, actor, space, sessionID, id string) (storage.Object, io.ReadCloser, error) {
	if o, reader, err := r.OpenInline(ctx, actor, space, id); !errors.Is(err, storage.ErrBlobNotFound) {
		return o, reader, err
	}
	if sessionID == "" {
		return storage.Object{}, nil, storage.ErrBlobNotFound
	}
	s, err := r.memberSession(ctx, actor, space, sessionID)
	if err != nil {
		return storage.Object{}, nil, err
	}
	s.Unlock()
	if value, ok := r.inline.Load(space + "/" + id); ok {
		item := value.(inline)
		return item.object, io.NopCloser(bytes.NewReader(item.raw)), nil
	}
	return storage.Object{}, nil, storage.ErrBlobNotFound
}

func (r *Runtime) remember(space, id, kind string, content any) storage.Ref {
	raw, ok := content.([]byte)
	if !ok {
		raw, _ = json.Marshal(content)
	}
	hash := sha256.Sum256(raw)
	o := storage.Object{SpaceID: space, ID: id, Kind: kind, State: "ready", Size: int64(len(raw)), SHA256: hex.EncodeToString(hash[:])}
	r.inline.Store(space+"/"+id, inline{object: o, raw: raw})
	return storage.Ref{ObjectID: id, SHA256: o.SHA256}
}

func stable(id, tag string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(id+":"+tag)).String()
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, storage.ErrBlobNotFound) {
		return identity.ErrNotFound
	}
	return err
}

func newConversation() *conversation {
	return &conversation{conversationState: conversationState{
		runs: make(map[string]*runState), attachments: make(map[string]run.Attachment),
		blobs: make(map[string]Ref), snapshots: make(map[string]storage.Snapshot),
	}}
}

func (s *conversation) trackInline(key string) {
	if s == nil || key == "" {
		return
	}
	if s.inlineKeys == nil {
		s.inlineKeys = make(map[string]struct{})
	}
	s.inlineKeys[key] = struct{}{}
}

func (s *conversation) trackTool(key string) {
	if s == nil || key == "" {
		return
	}
	if s.toolKeys == nil {
		s.toolKeys = make(map[string]struct{})
	}
	s.toolKeys[key] = struct{}{}
}

func (r *Runtime) rememberFor(s *conversation, space, id, kind string, content any) storage.Ref {
	ref := r.remember(space, id, kind, content)
	if s != nil {
		s.trackInline(space + "/" + id)
	}
	return ref
}

func (r *Runtime) storeTool(s *conversation, key string, tool trace.Tool) {
	r.tools.Store(key, tool)
	if s != nil {
		s.trackTool(key)
	}
}

func (r *Runtime) deleteOwnedLocked(s *conversation) {
	for k := range s.inlineKeys {
		r.inline.Delete(k)
	}
	for k := range s.toolKeys {
		r.tools.Delete(k)
	}
}

func (r *Runtime) sessionIdleTTL() time.Duration {
	if r.SessionIdleTTL > 0 {
		return r.SessionIdleTTL
	}
	return DefaultSessionIdleTTL
}

// SweepIdleSessions evicts persisted idle sessions along with all owned inline
// payloads, tool results, and the session map shell itself.
func (r *Runtime) SweepIdleSessions(now time.Time) {
	idleBefore := now.Add(-r.sessionIdleTTL())
	r.sessions.Range(func(key, value any) bool {
		s := value.(*conversation)
		if !s.TryLock() {
			return true
		}
		defer s.Unlock()
		if s.evicted {
			r.sessions.CompareAndDelete(key, value)
			return true
		}
		if !s.loaded || !s.persisted || !s.cacheReady || s.logPending || s.active != "" ||
			s.maintenance || s.lastAccess.After(idleBefore) {
			return true
		}
		for _, state := range s.runs {
			if state.needsPublish() {
				return true
			}
		}
		r.deleteOwnedLocked(s)
		s.conversationState = conversationState{}
		s.evicted = true
		r.sessions.CompareAndDelete(key, value)
		return true
	})
}

func (r *Runtime) withSessionLock(ctx context.Context, sessionID string, fn func(context.Context) error) error {
	if r.Lease == nil {
		return fn(ctx)
	}
	return r.Lease.WithSessionLock(ctx, sessionID, fn)
}

// loadConversation publishes a new in-memory version only after a full replay.
func (r *Runtime) loadConversation(ctx context.Context, s *conversation, space, id string, remoteSeq int64) error {
	log, err := r.Log.ReadLatest(ctx, space, id, remoteSeq)
	if err != nil {
		return notFound(err)
	}
	next := newConversation()
	replay := &Runtime{Log: r.Log}
	if err := replay.rehydrate(next, log.Records); err != nil {
		return err
	}
	if next.session.SpaceID != space || next.session.ID != id {
		return storage.ErrIntegrity
	}
	next.cacheReady = log.VerifiedLocal
	if log.Downloaded {
		err := r.Log.CacheDownload(ctx, space, id, log.Records)
		next.cacheReady = err == nil
		next.cacheConflict = errors.Is(err, storage.ErrConflict)
		if err != nil {
			r.persistFailed(next, "", "local_cache", int64(len(log.Records)), err)
		}
	}
	replay.inline.Range(func(key, value any) bool {
		r.inline.Store(key, value)
		if k, ok := key.(string); ok {
			next.trackInline(k)
		}
		return true
	})
	replay.tools.Range(func(key, value any) bool {
		r.tools.Store(key, value)
		if k, ok := key.(string); ok {
			next.trackTool(k)
		}
		return true
	})
	// Release any inline/tool keys owned by the previous state that are no longer
	// referenced after reload.
	for k := range s.inlineKeys {
		if _, keep := next.inlineKeys[k]; !keep {
			r.inline.Delete(k)
		}
	}
	for k := range s.toolKeys {
		if _, keep := next.toolKeys[k]; !keep {
			r.tools.Delete(k)
		}
	}
	next.records, next.loaded, next.persisted, next.syncedSeq = log.Records, true, true, remoteSeq
	s.conversationState = next.conversationState
	return nil
}

type sessionMeta struct {
	hide      bool
	remoteSeq int64
	title     sql.NullString
	updatedAt sql.NullTime
}

// lock returns a conversation reconstructed from its log, with the write lock held.
func (r *Runtime) lock(ctx context.Context, space, id string) (*conversation, error) {
	return r.lockWithMeta(ctx, space, id, false, sessionMeta{})
}

func (r *Runtime) lockWithMeta(ctx context.Context, space, id string, hasMeta bool, meta sessionMeta) (*conversation, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(id) {
		return nil, storage.ErrInvalid
	}
	hasDB := r.DB != nil && r.DB.DB != nil
	if hasDB && !hasMeta {
		err := r.DB.DB.QueryRowContext(ctx, "SELECT log_seq,title,updated_at FROM sessions WHERE space_id=? AND id=?", space, id).Scan(&meta.remoteSeq, &meta.title, &meta.updatedAt)
		if err != nil {
			return nil, notFound(err)
		}
	}
	remoteSeq, storedTitle, storedUpdatedAt := meta.remoteSeq, meta.title, meta.updatedAt
	key := space + "/" + id
	var s *conversation
	for {
		value, _ := r.sessions.LoadOrStore(key, &conversation{})
		s = value.(*conversation)
		s.Lock()
		if s.evicted {
			s.Unlock()
			r.sessions.CompareAndDelete(key, value)
			continue
		}
		break
	}
	s.lastAccess = time.Now()
	if !s.loaded || (hasDB && remoteSeq > s.syncedSeq) {
		if err := r.loadConversation(ctx, s, space, id, remoteSeq); err != nil {
			s.Unlock()
			return nil, err
		}
		if storedTitle.Valid {
			s.session.Title = storedTitle.String
		}
		if storedUpdatedAt.Valid && storedUpdatedAt.Time.After(s.session.UpdatedAt) {
			s.session.UpdatedAt = storedUpdatedAt.Time.UTC()
		}
		if err := r.maybeReconcileAccepted(ctx, space, id, s); err != nil {
			s.loaded = false
			s.Unlock()
			return nil, err
		}
	} else if hasDB {
		if storedTitle.Valid {
			s.session.Title = storedTitle.String
		}
		if storedUpdatedAt.Valid && storedUpdatedAt.Time.After(s.session.UpdatedAt) {
			s.session.UpdatedAt = storedUpdatedAt.Time.UTC()
		}
	}
	return s, nil
}

// An accepted record can survive a process exit just before its SQL summary
// was inserted. Index it as interrupted so reopening the session never replays it.
func (r *Runtime) maybeReconcileAccepted(ctx context.Context, space, id string, s *conversation) error {
	if s.active == "" || r.DB == nil || r.DB.DB == nil {
		return nil
	}
	state := s.runs[s.active]
	if state == nil || time.Since(state.view.CreatedAt) < 10*time.Second {
		return nil
	}
	var existing string
	err := r.DB.DB.QueryRowContext(ctx, "SELECT id FROM runs WHERE id=?", s.active).Scan(&existing)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Release s before acquiring the distributed session lock to preserve strict
	// lock order (distributed session lock -> s.Lock).
	s.Unlock()
	reconcileErr := r.withSessionLock(ctx, id, func(ctx context.Context) error {
		s.Lock()
		defer s.Unlock()
		if !s.loaded || s.active == "" {
			return nil
		}
		cur := s.runs[s.active]
		if cur == nil {
			return nil
		}
		var runID string
		if e := r.DB.DB.QueryRowContext(ctx, "SELECT id FROM runs WHERE id=?", s.active).Scan(&runID); !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if e := r.insertRun(ctx, s.session.ID, cur.view.ID, cur.view.Lane); e != nil {
			var me *mysql.MySQLError
			if errors.As(e, &me) && me.Number == 1062 {
				return nil
			}
			return e
		}
		p := journal.New(cur.view.ActorID, "run.finished", cur.view.ID, journal.FinishData{Status: "failed", Error: "interrupted"})
		diagnostic.Record(diagnostic.WithRun(ctx, r.DiagnosticLog, cur.view.Snapshot), "warn", "run.interrupted", "reason=recovery state=queued")
		return r.finish(ctx, s, cur, p)
	})
	s.Lock()
	if reconcileErr != nil {
		return reconcileErr
	}
	// Refresh title/seq/updated_at if another node advanced the session while unlocked.
	var remoteSeq int64
	var storedTitle sql.NullString
	var storedUpdatedAt sql.NullTime
	if err := r.DB.DB.QueryRowContext(ctx, "SELECT log_seq,title,updated_at FROM sessions WHERE space_id=? AND id=?", space, id).Scan(&remoteSeq, &storedTitle, &storedUpdatedAt); err == nil {
		if remoteSeq > s.syncedSeq {
			if err := r.loadConversation(ctx, s, space, id, remoteSeq); err != nil {
				return err
			}
		}
		if storedTitle.Valid {
			s.session.Title = storedTitle.String
		}
		if storedUpdatedAt.Valid && storedUpdatedAt.Time.After(s.session.UpdatedAt) {
			s.session.UpdatedAt = storedUpdatedAt.Time.UTC()
		}
	}
	return nil
}

func (r *Runtime) advanceLogSeq(ctx context.Context, s *conversation) error {
	if !s.persisted || r.DB == nil || r.DB.DB == nil {
		return nil
	}
	nextSeq := max(s.syncedSeq+1, int64(len(s.records)))
	now := time.Now().UTC().Truncate(time.Microsecond)
	res, err := r.DB.DB.ExecContext(ctx,
		"UPDATE sessions SET log_seq=?,updated_at=GREATEST(updated_at,?) WHERE space_id=? AND id=? AND log_seq<=?",
		nextSeq, now, s.session.SpaceID, s.session.ID, s.syncedSeq,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.ErrConflict
	}
	if now.After(s.session.UpdatedAt) {
		s.session.UpdatedAt = now
	}
	s.syncedSeq = nextSeq
	return nil
}

func (r *Runtime) commit(ctx context.Context, s *conversation, runID string, records ...any) error {
	space, session := s.session.SpaceID, s.session.ID
	if s.cacheConflict {
		return storage.ErrConflict
	}
	if err := r.Log.Save(ctx, space, session, s.records, records...); err != nil {
		r.persistFailed(s, runID, "local_save", int64(len(s.records)+len(records)), err)
		return err
	}
	s.logPending = true
	for _, value := range records {
		raw, _ := json.Marshal(value)
		s.records = append(s.records, raw)
	}
	var err error
	if !s.persisted {
		err = r.Log.UploadNew(ctx, space, session)
	} else {
		err = r.Log.Upload(ctx, space, session)
	}
	if err != nil {
		r.persistFailed(s, runID, "upload", int64(len(s.records)), err)
		return err
	}
	if err := r.advanceLogSeq(ctx, s); err != nil {
		r.persistFailed(s, runID, "log_seq", int64(len(s.records)), err)
		return err
	}
	s.logPending, s.cacheReady = false, true
	return nil
}

func (r *Runtime) persistFailed(s *conversation, runID, stage string, seq int64, err error) {
	if r.DiagnosticLog != nil {
		msg := fmt.Sprintf("stage=%s through_seq=%d", stage, seq)
		if cause := diagnostic.Cause(err); cause != "unknown" {
			msg += " cause=" + cause
		}
		r.DiagnosticLog.Write(s.session.SpaceID, s.session.ID, runID, "warn", "session.persist_failed", msg)
	}
}

func (s *conversation) append(p journal.Proposed) journal.Event {
	if p.Refs == nil {
		p.Refs = []storage.Ref{}
	}
	e := journal.Event{Proposed: p, SpaceID: s.session.SpaceID, SessionID: s.session.ID,
		Sequence: int64(len(s.events)) + 1, RecordedAt: p.OccurredAt}
	s.events = append(s.events, e)
	s.session.LastSequence = e.Sequence
	return e
}

func (r *Runtime) rehydrate(s *conversation, records []json.RawMessage) error {
	var summaries sessionlog.SummaryReplay
	for _, raw := range records {
		var h sessionlog.Header
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		switch h.Type {
		case sessionlog.SessionCreated:
			var d sessionlog.Created
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreCreated(s, d)
		case sessionlog.RunAccepted:
			var d sessionlog.Accepted
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreAccepted(s, d)
		case sessionlog.ModelStep:
			var d rehydrateStep
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreRehydratedStep(s, d, summaries)
		case sessionlog.ContextSummary:
			var d sessionlog.Summary
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			if err := r.restoreSummary(s, &summaries, d); err != nil {
				return err
			}
		case sessionlog.SubagentRun:
			var d sessionlog.Subagent
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreSubagentRun(s, d)
		case sessionlog.RunWaiting:
			var d sessionlog.Waiting
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			if err := r.restoreWaiting(s, d); err != nil {
				return err
			}
		case sessionlog.InteractionAnswered:
			var d sessionlog.Answered
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			if err := r.restoreAnswered(s, d); err != nil {
				return err
			}
		case sessionlog.RunFinished:
			var d sessionlog.Finished
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			if err := r.restoreFinished(s, records, d); err != nil {
				return err
			}
		case sessionlog.WorkspaceSnapshotAttached:
			var d sessionlog.SnapshotAttached
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			if err := r.restoreSnapshotAttached(s, d); err != nil {
				return err
			}
		case sessionlog.AttachmentAdded:
			var d sessionlog.Attachment
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			ref, err := r.attachmentRef(s, d.Value)
			if err != nil {
				return err
			}
			s.attachments[d.Value.ID] = d.Value
			s.blobs[ref.ID] = ref
		case sessionlog.WorkspaceRestored:
			var d sessionlog.Restored
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			s.session.WorkspaceError = ""
			e := journal.New(s.session.ActorID, "workspace.restored", d.RunID, journal.RestoreData{SnapshotID: d.SnapshotID, Reason: d.Reason})
			e.EventID, e.OccurredAt = d.EventID, d.OccurredAt
			s.append(e)
		case sessionlog.SystemReminder:
			var d sessionlog.Reminder
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreSystemReminder(s, d)
		case sessionlog.PublishPlanned:
			var entry sessionlog.Planned
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			s.rememberPublishPlan(entry.Plan)
		case sessionlog.PublishCompleted:
			var entry sessionlog.Published
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			s.publications = append(s.publications, entry.Publication)
		case sessionlog.ProactiveDelivery:
			var d sessionlog.Delivery
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreProactiveDelivery(s, d)
		case sessionlog.CoreMemorySync:
			var d sessionlog.MemorySync
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreCoreMemorySync(s, d)
		case sessionlog.DefinitionUpdated:
			var d sessionlog.DefinitionUpdate
			if err := json.Unmarshal(raw, &d); err != nil {
				return err
			}
			r.restoreDefinitionUpdated(s, d)
		}
	}
	return nil
}

func fromJSON[T any](raw []byte) T {
	var v T
	_ = json.Unmarshal(raw, &v)
	return v
}

func ptr[T any](value T) *T { return &value }
func orNil(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (r *Runtime) restoreCreated(s *conversation, d sessionlog.Created) {
	if len(d.DraftSkillPackages) > 0 {
		s.draftPackages = make(map[string]Ref, len(d.DraftSkillPackages))
		for _, asset := range d.DraftSkillPackages {
			s.draftPackages[asset.ID] = Ref{Object: asset.Object, Key: asset.Key}
		}
	}
	s.definition = d.Definition.Runtime(d.AgentID, d.VersionID)
	s.effectiveBuiltinSkills = make(map[string]builtinSkillState)
	for _, sk := range s.definition.Skills {
		if sk.ObjectID == "" && sk.ID != "" {
			s.effectiveBuiltinSkills[sk.ID] = builtinSkillState{Version: sk.Version, SHA256: sk.SHA256}
		}
	}
	ref := r.rememberFor(s, d.SpaceID, stable(d.SessionID, "definition"), "session.definition", s.definition)
	ref.Role = "definition"
	kind := run.NormalizeSessionKind(d.Kind)
	s.session = run.Session{ID: d.SessionID, SpaceID: d.SpaceID, ActorID: d.ActorID, Title: d.Title, Creativity: d.Creativity, DraftRevision: d.DraftRevision,
		AgentSourceSpaceID: d.AgentSourceSpaceID, AgentName: d.AgentName,
		Kind: kind, ParentSessionID: d.ParentSessionID,
		DefinitionID: d.AgentID, VersionID: d.VersionID, VersionLabel: d.VersionLabel, VersionDebug: d.Definition.Debug, DefinitionRef: ref,
		Interactive: d.Interactive, InteractionTimeoutSeconds: d.InteractionTimeoutSeconds, CreatedAt: d.CreatedAt, UpdatedAt: d.CreatedAt}
	e := journal.New(d.ActorID, "session.created", "", journal.SessionData{DefinitionRef: &ref, Creativity: d.Creativity,
		DraftRevision: d.DraftRevision, Interactive: d.Interactive, InteractionTimeoutSeconds: d.InteractionTimeoutSeconds,
		AgentSourceSpaceID: d.AgentSourceSpaceID, AgentName: d.AgentName,
		Kind: kind, ParentSessionID: d.ParentSessionID,
		DefinitionID: d.AgentID, VersionID: d.VersionID, VersionLabel: d.VersionLabel, Title: d.Title}, ref)
	e.EventID, e.OccurredAt = d.EventID, d.CreatedAt
	s.append(e)
}

func (r *Runtime) restoreDefinitionUpdated(s *conversation, d sessionlog.DefinitionUpdate) {
	s.definition = d.Definition.Runtime(d.AgentID, d.VersionID)
	if s.effectiveBuiltinSkills == nil {
		s.effectiveBuiltinSkills = make(map[string]builtinSkillState)
	}
	for _, sk := range s.definition.Skills {
		if sk.ObjectID == "" && sk.ID != "" {
			s.effectiveBuiltinSkills[sk.ID] = builtinSkillState{Version: sk.Version, SHA256: sk.SHA256}
		}
	}
	ref := r.rememberFor(s, s.session.SpaceID, stable(d.EventID, "definition"), "session.definition", s.definition)
	ref.Role = "definition"
	s.session.DefinitionID = d.AgentID
	s.session.VersionID = d.VersionID
	s.session.VersionLabel = d.VersionLabel
	s.session.VersionDebug = d.Definition.Debug
	s.session.DefinitionRef = ref
	if d.AgentName != "" {
		s.session.AgentName = d.AgentName
	}
}

func detectSpaceSkillUpgrades(prevSkills, nextSkills []run.Skill) []run.BuiltinSkillUpgrade {
	if len(prevSkills) == 0 || len(nextSkills) == 0 {
		return nil
	}
	prevByID := make(map[string]run.Skill, len(prevSkills))
	for _, sk := range prevSkills {
		if sk.ObjectID != "" && sk.ID != "" {
			prevByID[sk.ID] = sk
		}
	}
	if len(prevByID) == 0 {
		return nil
	}
	names := run.SkillMountNames(nextSkills)
	var upgrades []run.BuiltinSkillUpgrade
	for i, sk := range nextSkills {
		if sk.ObjectID == "" || sk.ID == "" || sk.SHA256 == "" {
			continue
		}
		old, existed := prevByID[sk.ID]
		if !existed || old.SHA256 == sk.SHA256 {
			continue
		}
		upgrades = append(upgrades, run.BuiltinSkillUpgrade{
			ID:          sk.ID,
			Name:        names[i],
			FromVersion: old.Version,
			Version:     sk.Version,
			SHA256:      sk.SHA256,
			Resources:   slices.Clone(sk.Resources),
		})
	}
	return upgrades
}

func formatSpaceSkillUpgradeReminder(upgrades []run.BuiltinSkillUpgrade) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	for i, u := range upgrades {
		if i > 0 {
			b.WriteByte('\n')
		}
		if u.FromVersion != "" && u.Version != "" && u.FromVersion != u.Version {
			fmt.Fprintf(&b, "Skill %q has been upgraded from %s to %s.\n", u.Name, u.FromVersion, u.Version)
		} else if u.Version != "" {
			fmt.Fprintf(&b, "Skill %q has been updated (version %s).\n", u.Name, u.Version)
		} else {
			fmt.Fprintf(&b, "Skill %q has been updated.\n", u.Name)
		}
		fmt.Fprintf(&b, "If this task uses %q, re-read \"$%s/%s/SKILL.md\" with read_file before using it.\n", u.Name, run.SkillsDirEnv, u.Name)
	}
	b.WriteString("</system-reminder>")
	return b.String()
}

func (r *Runtime) restoreSystemReminder(s *conversation, d sessionlog.Reminder) {
	if d.Kind == "builtin_skill_upgraded" && len(d.Skills) > 0 {
		if s.effectiveBuiltinSkills == nil {
			s.effectiveBuiltinSkills = make(map[string]builtinSkillState)
		}
		for _, sk := range d.Skills {
			if sk.ID != "" && sk.SHA256 != "" {
				s.effectiveBuiltinSkills[sk.ID] = builtinSkillState{Version: sk.Version, SHA256: sk.SHA256}
			}
		}
	}
	e := journal.New(s.session.ActorID, "system.reminder.recorded", d.RunID, journal.SystemReminderData{
		Kind:    d.Kind,
		Content: d.Content,
		Skills:  d.Skills,
	})
	e.EventID, e.OccurredAt = d.EventID, d.OccurredAt
	s.append(e)
}

func (r *Runtime) detectBuiltinSkillUpgrades(s *conversation) []run.BuiltinSkillUpgrade {
	if r == nil || r.LatestBuiltinSkill == nil || len(s.definition.Skills) == 0 {
		return nil
	}
	names := run.SkillMountNames(s.definition.Skills)
	var upgrades []run.BuiltinSkillUpgrade
	for i, sk := range s.definition.Skills {
		if sk.ObjectID != "" || sk.ID == "" {
			continue
		}
		latest, ok := r.LatestBuiltinSkill(sk.ID)
		if !ok || latest.SHA256 == "" {
			continue
		}
		eff, hasEff := s.effectiveBuiltinSkills[sk.ID]
		if !hasEff {
			eff = builtinSkillState{Version: sk.Version, SHA256: sk.SHA256}
		}
		if latest.SHA256 == eff.SHA256 {
			continue
		}
		upgrades = append(upgrades, run.BuiltinSkillUpgrade{
			ID:          sk.ID,
			Name:        names[i],
			FromVersion: eff.Version,
			Version:     latest.Version,
			SHA256:      latest.SHA256,
			Resources:   slices.Clone(latest.Resources),
		})
	}
	return upgrades
}

func formatBuiltinSkillUpgradeReminder(upgrades []run.BuiltinSkillUpgrade) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	for i, u := range upgrades {
		if i > 0 {
			b.WriteByte('\n')
		}
		if u.FromVersion != "" && u.Version != "" && u.FromVersion != u.Version {
			fmt.Fprintf(&b, "Built-in skill %q has been upgraded from %s to %s.\n", u.Name, u.FromVersion, u.Version)
		} else if u.Version != "" {
			fmt.Fprintf(&b, "Built-in skill %q has been updated (version %s).\n", u.Name, u.Version)
		} else {
			fmt.Fprintf(&b, "Built-in skill %q has been updated.\n", u.Name)
		}
		fmt.Fprintf(&b, "If this task uses %q, re-read \"$%s/%s/SKILL.md\" with read_file before using it.\n", u.Name, run.SkillsDirEnv, u.Name)
	}
	b.WriteString("</system-reminder>")
	return b.String()
}

func (r *Runtime) restoreAccepted(s *conversation, d sessionlog.Accepted) {
	ref := r.rememberFor(s, s.session.SpaceID, stable(d.RunID, "user"), "user.message", []byte(d.Message.Text))
	ref.Role = "content"
	e := journal.New(d.ActorID, "user.message.accepted", "", journal.UserMessageData{
		ID: d.MessageID, ContentID: ref.ObjectID, Attachments: d.Message.Attachments}, ref)
	e.EventID, e.OccurredAt = d.UserEventID, d.AcceptedAt
	for i, attachment := range d.Message.Attachments {
		if _, exists := s.blobs[attachment.Ref.ObjectID]; !exists {
			if blobRef, err := r.attachmentRef(s, attachment); err == nil {
				s.blobs[blobRef.ID] = blobRef
			}
		}
		ref := attachment.Ref
		ref.Ordinal = i
		e.Refs = append(e.Refs, ref)
	}
	s.append(e)
	def := s.definition
	def.Model, def.Tools, def.ToolPolicy, def.ModelAttempts = d.Execution.Model, d.Execution.Tools, d.Execution.ToolPolicy, d.Execution.ModelAttempts
	def.Instructions, def.Platform = "", ""
	def.Skills = slices.Clone(def.Skills)
	for i := range def.Skills {
		def.Skills[i].Markdown, def.Skills[i].Resources = "", nil
	}
	v := run.Snapshot{ID: d.RunID, SpaceID: s.session.SpaceID, SessionID: s.session.ID, ActorID: d.ActorID,
		AgentSourceSpaceID: s.session.AgentSourceSpaceID, Hide: s.session.Hide,
		Lane: run.NormalizeRunLane(d.Lane), SessionKind: run.NormalizeSessionKind(s.session.Kind), ParentSessionID: s.session.ParentSessionID,
		DefinitionRef: s.session.DefinitionRef, UserEventID: d.UserEventID, WorkspaceCleanup: d.WorkspaceCleanup, Definition: def, Build: d.Execution.Build,
		Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1,
		Interactive: d.Interactive, InteractionTimeoutSeconds: d.InteractionTimeoutSeconds, CreatedAt: d.AcceptedAt}
	if d.BaseSnapshotID != nil {
		v.BaseSnapshotID = *d.BaseSnapshotID
	}
	created := journal.New(d.ActorID, "run.created", d.RunID, journal.RunData{Snapshot: &v})
	created.EventID, created.CausationID, created.OccurredAt = d.EventID, d.UserEventID, d.AcceptedAt
	s.append(created)
	if len(s.runs) == 0 && s.session.Title == "" {
		s.session.Title = truncateTitle(d.Message.Text, sessionTitleLimit)
	}
	s.runs[d.RunID] = &runState{view: run.View{Snapshot: v, Status: "queued"}, key: d.RequestKey, digest: d.RequestDigest, answered: map[string]string{}}
	s.active = d.RunID
}

func stepUsage(u *trace.Usage) run.Usage {
	if u == nil {
		return run.Usage{}
	}
	return run.Usage{Input: ptr(u.InputTokens), Output: ptr(u.OutputTokens), CacheRead: ptr(u.InputCachedTokens)}
}

type contextSpecMeta struct {
	Epoch              int          `json:"context_epoch,omitempty"`
	ParentID           string       `json:"parent_projection_id,omitempty"`
	SummaryRef         *storage.Ref `json:"summary_ref,omitempty"`
	PrefixChangeReason string       `json:"prefix_change_reason,omitempty"`
	Purpose            string       `json:"purpose"`
	Through            int64        `json:"through_sequence,string"`
	Counter            string       `json:"counter"`
}

type contextMeta struct {
	ID          string          `json:"id"`
	EventID     string          `json:"event_id"`
	Fingerprint string          `json:"fingerprint"`
	Spec        contextSpecMeta `json:"spec"`
}

type rehydrateStep struct {
	sessionlog.Header
	SubagentID        string            `json:"subagent_id,omitempty"`
	ParentCallID      string            `json:"parent_call_id,omitempty"`
	Step              int               `json:"step"`
	AttemptID         string            `json:"attempt_id"`
	RetryOf           string            `json:"retry_of,omitempty"`
	Purpose           string            `json:"purpose"`
	StartedAt         time.Time         `json:"started_at"`
	StartID           string            `json:"start_event_id"`
	EventID           string            `json:"event_id"`
	MessageID         string            `json:"message_id"`
	ProjectionEventID string            `json:"projection_event_id"`
	Component         string            `json:"component,omitempty"`
	ContextRaw        json.RawMessage   `json:"context,omitempty"`
	NativeMessage     json.RawMessage   `json:"native_message,omitempty"`
	Model             trace.Model       `json:"model"`
	Tools             []sessionlog.Tool `json:"tools"`
}

func (r *Runtime) restoreStep(s *conversation, d sessionlog.Step) {
	var ctxRaw json.RawMessage
	if d.Context != nil {
		ctxRaw, _ = json.Marshal(d.Context)
	}
	r.restoreRehydratedStep(s, rehydrateStep{
		Header:            d.Header,
		SubagentID:        d.SubagentID,
		ParentCallID:      d.ParentCallID,
		Step:              d.Step,
		AttemptID:         d.AttemptID,
		RetryOf:           d.RetryOf,
		Purpose:           d.Purpose,
		StartedAt:         d.StartedAt,
		StartID:           d.StartID,
		EventID:           d.EventID,
		MessageID:         d.MessageID,
		ProjectionEventID: d.ProjectionEventID,
		Component:         d.Component,
		ContextRaw:        ctxRaw,
		NativeMessage:     d.NativeMessage,
		Model:             d.Model,
		Tools:             d.Tools,
	}, sessionlog.SummaryReplay{})
}

func (r *Runtime) restoreRehydratedStep(s *conversation, d rehydrateStep, summaries sessionlog.SummaryReplay) {
	if d.SubagentID != "" {
		for _, tool := range d.Tools {
			r.recordSpilledOutputs(s, tool.CallID, tool.Result)
			r.recordToolImages(s, tool.Result)
		}
		return
	}
	state := s.runs[d.RunID]
	if state == nil {
		return
	}
	a := state.view.ActorID
	if state.view.Status == "queued" {
		start := journal.New(a, "run.started", d.RunID, journal.StartData{})
		tag := "started"
		if state.view.StepsCompleted > 0 {
			tag = fmt.Sprintf("started:%d", d.Step)
		}
		start.EventID, start.OccurredAt = stable(d.RunID, tag), d.StartedAt
		s.append(start)
		state.view.Status = "running"
		if state.view.StartedAt == nil {
			state.view.StartedAt = ptr(d.StartedAt)
		}
	}
	if d.Step > state.view.StepsCompleted {
		state.view.StepsCompleted = d.Step
	}
	if ctxRaw := bytes.TrimSpace(d.ContextRaw); len(ctxRaw) > 0 && !bytes.Equal(ctxRaw, []byte("null")) {
		var meta contextMeta
		if json.Unmarshal(ctxRaw, &meta) == nil && meta.EventID != "" {
			needsAlign := summaries.Ref != nil && meta.Spec.SummaryRef != nil && meta.Spec.SummaryRef.ObjectID == summaries.Ref.ObjectID
			rawBytes := slices.Clone(ctxRaw)
			if needsAlign {
				var prepared run.Prepared
				if json.Unmarshal(rawBytes, &prepared) == nil {
					summaries.Align(&prepared)
					if aligned, err := json.Marshal(&prepared); err == nil {
						rawBytes = aligned
					}
				}
			}
			ref := r.rememberFor(s, s.session.SpaceID, stable(meta.EventID, "projection"), "context.projection", rawBytes)
			ref.Role = "projection"
			e := journal.New(a, "context.projected", d.RunID, journal.ProjectionData{ID: meta.ID, ContentID: ref.ObjectID,
				Fingerprint: meta.Fingerprint, Through: meta.Spec.Through, Counter: meta.Spec.Counter, Epoch: meta.Spec.Epoch,
				Purpose: meta.Spec.Purpose, ParentID: meta.Spec.ParentID, PrefixChangeReason: meta.Spec.PrefixChangeReason}, ref)
			e.EventID, e.OccurredAt = meta.EventID, d.StartedAt
			s.append(e)
		}
	}
	source := run.NormalizeModelSource(state.view.Definition.Model.Provider, run.ModelProviderArk)
	start := journal.New(a, "model.attempt.started", d.RunID, journal.AttemptData{
		ID: d.AttemptID, RetryOf: d.RetryOf, MessageID: d.MessageID, Purpose: d.Purpose,
		ProjectionEventID: d.ProjectionEventID, Source: source})
	start.EventID, start.OccurredAt = d.StartID, d.StartedAt
	s.append(start)
	when := d.StartedAt.Add(time.Duration(d.Model.DurationMS) * time.Millisecond)
	usage := stepUsage(d.Model.Usage)
	var observation *run.ModelObservation
	if d.Component != "" {
		observation = &run.ModelObservation{HTTPStatus: d.Model.HTTPStatus, DurationMS: d.Model.DurationMS, FirstTokenMS: d.Model.FirstTextMS, Component: d.Component}
	}
	if d.Model.Status != "succeeded" {
		e := journal.New(a, "model.attempt.failed", d.RunID, journal.AttemptFailedData{
			AttemptID: d.AttemptID, MessageID: d.MessageID, Error: d.Model.Error, Preview: preview(d.Model.Text), Usage: usage, Observation: observation})
		e.EventID, e.OccurredAt, e.CausationID = d.EventID, when, d.StartID
		s.append(e)
		return
	}
	var messageCalls []run.Call
	for i, call := range d.Model.ToolCalls {
		if i >= len(d.Tools) {
			break
		}
		tool := d.Tools[i]
		messageCalls = append(messageCalls, run.Call{ID: tool.CallID, NativeID: call.ID, Name: call.Function.Name,
			Arguments: call.Function.Arguments, ResponseEventID: d.EventID})
	}
	reply := run.Reply{MessageID: d.MessageID, Message: run.Message{Role: "assistant", Content: d.Model.Text, ToolCalls: messageCalls, Native: d.NativeMessage},
		FinishReason: d.Model.FinishReason, Usage: usage, Observation: observation, ResponseEventID: d.EventID, Source: source}
	ref := r.rememberFor(s, s.session.SpaceID, stable(d.EventID, "response"), "model.response", reply)
	ref.Role = "response"
	res := journal.New(a, "model.response.completed", d.RunID, journal.ResponseData{AttemptID: d.AttemptID, MessageID: d.MessageID,
		ContentID: ref.ObjectID, FinishReason: d.Model.FinishReason, Usage: usage, Observation: observation, Calls: journal.ResponseCalls(messageCalls), Preview: preview(d.Model.Text)}, ref)
	res.EventID, res.OccurredAt, res.CausationID = d.EventID, when, d.StartID
	s.append(res)
	for _, tool := range d.Tools {
		r.storeTool(s, d.RunID+"/"+tool.CallID, trace.Tool{CallID: tool.CallID, NativeCallID: tool.ToolCallID, Name: tool.Name,
			Status: tool.Status, DurationMS: tool.DurationMS, Result: tool.Result})
		r.recordSpilledOutputs(s, tool.CallID, tool.Result)
		r.recordToolImages(s, tool.Result)
		if tool.Artifact != nil {
			v := *tool.Artifact
			ref := r.fileRef(s, v.ObjectID, "artifact", v.MediaType, v.SHA256, tool.ArtifactSize)
			s.blobs[ref.ID] = ref
			e := journal.New(a, "artifact.published", d.RunID, v)
			e.OccurredAt = when
			s.append(e)
		}
		if tool.Name == "update_plan" && tool.Status == "completed" {
			result := fromJSON[run.ToolResult](tool.Result)
			plan := fromJSON[run.Plan](result.Data)
			if plan.Revision != 0 {
				e := journal.New(a, "plan.updated", d.RunID, plan)
				e.OperationID = tool.CallID
				e.CausationID = d.EventID
				e.OccurredAt = when
				s.append(e)
			}
		}
	}
}

func preview(text string) string {
	if len(text) <= 8192 {
		return text
	}
	text = text[:8192]
	return strings.ToValidUTF8(text, "")
}

func (r *Runtime) restoreSummary(s *conversation, replay *sessionlog.SummaryReplay, d sessionlog.Summary) error {
	r.recordArchive(s, d.ContentID, d.Summary)
	if d.SubagentID != "" {
		return nil
	}
	sequences := make(map[string]int64, len(s.events))
	for _, e := range s.events {
		sequences[e.EventID] = e.Sequence
	}
	if err := replay.Rebase(&d.Summary, sequences); err != nil {
		return err
	}
	ref := r.rememberFor(s, s.session.SpaceID, d.ContentID, "context.summary", d.Summary)
	ref.Role = "summary"
	*replay = sessionlog.SummaryReplay{Ref: &ref, Through: d.Summary.Through}
	e := journal.NewSummary(s.session.ActorID, d.RunID, d.Summary, ref)
	e.EventID = d.EventID
	if len(s.events) > 0 {
		e.OccurredAt = s.events[len(s.events)-1].OccurredAt
	}
	s.append(e)
	return nil
}

func (r *Runtime) recordArchive(s *conversation, id string, summary run.ContextSummary) {
	if summary.ArchivePath != "" {
		r.recordSpill(s, id, run.SpilledOutput{Path: summary.ArchivePath, Bytes: summary.ArchiveBytes, SHA256: summary.ArchiveSHA256})
	}
}

func (r *Runtime) restoreSubagentRun(s *conversation, d sessionlog.Subagent) {
	state := s.runs[d.RunID]
	if state == nil || d.Usage == nil {
		return
	}
	state.subagentUsage = append(state.subagentUsage, stepUsage(d.Usage))
}

func (r *Runtime) restoreWaiting(s *conversation, d sessionlog.Waiting) error {
	state := s.runs[d.RunID]
	if state == nil {
		return storage.ErrIntegrity
	}
	v := &state.view
	if d.WorkspaceSnapshot != nil {
		spec := d.WorkspaceSnapshot
		archiveID, manifestID := stable(d.RunID, "archive:wait:"+d.CallID), stable(d.RunID, "manifest:wait:"+d.CallID)
		ref := r.fileRef(s, archiveID, "workspace.archive", "application/gzip", spec.ArchiveSHA256, spec.ArchiveSize)
		ref.Key = r.workspaceKey(s, spec.ID)
		ref.URI = r.Log.Blobs.URI(ref.Key)
		s.blobs[archiveID] = ref
		r.rememberFor(s, s.session.SpaceID, manifestID, "workspace.manifest", spec.Manifest)
		snapshot := storage.Snapshot{ID: spec.ID, SpaceID: s.session.SpaceID, SessionID: s.session.ID, SourceRunID: d.RunID,
			BaseSnapshotID: v.BaseSnapshotID, ObjectID: archiveID, ManifestRef: manifestID, SHA256: spec.ArchiveSHA256, URI: ref.URI, FormatVersion: 1}
		s.snapshots[spec.ID] = snapshot
		v.WorkspaceSnapshotID, s.session.LatestSnapshotID = spec.ID, spec.ID
		e := journal.New(v.ActorID, "workspace.snapshot.created", d.RunID, snapshot)
		e.EventID, e.OccurredAt = stable(d.RunID, "snapshot.event:wait:"+d.CallID), d.Interaction.PausedAt
		s.append(e)
	}
	interaction := d.Interaction
	v.Status = "waiting_input"
	v.OwnerID = ""
	v.PendingInteraction = &interaction
	if d.StepsCompleted > v.StepsCompleted {
		v.StepsCompleted = d.StepsCompleted
	}
	s.append(waitingEvent(*v, d))
	s.active = d.RunID
	return nil
}

func (r *Runtime) restoreAnswered(s *conversation, d sessionlog.Answered) error {
	state := s.runs[d.RunID]
	if state == nil {
		return storage.ErrIntegrity
	}
	r.storeTool(s, d.RunID+"/"+d.CallID, trace.Tool{
		CallID:       d.CallID,
		NativeCallID: d.ToolCallID,
		Name:         run.AskUserTool,
		Status:       "completed",
		Result:       d.Result,
	})
	if d.RequestKey != "" {
		if state.answered == nil {
			state.answered = map[string]string{}
		}
		state.answered[d.RequestKey] = d.RequestDigest
	}
	state.view.Status = "queued"
	state.view.PendingInteraction = nil
	state.plan = nil
	s.append(answeredEvent(state.view, d))
	s.active = d.RunID
	return nil
}

func waitingEvent(v run.View, d sessionlog.Waiting) journal.Proposed {
	e := journal.New(v.ActorID, "run.waiting", d.RunID, journal.WaitingData{
		Interaction:    d.Interaction,
		StepsCompleted: d.StepsCompleted,
	})
	e.EventID, e.OccurredAt, e.Actor.Kind = d.EventID, d.Interaction.PausedAt, "system"
	return e
}

func answeredEvent(v run.View, d sessionlog.Answered) journal.Proposed {
	actor := d.ActorID
	if actor == "" {
		actor = v.ActorID
	}
	e := journal.New(actor, "interaction.answered", d.RunID, journal.AnsweredData{
		CallID:     d.CallID,
		ToolCallID: d.ToolCallID,
		Status:     d.Status,
		Answers:    d.Answers,
		Note:       d.Note,
		AnsweredBy: d.ActorID,
	})
	e.EventID, e.OccurredAt = d.EventID, d.AnsweredAt
	if d.Status == "timed_out" {
		e.Actor.Kind = "system"
	}
	return e
}

func (r *Runtime) restoreFinished(s *conversation, records []json.RawMessage, d sessionlog.Finished) error {
	state := s.runs[d.RunID]
	if state == nil {
		return storage.ErrIntegrity
	}
	v := &state.view
	v.Status, v.StartedAt, v.FinishedAt, v.SnapshotError = d.Status, d.StartedAt, ptr(d.FinishedAt), d.SnapshotError
	if d.Error != nil {
		v.Error = *d.Error
	}
	if d.FinalModelSeq != nil {
		seq := *d.FinalModelSeq
		if seq < 1 || seq > int64(len(records)) {
			return storage.ErrIntegrity
		}
		v.FinalResponseEventID = fromJSON[sessionlog.Step](records[seq-1]).EventID
	}
	if d.WorkspaceSnapshot != nil {
		r.registerRestoredSnapshot(s, state, *d.WorkspaceSnapshot, stable(d.RunID, "snapshot.event"), d.FinishedAt)
	}
	s.append(finishedEvent(*v, d))
	s.session.WorkspaceError = run.NextSessionWorkspaceError(s.session.WorkspaceError, "run.finished", d.SnapshotError, d.WorkspaceSnapshot != nil, v.WorkspaceCleanup)
	state.finished, state.final = true, &d
	if s.active == d.RunID {
		s.active = ""
	}
	return nil
}

func (r *Runtime) restoreSnapshotAttached(s *conversation, d sessionlog.SnapshotAttached) error {
	state := s.runs[d.RunID]
	if state == nil || !state.finished || state.final == nil {
		return storage.ErrIntegrity
	}
	r.registerRestoredSnapshot(s, state, d.WorkspaceSnapshot, d.EventID, d.OccurredAt)
	state.view.SnapshotError = ""
	s.session.WorkspaceError = ""
	spec := d.WorkspaceSnapshot
	f := *state.final
	f.WorkspaceSnapshot, f.SnapshotError = &spec, ""
	state.final = &f
	return nil
}

func (r *Runtime) registerRestoredSnapshot(s *conversation, state *runState, spec sessionlog.WorkspaceSnapshot, eventID string, occurredAt time.Time) {
	v := &state.view
	archiveID, manifestID := stable(v.ID, "archive"), stable(v.ID, "manifest")
	ref := r.fileRef(s, archiveID, "workspace.archive", "application/gzip", spec.ArchiveSHA256, spec.ArchiveSize)
	ref.Key = r.workspaceKey(s, spec.ID)
	ref.URI = r.Log.Blobs.URI(ref.Key)
	s.blobs[archiveID] = ref
	r.remember(s.session.SpaceID, manifestID, "workspace.manifest", spec.Manifest)
	snapshot := storage.Snapshot{ID: spec.ID, SpaceID: s.session.SpaceID, SessionID: s.session.ID, SourceRunID: v.ID,
		BaseSnapshotID: v.BaseSnapshotID, ObjectID: archiveID, ManifestRef: manifestID, SHA256: spec.ArchiveSHA256, URI: ref.URI, FormatVersion: 1}
	s.snapshots[spec.ID] = snapshot
	v.WorkspaceSnapshotID, s.session.LatestSnapshotID = spec.ID, spec.ID
	e := journal.New(v.ActorID, "workspace.snapshot.created", v.ID, snapshot)
	e.EventID, e.OccurredAt = eventID, occurredAt
	s.append(e)
}

func finishedEvent(v run.View, d sessionlog.Finished) journal.Proposed {
	e := journal.New(v.ActorID, "run.finished", d.RunID, journal.FinishData{Status: d.Status, Error: v.Error,
		SnapshotError: d.SnapshotError, FinalResponseEventID: v.FinalResponseEventID, FailureDetail: d.Failure})
	e.EventID, e.OccurredAt, e.Actor.Kind = d.EventID, d.FinishedAt, "system"
	return e
}

func (r *Runtime) fileRef(s *conversation, id, kind, media, hash string, size int64) Ref {
	key := strings.TrimSuffix(r.Log.Prefix, "/") + "/" + s.session.SpaceID + "/objects/" + id
	return Reference(storage.Object{ID: id, SpaceID: s.session.SpaceID, Kind: kind, MediaType: media, SHA256: hash, Size: size,
		Key: key, URI: r.Log.Blobs.URI(key), State: "ready"})
}

func (r *Runtime) attachmentRef(s *conversation, a run.Attachment) (Ref, error) {
	ref := r.fileRef(s, a.Ref.ObjectID, "attachment", a.MediaType, a.Ref.SHA256, a.Size)
	if a.Path != "" {
		if !run.ValidRelativeImagePath(a.Path) {
			return Ref{}, storage.ErrIntegrity
		}
		ref.Key = Key(r.Log.Prefix, s.session.SpaceID, "sessions", s.session.ID, a.Path)
		ref.URI = r.Log.Blobs.URI(ref.Key)
	}
	return ref, nil
}

func (r *Runtime) recordToolImages(s *conversation, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	result := fromJSON[run.ToolResult](raw)
	for _, img := range result.Images {
		if !storage.ValidID(img.Ref.ObjectID) {
			continue
		}
		if _, exists := s.blobs[img.Ref.ObjectID]; exists {
			continue
		}
		ref, err := r.toolImageRef(s, img)
		if err != nil {
			continue
		}
		s.blobs[ref.ID] = ref
	}
}

func (r *Runtime) toolImageRef(s *conversation, img run.ImagePart) (Ref, error) {
	media := img.MediaType
	if media == "" {
		media = "application/octet-stream"
	}
	ref := r.fileRef(s, img.Ref.ObjectID, "attachment", media, img.Ref.SHA256, img.Size)
	if img.Path != "" {
		if !run.ValidRelativeImagePath(img.Path) {
			return Ref{}, storage.ErrIntegrity
		}
		ref.Key = Key(r.Log.Prefix, s.session.SpaceID, "sessions", s.session.ID, img.Path)
		if r.Log != nil && r.Log.Blobs != nil {
			ref.URI = r.Log.Blobs.URI(ref.Key)
		}
	}
	return ref, nil
}

func (r *Runtime) recordSpilledOutputs(s *conversation, callID string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	result := fromJSON[run.ToolResult](raw)
	for _, sp := range result.SpilledOutputs {
		r.recordSpill(s, callID, sp)
	}
}

func (r *Runtime) recordSpill(s *conversation, id string, sp run.SpilledOutput) {
	if !run.ValidRelativeToolOutputPath(sp.Path) {
		return
	}
	ref := r.spilledOutputRef(s, id, sp)
	if _, exists := s.blobs[ref.ID]; !exists {
		s.blobs[ref.ID] = ref
		s.spilledOutputs = append(s.spilledOutputs, sp)
	}
}

func (r *Runtime) spilledOutputRef(s *conversation, callID string, sp run.SpilledOutput) Ref {
	media := "text/plain; charset=utf-8"
	if strings.HasSuffix(sp.Path, ".json") {
		media = "application/json"
	} else if strings.HasSuffix(sp.Path, ".bin") {
		media = "application/octet-stream"
	}
	id := stable(callID, "tool_output:"+s.session.SpaceID+"/"+s.session.ID+"/"+sp.Path)
	ref := r.fileRef(s, id, "tool.output", media, sp.SHA256, sp.Bytes)
	ref.Key = Key(r.Log.Prefix, s.session.SpaceID, "sessions", s.session.ID, sp.Path)
	if r.Log != nil && r.Log.Blobs != nil {
		ref.URI = r.Log.Blobs.URI(ref.Key)
	}
	return ref
}

// SpilledOutputs returns spilled tool outputs known from committed session
// history so run_command can hydrate any missing local cache entries from TOS.
func (r *Runtime) SpilledOutputs(space, session string) []run.SpilledOutput {
	if r == nil {
		return nil
	}
	value, ok := r.sessions.Load(space + "/" + session)
	if !ok {
		return nil
	}
	s := value.(*conversation)
	s.Lock()
	defer s.Unlock()
	if len(s.spilledOutputs) == 0 {
		return nil
	}
	return append([]run.SpilledOutput(nil), s.spilledOutputs...)
}

func (r *Runtime) workspaceKey(s *conversation, id string) string {
	return Key(r.Log.Prefix, s.session.SpaceID, "sessions", s.session.ID, "workspace", id+".tar.gz")
}

func (r *Runtime) memberSession(ctx context.Context, actor, space, id string) (*conversation, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return nil, err
	}
	var meta sessionMeta
	err := r.DB.DB.QueryRowContext(ctx, "SELECT hide,log_seq,title,updated_at FROM sessions WHERE space_id=? AND id=?", space, id).Scan(&meta.hide, &meta.remoteSeq, &meta.title, &meta.updatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	s, err := r.lockWithMeta(ctx, space, id, true, meta)
	if err == nil {
		allowed, accessErr := r.canAccessSession(ctx, actor, space, s.session.ActorID, s.session.Kind, s.session.ParentSessionID, meta.hide)
		if accessErr != nil {
			s.Unlock()
			return nil, accessErr
		}
		if !allowed {
			s.Unlock()
			return nil, identity.ErrNotFound
		}
		s.session.Hide = meta.hide
		for _, state := range s.runs {
			state.view.Hide = meta.hide
		}
		if meta.title.Valid {
			s.session.Title = meta.title.String
		}
	}
	return s, err
}

const sessionTitleLimit = 16

func nullableTitle(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func truncateTitle(text string, limit int) string {
	cleaned := strings.Join(strings.Fields(text), " ")
	if cleaned == "" || limit <= 0 {
		return ""
	}
	runes := []rune(cleaned)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return cleaned
}

func (r *Runtime) locateRun(ctx context.Context, runID string) (space, session string, err error) {
	err = r.DB.DB.QueryRowContext(ctx, "SELECT s.space_id,s.id FROM runs r JOIN sessions s ON s.id=r.session_id WHERE r.id=?", runID).Scan(&space, &session)
	return space, session, notFound(err)
}

func (r *Runtime) runSession(ctx context.Context, actor, space, id string) (*conversation, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return nil, err
	}
	actual, session, err := r.locateRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if actual != space {
		return nil, identity.ErrNotFound
	}
	s, err := r.lock(ctx, space, session)
	if err != nil {
		return nil, err
	}
	if s.session.ActorID != "" && s.session.ActorID != actor {
		// Non-owner read requires authoritative hide/kind lookup from MariaDB
		// because session_created in session.jsonl does not store hide.
		owner, kind, parentID := s.session.ActorID, s.session.Kind, s.session.ParentSessionID
		s.Unlock()
		rec, accessErr := r.authorizeSessionAccessByID(ctx, actor, space, session)
		if accessErr != nil {
			return nil, accessErr
		}
		if owner != rec.actorID || kind != rec.kind || parentID != rec.parentSessionID {
			allowed, err := r.canAccessSession(ctx, actor, space, rec.actorID, rec.kind, rec.parentSessionID, rec.hide)
			if err != nil {
				return nil, err
			}
			if !allowed {
				return nil, identity.ErrNotFound
			}
		}
		s, err = r.lock(ctx, space, session)
		if err != nil {
			return nil, err
		}
		s.session.Hide = rec.hide
	}
	return s, nil
}

func (r *Runtime) LookupInSession(ctx context.Context, space, sessionID, id string) (Ref, error) {
	s, err := r.lock(ctx, space, sessionID)
	if err != nil {
		return Ref{}, err
	}
	ref, ok := s.blobs[id]
	if !ok {
		ref, ok = s.draftPackages[id]
	}
	s.Unlock()
	if !ok {
		return Ref{}, identity.ErrNotFound
	}
	return ref, nil
}

func (r *Runtime) Lookup(_ context.Context, space, id string) (Ref, error) {
	prefix := space + "/"
	var found Ref
	var ok bool
	r.sessions.Range(func(key, value any) bool {
		if !strings.HasPrefix(key.(string), prefix) {
			return true
		}
		s := value.(*conversation)
		s.Lock()
		if s.loaded {
			if ref, hit := s.blobs[id]; hit {
				found, ok = ref, true
			} else if ref, hit := s.draftPackages[id]; hit {
				found, ok = ref, true
			}
		}
		s.Unlock()
		return !ok
	})
	if ok {
		return found, nil
	}
	return Ref{}, identity.ErrNotFound
}

func sequencePage(events []journal.Event, id string, after int64, through *int64, limit int) (journal.Page, error) {
	page := journal.Page{Events: []journal.Event{}, Through: int64(len(events)), Next: after}
	if through != nil {
		if *through > page.Through {
			return page, storage.ErrInvalid
		}
		page.Through = *through
	}
	if after < 0 || after > page.Through || limit < 1 || limit > 100 {
		return page, storage.ErrInvalid
	}
	for _, e := range events[after:page.Through] {
		if id != "" && e.RunID != id {
			continue
		}
		if len(page.Events) == limit {
			page.HasMore = true
			break
		}
		page.Events = append(page.Events, e)
		page.Next = e.Sequence
	}
	if !page.HasMore {
		page.Next = page.Through
	}
	return page, nil
}

func (r *Runtime) ReadEvents(ctx context.Context, actor, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	return sequencePage(s.events, "", after, through, limit)
}
func (r *Runtime) ReadRunEvents(ctx context.Context, actor, space, session, id string, after int64, through *int64, limit int) (journal.Page, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return journal.Page{}, err
	}
	defer s.Unlock()
	if s.runs[id] == nil {
		return journal.Page{}, identity.ErrNotFound
	}
	return sequencePage(s.events, id, after, through, limit)
}

func (r *Runtime) sessionViews(s *conversation, id string) []run.MessageView {
	items := []run.MessageView{}
	runByUser := map[string]string{}
	for _, v := range s.runs {
		runByUser[v.view.UserEventID] = v.view.ID
	}
	for _, e := range s.events {
		switch e.Type {
		case "user.message.accepted":
			d := fromJSON[journal.UserMessageData](e.Data)
			items = append(items, run.MessageView{ID: d.ID, Role: "user", RunID: runByUser[e.EventID], ContentID: d.ContentID,
				SourceEventID: e.EventID, Sequence: e.Sequence, Complete: true, Attachments: d.Attachments})
		case "model.response.completed":
			d := fromJSON[journal.ResponseData](e.Data)
			items = append(items, run.MessageView{ID: d.MessageID, Role: "assistant", RunID: e.RunID, ContentID: d.ContentID,
				SourceEventID: e.EventID, Sequence: e.Sequence, Complete: true})
		case "proactive.delivery.recorded":
			d := fromJSON[journal.ProactiveDeliveryData](e.Data)
			items = append(items, run.MessageView{ID: d.MessageID, Role: "assistant", RunID: "", ContentID: d.ContentID,
				SourceEventID: e.EventID, SourceRunID: d.SourceRunID, Proactive: true, Sequence: e.Sequence, Complete: true})
		}
	}
	return items
}

func (r *Runtime) RuntimeMessages(ctx context.Context, actor, space, session string, after int64, limit int) ([]run.MessageView, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	items := r.sessionViews(s, "")
	items = slices.DeleteFunc(items, func(v run.MessageView) bool { return v.Sequence <= after })
	return items[:min(limit, len(items))], nil
}
func (r *Runtime) RuntimeMessagesBefore(ctx context.Context, actor, space, session string, before int64, limit int) ([]run.MessageView, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	items := r.sessionViews(s, "")
	if before != 0 {
		items = slices.DeleteFunc(items, func(v run.MessageView) bool { return v.Sequence >= before })
	}
	slices.Reverse(items)
	return items[:min(limit+1, len(items))], nil
}

func (r *Runtime) RuntimeMessagesBeforeTurns(ctx context.Context, actor, space, session string, before int64, turnLimit int) ([]run.MessageView, bool, error) {
	if before < 0 || turnLimit < 1 || turnLimit > 50 {
		return nil, false, storage.ErrInvalid
	}
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return nil, false, err
	}
	defer s.Unlock()
	items, hasMore := run.SelectTurnsBefore(r.sessionViews(s, ""), before, turnLimit)
	return items, hasMore, nil
}
