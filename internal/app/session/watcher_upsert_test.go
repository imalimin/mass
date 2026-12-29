package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type stubWatcherSessionRepo struct {
	Repository
	rawURL     string
	rawHeaders map[string]string
	saved      run.CompanionWatcherUpsertInput
}

func (s *stubWatcherSessionRepo) ListCompanionWatchersSnapshot(_ context.Context, _, _, _, _ string) (run.CompanionWatchersSnapshot, error) {
	return run.CompanionWatchersSnapshot{}, nil
}
func (s *stubWatcherSessionRepo) ListCompanionWatchers(_ context.Context, _, _, _ string) ([]run.CompanionWatcher, error) {
	return nil, nil
}
func (s *stubWatcherSessionRepo) GetCompanionWatcherRawTarget(_ context.Context, _, _, _, _ string) (string, map[string]string, error) {
	return s.rawURL, s.rawHeaders, nil
}
func (s *stubWatcherSessionRepo) UpsertCompanionWatcher(_ context.Context, _, _, _ string, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	s.saved = in
	return run.CompanionWatcher{ID: in.WatcherID, Config: in.Config}.Redacted(), nil
}
func (s *stubWatcherSessionRepo) DeleteCompanionWatcher(_ context.Context, _, _, _, _ string) error {
	return nil
}
func (s *stubWatcherSessionRepo) ListCompanionWebhooks(_ context.Context, _, _, _, _ string) ([]run.CompanionWebhook, error) {
	return nil, nil
}
func (s *stubWatcherSessionRepo) CreateCompanionWebhook(_ context.Context, _, _, _, _ string, _ run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	return run.CompanionWebhook{}, nil
}
func (s *stubWatcherSessionRepo) DeleteCompanionWebhook(_ context.Context, _, _, _, _ string) error {
	return nil
}
func (s *stubWatcherSessionRepo) EnqueueCompanionWebhookEvent(_ context.Context, _, _, _ string, _ []byte, _ time.Time) (bool, int, error) {
	return false, 0, nil
}

func TestUpsertCompanionWatcherRestoresRedactedHeadersAndSkipsPreflightWhenDisabled(t *testing.T) {
	repo := &stubWatcherSessionRepo{
		rawURL:     "https://api.example.com/private",
		rawHeaders: map[string]string{"Authorization": "Bearer super-secret-key", "X-Client": "mass"},
	}
	var preflightCalls int
	var preflightAuth string
	svc := &Service{
		Repo: repo,
		WatcherPreflight: func(_ context.Context, _, _, _ string, cfg run.HTTPJSONWatcherConfig) (run.WatcherCursorState, error) {
			preflightCalls++
			preflightAuth = cfg.Headers["Authorization"]
			return run.WatcherCursorState{LastHash: "ok"}, nil
		},
	}

	// 1. Updating with redacted "***" restores the original secret in server memory before preflight & save,
	// while the returned response stays redacted.
	th := 100.0
	res, err := svc.UpsertCompanionWatcher(context.Background(), "actor-1", "sp00000000000001", "ps00000000000001", run.CompanionWatcherUpsertInput{
		WatcherID:          "w000000000000001",
		Name:               "Private API",
		IntervalSeconds:    30,
		WakePromptTemplate: "Check price",
		Config: run.HTTPJSONWatcherConfig{
			URL:         "https://api.example.com/private",
			Headers:     map[string]string{"Authorization": "***", "X-Client": "***"},
			ExtractPath: "price",
			Operator:    run.WatcherOpLT,
			Threshold:   &th,
		},
	})
	if err != nil {
		t.Fatalf("UpsertCompanionWatcher failed: %v", err)
	}
	if preflightCalls != 1 || preflightAuth != "Bearer super-secret-key" {
		t.Fatalf("expected preflight to receive restored secret header, calls=%d auth=%q", preflightCalls, preflightAuth)
	}
	if repo.saved.Config.Headers["Authorization"] != "Bearer super-secret-key" {
		t.Fatalf("expected persisted header to keep secret, got %q", repo.saved.Config.Headers["Authorization"])
	}
	if res.Config.Headers["Authorization"] != "***" {
		t.Fatalf("expected returned header to remain redacted, got %q", res.Config.Headers["Authorization"])
	}

	// 2. Disabling a broken watcher (enabled=false) skips preflight even when upstream fails!
	svc.WatcherPreflight = func(_ context.Context, _, _, _ string, _ run.HTTPJSONWatcherConfig) (run.WatcherCursorState, error) {
		return run.WatcherCursorState{}, errors.New("upstream 502")
	}
	disabled := false
	_, err = svc.UpsertCompanionWatcher(context.Background(), "actor-1", "sp00000000000001", "ps00000000000001", run.CompanionWatcherUpsertInput{
		WatcherID:          "w000000000000001",
		Name:               "Private API",
		IntervalSeconds:    30,
		WakePromptTemplate: "Check price",
		Enabled:            &disabled,
		Config: run.HTTPJSONWatcherConfig{
			URL:         "https://api.example.com/private",
			ExtractPath: "price",
			Operator:    run.WatcherOpLT,
			Threshold:   &th,
		},
	})
	if err != nil {
		t.Fatalf("expected disabling watcher to skip failing preflight, got %v", err)
	}
	// Also verify omitted headers on unchanged URL were preserved.
	if repo.saved.Config.Headers["Authorization"] != "Bearer super-secret-key" {
		t.Fatalf("expected omitted headers on same URL to preserve stored secret, got %+v", repo.saved.Config.Headers)
	}
}
