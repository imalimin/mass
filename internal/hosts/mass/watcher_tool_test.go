package mass

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
)

type fakeWatcherToolService struct {
	watchers []run.CompanionWatcher
	webhooks []run.CompanionWebhook
	err      error
}

func (f *fakeWatcherToolService) ListWatchers(_ context.Context, _ run.Snapshot) ([]run.CompanionWatcher, error) {
	return f.watchers, f.err
}
func (f *fakeWatcherToolService) UpsertWatcher(_ context.Context, _ run.Snapshot, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	if f.err != nil {
		return run.CompanionWatcher{}, f.err
	}
	w := run.CompanionWatcher{ID: "w000000000000001", Name: in.Name, IntervalSeconds: in.IntervalSeconds, Config: in.Config, Enabled: true}
	f.watchers = append(f.watchers, w)
	return w, nil
}
func (f *fakeWatcherToolService) DeleteWatcher(_ context.Context, _ run.Snapshot, _ string) error {
	return f.err
}
func (f *fakeWatcherToolService) ListWebhooks(_ context.Context, _ run.Snapshot) ([]run.CompanionWebhook, error) {
	return f.webhooks, f.err
}
func (f *fakeWatcherToolService) CreateWebhook(_ context.Context, _ run.Snapshot, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	if f.err != nil {
		return run.CompanionWebhook{}, f.err
	}
	wh := run.CompanionWebhook{
		ID:               "wh00000000000001",
		Name:             in.Name,
		EndpointTemplate: "https://mass.example/api/v1/webhooks/companion/wh00000000000001?token=<YOUR_OPENAPI_TOKEN>",
		Enabled:          true,
	}
	f.webhooks = append(f.webhooks, wh)
	return wh, nil
}
func (f *fakeWatcherToolService) DeleteWebhook(_ context.Context, _ run.Snapshot, _ string) error {
	return f.err
}

func TestWatcherToolInjectionGating(t *testing.T) {
	cfg := RunnerConfig{CompanionWatchers: &fakeWatcherToolService{}}
	def := run.Definition{Instructions: "Base prompt"}

	// 1. companion_primary visible session -> watcher injected.
	reqPrimary := buildRunRequest(run.Snapshot{SessionKind: run.SessionKindCompanionPrimary}, def, cfg)
	if !slices.Contains(reqPrimary.Tools, run.WatcherTool) {
		t.Fatalf("expected watcher tool in companion_primary, got %v", reqPrimary.Tools)
	}

	// 2. Scheduled background_episode of companion_primary -> watcher injected (for pre-market refresh).
	reqSched := buildRunRequest(run.Snapshot{
		SessionKind:       run.SessionKindBackgroundEpisode,
		ParentSessionKind: run.SessionKindCompanionPrimary,
		ScheduleID:        "sc00000000000001",
	}, def, cfg)
	if !slices.Contains(reqSched.Tools, run.WatcherTool) {
		t.Fatalf("expected watcher tool in scheduled companion episode, got %v", reqSched.Tools)
	}

	// 3. Standard session -> NOT injected.
	reqStd := buildRunRequest(run.Snapshot{SessionKind: run.SessionKindStandard}, def, cfg)
	if slices.Contains(reqStd.Tools, run.WatcherTool) {
		t.Fatalf("did not expect watcher tool in standard session, got %v", reqStd.Tools)
	}

	// 4. Hidden/eval companion_primary -> NOT injected.
	reqHidden := buildRunRequest(run.Snapshot{SessionKind: run.SessionKindCompanionPrimary, Hide: true}, def, cfg)
	if slices.Contains(reqHidden.Tools, run.WatcherTool) {
		t.Fatalf("did not expect watcher tool in hidden session, got %v", reqHidden.Tools)
	}

	// 5. Delegated (non-scheduled) background_episode -> NOT injected.
	reqDelegated := buildRunRequest(run.Snapshot{
		SessionKind:       run.SessionKindBackgroundEpisode,
		ParentSessionKind: run.SessionKindCompanionPrimary,
	}, def, cfg)
	if slices.Contains(reqDelegated.Tools, run.WatcherTool) {
		t.Fatalf("did not expect watcher tool in non-scheduled episode, got %v", reqDelegated.Tools)
	}
}

func TestWatcherToolExecuteActions(t *testing.T) {
	svc := &fakeWatcherToolService{}
	tool := &watcherTool{service: svc, snapshot: run.Snapshot{SessionKind: run.SessionKindCompanionPrimary}}

	res, err := tool.Execute(context.Background(), harness.ToolCall{ID: "c1"}, map[string]any{
		"action":               "upsert",
		"name":                 "GitHub Release",
		"interval_seconds":     60,
		"url":                  "https://api.github.com/repos/foo/bar/releases/latest",
		"extract_path":         "tag_name",
		"operator":             "changed",
		"wake_prompt_template": "Check new release",
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("upsert failed: status=%s err=%v data=%s", res.Status, err, string(res.Data))
	}

	res, err = tool.Execute(context.Background(), harness.ToolCall{ID: "c2"}, map[string]any{
		"action":               "webhook_create",
		"name":                 "TradingView",
		"debounce_seconds":     15,
		"wake_prompt_template": "Inspect alert",
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("webhook_create failed: status=%s err=%v data=%s", res.Status, err, string(res.Data))
	}
	var out map[string]any
	if err := json.Unmarshal(res.Data, &out); err != nil || out["setup_note"] == "" {
		t.Fatalf("expected setup_note in webhook_create result: %s", string(res.Data))
	}

	// SSRF error maps to forbidden_target_host error code.
	svc.err = run.ErrForbiddenTargetHost
	res, err = tool.Execute(context.Background(), harness.ToolCall{ID: "c3"}, map[string]any{
		"action":               "upsert",
		"name":                 "Bad",
		"interval_seconds":     10,
		"url":                  "http://127.0.0.1/internal",
		"operator":             "changed",
		"wake_prompt_template": "nope",
	})
	if err != nil || res.Status != "failed" || res.Error != "forbidden_target_host" {
		t.Fatalf("expected forbidden_target_host failure, got status=%s error=%s err=%v", res.Status, res.Error, err)
	}
}
