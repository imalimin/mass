package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	archiveadapter "github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/adapter/workspace"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/bootstrap"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	transport "github.com/imalimin/mass/internal/transport/http"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/provider/ark"
	"github.com/imalimin/mass/tests/fakes"
	"github.com/imalimin/mass/tests/testdb"
)

func TestContextStages(t *testing.T) {
	if os.Getenv("MASS_TEST_ADMIN_DSN") == "" {
		t.Skip("requires isolated MariaDB")
	}
	ctx := context.Background()
	db, err := testdb.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, _ := secrets.New(bytes.Repeat([]byte{7}, 32))
	auth, _ := identity.New(db.Store, cipher, time.Hour, []byte("context-test"))
	actor, err := auth.CreateUser(ctx, "alice", "correct-password-alice")
	if err != nil {
		t.Fatal(err)
	}
	space, err := auth.CreateSpace(ctx, actor.ID, "context")
	if err != nil {
		t.Fatal(err)
	}
	model, err := auth.SaveModel(ctx, actor.ID, space.ID, "", identity.Model{Name: "fixture", Provider: "ark", BaseURL: identity.ArkEndpoint, ModelID: "fixture", APIKey: "fixture-key", ContextWindow: 16384, MaxOutputTokens: 2048, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	blobs := fakes.NewBlobs()
	objects := &archiveadapter.Objects{Authorize: db.Store.CheckAccess}
	sessions := &archiveadapter.Runtime{DB: db.Store, Objects: objects, Log: &sessionlog.Store{Root: t.TempDir(), Prefix: "context", Blobs: blobs}}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "context", MaxBytes: storage.MaxContentObjectBytes, Inline: sessions}
	catalogStore := &archiveadapter.Catalog{Blobs: blobs, Prefix: "context", Objects: objects, Content: content, Model: db.Store.Model, Audit: db.Store.Audit, UpdateTimes: db.Store.DefinitionUpdateTimes}
	objects.Lookups = []archiveadapter.ObjectLookup{catalogStore.Lookup, sessions.Lookup}
	objects.SessionLookup = sessions.LookupInSession
	sessions.CatalogObject = catalogStore.Lookup
	catalogue := &catalog.Service{Repo: catalogStore, Content: content}
	agent, err := catalogue.Create(ctx, actor.ID, space.ID, "agent", "context-agent")
	if err != nil {
		t.Fatal(err)
	}
	config := catalog.Config{SchemaVersion: 1, Name: agent.Name, Model: model.ID, Skills: []catalog.SkillRef{}, Tools: []string{}}
	config.Context.MaxInputTokens = 8000
	config.Context.MaxTokens = 256
	config.Context.Compression = "summary"
	config.Limits.MaxSteps = 8
	config.Limits.TimeoutSeconds = 30
	raw, _ := json.Marshal(config)
	agent, err = catalogue.Save(ctx, actor.ID, space.ID, "agent", agent.ID, agent.Revision, catalog.Document{Markdown: "Preserve task history.", ConfigYAML: string(raw)})
	if err != nil {
		t.Fatal(err)
	}
	version, err := catalogue.Publish(ctx, actor.ID, space.ID, "agent", agent.ID, "v1", agent.Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	var summaries, tasks atomic.Int64

	fake := &ark.FakeChatModel{Respond: func(ctx context.Context, messages []*schema.Message) ([]*schema.Message, error) {
		text := "done"
		last := messages[len(messages)-1]
		tasks.Add(1)
		if last.Role == schema.User && last.Content == "compact" {
			summaries.Add(1)
			return []*schema.Message{{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{Index: pointer(0), ID: uuid.NewString(), Type: "function", Function: schema.FunctionCall{Name: run.CompactContextTool, Arguments: `{"scope":"older_turns","summary":"Saved facts: reports completed."}`}}}, ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_calls"}}}, nil
		}
		return []*schema.Message{{Role: schema.Assistant, Content: text, ResponseMeta: &schema.ResponseMeta{FinishReason: "stop", Usage: &schema.TokenUsage{PromptTokens: 100, CompletionTokens: 20}}}}, nil
	}}
	limits := storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 8 << 20}
	manager, err := workspace.New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	j := &journal.Journal{Repo: sessions}
	snapshots := &resource.SnapshotStore{Repo: sessions, Content: content, Journal: j, Workspaces: manager, Timeout: 10 * time.Second}
	cfg := bootstrap.Config{}
	cfg.Runtime.SnapshotTimeout = 10 * time.Second
	cfg.Storage.MaxObjectBytes = limits.MaxArchiveFileBytes
	cfg.Storage.MaxWorkspaceBytes = limits.MaxTotalBytes

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, lifecycle, err := bootstrap.StartRuntime(ctx, cfg, db.Store, auth, catalogue, content, manager, snapshots, "test", logger, &ark.Client{Fake: fake}, sessions)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.Close(ctx)
	create := func() run.Session {
		s, e := runtime.Service.Create(ctx, actor.ID, space.ID, sessionapp.CreateInput{Key: uuid.NewString(), AgentID: agent.ID, VersionID: version.ID, Title: "context"})
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	submit := func(session run.Session, text string) run.View {
		v, e := runtime.Service.Submit(ctx, actor.ID, space.ID, session.ID, sessionapp.SubmitInput{Key: uuid.NewString(), Text: text})
		if e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 1000; i++ {
			v, e = sessions.RuntimeRun(ctx, actor.ID, space.ID, v.ID)
			if e != nil {
				t.Fatal(e)
			}
			if run.Terminal(v.Status) {
				return v
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("run timeout")
		return v
	}
	session := create()
	var views []run.View
	for _, text := range []string{"first report", "compact"} {
		v := submit(session, text)
		if v.Status != "succeeded" {
			t.Fatal(v.Status, v.Error)
		}
		views = append(views, v)
	}
	if tasks.Load() != 3 {
		t.Fatalf("unexpected extra request: %d", tasks.Load())
	}
	if summaries.Load() != 1 {
		t.Fatalf("wanted one summary, got %d", summaries.Load())
	}
	for i := 0; i < 2; i++ {
		v := submit(session, "continue briefly")
		if v.Status != "succeeded" {
			t.Fatal(v.Status, v.Error)
		}
		views = append(views, v)
	}
	if summaries.Load() != 1 {
		t.Fatal("regenerated saved summary")
	}
	history, _, err := resource.History(ctx, j, actor.ID, space.ID, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	byRun := map[string]run.Snapshot{}
	for _, v := range views {
		byRun[v.ID] = v.Snapshot
	}
	var last *run.Prepared
	var inspectID, inspectRun string
	for _, e := range history {
		if e.Type != "context.projected" {
			continue
		}
		var d journal.ProjectionData
		journal.Decode(e.Data, &d)
		var saved run.Prepared
		if err = resource.ReadJSON(ctx, content, actor.ID, space.ID, d.ContentID, 32<<20, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.Spec.Purpose != "task" {
			t.Fatal(saved.Spec.Purpose)
		}
		if last != nil && last.Spec.Epoch == saved.Spec.Epoch {
			if len(saved.Messages) < len(last.Messages) || journal.Digest(saved.Messages[:len(last.Messages)]) != journal.Digest(last.Messages) {
				t.Fatal("same epoch prefix changed")
			}
		}
		copy := saved
		last = &copy
		inspectID = saved.ID
		inspectRun = byRun[e.RunID].ID
	}
	if last == nil || last.Spec.Epoch != 2 || last.Spec.SummaryThrough == 0 {
		t.Fatal("missing stage checkpoint")
	}
	messages, err := sessions.RuntimeMessages(ctx, actor.ID, space.ID, session.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != len(views)*2+int(summaries.Load()) {
		t.Fatalf("summary polluted messages: %d / %d", len(messages), len(views)*2)
	}
	for _, v := range views {
		cp, e := runtime.UI.CatchUp(ctx, actor.ID, space.ID, v.ID)
		if e != nil {
			t.Fatal(e)
		}
		if len(cp.State.Messages) == 0 {
			t.Fatal("missing task reply")
		}
		for _, m := range cp.State.Messages {
			if strings.Contains(m.Text, "Saved facts:") {
				t.Fatal("summary polluted AGUI")
			}
		}
	}
	handler := transport.NewHandler(fstest.MapFS{"index.html": {Data: []byte("MASS")}}, "test", logger, transport.IdentityOptions{Service: auth, Origin: "http://mass.test", Catalog: catalogue, Storage: &transport.StorageOptions{Content: content}, Runtime: runtime})
	_, token, _, _ := auth.Login(ctx, "alice", "correct-password-alice")
	path := "/spaces/" + space.ID + "/runs/" + inspectRun + "/contexts/" + inspectID
	request := httptest.NewRequest("GET", "http://mass.test/api/v1"+path, nil)
	request.Header.Set("Cookie", "mass_session="+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	if w.Code != 200 {
		t.Fatal("inspect", w.Code, w.Body.String())
	}
	contractValidator(t)("GET", path, w)
	var inspected struct {
		Requests []journal.Event `json:"requests"`
		Sources  []journal.Event `json:"source_events"`
	}
	json.Unmarshal(w.Body.Bytes(), &inspected)
	if len(inspected.Requests) != 0 || len(inspected.Sources) == 0 {
		t.Fatal("inspection provenance")
	}
	// A model configuration revision starts one explained epoch while reusing the
	// saved summary. A later compression recursively cites that summary.
	model.Temperature = 0.5
	model, err = auth.SaveModel(ctx, actor.ID, space.ID, model.ID, model)
	if err != nil {
		t.Fatal(err)
	}

	probeSnapshot := views[len(views)-1].Snapshot
	probeSnapshot.Definition.Model = sessionapp.Model(model)
	probeStore := &mass.Store{Snapshot: probeSnapshot, Journal: j, Content: content, ToolResultLookup: sessions.ToolResult}
	probeRecords, probeErr := probeStore.LoadHistory(ctx, session.ID)
	if probeErr != nil {
		t.Fatal(probeErr)
	}
	probeReq := harness.RunRequest{
		SessionID:      session.ID,
		RunID:          probeSnapshot.ID,
		PlatformPrompt: probeSnapshot.Definition.Platform,
		SystemPrompt:   probeSnapshot.Definition.Instructions,
		Model:          harness.ModelConfig{Provider: "ark", ModelID: probeSnapshot.Definition.Model.ModelID, Endpoint: probeSnapshot.Definition.Model.Endpoint, ContextWindow: probeSnapshot.Definition.Model.ContextWindow, MaxOutputTokens: probeSnapshot.Definition.OutputTokens, Temperature: probeSnapshot.Definition.Model.Temperature},
		Budget:         harness.BudgetConfig{MaxInputTokens: probeSnapshot.Definition.MaxInputTokens, Compression: probeSnapshot.Definition.Compression},
	}
	probe, probeErr := (&hcontext.Projector{}).Project(ctx, probeReq, probeRecords, nil)
	if probeErr != nil && !errors.Is(probeErr, harness.ErrOverflow) {
		t.Fatal(probeErr)
	}
	if probe.Meta.Epoch != 3 || probe.Meta.PrefixChangeReason != "configuration_changed" || probe.Meta.SummaryThrough != last.Spec.SummaryThrough {
		t.Fatal("configuration checkpoint changed saved summary", probe.Meta)
	}
	changed := submit(session, "continue after configuration change")
	if changed.Status != "succeeded" {
		t.Fatal(changed.Error)
	}
	views = append(views, changed)
	target := summaries.Load() + 1
	repeated := submit(session, "compact")
	if repeated.Status != "succeeded" {
		t.Fatal(repeated.Error)
	}
	views = append(views, repeated)
	if summaries.Load() != target {
		t.Fatal("missing recursive summary")
	}
	recursiveHistory, _, _ := resource.History(ctx, j, actor.ID, space.ID, session.ID)
	var recursive run.ContextSummary
	for _, e := range recursiveHistory {
		if e.Type == "context.summary.created" {
			var d journal.SummaryData
			journal.Decode(e.Data, &d)
			if err = resource.ReadJSON(ctx, content, actor.ID, space.ID, d.ContentID, 32<<20, &recursive); err != nil {
				t.Fatal(err)
			}
		}
	}
	if recursive.PreviousRef == nil {
		t.Fatal("recursive provenance lost")
	}
	v := submit(session, "brief after recursive summary")
	if v.Status != "succeeded" {
		t.Fatal(v.Error)
	}
	views = append(views, v)
	if summaries.Load() != target {
		t.Fatal("recursive summary not reused")
	}

	before := tasks.Load()
	overflow := submit(create(), strings.Repeat("x", 9000))
	if overflow.Status != "succeeded" || tasks.Load() != before+1 {
		t.Fatal("emergency overflow", overflow.Error)
	}
	overflowEvents, _, err := resource.History(ctx, j, actor.ID, space.ID, overflow.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range overflowEvents {
		if e.Type == "context.summary.created" {
			var d journal.SummaryData
			if journal.Decode(e.Data, &d) != nil || d.Scope != run.EmergencyOverflow || d.CallID != "" {
				t.Fatal("unexpected emergency summary", d)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("missing emergency summary")
	}
	// Semantic schema corruption and unauthorized actors must be rejected.
	broken := append([]journal.Event(nil), history...)
	broken[0].SchemaVersion = 999
	if e := journal.Validate(broken[0].Proposed); e == nil {
		t.Fatal("unknown version accepted")
	}
	// Loading history still asks the repository for authorization on every hit.
	bob, e := auth.CreateUser(ctx, "bob", "correct-password-bob")
	if e != nil {
		t.Fatal(e)
	}
	snapshot := views[len(views)-1].Snapshot
	snapshot.ActorID = bob.ID
	if _, e = (&mass.Store{Snapshot: snapshot, Journal: j, Content: content, ToolResultLookup: sessions.ToolResult}).LoadHistory(ctx, session.ID); e == nil {
		t.Fatal("store bypassed authorization")
	}
	if err = lifecycle.Close(ctx); err != nil {
		t.Fatal(err)
	}
	messages, err = sessions.RuntimeMessages(ctx, actor.ID, space.ID, session.ID, 0, 100)
	if err != nil || len(messages) != len(views)*2+int(summaries.Load()) {
		t.Fatal("summary polluted stored messages", err)
	}
}
