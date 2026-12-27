package mass

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
)

type fakeBgService struct {
	spawned []BackgroundSpawnRequest
	items   []run.EpisodeView
	cancel  string
}

func (f *fakeBgService) Spawn(_ context.Context, parent run.Snapshot, req BackgroundSpawnRequest) (run.EpisodeView, error) {
	f.spawned = append(f.spawned, req)
	return run.EpisodeView{
		SessionID:       "ep00000000000001",
		ParentSessionID: parent.SessionID,
		RunID:           "rn00000000000001",
		Title:           req.Title,
		Status:          "queued",
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
	}, nil
}

func (f *fakeBgService) List(_ context.Context, _ run.Snapshot, _ string) ([]run.EpisodeView, error) {
	return f.items, nil
}

func (f *fakeBgService) Cancel(_ context.Context, _ run.Snapshot, id string) (run.View, error) {
	f.cancel = id
	return run.View{Snapshot: run.Snapshot{ID: id}, Status: "running", CancelRequested: true}, nil
}

func TestBackgroundTaskToolLifecycleAndRoleIsolation(t *testing.T) {
	svc := &fakeBgService{
		items: []run.EpisodeView{{SessionID: "ep00000000000001", RunID: "rn00000000000001", Title: "Research", Status: "running"}},
	}
	tool := &backgroundTaskTool{
		service:  svc,
		snapshot: run.Snapshot{SpaceID: "sp00000000000001", SessionID: "ss00000000000001", ActorID: uuid.NewString()},
	}
	if tool.Spec().Capabilities.SubagentAllowed {
		t.Fatal("background_task must not be exposed to sync subagents")
	}

	res, err := tool.Execute(context.Background(), harness.ToolCall{ID: "c1"}, map[string]any{
		"action":         "spawn",
		"title":          "Backtest",
		"task":           "Run 3-year strategy backtest",
		"copy_workspace": true,
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("spawn failed: res=%+v err=%v", res, err)
	}
	if len(svc.spawned) != 1 || !svc.spawned[0].CopyWorkspace || svc.spawned[0].Title != "Backtest" {
		t.Fatalf("unexpected spawn request: %+v", svc.spawned)
	}

	listRes, err := tool.Execute(context.Background(), harness.ToolCall{ID: "c2"}, map[string]any{"action": "list"})
	if err != nil || listRes.Status != "completed" || !strings.Contains(string(listRes.Data), "rn00000000000001") {
		t.Fatalf("list failed: res=%+v err=%v", listRes, err)
	}

	cancelRes, err := tool.Execute(context.Background(), harness.ToolCall{ID: "c3"}, map[string]any{
		"action":         "cancel",
		"episode_run_id": "rn00000000000001",
	})
	if err != nil || cancelRes.Status != "completed" || svc.cancel != "rn00000000000001" {
		t.Fatalf("cancel failed: res=%+v err=%v", cancelRes, err)
	}

	// Verify role isolation strips background_task & ask_user from background_episode requests.
	epReq := buildRunRequest(run.Snapshot{
		SessionKind: run.SessionKindBackgroundEpisode,
		Definition: run.Definition{
			Tools: []run.ToolSpec{
				{Name: "read_file"},
				{Name: run.BackgroundTaskTool},
				{Name: run.AskUserTool},
			},
		},
	}, run.Definition{}, RunnerConfig{BackgroundTasks: svc})
	for _, name := range epReq.Tools {
		if name == run.BackgroundTaskTool || name == run.AskUserTool {
			t.Fatalf("background_episode must not include tool %q, got %v", name, epReq.Tools)
		}
	}

	// Verify eval (standard + Hide=true) sessions retain background_task when enabled.
	evalReq := buildRunRequest(run.Snapshot{
		SessionKind: run.SessionKindStandard,
		Hide:        true,
		Definition: run.Definition{
			Tools: []run.ToolSpec{{Name: "read_file"}, {Name: run.BackgroundTaskTool}},
		},
	}, run.Definition{}, RunnerConfig{BackgroundTasks: svc})
	foundBg := false
	for _, name := range evalReq.Tools {
		if name == run.BackgroundTaskTool {
			foundBg = true
		}
	}
	if !foundBg {
		t.Fatalf("standard eval session should retain background_task, got %v", evalReq.Tools)
	}
}

func TestProactiveDeliveryPreservesPrefixCacheEpoch(t *testing.T) {
	req := harness.RunRequest{
		SessionID:      "ss00000000000001",
		RunID:          "rn00000000000002",
		PlatformPrompt: "platform",
		SystemPrompt:   "system",
		Model: harness.ModelConfig{
			Provider:        "openai",
			ModelID:         "test-model",
			ContextWindow:   128000,
			MaxOutputTokens: 4096,
		},
		Budget: harness.BudgetConfig{MaxInputTokens: 64000, Compression: "summary"},
	}
	proj := &hcontext.Projector{}
	// Step 1: initial turn creates Epoch 1.
	baseRecords := []harness.Record{
		{Sequence: 1, EventID: uuid.NewString(), RunID: "rn00000000000001", Kind: harness.RecordUserTurn, UserTurn: &harness.UserTurnRecord{Text: "Run research in background"}},
	}
	p1, err := proj.Project(context.Background(), req, baseRecords, nil)
	if err != nil {
		t.Fatalf("p1 project: %v", err)
	}
	p1Meta := p1.Meta

	// Append real foreground reply (with Projection metadata) + proactive_delivery (Projection == nil) + follow-up user turn.
	deliveryContent := formatProactiveDeliveryForModel("Backtest finished: Sharpe 1.85.", journal.ProactiveDeliveryData{
		SourceRunID: "ep00000000000099",
		Capsule: run.HandoffCapsule{
			TriggerKind: "delegated_task",
			TaskSummary: "3Y strategy backtest",
			KeyFacts:    []string{"Sharpe=1.85", "MaxDD=6.2%"},
		},
	})
	if !strings.Contains(deliveryContent, "[Background Task Auto-Delivery | task=\"3Y strategy backtest\" | episode_run_id=ep00000000000099]") {
		t.Fatalf("expected explicit background delivery source header: %s", deliveryContent)
	}
	if !strings.Contains(deliveryContent, "<background_handoff") || !strings.Contains(deliveryContent, "MaxDD=6.2%") {
		t.Fatalf("expected handoff capsule in projected content: %s", deliveryContent)
	}

	nextRecords := append(baseRecords,
		harness.Record{
			Sequence: 2,
			EventID:  uuid.NewString(),
			RunID:    "rn00000000000001",
			Kind:     harness.RecordAssistantStep,
			AssistantStep: &harness.AssistantStepRecord{
				MessageID:  uuid.NewString(),
				Status:     "succeeded",
				Message:    harness.Message{Role: "assistant", Content: "Started in background."},
				Projection: &p1Meta,
			},
		},
		harness.Record{
			Sequence: 3,
			EventID:  uuid.NewString(),
			RunID:    "",
			Kind:     harness.RecordAssistantStep,
			AssistantStep: &harness.AssistantStepRecord{
				MessageID:  uuid.NewString(),
				Status:     "succeeded",
				Message:    harness.Message{Role: "assistant", Content: deliveryContent},
				Projection: nil,
			},
		},
		harness.Record{
			Sequence: 4,
			EventID:  uuid.NewString(),
			RunID:    "rn00000000000002",
			Kind:     harness.RecordUserTurn,
			UserTurn: &harness.UserTurnRecord{Text: "What was the max drawdown?"},
		},
	)
	p2, err := proj.Project(context.Background(), req, nextRecords, nil)
	if err != nil {
		t.Fatalf("p2 project: %v", err)
	}
	if p2.Meta.Epoch != p1.Meta.Epoch {
		t.Fatalf("expected Epoch unchanged (%d), got %d (reason=%s)", p1.Meta.Epoch, p2.Meta.Epoch, p2.Meta.PrefixChangeReason)
	}
	if p2.Meta.PrefixChangeReason != "append" {
		t.Fatalf("expected PrefixChangeReason=append, got %s", p2.Meta.PrefixChangeReason)
	}
	// Verify prefix messages [0..1] (system + user1) match byte-for-byte.
	b1, _ := json.Marshal(p1.Messages[:2])
	b2, _ := json.Marshal(p2.Messages[:2])
	if string(b1) != string(b2) {
		t.Fatalf("prefix mutated after proactive delivery:\n  before=%s\n  after=%s", b1, b2)
	}
}
