package attention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

type fakeWatcherStore struct {
	mu               sync.Mutex
	watchers         []run.CompanionWatcher
	webhooks         []run.CompanionWebhook
	policy           run.CompanionPolicy
	topicCooldown    time.Time
	alertCooldowns   map[string]time.Time
	budgetAllowed    bool
	activeRun        bool
	errorsCount      map[string]uint16
	settledCalled    int
	disabledUsers    int
	deliveries       []sessionlog.Delivery
	activeBound      map[string]string
	lastCursor       map[string]run.WatcherCursorState
	flushedPending   map[string][]run.WebhookPendingEvent
}

func (f *fakeWatcherStore) DueCompanionWatchers(_ context.Context, now time.Time, _ int) ([]run.CompanionWatcher, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []run.CompanionWatcher
	for _, w := range f.watchers {
		if w.Enabled && !w.NextCheckAt.After(now) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *fakeWatcherStore) ClaimCompanionWatcher(_ context.Context, w run.CompanionWatcher, nextCheck, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.watchers {
		if f.watchers[i].ID == w.ID && f.watchers[i].Enabled && f.watchers[i].NextCheckAt.Equal(w.NextCheckAt) {
			f.watchers[i].NextCheckAt = nextCheck
			t := now
			f.watchers[i].LastCheckedAt = &t
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeWatcherStore) RecordWatcherSuccess(_ context.Context, watcherID string, cursor run.WatcherCursorState, triggered bool, activeRunID string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastCursor == nil {
		f.lastCursor = map[string]run.WatcherCursorState{}
	}
	f.lastCursor[watcherID] = cursor
	for i := range f.watchers {
		if f.watchers[i].ID == watcherID {
			f.watchers[i].CursorState = cursor
			f.watchers[i].ConsecutiveErrors = 0
			if triggered && activeRunID != "" {
				f.watchers[i].ActiveRunID = activeRunID
				f.watchers[i].LastRunID = activeRunID
				t := now
				f.watchers[i].LastTriggeredAt = &t
			}
		}
	}
	return nil
}

func (f *fakeWatcherStore) RecordWatcherError(_ context.Context, watcherID string, maxErrors uint16, _ time.Time) (bool, uint16, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if maxErrors == 0 {
		maxErrors = run.MaxWatcherConsecutiveErrors
	}
	if f.errorsCount == nil {
		f.errorsCount = map[string]uint16{}
	}
	f.errorsCount[watcherID]++
	n := f.errorsCount[watcherID]
	tripped := false
	for i := range f.watchers {
		if f.watchers[i].ID == watcherID {
			f.watchers[i].ConsecutiveErrors = n
			if n >= maxErrors && f.watchers[i].Enabled {
				f.watchers[i].Enabled = false
				tripped = true
			}
		}
	}
	return tripped, n, nil
}

func (f *fakeWatcherStore) ReserveWatcherAlertCooldown(_ context.Context, _, _, _, topicKey string, cooldownSec int, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alertCooldowns == nil {
		f.alertCooldowns = map[string]time.Time{}
	}
	if until, ok := f.alertCooldowns[topicKey]; ok && until.After(now) {
		return false, nil
	}
	f.alertCooldowns[topicKey] = now.Add(time.Duration(cooldownSec) * time.Second)
	return true, nil
}

func (f *fakeWatcherStore) IsTopicInCooldown(_ context.Context, _, _, _, _ string, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.topicCooldown.IsZero() && f.topicCooldown.After(now), nil
}

func (f *fakeWatcherStore) DueCompanionWebhooks(_ context.Context, now time.Time, _ int) ([]run.CompanionWebhook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []run.CompanionWebhook
	for _, wh := range f.webhooks {
		if wh.Enabled && wh.PendingFlushAt != nil && !wh.PendingFlushAt.After(now) {
			out = append(out, wh)
		}
	}
	return out, nil
}

func (f *fakeWatcherStore) ClaimCompanionWebhookFlush(_ context.Context, webhookID string, expectedFlush time.Time, _ time.Time) ([]run.WebhookPendingEvent, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.webhooks {
		if f.webhooks[i].ID == webhookID && f.webhooks[i].PendingFlushAt != nil && f.webhooks[i].PendingFlushAt.Equal(expectedFlush) {
			evs := f.webhooks[i].PendingEvents
			f.webhooks[i].PendingEvents = nil
			f.webhooks[i].PendingFlushAt = nil
			return evs, len(evs) > 0, nil
		}
	}
	return nil, false, nil
}

func (f *fakeWatcherStore) MarkWebhookActiveRun(_ context.Context, webhookID, runID string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activeBound == nil {
		f.activeBound = map[string]string{}
	}
	f.activeBound[webhookID] = runID
	for i := range f.webhooks {
		if f.webhooks[i].ID == webhookID {
			f.webhooks[i].ActiveRunID = runID
			f.webhooks[i].LastRunID = runID
		}
	}
	return nil
}

func (f *fakeWatcherStore) SettleActiveWatchersAndWebhooks(_ context.Context, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settledCalled++
	return nil
}

func (f *fakeWatcherStore) DisableUserSpaceWatchersAndWebhooks(_ context.Context, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disabledUsers++
	return nil
}

func (f *fakeWatcherStore) DisableUserSpaceSchedules(_ context.Context, _, _ string) error {
	return nil
}

func (f *fakeWatcherStore) IsRunActive(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeRun, nil
}

func (f *fakeWatcherStore) CheckAndReserveAmbientBudget(_ context.Context, _, _, _ string, _ time.Time) (bool, string, run.CompanionPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.budgetAllowed {
		return false, "skipped_budget_runs", f.policy, nil
	}
	return true, "", f.policy, nil
}

func (f *fakeWatcherStore) GetCompanionPolicy(_ context.Context, _, _, _ string) (run.CompanionPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.policy, nil
}

func (f *fakeWatcherStore) DeliverToParent(_ context.Context, _, _ string, d sessionlog.Delivery, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliveries = append(f.deliveries, d)
	return true, nil
}

type fakeWatcherSpawner struct {
	mu      sync.Mutex
	spawned []sessionapp.SpawnEpisodeInput
}

func (s *fakeWatcherSpawner) SpawnBackgroundEpisode(_ context.Context, _, _, _ string, in sessionapp.SpawnEpisodeInput) (run.EpisodeView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spawned = append(s.spawned, in)
	return run.EpisodeView{RunID: "runid00000000001"}, nil
}

type fakeWatcherAccess struct{ err error }

func (a fakeWatcherAccess) CheckAccess(_ context.Context, _, _ string) error { return a.err }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWatcherEngineZeroTokenCooldownAndCircuitBreaker(t *testing.T) {
	var price atomic.Int64
	price.Store(82000)
	var failUpstream atomic.Bool
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if failUpstream.Load() {
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("bad gateway")),
					Request:    r,
				}, nil
			}
			raw, _ := json.Marshal(map[string]any{"price": price.Load()})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Request:    r,
			}, nil
		}),
	}

	th := 80000.0
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	store := &fakeWatcherStore{
		budgetAllowed: true,
		policy:        run.CompanionPolicy{Timezone: "UTC"},
		watchers: []run.CompanionWatcher{{
			ID:                 "w000000000000001",
			SpaceID:            "sp00000000000001",
			ActorID:            "actor-1",
			AgentID:            "ag00000000000001",
			PrimarySessionID:   "ps00000000000001",
			Name:               "BTC Stop",
			Driver:             run.WatcherDriverHTTPJSON,
			IntervalSeconds:    10,
			Config:             run.HTTPJSONWatcherConfig{URL: "https://api.example.com/ticker", ExtractPath: "price", Operator: run.WatcherOpLT, Threshold: &th},
			TopicKey:           "btc-stop",
			CooldownSeconds:    600,
			WakePromptTemplate: "Check BTC drop",
			Enabled:            true,
			NextCheckAt:        now,
		}},
	}
	spawner := &fakeWatcherSpawner{}
	eng := &WatcherEngine{
		Store:      store,
		Spawner:    spawner,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	}

	// 1. Normal poll (82000 >= 80000): 0 spawns.
	eng.Tick(context.Background())
	if len(spawner.spawned) != 0 {
		t.Fatalf("expected 0 spawns above threshold, got %d", len(spawner.spawned))
	}

	// 2. Price drops to 79000 -> spawns 1 autonomous run (and does NOT pre-write topicCooldown).
	price.Store(79000)
	now = now.Add(10 * time.Second)
	eng.Tick(context.Background())
	if len(spawner.spawned) != 1 || !spawner.spawned[0].Autonomous {
		t.Fatalf("expected 1 autonomous spawn, got %+v", spawner.spawned)
	}
	if !store.topicCooldown.IsZero() {
		t.Fatal("watcher must not pre-write companion_topic_cooldowns and self-block deliver_update")
	}

	// 3. Still 79000 10s later (inside 600s watcher last_triggered_at cooldown) -> 0 additional spawns!
	now = now.Add(10 * time.Second)
	eng.Tick(context.Background())
	if len(spawner.spawned) != 1 {
		t.Fatalf("expected watcher cooldown to block 2nd spawn, got %d", len(spawner.spawned))
	}

	// 4. Upstream fails 10 times -> auto-disables watcher & notifies parent session.
	failUpstream.Store(true)
	for i := 0; i < int(run.MaxWatcherConsecutiveErrors); i++ {
		now = now.Add(10 * time.Second)
		eng.Tick(context.Background())
	}
	if store.watchers[0].Enabled {
		t.Fatal("expected watcher to auto-disable after 10 consecutive errors")
	}
	if len(store.deliveries) != 1 || !strings.Contains(store.deliveries[0].Text, "自动停用") {
		t.Fatalf("expected circuit-tripped notification, got %+v", store.deliveries)
	}
}

func TestWatcherEngineWebhookBatchFlushAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 15, 0, time.UTC)
	flushAt := now
	store := &fakeWatcherStore{
		budgetAllowed: true,
		webhooks: []run.CompanionWebhook{{
			ID:                 "wh00000000000001",
			SpaceID:            "sp00000000000001",
			ActorID:            "actor-1",
			AgentID:            "ag00000000000001",
			PrimarySessionID:   "ps00000000000001",
			Name:               "TradingView",
			DebounceSeconds:    15,
			WakePromptTemplate: "Analyze alerts",
			Enabled:            true,
			PendingFlushAt:     &flushAt,
			PendingEvents: []run.WebhookPendingEvent{
				{ReceivedAt: now.Add(-10 * time.Second), Payload: json.RawMessage(`{"alert":"a1"}`)},
				{ReceivedAt: now.Add(-5 * time.Second), Payload: json.RawMessage(`{"alert":"a2"}`)},
			},
		}},
	}
	spawner := &fakeWatcherSpawner{}
	eng := &WatcherEngine{
		Store:   store,
		Spawner: spawner,
		Now:     func() time.Time { return now },
	}
	eng.Tick(context.Background())
	if len(spawner.spawned) != 1 {
		t.Fatalf("expected 1 merged webhook run, got %d", len(spawner.spawned))
	}
	if !spawner.spawned[0].Autonomous || !strings.Contains(spawner.spawned[0].Task, `count="2"`) {
		t.Fatalf("unexpected webhook task prompt: %s", spawner.spawned[0].Task)
	}
	if store.activeBound["wh00000000000001"] != "runid00000000001" {
		t.Fatalf("expected active run bound on webhook")
	}

	// Active webhook run defers flush without losing buffered events.
	flushAtOverlap := now.Add(30 * time.Second)
	store.activeRun = true
	store.webhooks[0].ActiveRunID = "runid00000000001"
	store.webhooks[0].PendingFlushAt = &flushAtOverlap
	store.webhooks[0].PendingEvents = []run.WebhookPendingEvent{{ReceivedAt: flushAtOverlap, Payload: json.RawMessage(`{"alert":"deferred"}`)}}
	now = flushAtOverlap
	eng.Tick(context.Background())
	if len(spawner.spawned) != 1 || len(store.webhooks[0].PendingEvents) != 1 {
		t.Fatalf("expected active webhook run to defer flush without losing events, spawns=%d pending=%d", len(spawner.spawned), len(store.webhooks[0].PendingEvents))
	}
	// Once prior run completes, next tick flushes the deferred event cleanly.
	store.activeRun = false
	eng.Tick(context.Background())
	if len(spawner.spawned) != 2 || len(store.webhooks[0].PendingEvents) != 0 {
		t.Fatalf("expected deferred webhook event to flush once active run finished, spawns=%d pending=%d", len(spawner.spawned), len(store.webhooks[0].PendingEvents))
	}

	// Revoked membership disables watchers/webhooks cleanly.
	flushAt2 := now.Add(time.Minute)
	store.webhooks[0].ActiveRunID = ""
	store.webhooks[0].PendingFlushAt = &flushAt2
	store.webhooks[0].PendingEvents = []run.WebhookPendingEvent{{ReceivedAt: flushAt2, Payload: json.RawMessage(`{"alert":"a3"}`)}}
	eng.Access = fakeWatcherAccess{err: identity.ErrForbidden}
	now = flushAt2
	eng.Tick(context.Background())
	if store.disabledUsers != 1 || len(spawner.spawned) != 2 {
		t.Fatalf("expected revoked user disabled without spawning, disabled=%d spawns=%d", store.disabledUsers, len(spawner.spawned))
	}
}

func TestExecuteHTTPJSONProbeBlocksSSRF(t *testing.T) {
	th := 10.0
	_, err := PreflightHTTPJSONWatcher(context.Background(), nil, run.HTTPJSONWatcherConfig{
		URL:         "http://127.0.0.1:8080/api",
		ExtractPath: "price",
		Operator:    run.WatcherOpLT,
		Threshold:   &th,
	})
	if !errors.Is(err, run.ErrForbiddenTargetHost) {
		t.Fatalf("expected ErrForbiddenTargetHost for loopback URL, got %v", err)
	}
}

func TestWatcherEngineEncryptedHeadersAuthFastStopAndHostDedup(t *testing.T) {
	cipher, err := secrets.New(bytes.Repeat([]byte{0x17}, 32))
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	sealHeaders := func(spaceID, watcherID string, headers map[string]string) (string, []byte) {
		raw, err := json.Marshal(headers)
		if err != nil {
			t.Fatalf("marshal headers: %v", err)
		}
		keyID, ct, err := cipher.Seal(spaceID, watcherID, raw)
		if err != nil {
			t.Fatalf("cipher.Seal: %v", err)
		}
		return keyID, ct
	}

	var authExpired atomic.Bool
	var lastMethod string
	var lastAuth string
	var lastBody string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			lastMethod = r.Method
			lastAuth = r.Header.Get("Authorization")
			if r.Body != nil {
				b, _ := io.ReadAll(r.Body)
				lastBody = string(b)
			}
			if authExpired.Load() {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(`{"code":401,"msg":"token expired"}`)),
					Request:    r,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"quotes":[{"lastPrice":380.5}]}}`)),
				Request:    r,
			}, nil
		}),
	}

	th := 390.0
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	k1, ct1 := sealHeaders("sp00000000000001", "w000000000000011", map[string]string{"Authorization": "Bearer fresh-read-token-123"})
	k2, ct2 := sealHeaders("sp00000000000001", "w000000000000012", map[string]string{"Authorization": "Bearer fresh-read-token-123"})
	store := &fakeWatcherStore{
		budgetAllowed: true,
		policy:        run.CompanionPolicy{Timezone: "UTC"},
		watchers: []run.CompanionWatcher{
			{
				ID:               "w000000000000011",
				SpaceID:          "sp00000000000001",
				ActorID:          "actor-1",
				AgentID:          "ag00000000000001",
				PrimarySessionID: "ps00000000000001",
				Name:             "00700 Quote",
				Driver:           run.WatcherDriverHTTPJSON,
				IntervalSeconds:  10,
				Config: run.HTTPJSONWatcherConfig{
					Method:      "POST",
					URL:         "https://fosun.afinn.cn/api/v1/market/quote",
					Headers:     map[string]string{"Authorization": "***"},
					Body:        json.RawMessage(`{"symbols":["00700.HK"]}`),
					ExtractPath: "data.quotes[0].lastPrice",
					Operator:    run.WatcherOpLT,
					Threshold:   &th,
				},
				HeadersKeyID:       k1,
				HeadersCiphertext:  ct1,
				TopicKey:           "hk-00700",
				CooldownSeconds:    600,
				WakePromptTemplate: "Check 00700 drop",
				Enabled:            true,
				NextCheckAt:        now,
			},
			{
				ID:               "w000000000000012",
				SpaceID:          "sp00000000000001",
				ActorID:          "actor-1",
				AgentID:          "ag00000000000001",
				PrimarySessionID: "ps00000000000001",
				Name:             "09988 Quote",
				Driver:           run.WatcherDriverHTTPJSON,
				IntervalSeconds:  10,
				Config: run.HTTPJSONWatcherConfig{
					Method:      "POST",
					URL:         "https://fosun.afinn.cn/api/v1/market/quote",
					Headers:     map[string]string{"Authorization": "***"},
					Body:        json.RawMessage(`{"symbols":["09988.HK"]}`),
					ExtractPath: "data.quotes[0].lastPrice",
					Operator:    run.WatcherOpLT,
					Threshold:   &th,
				},
				HeadersKeyID:       k2,
				HeadersCiphertext:  ct2,
				TopicKey:           "hk-09988",
				CooldownSeconds:    600,
				WakePromptTemplate: "Check 09988 drop",
				Enabled:            true,
				NextCheckAt:        now.Add(100 * time.Second), // Starts polling later after auth expires
			},
		},
	}
	spawner := &fakeWatcherSpawner{}
	eng := &WatcherEngine{
		Store:      store,
		Spawner:    spawner,
		Cipher:     cipher,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	}

	// 1. POST + JSON body + encrypted headers decrypts token at probe time and triggers.
	eng.Tick(context.Background())
	if lastMethod != http.MethodPost || lastAuth != "Bearer fresh-read-token-123" || !strings.Contains(lastBody, "00700.HK") {
		t.Fatalf("unexpected POST probe request: method=%q auth=%q body=%q", lastMethod, lastAuth, lastBody)
	}
	if len(spawner.spawned) != 1 {
		t.Fatalf("expected 1 spawn on POST quote drop, got %d", len(spawner.spawned))
	}

	// 2. Token expires (401) -> watcher 1 auto-disables after ONLY 3 consecutive auth errors (not 10).
	authExpired.Store(true)
	for i := 0; i < int(run.MaxWatcherAuthErrors); i++ {
		now = now.Add(10 * time.Second)
		eng.Tick(context.Background())
	}
	if store.watchers[0].Enabled {
		t.Fatalf("expected watcher 1 to fast-trip after %d auth errors", run.MaxWatcherAuthErrors)
	}
	if store.watchers[0].ConsecutiveErrors != run.MaxWatcherAuthErrors {
		t.Fatalf("expected consecutive_errors=%d, got %d", run.MaxWatcherAuthErrors, store.watchers[0].ConsecutiveErrors)
	}
	if len(store.deliveries) != 1 || !strings.Contains(store.deliveries[0].Text, "鉴权已失效") || !strings.Contains(store.deliveries[0].Text, "fosun.afinn.cn") {
		t.Fatalf("expected 1 auth-expired alert mentioning host, got %+v", store.deliveries)
	}

	// 3. Watcher 2 on the SAME host (fosun.afinn.cn) also trips with 401 within 1h ->
	// auto-disabled cleanly, but alert is deduplicated via watcher_auth:fosun.afinn.cn!
	now = time.Date(2026, 12, 29, 10, 1, 40, 0, time.UTC)
	for i := 0; i < int(run.MaxWatcherAuthErrors); i++ {
		eng.Tick(context.Background())
		now = now.Add(10 * time.Second)
	}
	if store.watchers[1].Enabled {
		t.Fatal("expected watcher 2 to also fast-trip after 3 auth errors")
	}
	if len(store.deliveries) != 1 {
		t.Fatalf("expected per-host 1h cooldown to deduplicate 2nd auth alert, got %d deliveries", len(store.deliveries))
	}

	// 4. Decryption failure (wrong key / corrupted ciphertext) fast-trips as auth failure without hitting upstream.
	otherCipher, _ := secrets.New(bytes.Repeat([]byte{0x29}, 32))
	eng.Cipher = otherCipher
	var upstreamHits atomic.Int32
	eng.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			upstreamHits.Add(1)
			return nil, errors.New("should not call upstream when decrypt fails")
		}),
	}
	store.watchers = []run.CompanionWatcher{
		{
			ID:                "w000000000000013",
			SpaceID:           "sp00000000000001",
			ActorID:           "actor-1",
			AgentID:           "ag00000000000001",
			PrimarySessionID:  "ps00000000000001",
			Name:              "Decrypt Fail Watcher",
			Driver:            run.WatcherDriverHTTPJSON,
			IntervalSeconds:   10,
			Config:            run.HTTPJSONWatcherConfig{Method: "GET", URL: "https://other.example.com/api", Headers: map[string]string{"Authorization": "***"}, Operator: run.WatcherOpChanged},
			HeadersKeyID:      k1,
			HeadersCiphertext: ct1,
			TopicKey:          "other-topic",
			Enabled:           true,
			NextCheckAt:       now,
		},
	}
	for i := 0; i < int(run.MaxWatcherAuthErrors); i++ {
		eng.Tick(context.Background())
		now = now.Add(10 * time.Second)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream HTTP calls when header decrypt fails, got %d", upstreamHits.Load())
	}
	if store.watchers[0].Enabled || store.watchers[0].ConsecutiveErrors != run.MaxWatcherAuthErrors {
		t.Fatalf("expected watcher to fast-trip after %d decrypt failures, got enabled=%v errs=%d", run.MaxWatcherAuthErrors, store.watchers[0].Enabled, store.watchers[0].ConsecutiveErrors)
	}
}
