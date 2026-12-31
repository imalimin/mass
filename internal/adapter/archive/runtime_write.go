package archive

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func (r *Runtime) findSessionRequest(ctx context.Context, actor, space, key, digest string) (string, bool, error) {
	var session, previous string
	err := r.DB.DB.QueryRowContext(ctx, "SELECT id,request_digest FROM sessions WHERE space_id=? AND actor_id=? AND request_key=?", space, actor, key).Scan(&session, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err == nil && digest != previous {
		err = storage.ErrConflict
	}
	return session, err == nil, err
}

func (r *Runtime) FindRuntimeRequest(ctx context.Context, actor, space, operation, key, digest string) (string, string, bool, error) {
	if operation == "run" {
		// The accepting path checks the request key in the target session while locked.
		return "", "", false, nil
	}
	if err := r.access(ctx, actor, space); err != nil {
		return "", "", false, err
	}
	session, found, err := r.findSessionRequest(ctx, actor, space, key, digest)
	return session, "", found, err
}

func (r *Runtime) FindRunRequest(ctx context.Context, actor, space, session, key, digest string) (string, bool, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return "", false, err
	}
	defer s.Unlock()
	for _, v := range s.runs {
		if v.key != key || v.view.ActorID != actor {
			continue
		}
		if v.digest != digest {
			return "", false, storage.ErrConflict
		}
		if err := r.ensureRun(ctx, s, v.view.ID); err != nil {
			return "", false, err
		}
		return v.view.ID, true, nil
	}
	return "", false, nil
}

func (r *Runtime) inlineBytes(space, id string) ([]byte, error) {
	v, ok := r.inline.Load(space + "/" + id)
	if !ok {
		return nil, storage.ErrIntegrity
	}
	return v.(inline).raw, nil
}

func (r *Runtime) loadStartedSessionRun(ctx context.Context, space, sessionID string) (run.Session, run.View, error) {
	s, err := r.lock(ctx, space, sessionID)
	if err != nil {
		return run.Session{}, run.View{}, err
	}
	var runID string
	var earliest time.Time
	for _, st := range s.runs {
		if runID == "" || st.view.CreatedAt.Before(earliest) || (st.view.CreatedAt.Equal(earliest) && st.view.ID < runID) {
			runID, earliest = st.view.ID, st.view.CreatedAt
		}
	}
	if runID == "" {
		s.Unlock()
		return run.Session{}, run.View{}, identity.ErrNotFound
	}
	if err := r.ensureRun(ctx, s, runID); err != nil {
		s.Unlock()
		return run.Session{}, run.View{}, err
	}
	sess := s.session
	v, err := view(s, runID)
	s.Unlock()
	if err != nil {
		return run.Session{}, run.View{}, err
	}
	r.enrichRunView(ctx, &v)
	return sess, v, nil
}

// AcceptSessionRun atomically commits session_created (seq=1) and run_accepted (seq=2)
// in a single session.jsonl upload followed by a single MariaDB transaction for
// the sessions and runs index rows.
func (r *Runtime) AcceptSessionRun(ctx context.Context, actor, space, key, digest string, batch journal.Batch) (run.Session, run.View, error) {
	if err := r.access(ctx, actor, space); err != nil {
		return run.Session{}, run.View{}, err
	}
	if batch.SpaceID != space || len(batch.Events) != 3 ||
		batch.Events[0].Type != "session.created" ||
		batch.Events[1].Type != "user.message.accepted" ||
		batch.Events[2].Type != "run.created" {
		return run.Session{}, run.View{}, storage.ErrInvalid
	}
	r.create.Lock()
	defer r.create.Unlock()
	if existingID, ok, err := r.findSessionRequest(ctx, actor, space, key, digest); err != nil {
		return run.Session{}, run.View{}, err
	} else if ok {
		return r.loadStartedSessionRun(ctx, space, existingID)
	}
	sessionEvent, msgEvent, runEvent := batch.Events[0], batch.Events[1], batch.Events[2]
	sd := fromJSON[journal.SessionData](sessionEvent.Data)
	if sd.DefinitionRef == nil {
		return run.Session{}, run.View{}, storage.ErrInvalid
	}
	message := fromJSON[journal.UserMessageData](msgEvent.Data)
	rd := fromJSON[journal.RunData](runEvent.Data)
	if rd.Snapshot == nil || !storage.ValidShortID(rd.Snapshot.ID) {
		return run.Session{}, run.View{}, storage.ErrInvalid
	}
	defRaw, err := r.inlineBytes(space, sd.DefinitionRef.ObjectID)
	if err != nil {
		return run.Session{}, run.View{}, err
	}
	defer r.inline.Delete(space + "/" + sd.DefinitionRef.ObjectID)
	body, err := r.inlineBytes(space, message.ContentID)
	if err != nil {
		return run.Session{}, run.View{}, err
	}
	defer r.inline.Delete(space + "/" + message.ContentID)
	if message.Attachments == nil {
		message.Attachments = []run.Attachment{}
	}
	v := rd.Snapshot
	created := sessionlog.Created{
		Header:                    sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		DraftRevision:             sd.DraftRevision,
		DraftSkillPackages:        sd.DraftSkillPackages,
		AgentSourceSpaceID:        sd.AgentSourceSpaceID,
		AgentName:                 sd.AgentName,
		Creativity:                sd.Creativity,
		Interactive:               sd.Interactive,
		InteractionTimeoutSeconds: sd.InteractionTimeoutSeconds,
		SchemaVersion:             1,
		SessionID:                 batch.SessionID,
		SpaceID:                   space,
		AgentID:                   sd.DefinitionID,
		VersionID:                 sd.VersionID,
		VersionLabel:              sd.VersionLabel,
		Kind:                      run.NormalizeSessionKind(sd.Kind),
		ParentSessionID:           sd.ParentSessionID,
		CreatedAt:                 sessionEvent.OccurredAt,
		ActorID:                   actor,
		Title:                     sd.Title,
		EventID:                   sessionEvent.EventID,
		Definition:                sessionlog.FixedDefinition(fromJSON[run.Definition](defRaw)),
	}
	var epMemSync *sessionlog.MemorySync
	nextSeq := int64(2)
	if run.NormalizeSessionKind(sd.Kind) == run.SessionKindBackgroundEpisode && sd.ParentSessionID != "" && r.Knowledge != nil {
		if view, kErr := r.Knowledge.Read(ctx, space, sd.ParentSessionID, run.KnowledgeMemoryFile); kErr == nil && view.Exists && strings.TrimSpace(view.Content) != "" {
			ms := sessionlog.MemorySync{
				Header:   sessionlog.Header{Seq: nextSeq, Type: sessionlog.CoreMemorySync, Role: "system"},
				EventID:  uuid.NewString(),
				SyncedAt: v.CreatedAt,
				Mode:     "snapshot",
				Path:     run.KnowledgeMemoryFile,
				SHA256:   view.SHA256,
				Content:  view.Content,
			}
			epMemSync = &ms
			nextSeq++
		}
	}
	accepted := sessionlog.Accepted{
		Header:                    sessionlog.Header{Seq: nextSeq, Type: sessionlog.RunAccepted, Role: "user", RunID: v.ID},
		ActorID:                   actor,
		EventID:                   runEvent.EventID,
		MessageID:                 message.ID,
		UserEventID:               msgEvent.EventID,
		AcceptedAt:                v.CreatedAt,
		RequestKey:                key,
		RequestDigest:             digest,
		BaseSnapshotID:            orNil(v.BaseSnapshotID),
		Interactive:               v.Interactive,
		InteractionTimeoutSeconds: v.InteractionTimeoutSeconds,
		WorkspaceCleanup:          v.WorkspaceCleanup,
		Lane:                      run.NormalizeRunLane(v.Lane),
		Message:                   sessionlog.Message{Text: string(body), Attachments: message.Attachments},
		Execution:                 sessionlog.Execution{Build: v.Build, Model: v.Definition.Model, Tools: v.Definition.Tools, ToolPolicy: v.Definition.ToolPolicy, ModelAttempts: v.Definition.ModelAttempts},
	}
	s := newConversation()
	s.loaded = true
	r.restoreCreated(s, created)
	if epMemSync != nil {
		r.restoreCoreMemorySync(s, *epMemSync)
	}
	r.restoreAccepted(s, accepted)
	if st := s.runs[v.ID]; st != nil {
		st.view.Snapshot.ParentSessionKind = v.ParentSessionKind
		st.view.Snapshot.ScheduleID = v.ScheduleID
		st.view.Snapshot.ConsumeDigest = v.ConsumeDigest
	}
	s.session.Hide = sd.Hide
	if v.CreatedAt.After(s.session.UpdatedAt) {
		s.session.UpdatedAt = v.CreatedAt
	}
	var commitErr error
	if epMemSync != nil {
		commitErr = r.commit(ctx, s, v.ID, created, *epMemSync, accepted)
	} else {
		commitErr = r.commit(ctx, s, v.ID, created, accepted)
	}
	if commitErr != nil {
		return run.Session{}, run.View{}, commitErr
	}
	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return run.Session{}, run.View{}, err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT INTO sessions(id,space_id,agent_id,actor_id,created_at,updated_at,request_key,request_digest,hide,title,log_seq,kind,parent_session_id,primary_actor_slot) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		batch.SessionID, space, sd.DefinitionID, actor, sessionEvent.OccurredAt, s.session.UpdatedAt, key, digest, sd.Hide, nullableTitle(s.session.Title), int64(len(s.records)), run.NormalizeSessionKind(sd.Kind), nullableParentSession(sd.ParentSessionID), nullablePrimaryActorSlot(run.NormalizeSessionKind(sd.Kind), actor),
	)
	if err == nil {
		if sd.ParentSessionID != "" {
			err = r.insertRunExecWithParentAndSchedule(ctx, tx, batch.SessionID, sd.ParentSessionID, v.ID, v.Lane, v.ScheduleID)
		} else {
			err = r.insertRunExec(ctx, tx, batch.SessionID, v.ID, v.Lane)
		}
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == 1062 {
			existingID, ok, findErr := r.findSessionRequest(ctx, actor, space, key, digest)
			if findErr != nil {
				return run.Session{}, run.View{}, findErr
			}
			if ok {
				return r.loadStartedSessionRun(ctx, space, existingID)
			}
		}
		return run.Session{}, run.View{}, err
	}
	s.persisted = true
	s.syncedSeq = int64(len(s.records))
	s.lastAccess = time.Now()
	state := s.runs[v.ID]
	state.view.OwnedLocally = true
	r.sessions.Store(space+"/"+batch.SessionID, s)
	return s.session, state.view, nil
}

func (r *Runtime) UpdateSessionDefinition(ctx context.Context, actor, space, sessionID string, def run.Definition, versionLabel, agentName string) (run.Session, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(sessionID) || def.VersionID == "" {
		return run.Session{}, storage.ErrInvalid
	}
	if err := r.access(ctx, actor, space); err != nil {
		return run.Session{}, err
	}
	if _, err := r.authorizeSessionAccessByID(ctx, actor, space, sessionID); err != nil {
		return run.Session{}, err
	}
	var updated run.Session
	err := r.withSessionLock(ctx, sessionID, func(ctx context.Context) error {
		s, err := r.lock(ctx, space, sessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		if s.session.VersionID == def.VersionID {
			updated = s.session
			return nil
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		nextSeq := int64(len(s.records)) + 1
		defUpdate := sessionlog.DefinitionUpdate{
			Header:       sessionlog.Header{Seq: nextSeq, Type: sessionlog.DefinitionUpdated, Role: "system"},
			EventID:      uuid.NewString(),
			OccurredAt:   now,
			AgentID:      def.AgentID,
			VersionID:    def.VersionID,
			VersionLabel: versionLabel,
			AgentName:    agentName,
			Definition:   sessionlog.FixedDefinition(def),
		}
		commitBatch := make([]any, 0, 2)
		commitBatch = append(commitBatch, defUpdate)
		lastSeq := defUpdate.Seq
		var reminder *sessionlog.Reminder
		if skillUpgrades := detectSpaceSkillUpgrades(s.definition.Skills, def.Skills); len(skillUpgrades) > 0 {
			rem := sessionlog.Reminder{
				Header:     sessionlog.Header{Seq: nextSeq + 1, Type: sessionlog.SystemReminder, Role: "user"},
				EventID:    uuid.NewString(),
				OccurredAt: now,
				Kind:       "skill_upgraded",
				Content:    formatSpaceSkillUpgradeReminder(skillUpgrades),
				Skills:     skillUpgrades,
			}
			reminder = &rem
			commitBatch = append(commitBatch, rem)
			lastSeq = rem.Seq
		}
		err = r.commit(ctx, s, "", commitBatch...)
		if int64(len(s.records)) == lastSeq {
			r.restoreDefinitionUpdated(s, defUpdate)
			if reminder != nil {
				r.restoreSystemReminder(s, *reminder)
			}
			updated = s.session
		}
		return err
	})
	if err != nil {
		return run.Session{}, err
	}
	return updated, nil
}

func (r *Runtime) AcceptRuntimeRequest(ctx context.Context, actor, space, operation, key, digest string, batch journal.Batch) (string, string, error) {
	if operation == "session_run" {
		sess, view, err := r.AcceptSessionRun(ctx, actor, space, key, digest, batch)
		if err != nil {
			return "", "", err
		}
		return sess.ID, view.ID, nil
	}
	if err := r.access(ctx, actor, space); err != nil {
		return "", "", err
	}
	if batch.SpaceID != space || len(batch.Events) == 0 {
		return "", "", storage.ErrInvalid
	}
	if operation == "session" {
		r.create.Lock()
		defer r.create.Unlock()
		id, ok, err := r.findSessionRequest(ctx, actor, space, key, digest)
		if ok || err != nil {
			return id, "", err
		}
		e := batch.Events[0]
		d := fromJSON[journal.SessionData](e.Data)
		if e.Type != "session.created" || d.DefinitionRef == nil {
			return "", "", storage.ErrInvalid
		}
		raw, err := r.inlineBytes(space, d.DefinitionRef.ObjectID)
		if err != nil {
			return "", "", err
		}
		defer r.inline.Delete(space + "/" + d.DefinitionRef.ObjectID)
		kind := run.NormalizeSessionKind(d.Kind)
		created := sessionlog.Created{Header: sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			DraftRevision: d.DraftRevision, DraftSkillPackages: d.DraftSkillPackages,
			AgentSourceSpaceID: d.AgentSourceSpaceID, AgentName: d.AgentName,
			Creativity:  d.Creativity,
			Interactive: d.Interactive, InteractionTimeoutSeconds: d.InteractionTimeoutSeconds,
			SchemaVersion: 1, SessionID: batch.SessionID, SpaceID: space, AgentID: d.DefinitionID, VersionID: d.VersionID, VersionLabel: d.VersionLabel,
			Kind: kind, ParentSessionID: d.ParentSessionID,
			CreatedAt: e.OccurredAt, ActorID: actor, Title: d.Title, EventID: e.EventID, Definition: sessionlog.FixedDefinition(fromJSON[run.Definition](raw))}
		s := newConversation()
		s.loaded = true
		r.restoreCreated(s, created)
		s.session.Hide = d.Hide
		if err := r.commit(ctx, s, "", created); err != nil {
			return "", "", err
		}
		_, err = r.DB.DB.ExecContext(ctx, "INSERT INTO sessions(id,space_id,agent_id,actor_id,created_at,updated_at,request_key,request_digest,hide,title,log_seq,kind,parent_session_id,primary_actor_slot) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			batch.SessionID, space, d.DefinitionID, actor, e.OccurredAt, e.OccurredAt, key, digest, d.Hide, nullableTitle(d.Title), int64(len(s.records)), kind, nullableParentSession(d.ParentSessionID), nullablePrimaryActorSlot(kind, actor))
		if err != nil {
			var me *mysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				if kind == run.SessionKindCompanionPrimary {
					if existingID, found, findErr := r.FindCompanionPrimarySession(ctx, actor, space, d.DefinitionID); findErr == nil && found {
						return existingID, "", nil
					}
				}
				existingID, ok, findErr := r.findSessionRequest(ctx, actor, space, key, digest)
				if ok || findErr != nil {
					return existingID, "", findErr
				}
			}
			return "", "", err
		}
		s.persisted = true
		s.syncedSeq = int64(len(s.records))
		s.lastAccess = time.Now()
		r.sessions.Store(space+"/"+batch.SessionID, s)
		return batch.SessionID, "", nil
	}
	if operation != "run" || len(batch.Events) != 2 || batch.Events[0].Type != "user.message.accepted" || batch.Events[1].Type != "run.created" {
		return "", "", storage.ErrInvalid
	}
	var acceptedSession, acceptedRun string
	err := r.withSessionLock(ctx, batch.SessionID, func(ctx context.Context) error {
		s, err := r.memberSession(ctx, actor, space, batch.SessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		msgEvent, runEvent := batch.Events[0], batch.Events[1]
		message := fromJSON[journal.UserMessageData](msgEvent.Data)
		defer r.inline.Delete(space + "/" + message.ContentID)
		for _, existing := range s.runs {
			if existing.key == key && existing.view.ActorID == actor {
				if existing.digest != digest {
					return storage.ErrConflict
				}
				if err := r.ensureRun(ctx, s, existing.view.ID); err != nil {
					return err
				}
				acceptedSession, acceptedRun = batch.SessionID, existing.view.ID
				return nil
			}
		}
		if s.active != "" || s.maintenance {
			return storage.ErrActive
		}
		// Flush any pending background deliveries buffered before a prior node crash
		// so they land strictly before the new user turn in session.jsonl.
		if err := r.flushPendingDeliveriesLocked(ctx, s); err != nil {
			return err
		}
		d := fromJSON[journal.RunData](runEvent.Data)
		if d.Snapshot == nil || !storage.ValidShortID(d.Snapshot.ID) {
			return storage.ErrInvalid
		}
		if err := run.CheckWorkspaceSubmission(s.session.WorkspaceError, d.Snapshot.WorkspaceCleanup); err != nil {
			return err
		}
		if d.Snapshot.BaseSnapshotID != s.session.LatestSnapshotID {
			return storage.ErrConflict
		}
		body, err := r.inlineBytes(space, message.ContentID)
		if err != nil {
			return err
		}
		if message.Attachments == nil {
			message.Attachments = []run.Attachment{}
		}
		v := d.Snapshot
		needTitle := len(s.runs) == 0 && s.session.Title == ""
		upgrades := r.detectBuiltinSkillUpgrades(s)
		var reminder *sessionlog.Reminder
		var memSync *sessionlog.MemorySync
		nextSeq := int64(len(s.records)) + 1
		if ms := r.maybeCoreMemorySyncForNextTurn(ctx, s, v.CreatedAt); ms != nil {
			ms.Header.Seq = nextSeq
			memSync = ms
			nextSeq++
		}
		if len(upgrades) > 0 {
			rem := sessionlog.Reminder{
				Header:     sessionlog.Header{Seq: nextSeq, Type: sessionlog.SystemReminder, Role: "user", RunID: v.ID},
				EventID:    uuid.NewString(),
				OccurredAt: v.CreatedAt,
				Kind:       "builtin_skill_upgraded",
				Content:    formatBuiltinSkillUpgradeReminder(upgrades),
				Skills:     upgrades,
			}
			reminder = &rem
			nextSeq++
		}
		entry := sessionlog.Accepted{Header: sessionlog.Header{Seq: nextSeq, Type: sessionlog.RunAccepted, Role: "user", RunID: v.ID},
			ActorID: actor, EventID: runEvent.EventID, MessageID: message.ID, UserEventID: msgEvent.EventID,
			AcceptedAt: v.CreatedAt, RequestKey: key, RequestDigest: digest, BaseSnapshotID: orNil(v.BaseSnapshotID),
			Interactive: v.Interactive, InteractionTimeoutSeconds: v.InteractionTimeoutSeconds, WorkspaceCleanup: v.WorkspaceCleanup,
			Lane:      run.NormalizeRunLane(v.Lane),
			Message:   sessionlog.Message{Text: string(body), Attachments: message.Attachments},
			Execution: sessionlog.Execution{Build: v.Build, Model: v.Definition.Model, Tools: v.Definition.Tools, ToolPolicy: v.Definition.ToolPolicy, ModelAttempts: v.Definition.ModelAttempts}}
		commitBatch := make([]any, 0, 3)
		if memSync != nil {
			commitBatch = append(commitBatch, *memSync)
		}
		if reminder != nil {
			commitBatch = append(commitBatch, *reminder)
		}
		commitBatch = append(commitBatch, entry)
		err = r.commit(ctx, s, v.ID, commitBatch...)
		if int64(len(s.records)) == entry.Seq {
			if memSync != nil {
				r.restoreCoreMemorySync(s, *memSync)
			}
			if reminder != nil {
				r.restoreSystemReminder(s, *reminder)
			}
			r.restoreAccepted(s, entry)
		}
		if err != nil {
			return err
		}
		if err := r.insertRunWithParent(ctx, s.session.ID, s.session.ParentSessionID, v.ID, v.Lane); err != nil {
			return err
		}
		if needTitle && s.session.Title != "" {
			now := time.Now().UTC().Truncate(time.Microsecond)
			if _, err := r.DB.DB.ExecContext(ctx, "UPDATE sessions SET title=?,updated_at=GREATEST(updated_at,?) WHERE space_id=? AND id=? AND (title IS NULL OR title='')",
				s.session.Title, now, s.session.SpaceID, s.session.ID); err != nil {
				return err
			}
			if now.After(s.session.UpdatedAt) {
				s.session.UpdatedAt = now
			}
		}
		acceptedSession, acceptedRun = batch.SessionID, v.ID
		return nil
	})
	return acceptedSession, acceptedRun, err
}

func (r *Runtime) ensureRun(ctx context.Context, s *conversation, id string) error {
	var status string
	err := r.DB.DB.QueryRowContext(ctx, "SELECT status FROM runs WHERE id=?", id).Scan(&status)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := r.uploadLocal(ctx, s); err != nil {
		return err
	}
	lane := run.RunLaneInteractive
	if state := s.runs[id]; state != nil {
		lane = state.view.Lane
	}
	return r.insertRun(ctx, s.session.ID, id, lane)
}

func (r *Runtime) uploadLocal(ctx context.Context, s *conversation) error {
	if s.cacheConflict {
		return storage.ErrConflict
	}
	if s.cacheReady && !s.logPending {
		return nil
	}
	err := r.Log.Upload(ctx, s.session.SpaceID, s.session.ID)
	if errors.Is(err, os.ErrNotExist) {
		// On cold reads the records already came from the committed object.
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.advanceLogSeq(ctx, s); err != nil {
		return err
	}
	s.logPending, s.cacheReady = false, true
	return nil
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (r *Runtime) insertRun(ctx context.Context, session, id, lane string) error {
	return r.insertRunExec(ctx, r.DB.DB, session, id, lane)
}

func (r *Runtime) insertRunWithParent(ctx context.Context, session, parentSession, id, lane string) error {
	return r.insertRunExecWithParent(ctx, r.DB.DB, session, parentSession, id, lane)
}

func (r *Runtime) insertRunExec(ctx context.Context, exec sqlExecer, session, id, lane string) error {
	return r.insertRunExecWithOwner(ctx, exec, session, id, lane, "")
}

func (r *Runtime) insertRunExecWithParent(ctx context.Context, exec sqlExecer, session, parentSession, id, lane string) error {
	return r.insertRunExecWithParentAndSchedule(ctx, exec, session, parentSession, id, lane, "")
}

func (r *Runtime) insertRunExecWithParentAndSchedule(ctx context.Context, exec sqlExecer, session, parentSession, id, lane, scheduleID string) error {
	owner := r.resolveAffinityOwnerNode(ctx, session, parentSession)
	return r.insertRunExecWithOwnerAndSchedule(ctx, exec, session, id, lane, owner, scheduleID)
}

func (r *Runtime) insertRunExecWithOwner(ctx context.Context, exec sqlExecer, session, id, lane, owner string) error {
	return r.insertRunExecWithOwnerAndSchedule(ctx, exec, session, id, lane, owner, "")
}

func (r *Runtime) insertRunExecWithOwnerAndSchedule(ctx context.Context, exec sqlExecer, session, id, lane, owner, scheduleID string) error {
	lane = run.NormalizeRunLane(lane)
	if r.Lease != nil && r.Lease.ID != "" {
		if owner == "" {
			owner = r.Lease.ID
		}
		leaseSec := max(1, int(r.Lease.LeaseDuration()/time.Second))
		if scheduleID != "" {
			_, err := exec.ExecContext(ctx,
				"INSERT INTO runs(id,session_id,status,error_code,lane,schedule_id,owner_node_id,lease_expires_at) VALUES(?,?,'queued','',?,?,?,DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
				id, session, lane, scheduleID, owner, leaseSec,
			)
			return err
		}
		_, err := exec.ExecContext(ctx,
			"INSERT INTO runs(id,session_id,status,error_code,lane,owner_node_id,lease_expires_at) VALUES(?,?,'queued','',?,?,DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND))",
			id, session, lane, owner, leaseSec,
		)
		return err
	}
	if scheduleID != "" {
		_, err := exec.ExecContext(ctx, "INSERT INTO runs(id,session_id,status,error_code,lane,schedule_id) VALUES(?,?,'queued','',?,?)", id, session, lane, scheduleID)
		return err
	}
	_, err := exec.ExecContext(ctx, "INSERT INTO runs(id,session_id,status,error_code,lane) VALUES(?,?,'queued','',?)", id, session, lane)
	return err
}

func (r *Runtime) RegisterAttachment(ctx context.Context, actor, space string, a run.Attachment) error {
	return r.withSessionLock(ctx, a.SessionID, func(ctx context.Context) error {
		s, err := r.memberSession(ctx, actor, space, a.SessionID)
		if err != nil {
			return err
		}
		defer s.Unlock()
		o, err := r.Objects.Object(ctx, actor, space, a.Ref.ObjectID, false)
		if err != nil {
			return err
		}
		defer r.Objects.Forget(space, o.ID)
		if o.SHA256 != a.Ref.SHA256 || o.Size != a.Size {
			return storage.ErrIntegrity
		}
		if a.Path != "" {
			if !run.ValidRelativeImagePath(a.Path) || o.Key != Key(r.Log.Prefix, space, "sessions", a.SessionID, a.Path) {
				return storage.ErrIntegrity
			}
		}
		entry := sessionlog.Attachment{Header: sessionlog.Header{Seq: int64(len(s.records)) + 1, Type: sessionlog.AttachmentAdded, Role: "system"}, Value: a}
		if err := r.commit(ctx, s, "", entry); err != nil {
			return err
		}
		s.attachments[a.ID] = a
		s.blobs[o.ID] = Reference(o)
		return nil
	})
}

func (r *Runtime) RuntimeAttachment(ctx context.Context, actor, space, session, id string) (run.Attachment, error) {
	s, err := r.memberSession(ctx, actor, space, session)
	if err != nil {
		return run.Attachment{}, err
	}
	defer s.Unlock()
	a, ok := s.attachments[id]
	if !ok {
		return a, identity.ErrNotFound
	}
	return a, nil
}

func (r *Runtime) AppendEvents(ctx context.Context, actor string, batch journal.Batch) ([]journal.Event, error) {
	if err := r.access(ctx, actor, batch.SpaceID); err != nil {
		return nil, err
	}
	return r.appendEvents(ctx, batch)
}

func batchPersistsSessionLog(batch journal.Batch) bool {
	for _, p := range batch.Events {
		switch p.Type {
		case "run.finished", "run.waiting", "workspace.snapshot.created":
			return true
		case "workspace.restored":
			if p.RunID == "" {
				return true
			}
		}
	}
	return false
}

func (r *Runtime) appendEvents(ctx context.Context, batch journal.Batch) ([]journal.Event, error) {
	return r.appendEventsWithLocker(ctx, batch, r.lock)
}

func (r *Runtime) appendEventsWithLocker(ctx context.Context, batch journal.Batch, locker func(context.Context, string, string) (*conversation, error)) ([]journal.Event, error) {
	var items []journal.Event
	var err error
	type episodeFinish struct {
		snap   run.Snapshot
		status string
		err    string
	}
	var epDeliveries []episodeFinish
	if batchPersistsSessionLog(batch) {
		err = r.withSessionLock(ctx, batch.SessionID, func(ctx context.Context) error {
			var e error
			items, e = r.appendEventsLocked(ctx, batch, r.lock)
			if e != nil {
				return e
			}
			for _, p := range batch.Events {
				if p.Type == "run.finished" {
					if val, ok := r.sessions.Load(batch.SpaceID + "/" + batch.SessionID); ok {
						conv := val.(*conversation)
						conv.Lock()
						if conv.loaded && conv.session.Kind == run.SessionKindBackgroundEpisode && conv.session.ParentSessionID != "" {
							if st := conv.runs[p.RunID]; st != nil && st.finished {
								fd := fromJSON[journal.FinishData](p.Data)
								epDeliveries = append(epDeliveries, episodeFinish{
									snap:   st.view.Snapshot,
									status: fd.Status,
									err:    fd.Error,
								})
							}
						}
						conv.Unlock()
					}
				}
			}
			return nil
		})
	} else {
		items, err = r.appendEventsLocked(ctx, batch, locker)
	}
	if err != nil {
		return nil, err
	}
	// Run outside the child's distributed session lock to keep lock ordering strictly acyclic.
	for _, ep := range epDeliveries {
		_ = r.AutoDeliverEpisode(ctx, ep.snap, ep.status, ep.err)
	}
	var syncRunID, syncActor string
	terminalOrWaiting := false
	for _, p := range batch.Events {
		switch p.Type {
		case "run.finished", "run.waiting":
			terminalOrWaiting = true
		default:
			if p.RunID != "" && isStepProgressEvent(p.Type) {
				syncRunID = p.RunID
				if p.Actor.ID != "" {
					syncActor = p.Actor.ID
				}
			}
		}
	}
	if !terminalOrWaiting && syncRunID != "" {
		r.ScheduleStepProgress(syncActor, batch.SpaceID, batch.SessionID, syncRunID)
	}
	return items, nil
}

func (r *Runtime) appendEventsLocked(ctx context.Context, batch journal.Batch, locker func(context.Context, string, string) (*conversation, error)) ([]journal.Event, error) {
	s, err := locker(ctx, batch.SpaceID, batch.SessionID)
	if err != nil {
		return nil, err
	}
	defer s.Unlock()
	if batch.ExpectedSequence != nil && *batch.ExpectedSequence != s.session.LastSequence {
		return nil, storage.ErrConflict
	}
	items := make([]journal.Event, 0, len(batch.Events))
	for _, p := range batch.Events {
		var prior *journal.Event
		for i := len(s.events) - 1; i >= 0; i-- {
			if s.events[i].EventID == p.EventID {
				prior = &s.events[i]
				break
			}
		}
		if prior != nil {
			if p.Type == "run.finished" {
				if err := r.publishSummary(ctx, s, s.runs[p.RunID]); err != nil {
					return nil, err
				}
			}
			items = append(items, *prior)
			continue
		}
		switch p.Type {
		case "artifact.published":
			v := fromJSON[run.Artifact](p.Data)
			o, ok := r.Objects.get(batch.SpaceID, v.ObjectID)
			if !ok {
				return nil, storage.ErrIntegrity
			}
			s.blobs[o.ID] = Reference(o)
			r.Objects.Forget(batch.SpaceID, o.ID)
		case "workspace.snapshot.created":
			snap := fromJSON[storage.Snapshot](p.Data)
			if o, ok := r.Objects.get(batch.SpaceID, snap.ObjectID); ok {
				s.blobs[o.ID] = Reference(o)
				r.Objects.Forget(batch.SpaceID, o.ID)
			}
			s.snapshots[snap.ID] = snap
			if snap.SourceRunID != "" {
				state := s.runs[snap.SourceRunID]
				if state.finished {
					if err := r.attachSnapshot(ctx, s, state, snap, p); err != nil {
						return nil, err
					}
					if len(s.events) > 0 && s.events[len(s.events)-1].EventID == p.EventID {
						items = append(items, s.events[len(s.events)-1])
					}
					continue
				}
				state.view.WorkspaceSnapshotID = snap.ID
			}
		case "workspace.restored":
			v := fromJSON[journal.RestoreData](p.Data)
			entry := sessionlog.Restored{Header: sessionlog.Header{Seq: int64(len(s.records)) + 1, Type: sessionlog.WorkspaceRestored, Role: "system", RunID: p.RunID},
				EventID: p.EventID, OccurredAt: p.OccurredAt, SnapshotID: v.SnapshotID, Reason: v.Reason}
			// A start-time restoration is only needed for the active run.
			if p.RunID == "" {
				if err := r.commit(ctx, s, "", entry); err != nil {
					return nil, err
				}
				s.session.WorkspaceError = ""
			}
		case "run.waiting":
			state := s.runs[p.RunID]
			if state == nil {
				return nil, identity.ErrNotFound
			}
			if err := r.pause(ctx, s, state, p); err != nil {
				return nil, err
			}
			if len(s.events) > 0 && s.events[len(s.events)-1].EventID == p.EventID {
				items = append(items, s.events[len(s.events)-1])
			}
			continue
		case "run.finished":
			state := s.runs[p.RunID]
			if state == nil {
				return nil, identity.ErrNotFound
			}
			if err := r.finish(ctx, s, state, p); err != nil {
				return nil, err
			}
			if state.finished && s.events[len(s.events)-1].EventID == p.EventID {
				items = append(items, s.events[len(s.events)-1])
			}
			continue
		}
		items = append(items, s.append(p))
	}
	return items, nil
}

func (r *Runtime) summaryRow(s *conversation, id string, seq int64, subID, parentCallID string, sm trace.SubagentSummary) sessionlog.Summary {
	r.recordArchive(s, sm.ContentID, sm.Summary)
	return sessionlog.Summary{Header: sessionlog.Header{Seq: seq, Type: sessionlog.ContextSummary, Role: "assistant", RunID: id},
		SubagentID: subID, ParentCallID: parentCallID, EventID: sm.EventID, ContentID: sm.ContentID, Summary: sm.Summary}
}

func (r *Runtime) collectStepRecords(s *conversation, id, finalResponseEventID string) ([]any, *int64, int64, error) {
	steps := r.Recorder.Steps(id)
	subagents := r.Recorder.Subagents(id)
	subByParent := make(map[string][]trace.SubagentRecord)
	for _, rec := range subagents {
		subByParent[rec.ParentCallID] = append(subByParent[rec.ParentCallID], rec)
	}
	emittedSubs := make(map[string]bool)
	state := s.runs[id]
	var emitSubagent func(rec trace.SubagentRecord, seq *int64, batch *[]any)
	emitSubagent = func(rec trace.SubagentRecord, seq *int64, batch *[]any) {
		dedupKey := rec.SubagentID + ":" + rec.ParentCallID
		if emittedSubs[dedupKey] {
			return
		}
		emittedSubs[dedupKey] = true
		var subFinalSeq *int64
		summaries := rec.Summaries
		for i := 0; i <= len(rec.Steps); i++ {
			for len(summaries) > 0 && summaries[0].AfterSteps == i {
				sm := summaries[0]
				summaries = summaries[1:]
				*seq++
				*batch = append(*batch, r.summaryRow(s, id, *seq, rec.SubagentID, rec.ParentCallID, sm))
			}
			if i == len(rec.Steps) {
				break
			}
			st := rec.Steps[i]
			*seq++
			subRow := sessionlog.Step{
				Header:            sessionlog.Header{Seq: *seq, Type: sessionlog.ModelStep, Role: "assistant", RunID: id},
				SubagentID:        rec.SubagentID,
				ParentCallID:      rec.ParentCallID,
				Step:              st.Step,
				AttemptID:         st.AttemptID,
				RetryOf:           st.RetryOf,
				Purpose:           st.Purpose,
				StartedAt:         st.StartedAt,
				StartID:           st.StartID,
				EventID:           st.EventID,
				MessageID:         st.MessageID,
				ProjectionEventID: st.ProjectionEventID,
				Component:         st.Component,
				Context:           st.Context,
				NativeMessage:     st.NativeMessage,
				Model:             st.Model,
				Tools:             []sessionlog.Tool{},
			}
			for _, t := range st.Tools {
				r.recordSpilledOutputs(s, t.CallID, t.Result)
				r.recordToolImages(s, t.Result)
				subRow.Tools = append(subRow.Tools, sessionlog.Tool{
					Role:       "tool",
					ToolCallID: t.NativeCallID,
					CallID:     t.CallID,
					Name:       t.Name,
					Status:     t.Status,
					DurationMS: t.DurationMS,
					Result:     t.Result,
				})
			}
			*batch = append(*batch, subRow)
			if rec.FinalEventID != "" && st.EventID == rec.FinalEventID {
				subFinalSeq = ptr(*seq)
			}
			for _, t := range st.Tools {
				for _, nested := range subByParent[t.CallID] {
					emitSubagent(nested, seq, batch)
				}
			}
		}
		*seq++
		tools := rec.Tools
		if tools == nil {
			tools = []string{}
		}
		*batch = append(*batch, sessionlog.Subagent{
			Header:           sessionlog.Header{Seq: *seq, Type: sessionlog.SubagentRun, Role: "system", RunID: id},
			SubagentID:       rec.SubagentID,
			UserEventID:      rec.UserEventID,
			ParentCallID:     rec.ParentCallID,
			ParentSubagentID: rec.ParentSubagentID,
			Depth:            rec.Depth,
			SubagentRole:     rec.Role,
			Mode:             rec.Mode,
			Tools:            tools,
			Task:             rec.Task,
			Instructions:     rec.Instructions,
			AgentAlias:       rec.AgentAlias,
			AgentID:          rec.AgentID,
			VersionID:        rec.VersionID,
			ResumedFrom:      rec.ResumedFrom,
			StartedAt:        rec.StartedAt,
			FinishedAt:       rec.FinishedAt,
			DurationMS:       rec.DurationMS,
			Status:           rec.Status,
			Error:            rec.Error,
			SideEffect:       rec.SideEffect,
			StepsUsed:        rec.StepsUsed,
			FinalModelSeq:    subFinalSeq,
			TouchedFiles:     rec.TouchedFiles,
			Usage:            rec.Usage,
		})
		if state != nil && rec.Usage != nil {
			state.subagentUsage = append(state.subagentUsage, stepUsage(rec.Usage))
		}
	}
	starts := map[string]journal.Event{}
	replies := map[string]journal.Event{}
	artifacts := map[string]run.Artifact{}
	var summaries []journal.Event
	var memSyncs []journal.Event
	contexts := map[string]journal.ProjectionData{}
	for _, e := range s.events {
		if e.RunID != id {
			continue
		}
		switch e.Type {
		case "model.attempt.started":
			d := fromJSON[journal.AttemptData](e.Data)
			starts[d.ID] = e
		case "model.response.completed":
			d := fromJSON[journal.ResponseData](e.Data)
			replies[d.AttemptID] = e
		case "model.attempt.failed":
			d := fromJSON[journal.AttemptFailedData](e.Data)
			replies[d.AttemptID] = e
		case "artifact.published":
			d := fromJSON[run.Artifact](e.Data)
			artifacts[d.CallID] = d
		case "run.waiting":
			// Earlier steps and summaries were flushed when this run paused.
			summaries = nil
			memSyncs = nil
		case "context.summary.created":
			summaries = append(summaries, e)
		case "core.memory.sync.recorded":
			memSyncs = append(memSyncs, e)
		case "context.projected":
			contexts[e.EventID] = fromJSON[journal.ProjectionData](e.Data)
		}
	}
	seq := int64(len(s.records))
	var finalSeq *int64
	var batch []any
	emitSummaries := func(before int64) error {
		for (len(summaries) > 0 && summaries[0].Sequence < before) || (len(memSyncs) > 0 && memSyncs[0].Sequence < before) {
			pickSummary := len(summaries) > 0 && summaries[0].Sequence < before &&
				(len(memSyncs) == 0 || summaries[0].Sequence <= memSyncs[0].Sequence)
			if pickSummary {
				e := summaries[0]
				summaries = summaries[1:]
				d := fromJSON[journal.SummaryData](e.Data)
				raw, err := r.inlineBytes(s.session.SpaceID, d.ContentID)
				if err != nil {
					return err
				}
				sm := trace.SubagentSummary{EventID: e.EventID, ContentID: d.ContentID, Summary: fromJSON[run.ContextSummary](raw)}
				seq++
				batch = append(batch, r.summaryRow(s, id, seq, "", "", sm))
				continue
			}
			e := memSyncs[0]
			memSyncs = memSyncs[1:]
			d := fromJSON[journal.CoreMemorySyncData](e.Data)
			seq++
			batch = append(batch, sessionlog.MemorySync{
				Header:   sessionlog.Header{Seq: seq, Type: sessionlog.CoreMemorySync, Role: "system", RunID: id},
				EventID:  e.EventID,
				SyncedAt: e.OccurredAt,
				Mode:     d.Mode,
				Path:     d.Path,
				SHA256:   d.SHA256,
				Content:  d.Content,
			})
		}
		return nil
	}
	for _, step := range steps {
		start := starts[step.AttemptID]
		a := fromJSON[journal.AttemptData](start.Data)
		reply := replies[step.AttemptID]
		if start.EventID == "" || reply.EventID == "" {
			continue
		}
		if err := emitSummaries(start.Sequence); err != nil {
			return nil, nil, seq, err
		}
		seq++
		row := sessionlog.Step{Header: sessionlog.Header{Seq: seq, Type: sessionlog.ModelStep, Role: "assistant", RunID: id},
			Step: step.Step, AttemptID: step.AttemptID, RetryOf: step.RetryOf, Purpose: step.Purpose, StartedAt: step.StartedAt,
			StartID: start.EventID, EventID: reply.EventID, MessageID: a.MessageID, ProjectionEventID: a.ProjectionEventID,
			Model: step.Model, Tools: []sessionlog.Tool{}}
		var observation *run.ModelObservation
		if reply.Type == "model.response.completed" {
			resp := fromJSON[journal.ResponseData](reply.Data)
			observation = resp.Observation
			if raw, err := r.inlineBytes(s.session.SpaceID, resp.ContentID); err == nil {
				row.NativeMessage = fromJSON[run.Reply](raw).Message.Native
			}
		} else {
			observation = fromJSON[journal.AttemptFailedData](reply.Data).Observation
		}
		if observation != nil {
			row.Component = observation.Component
		}
		if projection, ok := contexts[a.ProjectionEventID]; ok {
			raw, err := r.inlineBytes(s.session.SpaceID, projection.ContentID)
			if err != nil {
				return nil, nil, seq, err
			}
			prepared := fromJSON[run.Prepared](raw)
			prepared.Messages, prepared.Tools = nil, nil
			row.Context = &prepared
			delete(contexts, a.ProjectionEventID)
		}
		for _, t := range step.Tools {
			tool := sessionlog.Tool{Role: "tool", ToolCallID: t.NativeCallID, CallID: t.CallID, Name: t.Name,
				Status: t.Status, DurationMS: t.DurationMS, Result: t.Result}
			if a, ok := artifacts[t.CallID]; ok {
				tool.Artifact = ptr(a)
				tool.ArtifactSize = s.blobs[a.ObjectID].Size
			}
			row.Tools = append(row.Tools, tool)
			r.storeTool(s, id+"/"+t.CallID, t)
			r.recordSpilledOutputs(s, t.CallID, t.Result)
			r.recordToolImages(s, t.Result)
		}
		batch = append(batch, row)
		if finalResponseEventID != "" && reply.EventID == finalResponseEventID {
			finalSeq = ptr(seq)
		}
		for _, t := range step.Tools {
			for _, rec := range subByParent[t.CallID] {
				emitSubagent(rec, &seq, &batch)
			}
		}
	}
	if err := emitSummaries(s.session.LastSequence + 1); err != nil {
		return nil, nil, seq, err
	}
	for _, rec := range subagents {
		emitSubagent(rec, &seq, &batch)
	}
	return batch, finalSeq, seq, nil
}

func (r *Runtime) waitingRecords(s *conversation, id string, event journal.Proposed) ([]any, sessionlog.Waiting, error) {
	w := fromJSON[journal.WaitingData](event.Data)
	state := s.runs[id]
	batch, _, seq, err := r.collectStepRecords(s, id, "")
	if err != nil {
		return nil, sessionlog.Waiting{}, err
	}
	waitRecord := sessionlog.Waiting{
		Header:         sessionlog.Header{Seq: seq + 1, Type: sessionlog.RunWaiting, Role: "system", RunID: id},
		EventID:        event.EventID,
		CallID:         w.Interaction.CallID,
		StepsCompleted: w.StepsCompleted,
		Interaction:    w.Interaction,
	}
	if state.view.WorkspaceSnapshotID != "" {
		snap := s.snapshots[state.view.WorkspaceSnapshotID]
		spec, err := r.snapshotRecord(s, snap)
		if err != nil {
			return nil, waitRecord, err
		}
		waitRecord.WorkspaceSnapshot = spec
	}
	return append(batch, waitRecord), waitRecord, nil
}

func (r *Runtime) pause(ctx context.Context, s *conversation, state *runState, event journal.Proposed) error {
	w := fromJSON[journal.WaitingData](event.Data)
	if state.view.Status == "waiting_input" && state.view.PendingInteraction != nil && state.view.PendingInteraction.CallID == w.Interaction.CallID {
		return nil
	}
	batch, waitRecord, err := r.waitingRecords(s, event.RunID, event)
	if err != nil {
		return err
	}
	if err := r.commit(ctx, s, waitRecord.RunID, batch...); err != nil {
		return err
	}
	_, err = r.DB.DB.ExecContext(ctx,
		"UPDATE runs SET status='waiting_input',owner_node_id=NULL,lease_expires_at=NULL,wait_expires_at=?,workspace_dirty=0 WHERE id=? AND session_id=?",
		waitRecord.Interaction.ExpiresAt, waitRecord.RunID, s.session.ID,
	)
	if err != nil {
		r.persistFailed(s, waitRecord.RunID, "waiting_index", waitRecord.Seq, err)
		return err
	}
	r.ForgetPrefetchedModel(waitRecord.RunID)
	r.deleteRunProgress(ctx, waitRecord.RunID)
	interaction := waitRecord.Interaction
	state.view.Status = "waiting_input"
	state.view.OwnerID = ""
	state.view.WorkspaceDirty = false
	state.view.PendingInteraction = &interaction
	if waitRecord.StepsCompleted > state.view.StepsCompleted {
		state.view.StepsCompleted = waitRecord.StepsCompleted
	}
	if waitRecord.WorkspaceSnapshot != nil {
		s.session.LatestSnapshotID = waitRecord.WorkspaceSnapshot.ID
	}
	s.append(waitingEvent(state.view, waitRecord))
	r.Recorder.Forget(waitRecord.RunID)
	return nil
}

func (r *Runtime) finishedRecords(s *conversation, id string, final journal.Proposed) ([]any, sessionlog.Finished, error) {
	f := fromJSON[journal.FinishData](final.Data)
	state := s.runs[id]
	end := sessionlog.Finished{Status: f.Status, StartedAt: state.view.StartedAt, FinishedAt: final.OccurredAt,
		Error: orNil(f.Error), Failure: f.FailureDetail, EventID: final.EventID, SnapshotError: f.SnapshotError}
	if end.StartedAt != nil {
		end.DurationMS = ptr(end.FinishedAt.Sub(*end.StartedAt).Milliseconds())
	}
	batch, finalSeq, seq, err := r.collectStepRecords(s, id, f.FinalResponseEventID)
	if err != nil {
		return nil, end, err
	}
	end.FinalModelSeq = finalSeq
	if state.view.WorkspaceSnapshotID != "" {
		snap := s.snapshots[state.view.WorkspaceSnapshotID]
		spec, err := r.snapshotRecord(s, snap)
		if err != nil {
			return nil, end, err
		}
		end.WorkspaceSnapshot = spec
	} else if state.view.WorkspaceCleanup && end.SnapshotError == "" {
		// A cleanup that ends before saving (for example, while queued) leaves the workspace blocked.
		end.SnapshotError = s.session.WorkspaceError
	}
	end.Header = sessionlog.Header{Seq: seq + 1, Type: sessionlog.RunFinished, Role: "system", RunID: id}
	return append(batch, end), end, nil
}

func (r *Runtime) finish(ctx context.Context, s *conversation, state *runState, event journal.Proposed) error {
	if state.final != nil {
		return r.publishSummary(ctx, s, state)
	}
	batch, end, err := r.finishedRecords(s, event.RunID, event)
	if err != nil {
		return err
	}
	err = r.commit(ctx, s, end.RunID, batch...)
	if int64(len(s.records)) == end.Seq {
		state.final = &end
		if err != nil {
			// The local terminal record is complete and the upload worker retries it.
			state.uploadFailure = true
			return nil
		}
	}
	if err != nil {
		return err
	}
	return r.updateSummary(ctx, s, state)
}

func (r *Runtime) publishSummary(ctx context.Context, s *conversation, state *runState) error {
	if state == nil || state.final == nil {
		return storage.ErrIntegrity
	}
	if err := r.uploadLocal(ctx, s); err != nil {
		if !state.uploadFailure {
			r.persistFailed(s, state.final.RunID, "upload", state.final.Seq, err)
			state.uploadFailure = true
		}
		return err
	}
	state.uploadFailure = false
	return r.updateSummary(ctx, s, state)
}

func (r *Runtime) updateSummary(ctx context.Context, s *conversation, state *runState) error {
	end := state.final
	code := ""
	if end.Error != nil {
		code = *end.Error
	}
	totalTokens := sumRunTotalTokens(s, state, end.RunID)
	_, err := r.DB.DB.ExecContext(ctx, "UPDATE runs SET status=?,error_code=?,started_at=?,finished_at=?,total_tokens=?,owner_node_id=NULL,lease_expires_at=NULL,wait_expires_at=NULL WHERE id=? AND session_id=?",
		end.Status, code, end.StartedAt, end.FinishedAt, totalTokens, end.RunID, s.session.ID)
	if err != nil {
		if !state.summaryFailure {
			r.persistFailed(s, end.RunID, "terminal_index", end.Seq, err)
			state.summaryFailure = true
		}
		return err
	}
	r.ForgetPrefetchedModel(end.RunID)
	r.deleteRunProgress(ctx, end.RunID)
	state.summaryFailure = false
	state.view.Status, state.view.Error, state.view.FinishedAt, state.view.SnapshotError, state.view.PendingInteraction = end.Status, code, ptr(end.FinishedAt), end.SnapshotError, nil
	state.view.WorkspaceDirty = false
	if end.FinalModelSeq != nil {
		state.view.FinalResponseEventID = fromJSON[sessionlog.Step](s.records[*end.FinalModelSeq-1]).EventID
	}
	s.session.WorkspaceError = run.NextSessionWorkspaceError(s.session.WorkspaceError, "run.finished", end.SnapshotError, end.WorkspaceSnapshot != nil, state.view.WorkspaceCleanup)
	if end.WorkspaceSnapshot != nil {
		s.session.LatestSnapshotID = end.WorkspaceSnapshot.ID
		state.view.WorkspaceSnapshotID = end.WorkspaceSnapshot.ID
	}
	if s.active == end.RunID {
		s.active = ""
	}
	if !state.finished {
		s.append(finishedEvent(state.view, *end))
	}
	if state.pendingSnapshotEvent != nil {
		ev := *state.pendingSnapshotEvent
		exists := false
		for i := len(s.events) - 1; i >= 0; i-- {
			if s.events[i].EventID == ev.EventID {
				exists = true
				break
			}
		}
		if !exists {
			s.append(ev)
		}
		state.pendingSnapshotEvent = nil
	}
	state.finished = true
	s.lastAccess = time.Now()
	if r.Recorder != nil {
		r.Recorder.Forget(end.RunID)
	}
	if r.Live != nil {
		r.Live.Finished(s.session.SpaceID, end.RunID)
	}
	// Flush any background deliveries buffered while this run was active, strictly
	// after run_finished inside the same distributed session lock critical section.
	if s.active == "" {
		_ = r.flushPendingDeliveriesLocked(ctx, s)
	}
	return nil
}

func (r *Runtime) snapshotRecord(s *conversation, snap storage.Snapshot) (*sessionlog.WorkspaceSnapshot, error) {
	raw, err := r.inlineBytes(s.session.SpaceID, snap.ManifestRef)
	if err != nil {
		return nil, err
	}
	ref, ok := s.blobs[snap.ObjectID]
	if !ok {
		return nil, storage.ErrIntegrity
	}
	return &sessionlog.WorkspaceSnapshot{ID: snap.ID, ArchiveSHA256: snap.SHA256, ArchiveSize: ref.Size,
		Manifest: fromJSON[storage.Manifest](raw)}, nil
}

// Explicit retry appends a workspace_snapshot_attached record to keep
// session.jsonl strictly append-only without rewriting the terminal line.
func (r *Runtime) attachSnapshot(ctx context.Context, s *conversation, state *runState, snap storage.Snapshot, event journal.Proposed) error {
	if state == nil || state.final == nil {
		return storage.ErrIntegrity
	}
	if state.pendingSnapshotEvent != nil && state.pendingSnapshotEvent.EventID == event.EventID {
		return r.publishSummary(ctx, s, state)
	}
	spec, err := r.snapshotRecord(s, snap)
	if err != nil {
		return err
	}
	f := *state.final
	entry := sessionlog.SnapshotAttached{
		Header:            sessionlog.Header{Seq: int64(len(s.records)) + 1, Type: sessionlog.WorkspaceSnapshotAttached, Role: "system", RunID: f.RunID},
		EventID:           event.EventID,
		OccurredAt:        event.OccurredAt,
		WorkspaceSnapshot: *spec,
	}
	err = r.commit(ctx, s, f.RunID, entry)
	if int64(len(s.records)) == entry.Seq {
		f.WorkspaceSnapshot, f.SnapshotError = spec, ""
		ev := event
		state.final, state.pendingSnapshotEvent = &f, &ev
		if err != nil {
			state.uploadFailure = true
			return err
		}
		state.uploadFailure = false
		return r.updateSummary(ctx, s, state)
	}
	return err
}

func (r *Runtime) Cleanup(s run.Snapshot) resource.CleanupStore {
	return &cleanup{Runtime: r, snapshot: s}
}
