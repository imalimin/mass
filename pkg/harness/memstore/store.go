// Package memstore provides an in-memory RunStore supporting main conversation
// history, cross-turn sub-agent history, and binary blobs (with optional parent
// fallback for read-only blobs).
package memstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sync"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
)

type blobEntry struct {
	ref  core.BlobRef
	data []byte
}

// Store is a concurrency-safe in-memory implementation of core.RunStore.
type Store struct {
	mu        sync.RWMutex
	parent    core.RunStore
	sessions  map[string][]core.Record
	subagents map[string]map[string]*core.SubagentHistory
	blobs     map[string]blobEntry
}

// New creates an empty standalone in-memory RunStore.
func New() *Store {
	return NewWithParent(nil)
}

// NewWithParent creates an isolated in-memory RunStore that falls back to parent
// when GetBlob does not find a locally stored blob (used by sub-agents).
func NewWithParent(parent core.RunStore) *Store {
	return &Store{
		parent:    parent,
		sessions:  make(map[string][]core.Record),
		subagents: make(map[string]map[string]*core.SubagentHistory),
		blobs:     make(map[string]blobEntry),
	}
}

func (s *Store) LoadHistory(ctx context.Context, sessionID string) ([]core.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.sessions[sessionID]
	out := make([]core.Record, len(src))
	copy(out, src)
	return out, nil
}

func (s *Store) Append(ctx context.Context, sessionID string, records ...core.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.sessions[sessionID]
	for _, rec := range records {
		if rec.EventID == "" {
			rec.EventID = uuid.NewString()
		}
		if rec.Sequence <= 0 {
			rec.Sequence = int64(len(list)) + 1
		}
		list = append(list, rec)
	}
	s.sessions[sessionID] = list
	return nil
}

func (s *Store) LoadSubagentHistory(ctx context.Context, sessionID, subagentID string) (core.SubagentHistory, bool, error) {
	if err := ctx.Err(); err != nil {
		return core.SubagentHistory{}, false, err
	}
	s.mu.RLock()
	if bySub := s.subagents[sessionID]; bySub != nil {
		if hist, ok := bySub[subagentID]; ok {
			out := cloneSubagentHistory(*hist)
			s.mu.RUnlock()
			return out, true, nil
		}
	}
	parent := s.parent
	s.mu.RUnlock()
	if parent != nil {
		return parent.LoadSubagentHistory(ctx, sessionID, subagentID)
	}
	return core.SubagentHistory{}, false, nil
}

func (s *Store) SaveSubagentTurn(ctx context.Context, sessionID string, turn core.SubagentTurn) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if turn.SubagentID == "" {
		return core.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	bySub := s.subagents[sessionID]
	if bySub == nil {
		bySub = make(map[string]*core.SubagentHistory)
		s.subagents[sessionID] = bySub
	}
	hist := bySub[turn.SubagentID]
	if hist == nil {
		hist = &core.SubagentHistory{
			SubagentID:   turn.SubagentID,
			Role:         turn.Role,
			Mode:         turn.Mode,
			Tools:        append([]string(nil), turn.Tools...),
			Instructions: turn.Instructions,
			AgentAlias:   turn.AgentAlias,
			AgentID:      turn.AgentID,
			VersionID:    turn.VersionID,
		}
		bySub[turn.SubagentID] = hist
	}
	turnCopy := turn
	turnCopy.Tools = append([]string(nil), turn.Tools...)
	turnCopy.TouchedFiles = append([]string(nil), turn.TouchedFiles...)
	turnCopy.Records = append([]core.Record(nil), turn.Records...)
	turnCopy.Summaries = append([]core.ContextSummaryRecord(nil), turn.Summaries...)
	hist.Turns = append(hist.Turns, turnCopy)
	return nil
}

func (s *Store) PutBlob(ctx context.Context, meta core.BlobMeta, data []byte) (core.BlobRef, error) {
	if err := ctx.Err(); err != nil {
		return core.BlobRef{}, err
	}
	sum := sha256.Sum256(data)
	id := uuid.NewString()
	ext := meta.Ext
	if ext == "" && meta.MediaType != "" {
		if _, normExt, ok := core.NormalizeImageMediaType(meta.MediaType); ok {
			ext = normExt
		}
	}
	relPath := ""
	if meta.Kind == "image" && ext != "" {
		relPath = path.Join(core.ImageDirName, id+ext)
	}
	ref := core.BlobRef{
		ID:        id,
		SHA256:    hex.EncodeToString(sum[:]),
		MediaType: meta.MediaType,
		Size:      int64(len(data)),
		Path:      relPath,
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	s.mu.Lock()
	s.blobs[id] = blobEntry{ref: ref, data: buf}
	s.mu.Unlock()
	return ref, nil
}

func (s *Store) GetBlob(ctx context.Context, ref core.BlobRef) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	entry, ok := s.blobs[ref.ID]
	parent := s.parent
	s.mu.RUnlock()
	if ok {
		if ref.SHA256 != "" && entry.ref.SHA256 != ref.SHA256 {
			return nil, core.ErrIntegrity
		}
		out := make([]byte, len(entry.data))
		copy(out, entry.data)
		return out, nil
	}
	if parent != nil {
		return parent.GetBlob(ctx, ref)
	}
	return nil, core.ErrBlobNotFound
}

func cloneSubagentHistory(h core.SubagentHistory) core.SubagentHistory {
	out := h
	out.Tools = append([]string(nil), h.Tools...)
	out.Turns = make([]core.SubagentTurn, len(h.Turns))
	for i, t := range h.Turns {
		tc := t
		tc.Tools = append([]string(nil), t.Tools...)
		tc.TouchedFiles = append([]string(nil), t.TouchedFiles...)
		tc.Records = append([]core.Record(nil), t.Records...)
		tc.Summaries = append([]core.ContextSummaryRecord(nil), t.Summaries...)
		out.Turns[i] = tc
	}
	return out
}

var _ core.RunStore = (*Store)(nil)
