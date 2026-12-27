package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/transport/agui"
	"github.com/imalimin/mass/tests/fakes"
)

func TestSkillUsageAndDescriptionsUseSingleAuthInArchiveCatalog(t *testing.T) {
	ctx := t.Context()
	space := storage.NewShortID()
	blobs := fakes.NewBlobs()
	var authCalls atomic.Int32
	objects := &Objects{
		Authorize: func(context.Context, string, string, bool) error {
			authCalls.Add(1)
			return nil
		},
	}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: 8 << 20}
	model := identity.Model{
		ID: "00000000-0000-4000-8000-000000000001", Name: "fixture", Provider: "ark",
		ModelID: "fixture", BaseURL: identity.ArkEndpoint, ContextWindow: 32768, MaxOutputTokens: 4096, Enabled: true,
	}
	repo := &Catalog{
		Blobs:   blobs,
		Prefix:  "test",
		Objects: objects,
		Content: content,
		Model:   func(context.Context, string, string, string) (identity.Model, error) { return model, nil },
		Audit:   func(context.Context, string, string, string, string) error { return nil },
	}
	objects.Lookups = []ObjectLookup{repo.Lookup}
	svc := &catalog.Service{Repo: repo, Content: content}

	// Create 6 skills: 4 published (one with 3 versions for SkillUsage) + 2 draft-only.
	skillIDs := make([]string, 0, 6)
	var targetSkillID string
	for i := range 6 {
		name := fmt.Sprintf("skill-%d", i)
		desc := fmt.Sprintf("Description for %s", name)
		md := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n# %s\n", name, desc, name)
		d, err := svc.Create(ctx, "actor", space, "skill", name)
		if err != nil {
			t.Fatal(err)
		}
		d, err = svc.Save(ctx, "actor", space, "skill", d.ID, d.Revision, catalog.Document{Markdown: md})
		if err != nil {
			t.Fatal(err)
		}
		if i < 4 {
			if _, err := svc.Publish(ctx, "actor", space, "skill", d.ID, "v1", d.Revision, false); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 {
			targetSkillID = d.ID
			for v := 2; v <= 3; v++ {
				d, err = svc.Save(ctx, "actor", space, "skill", d.ID, d.Revision, catalog.Document{Markdown: md + fmt.Sprintf("\nv%d\n", v)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.Publish(ctx, "actor", space, "skill", d.ID, fmt.Sprintf("v%d", v), d.Revision, false); err != nil {
					t.Fatal(err)
				}
			}
		}
		skillIDs = append(skillIDs, d.ID)
	}

	// Create 5 agents referencing targetSkillID in draft + published version.
	for i := range 5 {
		a, err := svc.Create(ctx, "actor", space, "agent", fmt.Sprintf("agent-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		cfg := catalog.Config{
			SchemaVersion: 1, Name: a.Name, Model: model.ID,
			Skills: []catalog.SkillRef{{ID: targetSkillID, Version: "v1"}},
			Tools:  []string{"read_file"},
			Context: catalog.ContextConfig{
				MaxInputTokens: 20000, MaxTokens: 1024, Compression: "summary",
			},
		}
		cfg.Limits.MaxSteps, cfg.Limits.TimeoutSeconds = 5, 30
		rawCfg, _ := json.Marshal(cfg)
		a, err = svc.Save(ctx, "actor", space, "agent", a.ID, a.Revision, catalog.Document{Markdown: a.Name, ConfigYAML: string(rawCfg)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Publish(ctx, "actor", space, "agent", a.ID, "v1", a.Revision, false); err != nil {
			t.Fatal(err)
		}
	}

	// P1-1: SkillUsage across 5 agents and 3 skill versions must authorize exactly once.
	authCalls.Store(0)
	usage, err := svc.SkillUsage(ctx, "actor", space, targetSkillID)
	if err != nil {
		t.Fatalf("SkillUsage failed: %v", err)
	}
	if len(usage) != 5 {
		t.Fatalf("expected 5 referencing agents, got %d (%+v)", len(usage), usage)
	}
	for _, u := range usage {
		if !u.InDraft || len(u.Versions) != 1 || u.Versions[0] != "v1" {
			t.Fatalf("unexpected usage entry: %+v", u)
		}
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("SkillUsage authorized %d times, want 1", got)
	}

	// P1-2: SkillDescriptions across 6 skills (cold cache) must authorize exactly once.
	authCalls.Store(0)
	descs := svc.SkillDescriptions(ctx, "actor", space, skillIDs)
	if len(descs) != 6 {
		t.Fatalf("expected 6 descriptions, got %d (%+v)", len(descs), descs)
	}
	for i, id := range skillIDs {
		want := fmt.Sprintf("Description for skill-%d", i)
		if descs[id] != want {
			t.Fatalf("skill %s description = %q, want %q", id, descs[id], want)
		}
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("SkillDescriptions authorized %d times, want 1", got)
	}
}

type catchUpCountingDB struct {
	spaceID    string
	sessionID  string
	authCalls  atomic.Int32
	runLookups atomic.Int32
}

func (s *catchUpCountingDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *catchUpCountingDB) Driver() driver.Driver                        { return nil }
func (s *catchUpCountingDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *catchUpCountingDB) Close() error                                 { return nil }
func (s *catchUpCountingDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unexpected tx") }
func (s *catchUpCountingDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, errors.New("unexpected tx")
}

func (s *catchUpCountingDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM space_members"):
		s.authCalls.Add(1)
		return &catchUpRows{cols: []string{"is_owner"}, data: [][]driver.Value{{true}}}, nil
	case strings.Contains(query, "FROM runs r JOIN sessions s"):
		s.runLookups.Add(1)
		return &catchUpRows{cols: []string{"space_id", "id"}, data: [][]driver.Value{{s.spaceID, s.sessionID}}}, nil
	case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
		return &catchUpRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(0), "title", nil}}}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

type catchUpRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *catchUpRows) Columns() []string { return r.cols }
func (r *catchUpRows) Close() error      { return nil }
func (r *catchUpRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestCatchUpAuthorizesOnceAcrossMultiPageEvents(t *testing.T) {
	space := storage.NewShortID()
	session := storage.NewShortID()
	runID := storage.NewShortID()
	actor := uuid.NewString()

	stub := &catchUpCountingDB{spaceID: space, sessionID: session}
	db := sql.OpenDB(stub)
	defer db.Close()

	rt := &Runtime{
		DB:   &mariadb.Store{DB: db},
		Live: &agui.Live{},
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	mk := func(seq int64, kind string, data any) journal.Event {
		p := journal.New(actor, kind, runID, data)
		p.OccurredAt = now
		return journal.Event{Proposed: p, SpaceID: space, SessionID: session, Sequence: seq, RecordedAt: now}
	}

	// Build 250 events (> 2 pages of 100 events) so CatchUp iterates 3 times.
	events := make([]journal.Event, 0, 250)
	events = append(events, mk(1, "run.created", journal.RunData{}))
	events = append(events, mk(2, "run.started", journal.StartData{}))
	for seq := int64(3); seq <= 250; seq++ {
		events = append(events, mk(seq, "run.cancel.requested", struct{}{}))
	}

	conv := &conversation{}
	conv.loaded = true
	conv.session = run.Session{ID: session, SpaceID: space, ActorID: actor}
	conv.runs = map[string]*runState{
		runID: {view: run.View{Snapshot: run.Snapshot{ID: runID, SpaceID: space, SessionID: session, ActorID: actor}, Status: "running"}},
	}
	conv.events = events
	rt.sessions.Store(space+"/"+session, conv)

	p := &agui.Projector{Repo: rt, Live: rt.Live, ResponseText: rt.localResponseText, ToolState: rt.ToolState}
	cp, err := p.CatchUp(context.Background(), actor, space, runID)
	if err != nil {
		t.Fatalf("CatchUp failed: %v", err)
	}
	if cp.Source != 250 {
		t.Fatalf("CatchUp source = %d, want 250", cp.Source)
	}
	if got := stub.authCalls.Load(); got != 1 {
		t.Fatalf("CatchUp across 250 events authorized %d times, want 1", got)
	}
	if got := stub.runLookups.Load(); got != 1 {
		t.Fatalf("CatchUp across 250 events looked up run %d times, want 1", got)
	}
}
