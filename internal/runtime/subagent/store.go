// Package subagent runs isolated child ReAct executions inside a parent Run.
package subagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"

	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
)

type inlineBlob struct {
	object storage.Object
	raw    []byte
}

// memoryStore provides an isolated in-memory journal and inline content overlay
// for one Sub-Agent execution while falling back to the parent ContentStore for
// read-only shared resources (such as bound Skill packages).
type memoryStore struct {
	mu     sync.Mutex
	space  string
	sess   string
	events []journal.Event
	keys   map[string][]journal.Event
	inline map[string]inlineBlob
	parent *resource.ContentStore
}

func newMemoryStore(space, session string, parent *resource.ContentStore) *memoryStore {
	return &memoryStore{
		space:  space,
		sess:   session,
		keys:   make(map[string][]journal.Event),
		inline: make(map[string]inlineBlob),
		parent: parent,
	}
}

func (m *memoryStore) AppendEvents(ctx context.Context, _ string, batch journal.Batch) ([]journal.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if batch.SpaceID != m.space || batch.SessionID != m.sess {
		return nil, storage.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if batch.AppendKey != "" {
		if prev, ok := m.keys[batch.AppendKey]; ok {
			out := make([]journal.Event, len(prev))
			copy(out, prev)
			return out, nil
		}
	}
	if batch.ExpectedSequence != nil && *batch.ExpectedSequence != int64(len(m.events)) {
		return nil, storage.ErrConflict
	}
	committed := make([]journal.Event, 0, len(batch.Events))
	for _, p := range batch.Events {
		seq := int64(len(m.events)) + 1
		ev := journal.Event{
			SpaceID:   batch.SpaceID,
			SessionID: batch.SessionID,
			Sequence:  seq,
			Proposed:  p,
		}
		m.events = append(m.events, ev)
		committed = append(committed, ev)
	}
	if batch.AppendKey != "" {
		saved := make([]journal.Event, len(committed))
		copy(saved, committed)
		m.keys[batch.AppendKey] = saved
	}
	return committed, nil
}

func (m *memoryStore) ReadEvents(ctx context.Context, _, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	return m.read(ctx, space, session, "", after, through, limit)
}

func (m *memoryStore) ReadRunEvents(ctx context.Context, _, space, session, runID string, after int64, through *int64, limit int) (journal.Page, error) {
	return m.read(ctx, space, session, runID, after, through, limit)
}

func (m *memoryStore) read(ctx context.Context, space, session, runID string, after int64, through *int64, limit int) (journal.Page, error) {
	if err := ctx.Err(); err != nil {
		return journal.Page{}, err
	}
	if space != m.space || session != m.sess {
		return journal.Page{}, storage.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	top := int64(len(m.events))
	if through != nil && *through < top {
		top = *through
	}
	if limit <= 0 {
		limit = 100
	}
	page := journal.Page{Through: top, Next: after, Events: []journal.Event{}}
	for _, e := range m.events {
		if e.Sequence <= after {
			continue
		}
		if e.Sequence > top {
			break
		}
		if runID != "" && e.RunID != runID {
			continue
		}
		if len(page.Events) >= limit {
			page.HasMore = true
			break
		}
		page.Events = append(page.Events, e)
		page.Next = e.Sequence
	}
	return page, nil
}

func (m *memoryStore) Events() []journal.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]journal.Event, len(m.events))
	copy(out, m.events)
	return out
}

func (m *memoryStore) StoreInline(_ context.Context, o storage.Object, raw []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	buf := make([]byte, len(raw))
	copy(buf, raw)
	m.inline[o.ID] = inlineBlob{object: o, raw: buf}
	return nil
}

func (m *memoryStore) OpenInline(ctx context.Context, actor, space, id string) (storage.Object, io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return storage.Object{}, nil, err
	}
	m.mu.Lock()
	item, ok := m.inline[id]
	m.mu.Unlock()
	if ok {
		return item.object, io.NopCloser(bytes.NewReader(item.raw)), nil
	}
	if m.parent != nil && m.parent.Inline != nil {
		return m.parent.Inline.OpenInline(ctx, actor, space, id)
	}
	return storage.Object{}, nil, storage.ErrBlobNotFound
}

func (m *memoryStore) Raw(id string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.inline[id]
	if !ok {
		return nil, false
	}
	return item.raw, true
}

func (m *memoryStore) PutLocal(space, id, kind, media string, raw []byte) storage.Object {
	sum := sha256.Sum256(raw)
	o := storage.Object{
		SpaceID:   space,
		ID:        id,
		Kind:      kind,
		MediaType: media,
		Size:      int64(len(raw)),
		SHA256:    hex.EncodeToString(sum[:]),
		State:     "ready",
	}
	_ = m.StoreInline(context.Background(), o, raw)
	return o
}

func (m *memoryStore) ContentStore() *resource.ContentStore {
	if m.parent != nil {
		cs := *m.parent
		cs.Inline = m
		if cs.MaxBytes < 1 {
			cs.MaxBytes = 16 << 20
		}
		return &cs
	}
	return &resource.ContentStore{
		MaxBytes: 16 << 20,
		Inline:   m,
	}
}
