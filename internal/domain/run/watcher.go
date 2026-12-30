package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	WatcherTool           = "watcher"
	WatcherDriverHTTPJSON = "http_json"

	WatcherOpGT             = "gt"
	WatcherOpGTE            = "gte"
	WatcherOpLT             = "lt"
	WatcherOpLTE            = "lte"
	WatcherOpEQ             = "eq"
	WatcherOpNEQ            = "neq"
	WatcherOpChanged        = "changed"
	WatcherOpContains       = "contains"
	WatcherOpPctChangeGTE   = "pct_change_gte"
	WatcherOpPctChangeLTE   = "pct_change_lte"
	WatcherOpAbsPctChangeGE = "abs_pct_change_gte"

	MinWatcherIntervalSeconds     uint32 = 10
	MaxWatcherIntervalSeconds     uint32 = 86400
	DefaultWatcherCooldownSeconds uint32 = 1800
	MaxWatchersPerCompanion              = 30
	MaxWebhooksPerCompanion              = 20
	MaxWatcherConsecutiveErrors   uint16 = 10
	MaxWatcherAuthErrors          uint16 = 3
	WatcherAuthAlertCooldownSec          = 3600
	MaxWebhookDebounceSeconds     uint32 = 300
	DefaultWebhookDebounceSeconds uint32 = 15
	MaxWebhookPendingEvents              = 50
	MaxWatcherResponseBytes              = 512 << 10
	MaxWatcherRequestBodyBytes           = 16 << 10
	MaxWebhookPayloadBytes               = 128 << 10
	MaxWatcherNameBytes                  = 100
	MaxWatcherPromptBytes                = 16384
)

var (
	ErrWatcherLimitExceeded = errors.New("watcher_limit_exceeded")
	ErrWebhookLimitExceeded = errors.New("webhook_limit_exceeded")
	ErrInvalidWatcherConfig = errors.New("invalid_watcher_config")
	ErrForbiddenTargetHost  = errors.New("forbidden_target_host")
	ErrWatcherAuthFailed    = errors.New("watcher_auth_failed")
)

// WatcherActiveWindow constrains when a watcher actively polls (0 requests
// outside the configured local-time weekday/time ranges).
type WatcherActiveWindow struct {
	Timezone string   `json:"timezone,omitempty"`
	Days     []int    `json:"days,omitempty"`   // 0=Sun..6=Sat (7 also accepted as Sun)
	Ranges   []string `json:"ranges,omitempty"` // e.g. ["09:25-11:35", "12:55-15:05"]
}

// WatcherHeaderRef dynamically resolves a request header value at probe time
// from a JSON file stored inside the companion primary session's workspace,
// keeping plaintext credentials out of LLM context, session.jsonl, and DB.
type WatcherHeaderRef struct {
	Prefix            string `json:"prefix,omitempty"`
	WorkspaceJSONFile string `json:"workspace_json_file"`
	JSONPath          string `json:"json_path"`
}

// HTTPJSONWatcherConfig defines the declarative http_json probe target and
// deterministic trigger rule.
type HTTPJSONWatcherConfig struct {
	Method      string                      `json:"method,omitempty"` // "GET" (default) or "POST"
	URL         string                      `json:"url"`
	Headers     map[string]string           `json:"headers,omitempty"`
	HeaderRefs  map[string]WatcherHeaderRef `json:"header_refs,omitempty"`
	Body        json.RawMessage             `json:"body,omitempty"` // Optional JSON body for POST
	ExtractPath string                      `json:"extract_path,omitempty"`
	Operator    string                      `json:"operator"`
	Threshold   *float64                    `json:"threshold,omitempty"`
	TargetValue string                      `json:"target_value,omitempty"`
}

// WatcherCursorState stores cross-poll baseline state for change / pct_change
// evaluation and HTTP conditional caching.
type WatcherCursorState struct {
	LastValue    any      `json:"last_value,omitempty"`
	LastNumeric  *float64 `json:"last_numeric,omitempty"`
	LastHash     string   `json:"last_hash,omitempty"`
	ETag         string   `json:"etag,omitempty"`
	LastModified string   `json:"last_modified,omitempty"`
}

// CompanionWatcher represents a 0-token active polling probe row.
type CompanionWatcher struct {
	ID                 string                `json:"id"`
	SpaceID            string                `json:"space_id"`
	ActorID            string                `json:"actor_id"`
	AgentID            string                `json:"agent_id"`
	PrimarySessionID   string                `json:"primary_session_id"`
	Name               string                `json:"name"`
	Driver             string                `json:"driver"`
	IntervalSeconds    uint32                `json:"interval_seconds"`
	ActiveWindow       *WatcherActiveWindow  `json:"active_window,omitempty"`
	Config             HTTPJSONWatcherConfig `json:"config"`
	CursorState        WatcherCursorState    `json:"cursor_state,omitempty"`
	TopicKey           string                `json:"topic_key"`
	CooldownSeconds    uint32                `json:"cooldown_seconds"`
	WakePromptTemplate string                `json:"wake_prompt_template"`
	Subagent           string                `json:"subagent,omitempty"`
	Enabled            bool                  `json:"enabled"`
	NextCheckAt        time.Time             `json:"next_check_at"`
	ActiveRunID        string                `json:"active_run_id,omitempty"`
	LastRunID          string                `json:"last_run_id,omitempty"`
	ConsecutiveErrors  uint16                `json:"consecutive_errors"`
	LastCheckedAt      *time.Time            `json:"last_checked_at,omitempty"`
	LastTriggeredAt    *time.Time            `json:"last_triggered_at,omitempty"`
	CreatedAt          time.Time             `json:"created_at"`
	UpdatedAt          time.Time             `json:"updated_at"`
}

// Redacted returns a copy safe for read-only HTTP responses with sensitive
// custom HTTP header values replaced by "***".
func (w CompanionWatcher) Redacted() CompanionWatcher {
	if len(w.Config.Headers) > 0 {
		redacted := make(map[string]string, len(w.Config.Headers))
		for k := range w.Config.Headers {
			redacted[k] = "***"
		}
		w.Config.Headers = redacted
	}
	return w
}

// CompanionWatcherUpsertInput is used to create or update a watcher.
type CompanionWatcherUpsertInput struct {
	WatcherID          string                `json:"watcher_id,omitempty"`
	Name               string                `json:"name"`
	IntervalSeconds    uint32                `json:"interval_seconds"`
	ActiveWindow       *WatcherActiveWindow  `json:"active_window,omitempty"`
	Config             HTTPJSONWatcherConfig `json:"config"`
	CursorState        *WatcherCursorState   `json:"cursor_state,omitempty"`
	TopicKey           string                `json:"topic_key,omitempty"`
	CooldownSeconds    *uint32               `json:"cooldown_seconds,omitempty"`
	WakePromptTemplate string                `json:"wake_prompt_template"`
	Subagent           string                `json:"subagent,omitempty"`
	Enabled            *bool                 `json:"enabled,omitempty"`
}

// WebhookPendingEvent is one debounced event item stored in
// companion_webhooks.pending_events_json.
type WebhookPendingEvent struct {
	ReceivedAt time.Time       `json:"received_at"`
	Payload    json.RawMessage `json:"payload"`
}

// CompanionWebhook represents a passive push webhook endpoint row.
type CompanionWebhook struct {
	ID                 string                `json:"id"`
	SpaceID            string                `json:"space_id"`
	ActorID            string                `json:"actor_id"`
	AgentID            string                `json:"agent_id"`
	PrimarySessionID   string                `json:"primary_session_id"`
	Name               string                `json:"name"`
	DebounceSeconds    uint32                `json:"debounce_seconds"`
	FilterExpr         map[string]any        `json:"filter_expr,omitempty"`
	WakePromptTemplate string                `json:"wake_prompt_template"`
	Subagent           string                `json:"subagent,omitempty"`
	PendingCount       int                   `json:"pending_count"`
	PendingEvents      []WebhookPendingEvent `json:"-"`
	PendingFlushAt     *time.Time            `json:"pending_flush_at,omitempty"`
	ActiveRunID        string                `json:"active_run_id,omitempty"`
	LastRunID          string                `json:"last_run_id,omitempty"`
	Enabled            bool                  `json:"enabled"`
	EndpointTemplate   string                `json:"endpoint_template,omitempty"`
	CreatedAt          time.Time             `json:"created_at"`
	UpdatedAt          time.Time             `json:"updated_at"`
}

// CompanionWebhookCreateInput creates a new webhook rule bound to a companion session.
type CompanionWebhookCreateInput struct {
	Name               string         `json:"name"`
	DebounceSeconds    *uint32        `json:"debounce_seconds,omitempty"`
	FilterExpr         map[string]any `json:"filter_expr,omitempty"`
	WakePromptTemplate string         `json:"wake_prompt_template"`
	Subagent           string         `json:"subagent,omitempty"`
	Enabled            *bool          `json:"enabled,omitempty"`
}

// CompanionWatchersSnapshot is returned by the read-only HTTP companion watchers endpoint.
type CompanionWatchersSnapshot struct {
	Watchers []CompanionWatcher `json:"watchers"`
	Webhooks []CompanionWebhook `json:"webhooks"`
}

// ValidateHTTPJSONWatcherConfig checks method, body, header_refs, operator, threshold/value, and header syntax.
func ValidateHTTPJSONWatcherConfig(cfg HTTPJSONWatcherConfig) error {
	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = "GET"
	}
	if method != "GET" && method != "POST" {
		return fmt.Errorf("%w: method must be GET or POST", ErrInvalidWatcherConfig)
	}
	if len(cfg.Body) > 0 {
		if method != "POST" {
			return fmt.Errorf("%w: body is only allowed when method is POST", ErrInvalidWatcherConfig)
		}
		if len(cfg.Body) > MaxWatcherRequestBodyBytes || !json.Valid(cfg.Body) {
			return fmt.Errorf("%w: body must be valid JSON <= %d bytes", ErrInvalidWatcherConfig, MaxWatcherRequestBodyBytes)
		}
	}
	if strings.TrimSpace(cfg.URL) == "" || len(cfg.URL) > 4096 || !utf8.ValidString(cfg.URL) {
		return fmt.Errorf("%w: url is required", ErrInvalidWatcherConfig)
	}
	if len(cfg.ExtractPath) > 256 || !utf8.ValidString(cfg.ExtractPath) {
		return fmt.Errorf("%w: invalid extract_path", ErrInvalidWatcherConfig)
	}
	if len(cfg.Headers)+len(cfg.HeaderRefs) > 16 {
		return fmt.Errorf("%w: at most 16 custom headers/header_refs are allowed", ErrInvalidWatcherConfig)
	}
	for k, v := range cfg.Headers {
		k = strings.TrimSpace(k)
		if k == "" || len(k) > 128 || len(v) > 2048 || strings.ContainsAny(k+v, "\r\n\x00") {
			return fmt.Errorf("%w: invalid header %q", ErrInvalidWatcherConfig, k)
		}
	}
	for k, ref := range cfg.HeaderRefs {
		k = strings.TrimSpace(k)
		file := strings.TrimSpace(ref.WorkspaceJSONFile)
		jp := strings.TrimSpace(ref.JSONPath)
		if k == "" || len(k) > 128 || strings.ContainsAny(k+ref.Prefix, "\r\n\x00") || len(ref.Prefix) > 64 {
			return fmt.Errorf("%w: invalid header_ref %q", ErrInvalidWatcherConfig, k)
		}
		if file == "" || len(file) > 256 || strings.HasPrefix(file, "/") || strings.Contains(file, "\\") || strings.Contains(file, "..") || strings.ContainsAny(file, "\r\n\x00") {
			return fmt.Errorf("%w: invalid workspace_json_file in header_ref %q", ErrInvalidWatcherConfig, k)
		}
		if jp == "" || len(jp) > 256 {
			return fmt.Errorf("%w: json_path is required in header_ref %q", ErrInvalidWatcherConfig, k)
		}
	}
	switch cfg.Operator {
	case WatcherOpGT, WatcherOpGTE, WatcherOpLT, WatcherOpLTE,
		WatcherOpPctChangeGTE, WatcherOpPctChangeLTE, WatcherOpAbsPctChangeGE:
		if cfg.Threshold == nil || math.IsNaN(*cfg.Threshold) || math.IsInf(*cfg.Threshold, 0) {
			return fmt.Errorf("%w: operator %q requires a finite numeric threshold", ErrInvalidWatcherConfig, cfg.Operator)
		}
		if cfg.Operator == WatcherOpAbsPctChangeGE && *cfg.Threshold < 0 {
			return fmt.Errorf("%w: abs_pct_change_gte threshold must be >= 0", ErrInvalidWatcherConfig)
		}
	case WatcherOpEQ, WatcherOpNEQ, WatcherOpChanged:
		// TargetValue optional for neq/changed (defaults to change detection vs previous cursor).
		if cfg.Operator == WatcherOpEQ && cfg.TargetValue == "" && cfg.Threshold == nil {
			return fmt.Errorf("%w: operator eq requires target_value or threshold", ErrInvalidWatcherConfig)
		}
	case WatcherOpContains:
		if cfg.TargetValue == "" {
			return fmt.Errorf("%w: operator contains requires non-empty target_value", ErrInvalidWatcherConfig)
		}
	default:
		return fmt.Errorf("%w: unsupported operator %q", ErrInvalidWatcherConfig, cfg.Operator)
	}
	return nil
}

// ValidateActiveWindow verifies weekday numbers and HH:MM-HH:MM range syntax.
func ValidateActiveWindow(win *WatcherActiveWindow) error {
	if win == nil {
		return nil
	}
	if win.Timezone != "" {
		if _, err := time.LoadLocation(win.Timezone); err != nil {
			return fmt.Errorf("%w: invalid active_window timezone", ErrInvalidWatcherConfig)
		}
	}
	for _, d := range win.Days {
		if d < 0 || d > 7 {
			return fmt.Errorf("%w: active_window day must be 0..7", ErrInvalidWatcherConfig)
		}
	}
	for _, r := range win.Ranges {
		if _, _, err := parseHHMMRange(r); err != nil {
			return fmt.Errorf("%w: invalid active_window range %q", ErrInvalidWatcherConfig, r)
		}
	}
	return nil
}

func parseHHMMRange(raw string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 2 {
		return 0, 0, errors.New("bad range")
	}
	start, err := parseHHMMMinutes(parts[0])
	if err != nil {
		return 0, 0, err
	}
	end, err := parseHHMMMinutes(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return start, end, nil
}

func parseHHMMMinutes(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) != 5 || raw[2] != ':' {
		return 0, errors.New("bad hh:mm")
	}
	h, err := strconv.Atoi(raw[:2])
	if err != nil || h < 0 || h > 23 {
		return 0, errors.New("bad hour")
	}
	m, err := strconv.Atoi(raw[3:])
	if err != nil || m < 0 || m > 59 {
		return 0, errors.New("bad minute")
	}
	return h*60 + m, nil
}

// InActiveWindow reports whether now falls inside win (nil window means always active).
func InActiveWindow(win *WatcherActiveWindow, fallbackTZ string, now time.Time) bool {
	if win == nil {
		return true
	}
	tz := strings.TrimSpace(win.Timezone)
	if tz == "" {
		tz = strings.TrimSpace(fallbackTZ)
	}
	if tz == "" {
		tz = DefaultCompanionTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	if len(win.Days) > 0 {
		wd := int(local.Weekday()) // 0=Sun..6=Sat
		matched := false
		for _, d := range win.Days {
			if d == 7 {
				d = 0
			}
			if d == wd {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(win.Ranges) == 0 {
		return true
	}
	curMin := local.Hour()*60 + local.Minute()
	for _, r := range win.Ranges {
		start, end, err := parseHHMMRange(r)
		if err != nil {
			continue
		}
		if start <= end {
			if curMin >= start && curMin <= end {
				return true
			}
		} else {
			// Overnight range like 22:00-06:00.
			if curMin >= start || curMin <= end {
				return true
			}
		}
	}
	return false
}

// ExtractJSONPath extracts a nested value using dot and bracket syntax
// (e.g. "price", "$.data.items[0].price", "status.indicator").
func ExtractJSONPath(doc any, path string) (any, bool) {
	path = strings.TrimSpace(path)
	if path == "" || path == "$" {
		return doc, true
	}
	path = strings.TrimPrefix(path, "$.")
	path = strings.TrimPrefix(path, "$")
	cur := doc
	i := 0
	for i < len(path) {
		switch path[i] {
		case '.':
			i++
			continue
		case '[':
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return nil, false
			}
			token := strings.TrimSpace(path[i+1 : i+end])
			i += end + 1
			if len(token) >= 2 && ((token[0] == '"' && token[len(token)-1] == '"') || (token[0] == '\'' && token[len(token)-1] == '\'')) {
				key := token[1 : len(token)-1]
				m, ok := cur.(map[string]any)
				if !ok {
					return nil, false
				}
				cur, ok = m[key]
				if !ok {
					return nil, false
				}
				continue
			}
			idx, err := strconv.Atoi(token)
			if err != nil || idx < 0 {
				return nil, false
			}
			arr, ok := cur.([]any)
			if !ok || idx >= len(arr) {
				return nil, false
			}
			cur = arr[idx]
		default:
			start := i
			for i < len(path) && path[i] != '.' && path[i] != '[' {
				i++
			}
			key := path[start:i]
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			cur, ok = m[key]
			if !ok {
				return nil, false
			}
		}
	}
	return cur, true
}

func extractNumeric(val any) (float64, bool) {
	switch v := val.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(strings.ReplaceAll(v, ",", ""))
		s = strings.TrimSuffix(s, "%")
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func stringifyExtracted(val any) string {
	switch v := val.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// EvaluateWatcherCondition parses an HTTP JSON response, extracts the configured
// field, updates cursor state, and evaluates the deterministic trigger condition.
// When isBaseline is true (preflight creation), it validates extraction and returns
// the initial cursor state without triggering.
func EvaluateWatcherCondition(cfg HTTPJSONWatcherConfig, prev WatcherCursorState, body []byte, isBaseline bool) (triggered bool, next WatcherCursorState, signal map[string]any, err error) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return false, prev, nil, fmt.Errorf("response is not valid JSON: %w", err)
	}
	val, ok := ExtractJSONPath(doc, cfg.ExtractPath)
	if !ok {
		return false, prev, nil, fmt.Errorf("extract_path %q not found in JSON response", cfg.ExtractPath)
	}
	canonicalBytes, _ := json.Marshal(val)
	sum := sha256.Sum256(canonicalBytes)
	valHash := hex.EncodeToString(sum[:])

	next = prev
	next.LastValue = val
	next.LastHash = valHash

	num, hasNum := extractNumeric(val)
	if hasNum {
		numCopy := num
		next.LastNumeric = &numCopy
	}

	signal = map[string]any{
		"extract_path": cfg.ExtractPath,
		"operator":     cfg.Operator,
		"value":        val,
	}
	if prev.LastValue != nil {
		signal["previous_value"] = prev.LastValue
	}
	if cfg.Threshold != nil {
		signal["threshold"] = *cfg.Threshold
	}
	if cfg.TargetValue != "" {
		signal["target_value"] = cfg.TargetValue
	}

	// Verify numeric extractability even during baseline preflight for numeric operators.
	switch cfg.Operator {
	case WatcherOpGT, WatcherOpGTE, WatcherOpLT, WatcherOpLTE,
		WatcherOpPctChangeGTE, WatcherOpPctChangeLTE, WatcherOpAbsPctChangeGE:
		if !hasNum {
			return false, prev, nil, fmt.Errorf("extracted value %q is not numeric for operator %q", stringifyExtracted(val), cfg.Operator)
		}
	}
	if isBaseline {
		return false, next, signal, nil
	}

	switch cfg.Operator {
	case WatcherOpGT:
		triggered = num > *cfg.Threshold
	case WatcherOpGTE:
		triggered = num >= *cfg.Threshold
	case WatcherOpLT:
		triggered = num < *cfg.Threshold
	case WatcherOpLTE:
		triggered = num <= *cfg.Threshold
	case WatcherOpPctChangeGTE, WatcherOpPctChangeLTE, WatcherOpAbsPctChangeGE:
		if prev.LastNumeric == nil || *prev.LastNumeric == 0 {
			return false, next, signal, nil
		}
		pct := ((num - *prev.LastNumeric) / math.Abs(*prev.LastNumeric)) * 100
		signal["pct_change"] = math.Round(pct*10000) / 10000
		switch cfg.Operator {
		case WatcherOpPctChangeGTE:
			triggered = pct >= *cfg.Threshold
		case WatcherOpPctChangeLTE:
			triggered = pct <= *cfg.Threshold
		case WatcherOpAbsPctChangeGE:
			triggered = math.Abs(pct) >= *cfg.Threshold
		}
	case WatcherOpEQ:
		if cfg.Threshold != nil && hasNum {
			triggered = num == *cfg.Threshold
		} else {
			triggered = stringifyExtracted(val) == cfg.TargetValue
		}
	case WatcherOpNEQ:
		if cfg.TargetValue != "" {
			triggered = stringifyExtracted(val) != cfg.TargetValue
		} else if cfg.Threshold != nil && hasNum {
			triggered = num != *cfg.Threshold
		} else {
			triggered = prev.LastHash != "" && prev.LastHash != valHash
		}
	case WatcherOpChanged:
		triggered = prev.LastHash != "" && prev.LastHash != valHash
	case WatcherOpContains:
		triggered = strings.Contains(strings.ToLower(stringifyExtracted(val)), strings.ToLower(cfg.TargetValue))
	}
	return triggered, next, signal, nil
}

// MatchWebhookFilter checks lightweight key/path equality predicates against
// a decoded JSON webhook payload. Empty filter matches all payloads.
func MatchWebhookFilter(filterExpr map[string]any, payload any) bool {
	if len(filterExpr) == 0 {
		return true
	}
	for path, want := range filterExpr {
		got, ok := ExtractJSONPath(payload, path)
		if !ok {
			return false
		}
		switch expected := want.(type) {
		case []any:
			matched := false
			gotStr := stringifyExtracted(got)
			for _, candidate := range expected {
				if stringifyExtracted(candidate) == gotStr {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		default:
			if stringifyExtracted(got) != stringifyExtracted(expected) {
				return false
			}
		}
	}
	return true
}
