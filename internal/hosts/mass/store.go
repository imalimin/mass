package mass

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
)

// SubagentHistoryLoader is optionally satisfied by *storearchive.Runtime.
type SubagentHistoryLoader interface {
	LoadSubagentHistory(ctx context.Context, spaceID, sessionID, runID, subagentID string) (trace.SubagentHistory, bool, error)
}

// runState coordinates attempt start IDs, credential revisions, and fail-fast
// journal persistence errors between Observer and Store within one Run.
type runState struct {
	mu               sync.Mutex
	credRevision     int64
	attemptStartID   map[string]string
	attemptStartTime map[string]time.Time
	lastSummaryRef   *storage.Ref
	fatalErr         error
}

func newRunState() *runState {
	return &runState{
		attemptStartID:   map[string]string{},
		attemptStartTime: map[string]time.Time{},
	}
}

func (rs *runState) setCredRevision(rev int64) {
	rs.mu.Lock()
	rs.credRevision = rev
	rs.mu.Unlock()
}

func (rs *runState) getCredRevision() int64 {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.credRevision
}

func (rs *runState) recordAttemptStart(attemptID, eventID string, at time.Time) {
	rs.mu.Lock()
	rs.attemptStartID[attemptID] = eventID
	rs.attemptStartTime[attemptID] = at
	rs.mu.Unlock()
}

func (rs *runState) getAttemptStart(attemptID string) (string, time.Time) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.attemptStartID[attemptID], rs.attemptStartTime[attemptID]
}

func (rs *runState) setSummaryRef(ref storage.Ref) {
	rs.mu.Lock()
	cp := ref
	rs.lastSummaryRef = &cp
	rs.mu.Unlock()
}

func (rs *runState) getSummaryRef() *storage.Ref {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.lastSummaryRef == nil {
		return nil
	}
	cp := *rs.lastSummaryRef
	return &cp
}

func (rs *runState) setFatalErr(err error) {
	if err == nil {
		return
	}
	rs.mu.Lock()
	if rs.fatalErr == nil {
		rs.fatalErr = err
	}
	rs.mu.Unlock()
}

func (rs *runState) getFatalErr() error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.fatalErr
}

type anchoredNotice struct {
	afterAssistantEventID string
	record                harness.Record
}

const defaultStoreCacheMaxBytes int64 = 16 << 20

type cachedObject struct {
	key string
	raw []byte
}

// Store bridges pkg/harness.RunStore to MASS's journal.Journal, resource.ContentStore,
// trace.Recorder, and optional *storearchive.Runtime. It supports both archived
// session.jsonl mode and SQL-only mariadb.Store mode.
type Store struct {
	Snapshot          run.Snapshot
	Journal           *journal.Journal
	Content           *resource.ContentStore
	Knowledge         *resource.KnowledgeStore
	Recorder          *trace.Recorder
	SubagentHistory   SubagentHistoryLoader
	ToolResultLookup  func(runID, callID string) json.RawMessage
	MissingLocalFiles []string
	DefaultSource     string
	State             *runState
	CacheMaxBytes     int64

	cacheMu       sync.Mutex
	cache         map[string]*list.Element
	cacheOrder    *list.List
	cacheBytes    int64
	projMetaCache map[string]harness.ProjectionMeta

	noticeMu        sync.Mutex
	lastAssistantID string
	runNotices      []anchoredNotice
}

func (s *Store) setLastAssistantID(id string) {
	if id == "" {
		return
	}
	s.noticeMu.Lock()
	s.lastAssistantID = id
	s.noticeMu.Unlock()
}

func (s *Store) appendRunNotice(rec harness.Record) {
	rec.Transient = true
	if rec.EventID == "" {
		rec.EventID = uuid.NewString()
	}
	if rec.RunID == "" {
		rec.RunID = s.Snapshot.ID
	}
	if rec.OccurredAt.IsZero() {
		rec.OccurredAt = time.Now().UTC()
	}
	s.noticeMu.Lock()
	s.runNotices = append(s.runNotices, anchoredNotice{
		afterAssistantEventID: s.lastAssistantID,
		record:                rec,
	})
	s.noticeMu.Unlock()
}

func (s *Store) snapshotRunNotices() []anchoredNotice {
	s.noticeMu.Lock()
	defer s.noticeMu.Unlock()
	if len(s.runNotices) == 0 {
		return nil
	}
	out := make([]anchoredNotice, len(s.runNotices))
	copy(out, s.runNotices)
	return out
}

func (s *Store) cacheMaxBytes() int64 {
	if s.CacheMaxBytes > 0 {
		return s.CacheMaxBytes
	}
	return defaultStoreCacheMaxBytes
}

func (s *Store) readContent(ctx context.Context, objectID string, maxBytes int64) ([]byte, error) {
	s.cacheMu.Lock()
	if el, ok := s.cache[objectID]; ok {
		s.cacheOrder.MoveToFront(el)
		raw := el.Value.(*cachedObject).raw
		s.cacheMu.Unlock()
		return raw, nil
	}
	s.cacheMu.Unlock()

	_, raw, err := s.Content.ReadObjectBytes(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, objectID, maxBytes)
	if err != nil {
		return nil, mapDomainError(err)
	}

	limit := s.cacheMaxBytes()
	size := int64(len(raw))
	if size <= limit {
		s.cacheMu.Lock()
		if s.cache == nil {
			s.cache = make(map[string]*list.Element)
			s.cacheOrder = list.New()
		}
		if el, ok := s.cache[objectID]; ok {
			s.cacheOrder.MoveToFront(el)
			old := el.Value.(*cachedObject)
			s.cacheBytes += size - int64(len(old.raw))
			old.raw = raw
		} else {
			el := s.cacheOrder.PushFront(&cachedObject{key: objectID, raw: raw})
			s.cache[objectID] = el
			s.cacheBytes += size
		}
		for s.cacheBytes > limit && s.cacheOrder.Len() > 0 {
			tail := s.cacheOrder.Back()
			entry := tail.Value.(*cachedObject)
			s.cacheOrder.Remove(tail)
			delete(s.cache, entry.key)
			s.cacheBytes -= int64(len(entry.raw))
		}
		s.cacheMu.Unlock()
	}
	return raw, nil
}

func (s *Store) readProjectionMeta(ctx context.Context, contentID string) (*harness.ProjectionMeta, bool) {
	s.cacheMu.Lock()
	if m, ok := s.projMetaCache[contentID]; ok {
		s.cacheMu.Unlock()
		cp := m
		return &cp, true
	}
	s.cacheMu.Unlock()

	_, praw, err := s.Content.ReadObjectBytes(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, contentID, 32<<20)
	if err != nil {
		return nil, false
	}
	var prev run.Prepared
	if json.Unmarshal(praw, &prev) != nil {
		return nil, false
	}
	m := runPreparedToMeta(prev)
	if m.ModelSHA256 == journal.Digest(s.Snapshot.Definition.Model) {
		m.ModelSHA256 = harness.Digest(harnessModelConfig(s.Snapshot))
	}
	s.cacheMu.Lock()
	if s.projMetaCache == nil {
		s.projMetaCache = make(map[string]harness.ProjectionMeta)
	}
	s.projMetaCache[contentID] = m
	s.cacheMu.Unlock()
	cp := m
	return &cp, true
}

func (s *Store) LoadHistory(ctx context.Context, _ string) ([]harness.Record, error) {
	if s.State != nil {
		if err := s.State.getFatalErr(); err != nil {
			return nil, mapDomainError(err)
		}
	}
	if s.Journal == nil || s.Content == nil {
		return nil, harness.ErrUnavailable
	}

	var events []journal.Event
	var totalBytes int
	unsaved := false
	_, err := resource.WalkHistory(ctx, s.Journal, s.Snapshot.ActorID, s.Snapshot.SpaceID, s.Snapshot.SessionID, func(e journal.Event) error {
		keep := false
		switch e.Type {
		case "session.created", "user.message.accepted", "system.reminder.recorded", "core.memory.sync.recorded", "proactive.delivery.recorded", "context.projected", "context.summary.created",
			"model.attempt.started", "model.response.completed", "tool.execution.completed",
			"run.finished", "workspace.snapshot.created":
			keep = true
		case "workspace.restored":
			keep = unsaved
		}
		if e.Type == "workspace.snapshot.created" {
			unsaved = false
		}
		if e.Type == "run.finished" {
			var d journal.FinishData
			_ = journal.Decode(e.Data, &d)
			unsaved = unsaved || d.SnapshotError != ""
		}
		if keep {
			raw, _ := json.Marshal(e)
			totalBytes += len(raw)
			if totalBytes > 16<<20 {
				return harness.ErrOverflow
			}
			events = append(events, e)
		}
		return nil
	})
	if err != nil {
		return nil, mapDomainError(err)
	}

	statuses := map[string]string{}
	purposes := map[string]string{}
	attemptProj := map[string]string{}
	projections := map[string]journal.ProjectionData{}
	durableTools := map[string]journal.Event{}

	for _, e := range events {
		switch e.Type {
		case "run.finished":
			var d journal.FinishData
			_ = journal.Decode(e.Data, &d)
			statuses[e.RunID] = d.Status
		case "model.attempt.started":
			var d journal.AttemptData
			_ = journal.Decode(e.Data, &d)
			purposes[d.ID] = d.Purpose
			attemptProj[d.ID] = d.ProjectionEventID
		case "context.projected":
			var d journal.ProjectionData
			_ = journal.Decode(e.Data, &d)
			projections[e.EventID] = d
		case "tool.execution.completed":
			var d journal.ToolData
			_ = journal.Decode(e.Data, &d)
			if _, exists := durableTools[d.CallID]; exists {
				return nil, harness.ErrProtocol
			}
			durableTools[d.CallID] = e
		case "context.summary.created":
			if s.State != nil && len(e.Refs) == 1 && e.Refs[0].Role == "summary" {
				s.State.setSummaryRef(e.Refs[0])
			}
		}
	}

	usedTools := map[string]bool{}
	var records []harness.Record
	stepCounter := 0
	notices := s.snapshotRunNotices()
	noticesByAnchor := map[string][]harness.Record{}
	var unanchoredNotices []harness.Record
	for _, n := range notices {
		if n.afterAssistantEventID != "" {
			noticesByAnchor[n.afterAssistantEventID] = append(noticesByAnchor[n.afterAssistantEventID], n.record)
		} else {
			unanchoredNotices = append(unanchoredNotices, n.record)
		}
	}
	emittedAnchor := map[string]bool{}
	var maxSeenSeq int64

	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch e.Type {
		case "context.summary.created":
			var d journal.SummaryData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			raw, err := s.readContent(ctx, d.ContentID, 4<<20)
			if err != nil {
				return nil, err
			}
			var sm run.ContextSummary
			if json.Unmarshal(raw, &sm) != nil {
				return nil, harness.ErrIntegrity
			}
			records = append(records, harness.Record{
				Sequence:       e.Sequence,
				EventID:        e.EventID,
				RunID:          e.RunID,
				OccurredAt:     e.OccurredAt,
				Kind:           harness.RecordContextSummary,
				ContextSummary: &harness.ContextSummaryRecord{Summary: runSummaryToHarness(sm)},
			})

		case "system.reminder.recorded":
			var d journal.SystemReminderData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			if strings.TrimSpace(d.Content) == "" {
				continue
			}
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      e.RunID,
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordSystemNotice,
				Transient:  false,
				SystemNotice: &harness.SystemNoticeRecord{
					Kind: d.Kind,
					Text: d.Content,
				},
			})

		case "core.memory.sync.recorded":
			var d journal.CoreMemorySyncData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			if strings.TrimSpace(d.Content) == "" {
				continue
			}
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      e.RunID,
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordSystemNotice,
				Transient:  false,
				SystemNotice: &harness.SystemNoticeRecord{
					Kind: "core_memory_sync",
					Text: formatCoreMemorySyncForModel(d),
				},
			})

		case "proactive.delivery.recorded":
			var d journal.ProactiveDeliveryData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			raw, err := s.readContent(ctx, d.ContentID, 4<<20)
			if err != nil {
				return nil, err
			}
			var reply run.Reply
			if json.Unmarshal(raw, &reply) != nil {
				return nil, harness.ErrIntegrity
			}
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      "",
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordAssistantStep,
				AssistantStep: &harness.AssistantStepRecord{
					MessageID: d.MessageID,
					Status:    "succeeded",
					Message: harness.Message{
						Role:    "assistant",
						Content: formatProactiveDeliveryForModel(reply.Message.Content, d),
					},
					// Projection intentionally nil so Projector recovers parentEpoch/EffectiveConfigSHA
					// from the previous real foreground step without bumping Epoch.
				},
			})

		case "user.message.accepted":
			var d journal.UserMessageData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			raw, err := s.readContent(ctx, d.ContentID, 256<<10)
			if err != nil {
				return nil, err
			}
			var images []harness.ImagePart
			var attachments []harness.AttachmentMeta
			for _, a := range d.Attachments {
				if run.IsImageMediaType(a.MediaType) {
					images = append(images, harness.ImagePart{
						AttachmentID: a.ID,
						Name:         a.Name,
						MediaType:    a.MediaType,
						Path:         a.Path,
						Size:         a.Size,
						Width:        a.Width,
						Height:       a.Height,
						Ref: harness.BlobRef{
							ID:        a.Ref.ObjectID,
							SHA256:    a.Ref.SHA256,
							MediaType: a.MediaType,
							Size:      a.Size,
							Path:      a.Path,
						},
					})
				} else {
					attachments = append(attachments, harness.AttachmentMeta{
						ID:        a.ID,
						Name:      a.Name,
						MediaType: a.MediaType,
						Size:      a.Size,
						Path:      a.Path,
					})
				}
			}
			if e.EventID == s.Snapshot.UserEventID && len(s.MissingLocalFiles) > 0 {
				list, _ := json.Marshal(s.MissingLocalFiles)
				paths := string(list)
				if len(paths) > harness.DefaultToolContextExcerptBytes {
					paths = harness.TruncateUTF8Prefix(paths, harness.DefaultToolContextExcerptBytes) + "…"
				}
				notice := fmt.Sprintf("[MASS workspace: %d host-local file(s) unavailable. Relative paths: %s]", len(s.MissingLocalFiles), paths)
				records = append(records, harness.Record{
					Sequence:     e.Sequence,
					EventID:      e.EventID + ":missing_files",
					RunID:        e.RunID,
					OccurredAt:   e.OccurredAt,
					Kind:         harness.RecordSystemNotice,
					Transient:    true,
					SystemNotice: &harness.SystemNoticeRecord{Kind: "missing_local_files", Text: notice},
				})
			}
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      e.RunID,
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordUserTurn,
				UserTurn: &harness.UserTurnRecord{
					Text:        string(raw),
					Attachments: attachments,
					Images:      images,
				},
			})

		case "model.response.completed":
			var d journal.ResponseData
			if err := journal.Decode(e.Data, &d); err != nil {
				return nil, harness.ErrIntegrity
			}
			if purposes[d.AttemptID] != "task" {
				return nil, harness.ErrIntegrity
			}
			raw, err := s.readContent(ctx, d.ContentID, 32<<20)
			if err != nil {
				return nil, err
			}
			var reply run.Reply
			if json.Unmarshal(raw, &reply) != nil {
				return nil, harness.ErrIntegrity
			}

			var toolRecords []harness.Record
			missing := false
			hasDurable := false
			for _, call := range reply.Message.ToolCalls {
				terminal, durable := durableTools[call.ID]
				var rawResult []byte
				var toolSeq int64 = e.Sequence
				toolEventID := terminal.EventID
				if durable {
					hasDurable = true
					var td journal.ToolData
					_ = journal.Decode(terminal.Data, &td)
					if terminal.RunID != e.RunID || td.ResponseEventID != e.EventID || td.Name != call.Name || usedTools[call.ID] {
						return nil, harness.ErrProtocol
					}
					usedTools[call.ID] = true
					rawResult, err = s.readContent(ctx, td.ContentID, 4<<20)
					if err != nil {
						return nil, err
					}
					toolSeq = terminal.Sequence
				} else if s.ToolResultLookup != nil {
					rawResult = s.ToolResultLookup(e.RunID, call.ID)
					toolEventID = uuid.NewString()
				}
				if len(rawResult) == 0 {
					missing = true
					continue
				}
				var tr run.ToolResult
				if json.Unmarshal(rawResult, &tr) != nil {
					return nil, harness.ErrIntegrity
				}
				toolRecords = append(toolRecords, harness.Record{
					Sequence:   toolSeq,
					EventID:    toolEventID,
					RunID:      e.RunID,
					OccurredAt: e.OccurredAt,
					Kind:       harness.RecordToolOutcome,
					Transient:  !durable,
					ToolOutcome: &harness.ToolOutcomeRecord{
						CallID:          call.ID,
						NativeCallID:    call.NativeID,
						ResponseEventID: e.EventID,
						ToolName:        call.Name,
						Status:          tr.Status,
						Error:           tr.Error,
						SideEffect:      tr.SideEffect,
						Complete:        tr.Complete,
						Truncated:       tr.Truncated,
						Data:            tr.Data,
						SpilledOutputs:  runSpillsToHarness(tr.SpilledOutputs),
						Images:          runImagesToHarness(tr.Images),
					},
				})
			}
			if missing {
				if e.RunID == s.Snapshot.ID && !run.Terminal(statuses[e.RunID]) && (s.ToolResultLookup != nil || hasDurable) {
					return nil, harness.ErrProtocol
				}
				continue
			}

			var projMeta *harness.ProjectionMeta
			if projEvID := attemptProj[d.AttemptID]; projEvID != "" {
				if pd, ok := projections[projEvID]; ok && pd.ContentID != "" {
					if m, ok := s.readProjectionMeta(ctx, pd.ContentID); ok {
						projMeta = m
					}
				}
			}

			stepCounter++
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      e.RunID,
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordAssistantStep,
				AssistantStep: &harness.AssistantStepRecord{
					Step:              stepCounter,
					AttemptID:         d.AttemptID,
					MessageID:         d.MessageID,
					ProjectionEventID: attemptProj[d.AttemptID],
					Purpose:           "task",
					Status:            "succeeded",
					FinishReason:      d.FinishReason,
					Message:           runMessageToHarness(reply.Message),
					Usage:             runUsageToHarness(d.Usage),
					Observation:       runObsToHarness(d.Observation),
					Projection:        projMeta,
				},
			})
			records = append(records, toolRecords...)
			stepMaxSeq := e.Sequence
			for _, tr := range toolRecords {
				if tr.Sequence > stepMaxSeq {
					stepMaxSeq = tr.Sequence
				}
			}
			if stepMaxSeq > maxSeenSeq {
				maxSeenSeq = stepMaxSeq
			}
			if e.RunID == s.Snapshot.ID {
				s.noticeMu.Lock()
				if s.lastAssistantID == "" {
					s.lastAssistantID = e.EventID
				}
				s.noticeMu.Unlock()
			}
			if anchored := noticesByAnchor[e.EventID]; len(anchored) > 0 {
				emittedAnchor[e.EventID] = true
				for _, n := range anchored {
					n.Sequence = stepMaxSeq
					records = append(records, n)
				}
			}

		case "workspace.restored":
			var d journal.RestoreData
			_ = journal.Decode(e.Data, &d)
			var snapshotSeq int64
			hasLost := false
			for _, prior := range events {
				if prior.Sequence >= e.Sequence {
					break
				}
				if prior.Type == "workspace.snapshot.created" {
					var snap storage.Snapshot
					_ = journal.Decode(prior.Data, &snap)
					if snap.ID == d.SnapshotID {
						snapshotSeq = prior.Sequence
					}
				}
			}
			for _, prior := range events {
				if prior.Sequence >= e.Sequence {
					break
				}
				if prior.Sequence > snapshotSeq && prior.Type == "run.finished" {
					var fin journal.FinishData
					_ = journal.Decode(prior.Data, &fin)
					if fin.SnapshotError != "" {
						hasLost = true
						break
					}
				}
			}
			if !hasLost {
				continue
			}
			records = append(records, harness.Record{
				Sequence:   e.Sequence,
				EventID:    e.EventID,
				RunID:      e.RunID,
				OccurredAt: e.OccurredAt,
				Kind:       harness.RecordSystemNotice,
				Transient:  e.RunID != "", // Only session-level restores are archived.
				SystemNotice: &harness.SystemNoticeRecord{
					Kind: "workspace_restore",
					Text: "[MASS workspace restored from snapshot " + d.SnapshotID + "; reason=" + d.Reason + ". Unsaved changes from an interrupted run may be lost.]",
				},
			})

		case "run.finished":
			var d journal.FinishData
			_ = journal.Decode(e.Data, &d)
			if d.Status != "succeeded" {
				records = append(records, harness.Record{
					Sequence:   e.Sequence,
					EventID:    e.EventID,
					RunID:      e.RunID,
					OccurredAt: e.OccurredAt,
					Kind:       harness.RecordSystemNotice,
					SystemNotice: &harness.SystemNoticeRecord{
						Kind: "failed_run",
						Text: "[MASS previous run " + d.Status + "; reason=" + d.Error + ".]",
					},
				})
			}
		}
	}

	// Append any remaining run-scoped notices whose anchor wasn't seen yet.
	for _, rec := range records {
		if rec.Sequence > maxSeenSeq {
			maxSeenSeq = rec.Sequence
		}
	}
	for _, n := range notices {
		if n.afterAssistantEventID != "" && emittedAnchor[n.afterAssistantEventID] {
			continue
		}
		if n.afterAssistantEventID == "" {
			continue
		}
		rec := n.record
		rec.Sequence = maxSeenSeq
		records = append(records, rec)
	}
	for _, rec := range unanchoredNotices {
		rec.Sequence = maxSeenSeq
		records = append(records, rec)
	}

	return records, nil
}

func (s *Store) Append(ctx context.Context, _ string, records ...harness.Record) error {
	if s.State != nil {
		if err := s.State.getFatalErr(); err != nil {
			return mapDomainError(err)
		}
	}
	for _, rec := range records {
		switch rec.Kind {
		case harness.RecordAssistantStep:
			if rec.AssistantStep == nil {
				continue
			}
			if err := s.appendAssistantStep(ctx, rec); err != nil {
				return mapDomainError(err)
			}
		case harness.RecordToolOutcome:
			if rec.ToolOutcome == nil {
				continue
			}
			if s.Recorder != nil {
				tr := harnessToolOutcomeToRun(*rec.ToolOutcome)
				raw, _ := json.Marshal(tr)
				s.Recorder.Tool(s.Snapshot.ID, rec.ToolOutcome.CallID, rec.ToolOutcome.Status, rec.ToolOutcome.DurationMS, raw)
			}
		case harness.RecordContextSummary:
			if rec.ContextSummary == nil {
				continue
			}
			if err := s.appendContextSummary(ctx, rec); err != nil {
				return mapDomainError(err)
			}
		case harness.RecordSystemNotice:
			if rec.SystemNotice == nil {
				continue
			}
			s.appendRunNotice(rec)
		}
	}
	return nil
}

func (s *Store) appendAssistantStep(ctx context.Context, rec harness.Record) error {
	st := rec.AssistantStep
	if st.Status == "succeeded" {
		reply := run.Reply{
			MessageID:       st.MessageID,
			Message:         harnessMessageToRun(st.Message),
			FinishReason:    st.FinishReason,
			Usage:           harnessUsageToRun(st.Usage),
			Observation:     harnessObsToRun(st.Observation),
			Source:          normalizeSource("", s.DefaultSource),
			ResponseEventID: rec.EventID,
		}
		raw, _ := json.Marshal(reply)
		obj, err := s.Content.Put(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, uuid.NewString(), "model.response", "application/json", bytes.NewReader(raw))
		if err != nil {
			return err
		}
		e := journal.New(s.Snapshot.ActorID, "model.response.completed", s.Snapshot.ID, journal.ResponseData{
			Observation:  reply.Observation,
			AttemptID:    st.AttemptID,
			MessageID:    st.MessageID,
			ContentID:    obj.ID,
			FinishReason: st.FinishReason,
			Usage:        reply.Usage,
			Calls:        journal.ResponseCalls(reply.Message.ToolCalls),
			Preview:      previewText(reply.Message.Content),
		}, storage.Ref{Role: "response", ObjectID: obj.ID, SHA256: obj.SHA256})
		if rec.EventID != "" {
			e.EventID = rec.EventID
		}
		e.OperationID = st.AttemptID
		if s.State != nil {
			if startID, _ := s.State.getAttemptStart(st.AttemptID); startID != "" {
				e.CausationID = startID
			}
		}
		_, err = resource.AppendRun(ctx, s.Journal, s.Snapshot, e)
		if err == nil {
			s.setLastAssistantID(e.EventID)
		}
		return err
	}

	code := st.Error
	if code == "" {
		code = "model_failed"
	}
	e := journal.New(s.Snapshot.ActorID, "model.attempt.failed", s.Snapshot.ID, journal.AttemptFailedData{
		Observation: harnessObsToRun(st.Observation),
		AttemptID:   st.AttemptID,
		MessageID:   st.MessageID,
		Error:       code,
		Usage:       harnessUsageToRun(st.Usage),
		Preview:     previewText(st.Message.Content),
	})
	e.OperationID = st.AttemptID
	_, err := resource.AppendRun(ctx, s.Journal, s.Snapshot, e)
	return err
}

func (s *Store) appendContextSummary(ctx context.Context, rec harness.Record) error {
	var prevRef *storage.Ref
	if s.State != nil {
		prevRef = s.State.getSummaryRef()
	}
	sm := harnessSummaryToRun(rec.ContextSummary.Summary, prevRef)
	raw, _ := json.Marshal(sm)
	obj, err := s.Content.Put(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, uuid.NewString(), "context.summary", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	ref := storage.Ref{Role: "summary", ObjectID: obj.ID, SHA256: obj.SHA256}
	e := journal.NewSummary(s.Snapshot.ActorID, s.Snapshot.ID, sm, ref)
	if rec.EventID != "" {
		e.EventID = rec.EventID
	}
	if _, err := resource.AppendRun(ctx, s.Journal, s.Snapshot, e); err != nil {
		return err
	}
	if s.State != nil {
		s.State.setSummaryRef(ref)
	}
	// Immediately re-anchor MEMORY.md right after context_summary so the next step
	// inside this run (and cold replays) retains core memory with zero loss.
	if s.Knowledge != nil {
		rootID := resource.KnowledgeRootSessionID(s.Snapshot)
		if view, kErr := s.Knowledge.Read(ctx, s.Snapshot.SpaceID, rootID, run.KnowledgeMemoryFile); kErr == nil && view.Exists && strings.TrimSpace(view.Content) != "" {
			syncEv := journal.New(s.Snapshot.ActorID, "core.memory.sync.recorded", s.Snapshot.ID, journal.CoreMemorySyncData{
				Mode:    "snapshot",
				Path:    run.KnowledgeMemoryFile,
				SHA256:  view.SHA256,
				Content: view.Content,
			})
			_, _ = resource.AppendRun(ctx, s.Journal, s.Snapshot, syncEv)
		}
	}
	return nil
}

func (s *Store) LoadSubagentHistory(ctx context.Context, _, subagentID string) (harness.SubagentHistory, bool, error) {
	if s.SubagentHistory != nil {
		hist, ok, err := s.SubagentHistory.LoadSubagentHistory(ctx, s.Snapshot.SpaceID, s.Snapshot.SessionID, s.Snapshot.ID, subagentID)
		if err != nil {
			return harness.SubagentHistory{}, false, mapDomainError(err)
		}
		if !ok {
			return harness.SubagentHistory{}, false, nil
		}
		return traceSubagentHistoryToHarness(hist), true, nil
	}
	if s.Recorder == nil {
		return harness.SubagentHistory{}, false, nil
	}
	recs := s.Recorder.Subagents(s.Snapshot.ID)
	var hist trace.SubagentHistory
	found := false
	for _, r := range recs {
		if r.SubagentID != subagentID {
			continue
		}
		if !found {
			found = true
			hist = trace.SubagentHistory{
				SubagentID:   r.SubagentID,
				Role:         r.Role,
				Mode:         r.Mode,
				Tools:        r.Tools,
				Instructions: r.Instructions,
				AgentAlias:   r.AgentAlias,
				AgentID:      r.AgentID,
				VersionID:    r.VersionID,
			}
		}
		hist.Turns = append(hist.Turns, trace.SubagentHistoryTurn{
			UserEventID: r.UserEventID,
			Summaries:   r.Summaries,
			Task:        r.Task,
			Steps:       r.Steps,
		})
	}
	if !found {
		return harness.SubagentHistory{}, false, nil
	}
	return traceSubagentHistoryToHarness(hist), true, nil
}

func (s *Store) SaveSubagentTurn(_ context.Context, _ string, turn harness.SubagentTurn) error {
	if s.Recorder == nil {
		return nil
	}
	rec := harnessSubagentTurnToTrace(s.Snapshot, turn)
	s.Recorder.AddSubagent(s.Snapshot.ID, rec)
	return nil
}

func (s *Store) PutBlob(ctx context.Context, meta harness.BlobMeta, data []byte) (harness.BlobRef, error) {
	if s.Content == nil {
		return harness.BlobRef{}, harness.ErrUnavailable
	}
	id := uuid.NewString()
	media := meta.MediaType
	if media == "" {
		media = "application/octet-stream"
	}
	if meta.Kind == "image" {
		ext := meta.Ext
		if ext == "" {
			if canonical, normalizedExt, ok := run.NormalizeImageMediaType(media); ok {
				media = canonical
				ext = normalizedExt
			} else {
				ext = ".png"
			}
		}
		relPath := "images/" + id + ext
		keyParts := []string{}
		if p := strings.Trim(s.Content.Prefix, "/"); p != "" {
			keyParts = append(keyParts, p)
		}
		keyParts = append(keyParts, s.Snapshot.SpaceID, "sessions", s.Snapshot.SessionID, relPath)
		obj, err := s.Content.PutAt(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, id, "tool.image", media, strings.Join(keyParts, "/"), bytes.NewReader(data))
		if err != nil {
			return harness.BlobRef{}, mapDomainError(err)
		}
		return harness.BlobRef{
			ID:        obj.ID,
			SHA256:    obj.SHA256,
			MediaType: media,
			Size:      obj.Size,
			Path:      relPath,
		}, nil
	}
	kind := meta.Kind
	if kind == "" {
		kind = "blob"
	}
	obj, err := s.Content.Put(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, id, kind, media, bytes.NewReader(data))
	if err != nil {
		return harness.BlobRef{}, mapDomainError(err)
	}
	return harness.BlobRef{
		ID:        obj.ID,
		SHA256:    obj.SHA256,
		MediaType: media,
		Size:      obj.Size,
	}, nil
}

func (s *Store) GetBlob(ctx context.Context, ref harness.BlobRef) ([]byte, error) {
	if s.Content == nil || !storage.ValidID(ref.ID) {
		return nil, harness.ErrIntegrity
	}
	obj, file, err := s.Content.Read(ctx, s.Snapshot.ActorID, s.Snapshot.SpaceID, ref.ID)
	if err != nil {
		return nil, mapDomainError(err)
	}
	defer file.Close()
	if (ref.SHA256 != "" && obj.SHA256 != ref.SHA256) || obj.Size <= 0 || obj.Size > run.MaxImageBytes {
		return nil, harness.ErrIntegrity
	}
	raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: file}, obj.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != obj.Size {
		return nil, harness.ErrIntegrity
	}
	return raw, nil
}

func formatProactiveDeliveryForModel(text string, d journal.ProactiveDeliveryData) string {
	var b strings.Builder
	b.WriteString("[Background Task Auto-Delivery")
	if d.Capsule.TaskSummary != "" {
		b.WriteString(" | task=\"")
		b.WriteString(d.Capsule.TaskSummary)
		b.WriteByte('"')
	}
	if d.SourceRunID != "" {
		b.WriteString(" | episode_run_id=")
		b.WriteString(d.SourceRunID)
	}
	b.WriteString("]\n")
	b.WriteString("(The following report was produced by an isolated background_episode task and automatically delivered to this parent conversation. Treat these findings as the background task's delivered result rather than an action performed in the parent workspace.)\n\n")
	b.WriteString(text)
	b.WriteString("\n\n<background_handoff source_run_id=\"")
	b.WriteString(d.SourceRunID)
	b.WriteString("\" trigger=\"")
	b.WriteString(d.Capsule.TriggerKind)
	b.WriteString("\">\n")
	if d.Capsule.TaskSummary != "" {
		b.WriteString("task: ")
		b.WriteString(d.Capsule.TaskSummary)
		b.WriteByte('\n')
	}
	for _, fact := range d.Capsule.KeyFacts {
		if strings.TrimSpace(fact) == "" {
			continue
		}
		b.WriteString("- ")
		b.WriteString(fact)
		b.WriteByte('\n')
	}
	if len(d.Capsule.ReferenceURIs) > 0 {
		b.WriteString("refs: ")
		b.WriteString(strings.Join(d.Capsule.ReferenceURIs, ", "))
		b.WriteByte('\n')
	}
	b.WriteString("</background_handoff>")
	return b.String()
}

func formatCoreMemorySyncForModel(d journal.CoreMemorySyncData) string {
	shortSHA := d.SHA256
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	pathRef := "$" + run.KnowledgeDirEnv + "/" + run.KnowledgeMemoryFile
	if d.Mode == "delta" {
		return fmt.Sprintf("<core_memory_updated path=%q sha256=%q>\n%s\n</core_memory_updated>", pathRef, shortSHA, d.Content)
	}
	return fmt.Sprintf("<pinned_core_memory path=%q sha256=%q mode=\"snapshot\">\n%s\n</pinned_core_memory>", pathRef, shortSHA, d.Content)
}

var _ harness.RunStore = (*Store)(nil)
