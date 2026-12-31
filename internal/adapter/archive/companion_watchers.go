package archive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

// resolveCompanionWatcherScope authorizes actor access and resolves the owning
// companion_primary session (either sessionID itself or its parent when called
// from a companion-spawned background_episode such as a pre-market schedule).
func (r *Runtime) resolveCompanionWatcherScope(ctx context.Context, actor, space, sessionID string, allowChildEpisode bool) (primarySessionID, agentID, sessionActor string, err error) {
	if err := r.access(ctx, actor, space); err != nil {
		return "", "", "", err
	}
	if !storage.ValidShortID(sessionID) {
		return "", "", "", identity.ErrInvalid
	}
	var kind string
	var parentID sql.NullString
	err = r.DB.DB.QueryRowContext(ctx,
		"SELECT agent_id, actor_id, COALESCE(kind,'standard'), parent_session_id FROM sessions WHERE space_id=? AND id=?",
		space, sessionID,
	).Scan(&agentID, &sessionActor, &kind, &parentID)
	if err != nil {
		return "", "", "", notFound(err)
	}
	if sessionActor != actor {
		return "", "", "", identity.ErrForbidden
	}
	if kind == run.SessionKindCompanionPrimary {
		return sessionID, agentID, sessionActor, nil
	}
	if allowChildEpisode && kind == run.SessionKindBackgroundEpisode && parentID.Valid && storage.ValidShortID(parentID.String) {
		var pKind, pAgent, pActor string
		err = r.DB.DB.QueryRowContext(ctx,
			"SELECT agent_id, actor_id, COALESCE(kind,'standard') FROM sessions WHERE space_id=? AND id=?",
			space, parentID.String,
		).Scan(&pAgent, &pActor, &pKind)
		if err != nil {
			return "", "", "", notFound(err)
		}
		if pActor != actor {
			return "", "", "", identity.ErrForbidden
		}
		if pKind == run.SessionKindCompanionPrimary {
			return parentID.String, pAgent, pActor, nil
		}
	}
	return "", "", "", run.ErrNotCompanionSession
}

func formatWebhookEndpointTemplate(publicURL, webhookID string) string {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	path := "/api/v1/webhooks/companion/" + webhookID + "?token=<YOUR_OPENAPI_TOKEN>"
	if base == "" {
		return path
	}
	return base + path
}

// ListCompanionWatchersSnapshot returns the read-only watchers and webhooks
// bound to a companion_primary session (with sensitive HTTP headers redacted).
func (r *Runtime) ListCompanionWatchersSnapshot(ctx context.Context, actor, space, sessionID, publicURL string) (run.CompanionWatchersSnapshot, error) {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, false)
	if err != nil {
		return run.CompanionWatchersSnapshot{}, err
	}
	watchers, err := r.listCompanionWatchersByPrimary(ctx, primaryID, true)
	if err != nil {
		return run.CompanionWatchersSnapshot{}, err
	}
	webhooks, err := r.listCompanionWebhooksByPrimary(ctx, primaryID, publicURL)
	if err != nil {
		return run.CompanionWatchersSnapshot{}, err
	}
	return run.CompanionWatchersSnapshot{
		Watchers: watchers,
		Webhooks: webhooks,
	}, nil
}

// ListCompanionWatchers returns watchers for the companion session (or parent
// companion session when called from a companion background_episode).
func (r *Runtime) ListCompanionWatchers(ctx context.Context, actor, space, sessionID string) ([]run.CompanionWatcher, error) {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return nil, err
	}
	return r.listCompanionWatchersByPrimary(ctx, primaryID, true)
}

func (r *Runtime) listCompanionWatchersByPrimary(ctx context.Context, primarySessionID string, redact bool) ([]run.CompanionWatcher, error) {
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, driver,
		        interval_seconds, active_window_json, config_json, cursor_state_json,
		        topic_key, cooldown_seconds, wake_prompt_template, subagent, enabled, next_check_at,
		        active_run_id, last_run_id, consecutive_errors, last_checked_at,
		        last_triggered_at, created_at, updated_at
		 FROM companion_watchers
		 WHERE primary_session_id=?
		 ORDER BY created_at ASC, id ASC`,
		primarySessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanCompanionWatchers(rows)
	if err != nil {
		return nil, err
	}
	if redact {
		for i := range items {
			items[i] = items[i].Redacted()
		}
	}
	return items, nil
}

type storedEncryptedHeaders struct {
	KeyID      string `json:"key_id"`
	Ciphertext []byte `json:"ciphertext"`
}

type storedHTTPJSONWatcherConfig struct {
	run.HTTPJSONWatcherConfig
	EncryptedHeaders *storedEncryptedHeaders `json:"encrypted_headers,omitempty"`
}

func encodeWatcherConfig(cipher identity.Cipher, space, watcherID string, cfg run.HTTPJSONWatcherConfig) ([]byte, error) {
	stored := storedHTTPJSONWatcherConfig{HTTPJSONWatcherConfig: cfg}
	if len(cfg.Headers) > 0 {
		if cipher == nil {
			return nil, fmt.Errorf("%w: credential cipher unavailable", run.ErrUnavailable)
		}
		rawHeaders, err := json.Marshal(cfg.Headers)
		if err != nil {
			return nil, err
		}
		keyID, ciphertext, err := cipher.Seal(space, watcherID, rawHeaders)
		if err != nil {
			return nil, err
		}
		stored.EncryptedHeaders = &storedEncryptedHeaders{
			KeyID:      keyID,
			Ciphertext: ciphertext,
		}
		redacted := make(map[string]string, len(cfg.Headers))
		for k := range cfg.Headers {
			redacted[k] = "***"
		}
		stored.Headers = redacted
	} else {
		stored.Headers = nil
		stored.EncryptedHeaders = nil
	}
	return json.Marshal(stored)
}

func decodeWatcherConfig(raw string) (run.HTTPJSONWatcherConfig, string, []byte) {
	var stored storedHTTPJSONWatcherConfig
	_ = json.Unmarshal([]byte(raw), &stored)
	if stored.EncryptedHeaders != nil {
		return stored.HTTPJSONWatcherConfig, stored.EncryptedHeaders.KeyID, stored.EncryptedHeaders.Ciphertext
	}
	return stored.HTTPJSONWatcherConfig, "", nil
}

func decryptWatcherHeaders(cipher identity.Cipher, space, watcherID, keyID string, ciphertext []byte) (map[string]string, error) {
	if len(ciphertext) == 0 {
		return nil, nil
	}
	if cipher == nil {
		return nil, fmt.Errorf("%w: credential cipher unavailable", run.ErrWatcherAuthFailed)
	}
	plain, err := cipher.Open(space, watcherID, keyID, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", run.ErrWatcherAuthFailed, err)
	}
	var headers map[string]string
	if err := json.Unmarshal(plain, &headers); err != nil {
		return nil, fmt.Errorf("%w: invalid encrypted watcher headers", run.ErrWatcherAuthFailed)
	}
	return headers, nil
}

func scanCompanionWatchers(rows *sql.Rows) ([]run.CompanionWatcher, error) {
	items := []run.CompanionWatcher{}
	for rows.Next() {
		var w run.CompanionWatcher
		var activeWinRaw, cursorRaw, subagent, activeRun, lastRun sql.NullString
		var configRaw string
		var lastChecked, lastTriggered sql.NullTime
		if err := rows.Scan(
			&w.ID, &w.SpaceID, &w.ActorID, &w.AgentID, &w.PrimarySessionID,
			&w.Name, &w.Driver, &w.IntervalSeconds, &activeWinRaw, &configRaw, &cursorRaw,
			&w.TopicKey, &w.CooldownSeconds, &w.WakePromptTemplate, &subagent, &w.Enabled, &w.NextCheckAt,
			&activeRun, &lastRun, &w.ConsecutiveErrors, &lastChecked, &lastTriggered,
			&w.CreatedAt, &w.UpdatedAt,
		); err != nil {
			return nil, err
		}
		w.Subagent = subagent.String
		if activeWinRaw.Valid && strings.TrimSpace(activeWinRaw.String) != "" && strings.TrimSpace(activeWinRaw.String) != "null" {
			var win run.WatcherActiveWindow
			if json.Unmarshal([]byte(activeWinRaw.String), &win) == nil {
				w.ActiveWindow = &win
			}
		}
		w.Config, w.HeadersKeyID, w.HeadersCiphertext = decodeWatcherConfig(configRaw)
		if cursorRaw.Valid && strings.TrimSpace(cursorRaw.String) != "" && strings.TrimSpace(cursorRaw.String) != "null" {
			_ = json.Unmarshal([]byte(cursorRaw.String), &w.CursorState)
		}
		w.ActiveRunID = activeRun.String
		w.LastRunID = lastRun.String
		w.NextCheckAt = w.NextCheckAt.UTC()
		if lastChecked.Valid {
			t := lastChecked.Time.UTC()
			w.LastCheckedAt = &t
		}
		if lastTriggered.Valid {
			t := lastTriggered.Time.UTC()
			w.LastTriggeredAt = &t
		}
		w.CreatedAt = w.CreatedAt.UTC()
		w.UpdatedAt = w.UpdatedAt.UTC()
		items = append(items, w)
	}
	return items, rows.Err()
}

// UpsertCompanionWatcher creates or updates an http_json watcher bound to the
// companion_primary session. Callers should run SSRF + connectivity preflight
// before persisting so CursorState is initialized with the baseline sample.
func (r *Runtime) UpsertCompanionWatcher(ctx context.Context, actor, space, sessionID string, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	primaryID, agentID, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return run.CompanionWatcher{}, err
	}
	name := strings.TrimSpace(in.Name)
	prompt := strings.TrimSpace(in.WakePromptTemplate)
	if name == "" || len(name) > run.MaxWatcherNameBytes || !utf8.ValidString(name) {
		return run.CompanionWatcher{}, fmt.Errorf("%w: name must be 1..%d bytes", run.ErrInvalidWatcherConfig, run.MaxWatcherNameBytes)
	}
	if prompt == "" || len(prompt) > run.MaxWatcherPromptBytes || !utf8.ValidString(prompt) {
		return run.CompanionWatcher{}, fmt.Errorf("%w: wake_prompt_template must be 1..%d bytes", run.ErrInvalidWatcherConfig, run.MaxWatcherPromptBytes)
	}
	if in.IntervalSeconds < run.MinWatcherIntervalSeconds || in.IntervalSeconds > run.MaxWatcherIntervalSeconds {
		return run.CompanionWatcher{}, fmt.Errorf("%w: interval_seconds must be between %d and %d", run.ErrInvalidWatcherConfig, run.MinWatcherIntervalSeconds, run.MaxWatcherIntervalSeconds)
	}
	if err := run.ValidateHTTPJSONWatcherConfig(in.Config); err != nil {
		return run.CompanionWatcher{}, err
	}
	if err := run.ValidateActiveWindow(in.ActiveWindow); err != nil {
		return run.CompanionWatcher{}, err
	}
	topicKey, err := normalizeTopicKey(in.TopicKey)
	if err != nil {
		return run.CompanionWatcher{}, fmt.Errorf("%w: invalid topic_key", run.ErrInvalidWatcherConfig)
	}
	cooldown := run.DefaultWatcherCooldownSeconds
	if in.CooldownSeconds != nil {
		if int(*in.CooldownSeconds) > run.MaxCooldownSeconds {
			return run.CompanionWatcher{}, fmt.Errorf("%w: cooldown_seconds exceeds max %d", run.ErrInvalidWatcherConfig, run.MaxCooldownSeconds)
		}
		cooldown = *in.CooldownSeconds
	}
	subagent := strings.TrimSpace(in.Subagent)
	if subagent != "" && !run.ValidSubagentAlias(subagent) {
		return run.CompanionWatcher{}, fmt.Errorf("%w: invalid subagent alias", run.ErrInvalidWatcherConfig)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	var activeWinArg any
	if in.ActiveWindow != nil {
		raw, err := json.Marshal(in.ActiveWindow)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		activeWinArg = string(raw)
	}
	var cursorArg any
	var cursorVal run.WatcherCursorState
	if in.CursorState != nil {
		cursorVal = *in.CursorState
		raw, err := json.Marshal(cursorVal)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		cursorArg = string(raw)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	nextCheck := now.Add(time.Duration(in.IntervalSeconds) * time.Second)

	watcherID := strings.TrimSpace(in.WatcherID)
	if watcherID != "" {
		if !storage.ValidShortID(watcherID) {
			return run.CompanionWatcher{}, identity.ErrInvalid
		}
		if topicKey == "" {
			topicKey = "watcher:" + watcherID
		}
		var existingEnabled bool
		err := r.DB.DB.QueryRowContext(ctx,
			"SELECT enabled FROM companion_watchers WHERE id=? AND primary_session_id=?",
			watcherID, primaryID,
		).Scan(&existingEnabled)
		if err != nil {
			return run.CompanionWatcher{}, notFound(err)
		}
		if enabled && !existingEnabled {
			if err := r.checkWatcherLimit(ctx, space, actor, agentID); err != nil {
				return run.CompanionWatcher{}, err
			}
		}
		cfgRaw, err := encodeWatcherConfig(r.Cipher, space, watcherID, in.Config)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		_, err = r.DB.DB.ExecContext(ctx,
			`UPDATE companion_watchers
			 SET name=?, interval_seconds=?, active_window_json=?, config_json=?, cursor_state_json=COALESCE(?, cursor_state_json),
			     topic_key=?, cooldown_seconds=?, wake_prompt_template=?, subagent=?, enabled=?, next_check_at=?,
			     consecutive_errors=0, updated_at=?
			 WHERE id=? AND primary_session_id=?`,
			name, in.IntervalSeconds, activeWinArg, string(cfgRaw), cursorArg,
			topicKey, cooldown, prompt, nullableString(subagent), enabled, nextCheck, now,
			watcherID, primaryID,
		)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		w, err := r.getCompanionWatcherByID(ctx, watcherID, primaryID)
		if err != nil {
			return run.CompanionWatcher{}, err
		}
		return w.Redacted(), nil
	}

	if enabled {
		if err := r.checkWatcherLimit(ctx, space, actor, agentID); err != nil {
			return run.CompanionWatcher{}, err
		}
	}
	watcherID = storage.NewShortID()
	if topicKey == "" {
		topicKey = "watcher:" + watcherID
	}
	cfgRaw, err := encodeWatcherConfig(r.Cipher, space, watcherID, in.Config)
	if err != nil {
		return run.CompanionWatcher{}, err
	}
	_, err = r.DB.DB.ExecContext(ctx,
		`INSERT INTO companion_watchers
		 (id, space_id, actor_id, agent_id, primary_session_id, name, driver,
		  interval_seconds, active_window_json, config_json, cursor_state_json,
		  topic_key, cooldown_seconds, wake_prompt_template, subagent, enabled, next_check_at,
		  active_run_id, last_run_id, consecutive_errors, last_checked_at, last_triggered_at,
		  created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, 0, NULL, NULL, ?, ?)`,
		watcherID, space, actor, agentID, primaryID, name, run.WatcherDriverHTTPJSON,
		in.IntervalSeconds, activeWinArg, string(cfgRaw), cursorArg,
		topicKey, cooldown, prompt, nullableString(subagent), enabled, nextCheck, now, now,
	)
	if err != nil {
		return run.CompanionWatcher{}, err
	}
	return run.CompanionWatcher{
		ID:                 watcherID,
		SpaceID:            space,
		ActorID:            actor,
		AgentID:            agentID,
		PrimarySessionID:   primaryID,
		Name:               name,
		Driver:             run.WatcherDriverHTTPJSON,
		IntervalSeconds:    in.IntervalSeconds,
		ActiveWindow:       in.ActiveWindow,
		Config:             in.Config,
		CursorState:        cursorVal,
		TopicKey:           topicKey,
		CooldownSeconds:    cooldown,
		WakePromptTemplate: prompt,
		Subagent:           subagent,
		Enabled:            enabled,
		NextCheckAt:        nextCheck,
		CreatedAt:          now,
		UpdatedAt:          now,
	}.Redacted(), nil
}

func (r *Runtime) checkWatcherLimit(ctx context.Context, space, actor, agentID string) error {
	var count int
	if err := r.DB.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM companion_watchers WHERE space_id=? AND actor_id=? AND agent_id=? AND enabled=TRUE",
		space, actor, agentID,
	).Scan(&count); err != nil {
		return err
	}
	if count >= run.MaxWatchersPerCompanion {
		return run.ErrWatcherLimitExceeded
	}
	return nil
}

func (r *Runtime) getCompanionWatcherByID(ctx context.Context, watcherID, primarySessionID string) (run.CompanionWatcher, error) {
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, driver,
		        interval_seconds, active_window_json, config_json, cursor_state_json,
		        topic_key, cooldown_seconds, wake_prompt_template, subagent, enabled, next_check_at,
		        active_run_id, last_run_id, consecutive_errors, last_checked_at,
		        last_triggered_at, created_at, updated_at
		 FROM companion_watchers
		 WHERE id=? AND primary_session_id=?`,
		watcherID, primarySessionID,
	)
	if err != nil {
		return run.CompanionWatcher{}, err
	}
	defer rows.Close()
	items, err := scanCompanionWatchers(rows)
	if err != nil {
		return run.CompanionWatcher{}, err
	}
	if len(items) == 0 {
		return run.CompanionWatcher{}, identity.ErrNotFound
	}
	return items[0], nil
}

// GetCompanionWatcherRawTarget loads the unredacted URL and decrypted HTTP
// headers of an existing watcher strictly inside server memory so
// UpsertCompanionWatcher can preserve redacted ("***") or omitted headers
// without leaking secrets outward.
func (r *Runtime) GetCompanionWatcherRawTarget(ctx context.Context, actor, space, sessionID, watcherID string) (string, map[string]string, error) {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return "", nil, err
	}
	if !storage.ValidShortID(watcherID) {
		return "", nil, identity.ErrInvalid
	}
	w, err := r.getCompanionWatcherByID(ctx, watcherID, primaryID)
	if err != nil {
		return "", nil, err
	}
	headers, err := decryptWatcherHeaders(r.Cipher, w.SpaceID, w.ID, w.HeadersKeyID, w.HeadersCiphertext)
	if err != nil {
		return "", nil, err
	}
	return w.Config.URL, headers, nil
}

// DeleteCompanionWatcher permanently removes a watcher owned by the companion session.
func (r *Runtime) DeleteCompanionWatcher(ctx context.Context, actor, space, sessionID, watcherID string) error {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return err
	}
	if !storage.ValidShortID(watcherID) {
		return identity.ErrInvalid
	}
	res, err := r.DB.DB.ExecContext(ctx,
		"DELETE FROM companion_watchers WHERE id=? AND primary_session_id=?",
		watcherID, primaryID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return identity.ErrNotFound
	}
	return nil
}

// ListCompanionWebhooks returns webhooks bound to the companion session.
func (r *Runtime) ListCompanionWebhooks(ctx context.Context, actor, space, sessionID, publicURL string) ([]run.CompanionWebhook, error) {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return nil, err
	}
	return r.listCompanionWebhooksByPrimary(ctx, primaryID, publicURL)
}

func (r *Runtime) listCompanionWebhooksByPrimary(ctx context.Context, primarySessionID, publicURL string) ([]run.CompanionWebhook, error) {
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name,
		        debounce_seconds, filter_expr, wake_prompt_template, subagent,
		        pending_events_json, pending_flush_at, active_run_id, last_run_id,
		        enabled, created_at, updated_at
		 FROM companion_webhooks
		 WHERE primary_session_id=?
		 ORDER BY created_at ASC, id ASC`,
		primarySessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCompanionWebhooks(rows, publicURL)
}

func scanCompanionWebhooks(rows *sql.Rows, publicURL string) ([]run.CompanionWebhook, error) {
	items := []run.CompanionWebhook{}
	for rows.Next() {
		var wh run.CompanionWebhook
		var filterRaw, subagent, pendingRaw, activeRun, lastRun sql.NullString
		var pendingFlush sql.NullTime
		if err := rows.Scan(
			&wh.ID, &wh.SpaceID, &wh.ActorID, &wh.AgentID, &wh.PrimarySessionID,
			&wh.Name, &wh.DebounceSeconds, &filterRaw, &wh.WakePromptTemplate, &subagent,
			&pendingRaw, &pendingFlush, &activeRun, &lastRun,
			&wh.Enabled, &wh.CreatedAt, &wh.UpdatedAt,
		); err != nil {
			return nil, err
		}
		wh.Subagent = subagent.String
		if filterRaw.Valid && strings.TrimSpace(filterRaw.String) != "" && strings.TrimSpace(filterRaw.String) != "null" {
			var f map[string]any
			if json.Unmarshal([]byte(filterRaw.String), &f) == nil {
				wh.FilterExpr = f
			}
		}
		if pendingRaw.Valid && strings.TrimSpace(pendingRaw.String) != "" && strings.TrimSpace(pendingRaw.String) != "null" {
			var evs []run.WebhookPendingEvent
			if json.Unmarshal([]byte(pendingRaw.String), &evs) == nil {
				wh.PendingEvents = evs
				wh.PendingCount = len(evs)
			}
		}
		if pendingFlush.Valid {
			t := pendingFlush.Time.UTC()
			wh.PendingFlushAt = &t
		}
		wh.ActiveRunID = activeRun.String
		wh.LastRunID = lastRun.String
		wh.EndpointTemplate = formatWebhookEndpointTemplate(publicURL, wh.ID)
		wh.CreatedAt = wh.CreatedAt.UTC()
		wh.UpdatedAt = wh.UpdatedAt.UTC()
		items = append(items, wh)
	}
	return items, rows.Err()
}

// CreateCompanionWebhook creates a passive webhook endpoint bound to the
// companion_primary session. Auth reuses Space OpenAPI Tokens with the
// companion_webhooks permission via pure URL ?token=<openapi_token>.
func (r *Runtime) CreateCompanionWebhook(ctx context.Context, actor, space, sessionID, publicURL string, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	primaryID, agentID, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return run.CompanionWebhook{}, err
	}
	name := strings.TrimSpace(in.Name)
	prompt := strings.TrimSpace(in.WakePromptTemplate)
	if name == "" || len(name) > run.MaxWatcherNameBytes || !utf8.ValidString(name) {
		return run.CompanionWebhook{}, fmt.Errorf("%w: name must be 1..%d bytes", run.ErrInvalidWatcherConfig, run.MaxWatcherNameBytes)
	}
	if prompt == "" || len(prompt) > run.MaxWatcherPromptBytes || !utf8.ValidString(prompt) {
		return run.CompanionWebhook{}, fmt.Errorf("%w: wake_prompt_template must be 1..%d bytes", run.ErrInvalidWatcherConfig, run.MaxWatcherPromptBytes)
	}
	debounce := run.DefaultWebhookDebounceSeconds
	if in.DebounceSeconds != nil {
		if *in.DebounceSeconds > run.MaxWebhookDebounceSeconds {
			return run.CompanionWebhook{}, fmt.Errorf("%w: debounce_seconds must be 0..%d", run.ErrInvalidWatcherConfig, run.MaxWebhookDebounceSeconds)
		}
		debounce = *in.DebounceSeconds
	}
	subagent := strings.TrimSpace(in.Subagent)
	if subagent != "" && !run.ValidSubagentAlias(subagent) {
		return run.CompanionWebhook{}, fmt.Errorf("%w: invalid subagent alias", run.ErrInvalidWatcherConfig)
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	var count int
	if err := r.DB.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM companion_webhooks WHERE space_id=? AND actor_id=? AND agent_id=?",
		space, actor, agentID,
	).Scan(&count); err != nil {
		return run.CompanionWebhook{}, err
	}
	if count >= run.MaxWebhooksPerCompanion {
		return run.CompanionWebhook{}, run.ErrWebhookLimitExceeded
	}
	var filterArg any
	if len(in.FilterExpr) > 0 {
		raw, err := json.Marshal(in.FilterExpr)
		if err != nil {
			return run.CompanionWebhook{}, err
		}
		if len(raw) > 4096 {
			return run.CompanionWebhook{}, fmt.Errorf("%w: filter_expr exceeds 4096 bytes", run.ErrInvalidWatcherConfig)
		}
		filterArg = string(raw)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := storage.NewShortID()
	_, err = r.DB.DB.ExecContext(ctx,
		`INSERT INTO companion_webhooks
		 (id, space_id, actor_id, agent_id, primary_session_id, name,
		  debounce_seconds, filter_expr, wake_prompt_template, subagent,
		  pending_events_json, pending_flush_at, active_run_id, last_run_id,
		  enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, NULL, ?, ?, ?)`,
		id, space, actor, agentID, primaryID, name,
		debounce, filterArg, prompt, nullableString(subagent), enabled, now, now,
	)
	if err != nil {
		return run.CompanionWebhook{}, err
	}
	return run.CompanionWebhook{
		ID:                 id,
		SpaceID:            space,
		ActorID:            actor,
		AgentID:            agentID,
		PrimarySessionID:   primaryID,
		Name:               name,
		DebounceSeconds:    debounce,
		FilterExpr:         in.FilterExpr,
		WakePromptTemplate: prompt,
		Subagent:           subagent,
		Enabled:            enabled,
		EndpointTemplate:   formatWebhookEndpointTemplate(publicURL, id),
		CreatedAt:          now,
		UpdatedAt:          now,
	}, nil
}

// DeleteCompanionWebhook deletes a webhook rule owned by the companion session.
func (r *Runtime) DeleteCompanionWebhook(ctx context.Context, actor, space, sessionID, webhookID string) error {
	primaryID, _, _, err := r.resolveCompanionWatcherScope(ctx, actor, space, sessionID, true)
	if err != nil {
		return err
	}
	if !storage.ValidShortID(webhookID) {
		return identity.ErrInvalid
	}
	res, err := r.DB.DB.ExecContext(ctx,
		"DELETE FROM companion_webhooks WHERE id=? AND primary_session_id=?",
		webhookID, primaryID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return identity.ErrNotFound
	}
	return nil
}

// EnqueueCompanionWebhookEvent authenticates ownership of webhookID by
// (space, actor), evaluates filter_expr (0-token drop if unmatched), and
// atomically appends the event into companion_webhooks.pending_events_json
// with a bounded debounce flush timestamp.
func (r *Runtime) EnqueueCompanionWebhookEvent(ctx context.Context, space, actor, webhookID string, rawPayload []byte, now time.Time) (matched bool, pendingCount int, err error) {
	if !storage.ValidShortID(webhookID) {
		return false, 0, identity.ErrNotFound
	}
	var decoded any
	if err := json.Unmarshal(rawPayload, &decoded); err != nil {
		return false, 0, identity.ErrInvalid
	}

	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var debounce uint32
	var enabled bool
	var filterRaw, pendingRaw sql.NullString
	var pendingFlush sql.NullTime
	err = tx.QueryRowContext(ctx,
		`SELECT debounce_seconds, enabled, filter_expr, pending_events_json, pending_flush_at
		 FROM companion_webhooks
		 WHERE id=? AND space_id=? AND actor_id=?
		 FOR UPDATE`,
		webhookID, space, actor,
	).Scan(&debounce, &enabled, &filterRaw, &pendingRaw, &pendingFlush)
	if err != nil {
		return false, 0, notFound(err)
	}
	if !enabled {
		return false, 0, identity.ErrConflict
	}
	if filterRaw.Valid && strings.TrimSpace(filterRaw.String) != "" && strings.TrimSpace(filterRaw.String) != "null" {
		var filter map[string]any
		if json.Unmarshal([]byte(filterRaw.String), &filter) == nil {
			if !run.MatchWebhookFilter(filter, decoded) {
				if err := tx.Commit(); err != nil {
					return false, 0, err
				}
				tx = nil
				return false, 0, nil
			}
		}
	}

	var events []run.WebhookPendingEvent
	if pendingRaw.Valid && strings.TrimSpace(pendingRaw.String) != "" && strings.TrimSpace(pendingRaw.String) != "null" {
		_ = json.Unmarshal([]byte(pendingRaw.String), &events)
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	// Compact payload representation capped at 4 KiB per buffered item.
	compactPayload := compactWebhookPayload(rawPayload, 4096)
	events = append(events, run.WebhookPendingEvent{
		ReceivedAt: nowUTC,
		Payload:    compactPayload,
	})
	if len(events) > run.MaxWebhookPendingEvents {
		events = events[len(events)-run.MaxWebhookPendingEvents:]
	}
	encodedEvents, err := json.Marshal(events)
	if err != nil {
		return false, 0, err
	}

	// Compute flush deadline: keep the earliest event's +debounce ceiling so
	// continuous storms always flush deterministically instead of starving.
	var flushAt time.Time
	if debounce == 0 {
		flushAt = nowUTC
	} else if pendingFlush.Valid {
		flushAt = pendingFlush.Time.UTC()
	} else {
		flushAt = nowUTC.Add(time.Duration(debounce) * time.Second)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE companion_webhooks
		 SET pending_events_json=?, pending_flush_at=?, updated_at=?
		 WHERE id=?`,
		string(encodedEvents), flushAt, nowUTC, webhookID,
	); err != nil {
		return false, 0, err
	}
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	tx = nil
	return true, len(events), nil
}

func compactWebhookPayload(raw []byte, maxBytes int) json.RawMessage {
	var buf strings.Builder
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) <= maxBytes {
		return json.RawMessage(trimmed)
	}
	truncated := truncateUTF8Bytes(trimmed, maxBytes-64, "...")
	wrapped, _ := json.Marshal(map[string]any{
		"_truncated": true,
		"excerpt":    truncated,
	})
	buf.Write(wrapped)
	return json.RawMessage(buf.String())
}

// DueCompanionWatchers returns enabled watchers whose next_check_at <= now.
func (r *Runtime) DueCompanionWatchers(ctx context.Context, now time.Time, limit int) ([]run.CompanionWatcher, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, driver,
		        interval_seconds, active_window_json, config_json, cursor_state_json,
		        topic_key, cooldown_seconds, wake_prompt_template, subagent, enabled, next_check_at,
		        active_run_id, last_run_id, consecutive_errors, last_checked_at,
		        last_triggered_at, created_at, updated_at
		 FROM companion_watchers
		 WHERE enabled=TRUE AND next_check_at <= ?
		 ORDER BY next_check_at ASC, id ASC
		 LIMIT ?`,
		now.UTC().Truncate(time.Microsecond), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCompanionWatchers(rows)
}

// ClaimCompanionWatcher optimistically claims a due watcher across nodes and
// advances next_check_at in a single CAS UPDATE.
func (r *Runtime) ClaimCompanionWatcher(ctx context.Context, w run.CompanionWatcher, nextCheck, now time.Time) (bool, error) {
	res, err := r.DB.DB.ExecContext(ctx,
		`UPDATE companion_watchers
		 SET next_check_at=?, last_checked_at=?, updated_at=?
		 WHERE id=? AND enabled=TRUE AND next_check_at=?`,
		nextCheck.UTC().Truncate(time.Microsecond),
		now.UTC().Truncate(time.Microsecond),
		now.UTC().Truncate(time.Microsecond),
		w.ID, w.NextCheckAt.UTC().Truncate(time.Microsecond),
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// RecordWatcherSuccess persists updated cursor_state_json, resets
// consecutive_errors, and optionally binds the spawned run ID.
func (r *Runtime) RecordWatcherSuccess(ctx context.Context, watcherID string, cursor run.WatcherCursorState, triggered bool, activeRunID string, now time.Time) error {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	ts := now.UTC().Truncate(time.Microsecond)
	if triggered && activeRunID != "" {
		_, err = r.DB.DB.ExecContext(ctx,
			`UPDATE companion_watchers
			 SET cursor_state_json=?, consecutive_errors=0, active_run_id=?, last_run_id=?, last_triggered_at=?, updated_at=?
			 WHERE id=?`,
			string(raw), activeRunID, activeRunID, ts, ts, watcherID,
		)
		return err
	}
	_, err = r.DB.DB.ExecContext(ctx,
		`UPDATE companion_watchers
		 SET cursor_state_json=?, consecutive_errors=0, updated_at=?
		 WHERE id=?`,
		string(raw), ts, watcherID,
	)
	return err
}

// RecordWatcherError increments consecutive_errors and auto-disables the
// watcher once it reaches maxErrors (defaults to MaxWatcherConsecutiveErrors=10,
// or MaxWatcherAuthErrors=3 for 401/403/missing credential failures).
func (r *Runtime) RecordWatcherError(ctx context.Context, watcherID string, maxErrors uint16, now time.Time) (tripped bool, consecutive uint16, err error) {
	if maxErrors == 0 {
		maxErrors = run.MaxWatcherConsecutiveErrors
	}
	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	var curErrors uint16
	var enabled bool
	if err := tx.QueryRowContext(ctx,
		"SELECT consecutive_errors, enabled FROM companion_watchers WHERE id=? FOR UPDATE",
		watcherID,
	).Scan(&curErrors, &enabled); err != nil {
		return false, 0, err
	}
	nextErrors := curErrors + 1
	nextEnabled := enabled
	if nextErrors >= maxErrors && enabled {
		nextEnabled = false
		tripped = true
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE companion_watchers SET consecutive_errors=?, enabled=?, updated_at=? WHERE id=?",
		nextErrors, nextEnabled, now.UTC().Truncate(time.Microsecond), watcherID,
	); err != nil {
		return false, 0, err
	}
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	tx = nil
	return tripped, nextErrors, nil
}

// ReserveWatcherAlertCooldown deduplicates repeated watcher system alerts
// (such as multiple watchers sharing an expired credential on the same host)
// via companion_topic_cooldowns.
func (r *Runtime) ReserveWatcherAlertCooldown(ctx context.Context, space, actor, agentID, topicKey string, cooldownSec int, now time.Time) (bool, error) {
	norm, err := normalizeTopicKey(topicKey)
	if err != nil || norm == "" || cooldownSec <= 0 {
		return true, nil
	}
	allowed, _, _, err := r.checkAndUpdateTopicCooldown(ctx, space, actor, agentID, norm, run.DeliveryLevelNormal, "", cooldownSec, now.UTC().Truncate(time.Microsecond))
	return allowed, err
}

// IsTopicInCooldown performs a read-only check on companion_topic_cooldowns
// without writing a new cooldown window (so watcher pre-trigger throttling
// never self-blocks the woken episode's own deliver_update call).
func (r *Runtime) IsTopicInCooldown(ctx context.Context, space, actor, agentID, topicKey string, now time.Time) (bool, error) {
	if topicKey == "" {
		return false, nil
	}
	var until time.Time
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT cooldown_until
		 FROM companion_topic_cooldowns
		 WHERE space_id=? AND actor_id=? AND agent_id=? AND topic_key=?`,
		space, actor, agentID, topicKey,
	).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return until.UTC().After(now.UTC()), nil
}

// DueCompanionWebhooks returns enabled webhooks whose debounce flush time <= now.
func (r *Runtime) DueCompanionWebhooks(ctx context.Context, now time.Time, limit int) ([]run.CompanionWebhook, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name,
		        debounce_seconds, filter_expr, wake_prompt_template, subagent,
		        pending_events_json, pending_flush_at, active_run_id, last_run_id,
		        enabled, created_at, updated_at
		 FROM companion_webhooks
		 WHERE enabled=TRUE AND pending_flush_at IS NOT NULL AND pending_flush_at <= ?
		 ORDER BY pending_flush_at ASC, id ASC
		 LIMIT ?`,
		now.UTC().Truncate(time.Microsecond), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCompanionWebhooks(rows, "")
}

// ClaimCompanionWebhookFlush atomically pops pending_events_json and clears
// pending_flush_at for a due webhook so exactly one node spawns the batch run.
func (r *Runtime) ClaimCompanionWebhookFlush(ctx context.Context, webhookID string, expectedFlush time.Time, now time.Time) ([]run.WebhookPendingEvent, bool, error) {
	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	var pendingRaw sql.NullString
	var flushAt sql.NullTime
	var enabled bool
	if err := tx.QueryRowContext(ctx,
		"SELECT enabled, pending_events_json, pending_flush_at FROM companion_webhooks WHERE id=? FOR UPDATE",
		webhookID,
	).Scan(&enabled, &pendingRaw, &flushAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !enabled || !flushAt.Valid || !flushAt.Time.UTC().Equal(expectedFlush.UTC().Truncate(time.Microsecond)) {
		return nil, false, nil
	}
	var events []run.WebhookPendingEvent
	if pendingRaw.Valid && strings.TrimSpace(pendingRaw.String) != "" && strings.TrimSpace(pendingRaw.String) != "null" {
		_ = json.Unmarshal([]byte(pendingRaw.String), &events)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE companion_webhooks SET pending_events_json=NULL, pending_flush_at=NULL, updated_at=? WHERE id=?",
		now.UTC().Truncate(time.Microsecond), webhookID,
	); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	tx = nil
	if len(events) == 0 {
		return nil, false, nil
	}
	return events, true, nil
}

// MarkWebhookActiveRun binds the spawned run ID to the webhook row.
func (r *Runtime) MarkWebhookActiveRun(ctx context.Context, webhookID, runID string, now time.Time) error {
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_webhooks SET active_run_id=?, last_run_id=?, updated_at=? WHERE id=?",
		runID, runID, now.UTC().Truncate(time.Microsecond), webhookID,
	)
	return err
}

// SettleActiveWatchersAndWebhooks settles any watcher/webhook active_run_id
// whose run has reached a terminal status, crediting runs.total_tokens to
// companion_policies.used_daily_tokens and clearing active_run_id while keeping
// last_run_id intact for zero-coupling AutoDeliverEpisode silent detection.
func (r *Runtime) SettleActiveWatchersAndWebhooks(ctx context.Context, now time.Time) error {
	ts := now.UTC().Truncate(time.Microsecond)
	if err := r.settleActiveTriggerTable(ctx, "companion_watchers", ts); err != nil {
		return err
	}
	return r.settleActiveTriggerTable(ctx, "companion_webhooks", ts)
}

func (r *Runtime) settleActiveTriggerTable(ctx context.Context, table string, ts time.Time) error {
	rows, err := r.DB.DB.QueryContext(ctx,
		fmt.Sprintf(`SELECT t.id, t.space_id, t.actor_id, t.agent_id, t.active_run_id, r.total_tokens
		 FROM %s t
		 JOIN runs r ON r.id = t.active_run_id
		 WHERE t.active_run_id IS NOT NULL
		   AND r.status IN ('succeeded','failed','cancelled')
		 LIMIT 50`, table),
	)
	if err != nil {
		return err
	}
	type item struct {
		id, space, actor, agent, runID string
		tokens                         uint64
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.space, &it.actor, &it.agent, &it.runID, &it.tokens); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		res, err := r.DB.DB.ExecContext(ctx,
			fmt.Sprintf("UPDATE %s SET active_run_id=NULL, updated_at=? WHERE id=? AND active_run_id=?", table),
			ts, it.id, it.runID,
		)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		if it.tokens > 0 {
			_, _ = r.DB.DB.ExecContext(ctx,
				`UPDATE companion_policies
				 SET used_daily_tokens = used_daily_tokens + ?, updated_at=?
				 WHERE space_id=? AND actor_id=? AND agent_id=?`,
				it.tokens, ts, it.space, it.actor, it.agent,
			)
		}
	}
	return nil
}

// DisableUserSpaceWatchersAndWebhooks disables all watchers and webhooks for
// a user in a space when membership or access is revoked.
func (r *Runtime) DisableUserSpaceWatchersAndWebhooks(ctx context.Context, space, actor string) error {
	ts := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_watchers SET enabled=FALSE, updated_at=? WHERE space_id=? AND actor_id=? AND enabled=TRUE",
		ts, space, actor,
	); err != nil {
		return err
	}
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_webhooks SET enabled=FALSE, pending_events_json=NULL, pending_flush_at=NULL, updated_at=? WHERE space_id=? AND actor_id=? AND enabled=TRUE",
		ts, space, actor,
	)
	return err
}

// autonomousWatcherOrWebhookKind returns "watcher", "webhook", or "" by
// checking companion_watchers and companion_webhooks via active_run_id /
// last_run_id (zero changes to runs table or sessions.request_key).
func (r *Runtime) autonomousWatcherOrWebhookKind(ctx context.Context, runID string) string {
	if r == nil || r.DB == nil || r.DB.DB == nil || runID == "" {
		return ""
	}
	var kind string
	if err := r.DB.DB.QueryRowContext(ctx,
		`SELECT CASE
		   WHEN EXISTS(SELECT 1 FROM companion_watchers WHERE active_run_id=? OR last_run_id=?) THEN 'watcher'
		   WHEN EXISTS(SELECT 1 FROM companion_webhooks WHERE active_run_id=? OR last_run_id=?) THEN 'webhook'
		   ELSE ''
		 END`,
		runID, runID, runID, runID,
	).Scan(&kind); err != nil {
		return ""
	}
	return kind
}

// isAutonomousWatcherOrWebhookRun reports whether runID was woken autonomously
// by a companion watcher or webhook.
func (r *Runtime) isAutonomousWatcherOrWebhookRun(ctx context.Context, runID string) bool {
	return r.autonomousWatcherOrWebhookKind(ctx, runID) != ""
}
