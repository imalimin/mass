package attention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/netutil"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

const (
	defaultWatcherTickInterval = 2 * time.Second
	defaultWatcherBatchSize    = 30
	defaultWebhookBatchSize    = 20
	defaultMaxConcurrentProbes = 8
	watcherHTTPTimeout         = 5 * time.Second
)

// WatcherStore captures persistence operations required by WatcherEngine.
type WatcherStore interface {
	DueCompanionWatchers(ctx context.Context, now time.Time, limit int) ([]run.CompanionWatcher, error)
	ClaimCompanionWatcher(ctx context.Context, w run.CompanionWatcher, nextCheck, now time.Time) (bool, error)
	RecordWatcherSuccess(ctx context.Context, watcherID string, cursor run.WatcherCursorState, triggered bool, activeRunID string, now time.Time) error
	RecordWatcherError(ctx context.Context, watcherID string, now time.Time) (tripped bool, consecutive uint16, err error)
	IsTopicInCooldown(ctx context.Context, space, actor, agentID, topicKey string, now time.Time) (bool, error)
	DueCompanionWebhooks(ctx context.Context, now time.Time, limit int) ([]run.CompanionWebhook, error)
	ClaimCompanionWebhookFlush(ctx context.Context, webhookID string, expectedFlush time.Time, now time.Time) ([]run.WebhookPendingEvent, bool, error)
	MarkWebhookActiveRun(ctx context.Context, webhookID, runID string, now time.Time) error
	SettleActiveWatchersAndWebhooks(ctx context.Context, now time.Time) error
	DisableUserSpaceWatchersAndWebhooks(ctx context.Context, space, actor string) error
	DisableUserSpaceSchedules(ctx context.Context, space, actor string) error
	IsRunActive(ctx context.Context, runID string) (bool, error)
	CheckAndReserveAmbientBudget(ctx context.Context, space, actor, agentID string, now time.Time) (bool, string, run.CompanionPolicy, error)
	GetCompanionPolicy(ctx context.Context, actor, space, sessionID string) (run.CompanionPolicy, error)
	DeliverToParent(ctx context.Context, space, parentSessionID string, d sessionlog.Delivery, idempotencyKey string) (bool, error)
}

// ProbeResult captures the outcome of a single 0-token http_json probe.
type ProbeResult struct {
	NotModified bool
	Triggered   bool
	NextCursor  run.WatcherCursorState
	Signal      map[string]any
}

// DefaultSafeWatcherHTTPClient returns an SSRF-hardened *http.Client tuned for
// 5-second http_json watcher probes.
func DefaultSafeWatcherHTTPClient() *http.Client {
	return netutil.NewSafeHTTPClient(netutil.SafeHTTPClientOptions{
		Timeout:               watcherHTTPTimeout,
		DialTimeout:           3 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
		MaxRedirects:          3,
		MaxURLLength:          4096,
	})
}

// ExecuteHTTPJSONProbe performs an SSRF-validated HTTP GET against cfg.URL,
// enforces the 512 KiB response limit, and evaluates the deterministic rule.
// If skipURLValidation is false (production default), cfg.URL is validated with
// netutil.ValidatePublicHTTPURL before issuing any request.
func ExecuteHTTPJSONProbe(ctx context.Context, client *http.Client, cfg run.HTTPJSONWatcherConfig, prev run.WatcherCursorState, isBaseline bool, skipURLValidation bool) (ProbeResult, error) {
	if err := run.ValidateHTTPJSONWatcherConfig(cfg); err != nil {
		return ProbeResult{}, err
	}
	if !skipURLValidation {
		if _, err := netutil.ValidatePublicHTTPURL(cfg.URL, netutil.DefaultMaxURLLength); err != nil {
			return ProbeResult{}, fmt.Errorf("%w: target URL is not an allowed public HTTP(S) endpoint", run.ErrForbiddenTargetHost)
		}
	}
	if client == nil {
		client = DefaultSafeWatcherHTTPClient()
	}
	reqCtx, cancel := context.WithTimeout(ctx, watcherHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cfg.URL, nil)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("%w: %v", run.ErrInvalidWatcherConfig, err)
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.5")
	req.Header.Set("User-Agent", "MASS-Companion-Watcher/1.0")
	for k, v := range cfg.Headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "host" || lk == "content-length" || lk == "transfer-encoding" {
			continue
		}
		req.Header.Set(k, v)
	}
	if !isBaseline {
		if prev.ETag != "" {
			req.Header.Set("If-None-Match", prev.ETag)
		}
		if prev.LastModified != "" {
			req.Header.Set("If-Modified-Since", prev.LastModified)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, netutil.ErrBlockedTarget) {
			return ProbeResult{}, fmt.Errorf("%w: %v", run.ErrForbiddenTargetHost, err)
		}
		return ProbeResult{}, fmt.Errorf("watcher http request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && !isBaseline {
		return ProbeResult{
			NotModified: true,
			Triggered:   false,
			NextCursor:  prev,
		}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProbeResult{}, fmt.Errorf("watcher http status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, run.MaxWatcherResponseBytes+1))
	if err != nil {
		return ProbeResult{}, fmt.Errorf("failed reading watcher response: %w", err)
	}
	if len(body) > run.MaxWatcherResponseBytes {
		return ProbeResult{}, fmt.Errorf("watcher response exceeds %d bytes", run.MaxWatcherResponseBytes)
	}

	triggered, nextCursor, signal, err := run.EvaluateWatcherCondition(cfg, prev, body, isBaseline)
	if err != nil {
		return ProbeResult{}, err
	}
	if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
		nextCursor.ETag = etag
	}
	if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
		nextCursor.LastModified = lm
	}
	return ProbeResult{
		Triggered:  triggered,
		NextCursor: nextCursor,
		Signal:     signal,
	}, nil
}

// PreflightHTTPJSONWatcher validates SSRF, connectivity, JSON parsing, and
// extract_path before persisting a watcher, returning the initial cursor state.
func PreflightHTTPJSONWatcher(ctx context.Context, client *http.Client, cfg run.HTTPJSONWatcherConfig) (run.WatcherCursorState, error) {
	res, err := ExecuteHTTPJSONProbe(ctx, client, cfg, run.WatcherCursorState{}, true, false)
	if err != nil {
		return run.WatcherCursorState{}, err
	}
	return res.NextCursor, nil
}

// WatcherEngine executes 0-token active http_json probes and flushes debounced
// webhook batches across stateless nodes, waking background_episode runs only
// when deterministic conditions match and governance/cooldown budgets allow.
type WatcherEngine struct {
	Store               WatcherStore
	Access              AccessChecker
	Spawner             EpisodeSpawner
	HTTPClient          *http.Client
	SkipURLValidation   bool // Test-only override for httptest loopback servers.
	MaxConcurrentProbes int
	Logger              *slog.Logger
	TickInterval        time.Duration
	Now                 func() time.Time
}

func (e *WatcherEngine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *WatcherEngine) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

func (e *WatcherEngine) httpClient() *http.Client {
	if e.HTTPClient != nil {
		return e.HTTPClient
	}
	return DefaultSafeWatcherHTTPClient()
}

// Run loops until ctx is cancelled.
func (e *WatcherEngine) Run(ctx context.Context) {
	interval := e.TickInterval
	if interval <= 0 {
		interval = defaultWatcherTickInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tickCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		e.Tick(tickCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs one settlement + due-webhook flush + bounded-concurrent due-watcher probe cycle.
func (e *WatcherEngine) Tick(ctx context.Context) {
	if e == nil || e.Store == nil || e.Spawner == nil {
		return
	}
	now := e.now()

	if err := e.Store.SettleActiveWatchersAndWebhooks(ctx, now); err != nil && ctx.Err() == nil {
		e.logger().Warn("companion watcher/webhook settlement pending", "error", err)
	}

	// Flush due debounced webhooks first (fast DB-only path; never blocked by slow HTTP probes).
	dueWebhooks, err := e.Store.DueCompanionWebhooks(ctx, now, defaultWebhookBatchSize)
	if err != nil {
		if ctx.Err() == nil {
			e.logger().Warn("companion due webhooks query pending", "error", err)
		}
	} else {
		for _, wh := range dueWebhooks {
			if ctx.Err() != nil {
				return
			}
			e.processWebhookFlush(ctx, wh, now)
		}
	}

	// Execute due http_json probes concurrently with a process-local bounded semaphore.
	dueWatchers, err := e.Store.DueCompanionWatchers(ctx, now, defaultWatcherBatchSize)
	if err != nil {
		if ctx.Err() == nil {
			e.logger().Warn("companion due watchers query pending", "error", err)
		}
		return
	}
	if len(dueWatchers) == 0 {
		return
	}
	limit := e.MaxConcurrentProbes
	if limit <= 0 {
		limit = defaultMaxConcurrentProbes
	}
	if limit > len(dueWatchers) {
		limit = len(dueWatchers)
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, w := range dueWatchers {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break
		}
		wg.Add(1)
		go func(watcher run.CompanionWatcher) {
			defer wg.Done()
			defer func() { <-sem }()
			e.processWatcher(ctx, watcher, now)
		}(w)
	}
	wg.Wait()
}

func (e *WatcherEngine) processWatcher(ctx context.Context, w run.CompanionWatcher, now time.Time) {
	nextCheck := now.Add(time.Duration(max(w.IntervalSeconds, run.MinWatcherIntervalSeconds)) * time.Second)
	claimed, err := e.Store.ClaimCompanionWatcher(ctx, w, nextCheck, now)
	if err != nil || !claimed {
		return
	}

	// 1. Live membership re-check.
	if e.Access != nil {
		if err := e.Access.CheckAccess(ctx, w.ActorID, w.SpaceID); err != nil {
			if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrNotFound) {
				_ = e.Store.DisableUserSpaceWatchersAndWebhooks(ctx, w.SpaceID, w.ActorID)
				_ = e.Store.DisableUserSpaceSchedules(ctx, w.SpaceID, w.ActorID)
			}
			return
		}
	}

	// 2. Active window guard (0 HTTP requests & 0 tokens outside window).
	tz := run.DefaultCompanionTimezone
	if pol, err := e.Store.GetCompanionPolicy(ctx, w.ActorID, w.SpaceID, w.PrimarySessionID); err == nil {
		if pol.Paused {
			return
		}
		if pol.Timezone != "" {
			tz = pol.Timezone
		}
	}
	if !run.InActiveWindow(w.ActiveWindow, tz, now) {
		return
	}

	// 3. Skip-on-Overrun if prior triggered episode is still running.
	if w.ActiveRunID != "" {
		active, err := e.Store.IsRunActive(ctx, w.ActiveRunID)
		if err != nil || active {
			return
		}
	}

	// 4. Execute 0-token http_json probe.
	probeRes, err := ExecuteHTTPJSONProbe(ctx, e.httpClient(), w.Config, w.CursorState, false, e.SkipURLValidation)
	if err != nil {
		tripped, errs, recErr := e.Store.RecordWatcherError(ctx, w.ID, now)
		if recErr == nil && tripped {
			e.deliverWatcherCircuitTripped(ctx, w, errs, err, now)
		}
		return
	}

	if !probeRes.Triggered {
		_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, false, "", now)
		return
	}

	// 5. Cooldown guard (0 LLM tokens when inside cooldown; read-only check on
	// companion_topic_cooldowns so we never self-block the woken episode's own
	// deliver_update call).
	if w.CooldownSeconds > 0 && w.LastTriggeredAt != nil {
		if now.Before(w.LastTriggeredAt.Add(time.Duration(w.CooldownSeconds) * time.Second)) {
			_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, false, "", now)
			return
		}
	}
	if w.TopicKey != "" {
		inCooldown, err := e.Store.IsTopicInCooldown(ctx, w.SpaceID, w.ActorID, w.AgentID, w.TopicKey, now)
		if err != nil || inCooldown {
			_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, false, "", now)
			return
		}
	}

	// 6. Governance paused + daily budget reservation.
	allowedBudget, _, _, err := e.Store.CheckAndReserveAmbientBudget(ctx, w.SpaceID, w.ActorID, w.AgentID, now)
	if err != nil || !allowedBudget {
		_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, false, "", now)
		return
	}

	// 7. Wake background_episode (100% reuses Stage 1-3 episode + deliver_update pipeline).
	title := strings.TrimSpace("[探针] " + w.Name)
	if len(title) > 120 {
		title = title[:120]
	}
	ep, err := e.Spawner.SpawnBackgroundEpisode(ctx, w.ActorID, w.SpaceID, w.PrimarySessionID, sessionapp.SpawnEpisodeInput{
		Title:      title,
		Task:       buildWatcherWakePrompt(w, probeRes.Signal, now),
		Autonomous: true,
	})
	if err != nil {
		e.logger().Warn("failed spawning watcher episode", "watcher_id", w.ID, "error", err)
		_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, false, "", now)
		return
	}
	_ = e.Store.RecordWatcherSuccess(ctx, w.ID, probeRes.NextCursor, true, ep.RunID, now)
}

func (e *WatcherEngine) processWebhookFlush(ctx context.Context, wh run.CompanionWebhook, now time.Time) {
	if wh.PendingFlushAt == nil {
		return
	}
	// Defer flush without popping pending_events_json if a previous run for this
	// webhook is still active (zero dropped events, zero concurrent overlap).
	if wh.ActiveRunID != "" {
		active, err := e.Store.IsRunActive(ctx, wh.ActiveRunID)
		if err != nil || active {
			return
		}
	}
	events, claimed, err := e.Store.ClaimCompanionWebhookFlush(ctx, wh.ID, *wh.PendingFlushAt, now)
	if err != nil || !claimed || len(events) == 0 {
		return
	}

	// 1. Live membership re-check.
	if e.Access != nil {
		if err := e.Access.CheckAccess(ctx, wh.ActorID, wh.SpaceID); err != nil {
			if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrNotFound) {
				_ = e.Store.DisableUserSpaceWatchersAndWebhooks(ctx, wh.SpaceID, wh.ActorID)
				_ = e.Store.DisableUserSpaceSchedules(ctx, wh.SpaceID, wh.ActorID)
			}
			return
		}
	}

	// 2. Governance paused + daily budget reservation.
	allowedBudget, _, _, err := e.Store.CheckAndReserveAmbientBudget(ctx, wh.SpaceID, wh.ActorID, wh.AgentID, now)
	if err != nil || !allowedBudget {
		return
	}

	// 3. Wake 1 background_episode containing the debounced event batch.
	title := strings.TrimSpace("[Webhook] " + wh.Name)
	if len(title) > 120 {
		title = title[:120]
	}
	ep, err := e.Spawner.SpawnBackgroundEpisode(ctx, wh.ActorID, wh.SpaceID, wh.PrimarySessionID, sessionapp.SpawnEpisodeInput{
		Title:      title,
		Task:       buildWebhookWakePrompt(wh, events, now),
		Autonomous: true,
	})
	if err != nil {
		e.logger().Warn("failed spawning webhook episode", "webhook_id", wh.ID, "error", err)
		return
	}
	_ = e.Store.MarkWebhookActiveRun(ctx, wh.ID, ep.RunID, now)
}

func (e *WatcherEngine) deliverWatcherCircuitTripped(ctx context.Context, w run.CompanionWatcher, consecutive uint16, lastErr error, now time.Time) {
	reason := "upstream_error"
	if lastErr != nil {
		reason = lastErr.Error()
		if len(reason) > 240 {
			reason = reason[:240]
		}
	}
	text := fmt.Sprintf("主动探针「%s」（ID: `%s`）已连续探测失败 %d 次（最近错误：`%s`），为避免无效重试已自动停用。如需恢复，请告诉我修正接口地址或条件后重新启用。",
		w.Name, w.ID, consecutive, reason)
	delivery := sessionlog.Delivery{
		Header:          sessionlog.Header{Type: sessionlog.ProactiveDelivery, Role: "assistant"},
		EventID:         uuid.NewString(),
		MessageID:       uuid.NewString(),
		DeliveredAt:     now,
		SourceSessionID: w.PrimarySessionID,
		SourceRunID:     w.ID,
		Priority:        run.DeliveryLevelNormal,
		Text:            text,
		Capsule: run.HandoffCapsule{
			TriggerKind: "watcher",
			TaskSummary: fmt.Sprintf("Watcher %q auto-disabled after %d consecutive probe errors", w.Name, consecutive),
			KeyFacts:    []string{fmt.Sprintf("watcher_id=%s", w.ID), "error=" + reason},
		},
	}
	idem := fmt.Sprintf("watcher_circuit:%s:%d", w.ID, now.Unix())
	_, _ = e.Store.DeliverToParent(ctx, w.SpaceID, w.PrimarySessionID, delivery, idem)
}

func buildWatcherWakePrompt(w run.CompanionWatcher, signal map[string]any, now time.Time) string {
	sigBytes, _ := json.MarshalIndent(signal, "", "  ")
	var b strings.Builder
	b.WriteString(strings.TrimSpace(w.WakePromptTemplate))
	b.WriteString("\n\n<watcher_signal watcher_id=\"")
	b.WriteString(w.ID)
	b.WriteString("\" name=\"")
	b.WriteString(strings.ReplaceAll(w.Name, `"`, "'"))
	b.WriteString("\" topic_key=\"")
	b.WriteString(w.TopicKey)
	b.WriteString("\" triggered_at=\"")
	b.WriteString(now.UTC().Format(time.RFC3339))
	b.WriteString("\">\n")
	b.Write(sigBytes)
	b.WriteString("\n</watcher_signal>\n")
	b.WriteString("\nVerify whether this signal warrants notifying the user, then call deliver_update with level='urgent'|'normal'|'digest'|'silent'. If you do not call deliver_update, this wake stays silent by default.")
	return b.String()
}

func buildWebhookWakePrompt(wh run.CompanionWebhook, events []run.WebhookPendingEvent, now time.Time) string {
	evBytes, _ := json.MarshalIndent(events, "", "  ")
	var b strings.Builder
	b.WriteString(strings.TrimSpace(wh.WakePromptTemplate))
	b.WriteString("\n\n<webhook_events webhook_id=\"")
	b.WriteString(wh.ID)
	b.WriteString("\" name=\"")
	b.WriteString(strings.ReplaceAll(wh.Name, `"`, "'"))
	b.WriteString("\" count=\"")
	b.WriteString(fmt.Sprintf("%d", len(events)))
	b.WriteString("\" flushed_at=\"")
	b.WriteString(now.UTC().Format(time.RFC3339))
	b.WriteString("\">\n")
	b.Write(evBytes)
	b.WriteString("\n</webhook_events>\n")
	b.WriteString("\nEvaluate this webhook event batch and call deliver_update with level='urgent'|'normal'|'digest'|'silent'. If you do not call deliver_update, this wake stays silent by default.")
	return b.String()
}
