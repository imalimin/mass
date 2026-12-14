package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	DefaultDeepSeekWebBaseURL  = "https://api.deepseek.com"
	DefaultWebSearchTimeout    = 30 * time.Second
	DefaultWebFetchTimeout     = 60 * time.Second
	DefaultWebMaxRetries       = 2
	DefaultWebMaxResponseBytes = int64(8 << 20)
	DefaultWebSearchCount      = 10
	MaxWebSearchCount          = 50
	MaxWebQueryRunes           = 128
	MaxWebURLBytes             = 8192
)

// WebCredentials resolves the DeepSeek API Key for a run snapshot.
// Callers must clear the returned slice after use.
type WebCredentials interface {
	ResolveWebAPIKey(ctx context.Context, s run.Snapshot) ([]byte, error)
}

type WebInput struct {
	CallID         string
	Action         string
	Query          string
	Count          int
	HasCount       bool
	OriQuestion    string
	NeedContent    bool
	HasNeedContent bool
	URL            string
}

type WebService struct {
	Credentials      WebCredentials
	ToolOutputs      *ToolOutputStore
	BaseURL          string
	Transport        http.RoundTripper
	SearchTimeout    time.Duration
	FetchTimeout     time.Duration
	MaxRetries       int
	MaxResponseBytes int64
	InlineBytes      int
	Check            func(context.Context, run.Snapshot) error
}

type deepSeekSearchRequest struct {
	Query       string `json:"query"`
	Count       int    `json:"count,omitempty"`
	OriQuestion string `json:"ori_question,omitempty"`
	NeedContent bool   `json:"need_content,omitempty"`
}

type deepSeekSearchItem struct {
	RerankScore float64 `json:"rerank_score,omitempty"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet,omitempty"`
	Summary     string  `json:"summary,omitempty"`
	Content     string  `json:"content,omitempty"`
	SiteName    string  `json:"site_name,omitempty"`
	Date        string  `json:"date,omitempty"`
}

type deepSeekSearchResponse struct {
	Results []deepSeekSearchItem `json:"results"`
}

type deepSeekFetchRequest struct {
	URL string `json:"url"`
}

type deepSeekFetchResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
}

type webSearchOutput struct {
	Action       string               `json:"action"`
	Query        string               `json:"query"`
	Total        int                  `json:"total"`
	ResultsShown int                  `json:"results_shown,omitempty"`
	Results      []deepSeekSearchItem `json:"results"`
	Truncated    bool                 `json:"truncated,omitempty"`
	Note         string               `json:"note,omitempty"`
	DurationMS   int64                `json:"duration_ms"`
}

type webFetchOutput struct {
	Action       string `json:"action"`
	URL          string `json:"url"`
	Title        string `json:"title"`
	Content      string `json:"content"`
	ContentBytes int    `json:"content_bytes"`
	Truncated    bool   `json:"truncated,omitempty"`
	DurationMS   int64  `json:"duration_ms"`
}

func (w *WebService) baseURL() string {
	if w != nil && strings.TrimSpace(w.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(w.BaseURL), "/")
	}
	return DefaultDeepSeekWebBaseURL
}

func (w *WebService) searchTimeout() time.Duration {
	if w != nil && w.SearchTimeout > 0 {
		return w.SearchTimeout
	}
	return DefaultWebSearchTimeout
}

func (w *WebService) fetchTimeout() time.Duration {
	if w != nil && w.FetchTimeout > 0 {
		return w.FetchTimeout
	}
	return DefaultWebFetchTimeout
}

func (w *WebService) maxRetries() int {
	if w == nil || w.MaxRetries < 0 {
		return DefaultWebMaxRetries
	}
	return w.MaxRetries
}

func (w *WebService) maxResponseBytes() int64 {
	if w != nil && w.MaxResponseBytes > 0 {
		return w.MaxResponseBytes
	}
	return DefaultWebMaxResponseBytes
}

func (w *WebService) inlineLimit() int {
	if w != nil && w.InlineBytes > 0 {
		return w.InlineBytes
	}
	return run.DefaultToolInlineBytes
}

func webErrorResult(code, detail string) run.ToolResult {
	raw, _ := json.Marshal(map[string]string{"error_detail": detail})
	return run.ToolResult{
		Status:     "failed",
		Error:      code,
		SideEffect: "none",
		Complete:   true,
		SourceRefs: []storage.Ref{},
		Data:       raw,
	}
}

func validateWebURL(raw string) error {
	if len(raw) == 0 || len(raw) > MaxWebURLBytes || !utf8.ValidString(raw) {
		return errors.New("url must be a valid UTF-8 HTTP/HTTPS URL between 1 and 8192 bytes")
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") {
		return errors.New("url must not contain whitespace or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("url is not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("url scheme must be http or https")
	}
	if u.Host == "" {
		return errors.New("url must include a host")
	}
	if u.User != nil {
		return errors.New("url must not contain username or password")
	}
	return nil
}

func (w *WebService) Execute(ctx context.Context, s run.Snapshot, in WebInput) (run.ToolResult, error) {
	if w.Check != nil {
		if err := w.Check(ctx, s); err != nil {
			return run.ToolResult{}, err
		}
	}
	switch in.Action {
	case "search":
		if in.URL != "" {
			return webErrorResult("invalid_tool_input", "url is not allowed when action='search'"), nil
		}
		if strings.TrimSpace(in.Query) == "" || utf8.RuneCountInString(in.Query) > MaxWebQueryRunes {
			return webErrorResult("invalid_tool_input", "query is required for action='search' and must be 1-128 non-blank Unicode characters"), nil
		}
		if in.OriQuestion != "" && (strings.TrimSpace(in.OriQuestion) == "" || utf8.RuneCountInString(in.OriQuestion) > MaxWebQueryRunes) {
			return webErrorResult("invalid_tool_input", "ori_question must be 1-128 non-blank Unicode characters"), nil
		}
		count := DefaultWebSearchCount
		if in.HasCount {
			if in.Count < 1 || in.Count > MaxWebSearchCount {
				return webErrorResult("invalid_tool_input", "count must be between 1 and 50"), nil
			}
			count = in.Count
		}
		in.Count = count
		return w.executeSearch(ctx, s, in)
	case "fetch":
		if in.Query != "" || in.HasCount || in.OriQuestion != "" || in.HasNeedContent {
			return webErrorResult("invalid_tool_input", "query, count, ori_question, and need_content are not allowed when action='fetch'"), nil
		}
		if err := validateWebURL(in.URL); err != nil {
			return webErrorResult("invalid_tool_input", err.Error()), nil
		}
		return w.executeFetch(ctx, s, in)
	default:
		return webErrorResult("invalid_tool_input", "action must be 'search' or 'fetch'"), nil
	}
}

func (w *WebService) executeSearch(ctx context.Context, s run.Snapshot, in WebInput) (run.ToolResult, error) {
	started := time.Now()
	reqBody, err := json.Marshal(deepSeekSearchRequest{
		Query:       in.Query,
		Count:       in.Count,
		OriQuestion: in.OriQuestion,
		NeedContent: in.NeedContent,
	})
	if err != nil {
		return webErrorResult("invalid_tool_input", "failed to encode search request"), nil
	}
	body, failResult, callErr := w.postDeepSeek(ctx, s, "search", "/v1/tools/search", reqBody, w.searchTimeout())
	if callErr != nil {
		return run.ToolResult{}, callErr
	}
	if failResult != nil {
		return *failResult, nil
	}
	var parsed deepSeekSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return webErrorResult("web_upstream_failed", "DeepSeek Search API returned malformed JSON"), nil
	}
	if parsed.Results == nil {
		parsed.Results = []deepSeekSearchItem{}
	}
	out := webSearchOutput{
		Action:     "search",
		Query:      in.Query,
		Total:      len(parsed.Results),
		Results:    parsed.Results,
		DurationMS: time.Since(started).Milliseconds(),
	}
	return w.formatSearchResult(ctx, s, in.CallID, out), nil
}

func (w *WebService) executeFetch(ctx context.Context, s run.Snapshot, in WebInput) (run.ToolResult, error) {
	started := time.Now()
	reqBody, err := json.Marshal(deepSeekFetchRequest{URL: in.URL})
	if err != nil {
		return webErrorResult("invalid_tool_input", "failed to encode fetch request"), nil
	}
	body, failResult, callErr := w.postDeepSeek(ctx, s, "fetch", "/v1/tools/fetch", reqBody, w.fetchTimeout())
	if callErr != nil {
		return run.ToolResult{}, callErr
	}
	if failResult != nil {
		return *failResult, nil
	}
	var parsed deepSeekFetchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return webErrorResult("web_upstream_failed", "DeepSeek Fetch API returned malformed JSON"), nil
	}
	out := webFetchOutput{
		Action:       "fetch",
		URL:          in.URL,
		Title:        parsed.Title,
		Content:      parsed.Content,
		ContentBytes: len(parsed.Content),
		DurationMS:   time.Since(started).Milliseconds(),
	}
	return w.formatFetchResult(ctx, s, in.CallID, out), nil
}

func (w *WebService) formatSearchResult(ctx context.Context, s run.Snapshot, callID string, out webSearchOutput) run.ToolResult {
	fullRaw, _ := json.Marshal(out)
	limit := w.inlineLimit()
	if len(fullRaw) <= limit {
		return dataResult(out, "none")
	}
	var spilled []run.SpilledOutput
	spillHint := ""
	if w.ToolOutputs != nil {
		if sp, err := w.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, callID, "web_search", fullRaw, false); err == nil {
			spilled = []run.SpilledOutput{sp}
			spillHint = fmt.Sprintf("Full search results (%d bytes) saved to $%s/%s; inspect with read_file or grep.", len(fullRaw), run.SessionDirEnv, sp.Path)
		}
	}
	preview := out
	preview.Truncated = true
	preview.Note = spillHint
	preview.Results = make([]deepSeekSearchItem, len(out.Results))
	copy(preview.Results, out.Results)

	// Stage 1: drop full page content bodies first while preserving metadata/summaries.
	for i := range preview.Results {
		preview.Results[i].Content = ""
	}
	if raw, _ := json.Marshal(preview); len(raw) <= limit {
		res := dataResult(preview, "none")
		res.Truncated = true
		res.SpilledOutputs = spilled
		return res
	}

	// Stage 2: compact long summaries and keep as many leading ranked results as fit.
	for i := range preview.Results {
		if len(preview.Results[i].Summary) > 320 {
			preview.Results[i].Summary = TruncateUTF8Prefix(preview.Results[i].Summary, 320) + "..."
		}
		if len(preview.Results[i].Snippet) > 200 {
			preview.Results[i].Snippet = TruncateUTF8Prefix(preview.Results[i].Snippet, 200) + "..."
		}
	}
	kept := make([]deepSeekSearchItem, 0, len(preview.Results))
	for _, item := range preview.Results {
		candidate := preview
		candidate.Results = append(kept, item)
		candidate.ResultsShown = len(candidate.Results)
		if raw, _ := json.Marshal(candidate); len(raw) > limit && len(kept) > 0 {
			break
		}
		kept = append(kept, item)
	}
	preview.Results = kept
	preview.ResultsShown = len(kept)
	res := dataResult(preview, "none")
	res.Truncated = true
	res.SpilledOutputs = spilled
	return res
}

func (w *WebService) formatFetchResult(ctx context.Context, s run.Snapshot, callID string, out webFetchOutput) run.ToolResult {
	limit := w.inlineLimit()
	fullRaw, _ := json.Marshal(out)
	if len(fullRaw) <= limit {
		return dataResult(out, "none")
	}
	var spilled []run.SpilledOutput
	marker := fmt.Sprintf("\n... [omitted from %d-byte Markdown page] ...\n", len(out.Content))
	if w.ToolOutputs != nil {
		if sp, err := w.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, callID, "web_fetch", []byte(out.Content), false); err == nil {
			spilled = []run.SpilledOutput{sp}
			marker = fmt.Sprintf("\n... [omitted; full %d-byte Markdown saved to $%s/%s — inspect with read_file (range) or grep] ...\n", len(out.Content), run.SessionDirEnv, sp.Path)
		}
	}
	contentBudget := limit - 1024
	if contentBudget < 512 {
		contentBudget = limit / 2
	}
	preview := out
	preview.Truncated = true
	preview.Content = FormatHeadTailPreview(out.Content, contentBudget, 70, marker)
	res := dataResult(preview, "none")
	res.Truncated = true
	res.SpilledOutputs = spilled
	return res
}

func (w *WebService) postDeepSeek(ctx context.Context, s run.Snapshot, action, endpoint string, payload []byte, timeout time.Duration) ([]byte, *run.ToolResult, error) {
	if w == nil || w.Credentials == nil {
		res := webErrorResult("web_credential_unavailable", "DeepSeek API Key is not configured for this Agent")
		return nil, &res, nil
	}
	apiKey, err := w.Credentials.ResolveWebAPIKey(ctx, s)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, err
		}
		diagnostic.Record(ctx, "warn", "web.credential_unavailable", "action=%s", action)
		res := webErrorResult("web_credential_unavailable", "DeepSeek API Key is missing or unavailable; configure it in the Agent editor")
		return nil, &res, nil
	}
	defer clear(apiKey)

	transport := w.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	fullURL := w.baseURL() + endpoint
	maxAttempts := w.maxRetries() + 1
	maxResp := w.maxResponseBytes()
	authHeader := "Bearer " + string(apiKey)
	defer func() { authHeader = "" }()

	var lastStatus int
	var lastErr error
	var lastMsg string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, fullURL, bytes.NewReader(payload))
		if reqErr != nil {
			cancel()
			res := webErrorResult("web_upstream_failed", "failed to build DeepSeek request")
			return nil, &res, nil
		}
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		started := time.Now()
		resp, doErr := client.Do(req)
		if doErr != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			lastStatus = 0
			lastErr = doErr
			lastMsg = ""
			diagnostic.Record(ctx, "warn", "web.request_failed", "action=%s attempt=%d duration_ms=%d error=%s", action, attempt, time.Since(started).Milliseconds(), classifyWebNetError(doErr))
			if attempt < maxAttempts {
				if waitErr := waitBackoff(ctx, attempt, ""); waitErr != nil {
					return nil, nil, waitErr
				}
				continue
			}
			res := mapWebNetworkError(doErr)
			return nil, &res, nil
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResp+1))
		_ = resp.Body.Close()
		cancel()

		if readErr != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			lastStatus = resp.StatusCode
			lastErr = readErr
			diagnostic.Record(ctx, "warn", "web.request_failed", "action=%s attempt=%d http_status=%d duration_ms=%d error=read_failed", action, attempt, resp.StatusCode, time.Since(started).Milliseconds())
			if attempt < maxAttempts {
				if waitErr := waitBackoff(ctx, attempt, ""); waitErr != nil {
					return nil, nil, waitErr
				}
				continue
			}
			res := mapWebNetworkError(readErr)
			return nil, &res, nil
		}
		if int64(len(body)) > maxResp {
			res := webErrorResult("web_response_too_large", fmt.Sprintf("DeepSeek %s response exceeded %d bytes", action, maxResp))
			return nil, &res, nil
		}
		if resp.StatusCode == http.StatusOK {
			diagnostic.Record(ctx, "info", "web.request_completed", "action=%s attempt=%d http_status=200 duration_ms=%d bytes=%d", action, attempt, time.Since(started).Milliseconds(), len(body))
			return body, nil, nil
		}

		lastStatus = resp.StatusCode
		lastErr = nil
		lastMsg = extractUpstreamErrorMessage(body)
		retryable := isRetryableWebStatus(resp.StatusCode)
		diagnostic.Record(ctx, "warn", "web.request_failed", "action=%s attempt=%d http_status=%d duration_ms=%d retryable=%t", action, attempt, resp.StatusCode, time.Since(started).Milliseconds(), retryable)
		if retryable && attempt < maxAttempts {
			if waitErr := waitBackoff(ctx, attempt, resp.Header.Get("Retry-After")); waitErr != nil {
				return nil, nil, waitErr
			}
			continue
		}
		res := mapWebHTTPError(action, lastStatus, lastMsg)
		return nil, &res, nil
	}

	if lastErr != nil {
		res := mapWebNetworkError(lastErr)
		return nil, &res, nil
	}
	res := mapWebHTTPError(action, lastStatus, lastMsg)
	return nil, &res, nil
}

func isRetryableWebStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func waitBackoff(ctx context.Context, attempt int, retryAfter string) error {
	delay := 250 * time.Millisecond << (attempt - 1)
	if delay > 3*time.Second {
		delay = 3 * time.Second
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > 5*time.Second {
			d = 5 * time.Second
		}
		delay = d
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func classifyWebNetError(err error) string {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timeout"
	}
	return "network_error"
}

func mapWebNetworkError(err error) run.ToolResult {
	if classifyWebNetError(err) == "timeout" {
		return webErrorResult("web_upstream_timeout", "DeepSeek web API request timed out; retry or simplify the request")
	}
	return webErrorResult("web_upstream_failed", "DeepSeek web API request failed due to a network error")
}

func extractUpstreamErrorMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	msg := envelope.Error.Message
	if msg == "" {
		msg = envelope.Message
	}
	if msg == "" {
		msg = envelope.Detail
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 300 {
		msg = TruncateUTF8Prefix(msg, 300)
	}
	return msg
}

func mapWebHTTPError(action string, status int, msg string) run.ToolResult {
	suffix := ""
	if msg != "" {
		suffix = ": " + msg
	}
	switch status {
	case http.StatusUnauthorized:
		return webErrorResult("web_auth_failed", "DeepSeek API authentication failed (HTTP 401); check the configured DeepSeek API Key")
	case http.StatusPaymentRequired:
		return webErrorResult("web_insufficient_balance", "DeepSeek account has insufficient balance (HTTP 402)")
	case http.StatusForbidden:
		return webErrorResult("web_fetch_forbidden", "Target site blocked the fetch request (HTTP 403)"+suffix)
	case http.StatusNotFound:
		return webErrorResult("web_fetch_not_found", "Could not retrieve usable page content (HTTP 404)"+suffix)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return webErrorResult("invalid_tool_input", fmt.Sprintf("DeepSeek %s rejected the parameters (HTTP %d)%s", action, status, suffix))
	case http.StatusTooManyRequests:
		return webErrorResult("web_rate_limited", fmt.Sprintf("DeepSeek %s rate limit exceeded (HTTP 429); try again later", action))
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return webErrorResult("web_upstream_timeout", fmt.Sprintf("DeepSeek %s request timed out (HTTP %d)", action, status))
	default:
		return webErrorResult("web_upstream_failed", fmt.Sprintf("DeepSeek %s request failed (HTTP %d)%s", action, status, suffix))
	}
}
