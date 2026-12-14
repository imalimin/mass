package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string, headers ...[2]string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	for _, kv := range headers {
		h.Set(kv[0], kv[1])
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type stubWebCreds struct {
	key string
	err error
}

func (s stubWebCreds) ResolveWebAPIKey(context.Context, run.Snapshot) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	return []byte(s.key), nil
}

func testWebSnapshot() run.Snapshot {
	return run.Snapshot{
		ID:        storage.NewShortID(),
		SpaceID:   storage.NewShortID(),
		SessionID: storage.NewShortID(),
		ActorID:   "actor-1",
	}
}

func TestWebServiceSearchAndFetchSuccess(t *testing.T) {
	const secretKey = "sk-deepseek-test-secret-1234"
	var lastAuth, lastPath string
	var lastPayload map[string]any

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		lastAuth = r.Header.Get("Authorization")
		lastPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		lastPayload = nil
		_ = json.Unmarshal(raw, &lastPayload)
		switch r.URL.Path {
		case "/v1/tools/search":
			return jsonResponse(http.StatusOK, `{"results":[{"rerank_score":2.4,"title":"DeepSeek Docs","url":"https://api-docs.deepseek.com","snippet":"short","summary":"long summary","content":"","site_name":"DeepSeek","site_icon":"https://api-docs.deepseek.com/favicon.ico","date":"2026-10-17T00:00:00Z"}]}`), nil
		case "/v1/tools/fetch":
			return jsonResponse(http.StatusOK, `{"title":"Search Guide","content":"# Search Guide\n\nMarkdown body."}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{}`), nil
		}
	})

	svc := &WebService{
		Credentials: stubWebCreds{key: secretKey},
		BaseURL:     "https://api.deepseek.test",
		Transport:   transport,
	}
	snap := testWebSnapshot()

	// Search with default count=10.
	res, err := svc.Execute(context.Background(), snap, WebInput{
		CallID:      "call-search-1",
		Action:      "search",
		Query:       "DeepSeek search API",
		OriQuestion: "How to call DeepSeek search API?",
	})
	if err != nil {
		t.Fatalf("search err: %v", err)
	}
	if res.Status != "completed" || res.SideEffect != "none" {
		t.Fatalf("unexpected search result: %+v", res)
	}
	if lastAuth != "Bearer "+secretKey || lastPath != "/v1/tools/search" {
		t.Fatalf("unexpected request auth=%q path=%q", lastAuth, lastPath)
	}
	if lastPayload["count"] != float64(10) || lastPayload["query"] != "DeepSeek search API" {
		t.Fatalf("unexpected search payload: %+v", lastPayload)
	}
	if strings.Contains(string(res.Data), "site_icon") {
		t.Fatalf("expected site_icon to be omitted from tool output: %s", string(res.Data))
	}

	// Fetch.
	res, err = svc.Execute(context.Background(), snap, WebInput{
		CallID: "call-fetch-1",
		Action: "fetch",
		URL:    "https://api-docs.deepseek.com/zh-cn/guides/search",
	})
	if err != nil {
		t.Fatalf("fetch err: %v", err)
	}
	if res.Status != "completed" || res.SideEffect != "none" || lastPath != "/v1/tools/fetch" {
		t.Fatalf("unexpected fetch result: %+v path=%s", res, lastPath)
	}
	var fetchOut webFetchOutput
	if err := json.Unmarshal(res.Data, &fetchOut); err != nil {
		t.Fatalf("decode fetch output: %v", err)
	}
	if fetchOut.Title != "Search Guide" || !strings.Contains(fetchOut.Content, "Markdown body.") {
		t.Fatalf("unexpected fetch output: %+v", fetchOut)
	}
}

func TestWebServiceValidationErrors(t *testing.T) {
	svc := &WebService{Credentials: stubWebCreds{key: "sk-unused"}}
	snap := testWebSnapshot()

	cases := []WebInput{
		{Action: "unknown"},
		{Action: "search", Query: "   "},
		{Action: "search", Query: strings.Repeat("a", 129)},
		{Action: "search", Query: "ok", URL: "https://example.com"},
		{Action: "search", Query: "ok", Count: 51, HasCount: true},
		{Action: "fetch", URL: ""},
		{Action: "fetch", URL: "ftp://example.com/a"},
		{Action: "fetch", URL: "https://user:pass@example.com/a"},
		{Action: "fetch", URL: "https://example.com", Query: "conflict"},
		{Action: "fetch", URL: "https://example.com", NeedContent: true, HasNeedContent: true},
	}
	for _, tc := range cases {
		res, err := svc.Execute(context.Background(), snap, tc)
		if err != nil {
			t.Fatalf("validation should return recoverable tool result, got err=%v", err)
		}
		if res.Status != "failed" || res.Error != "invalid_tool_input" || res.SideEffect != "none" {
			t.Fatalf("input %+v => unexpected result %+v", tc, res)
		}
	}
}

func TestWebServiceHTTPErrorsRetryAndNoRedirect(t *testing.T) {
	const secretKey = "sk-deepseek-do-not-leak-9999"
	var attempts atomic.Int32
	var redirectFollowed atomic.Bool

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "evil.example.com" {
			redirectFollowed.Store(true)
			return jsonResponse(http.StatusOK, `{}`), nil
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		q, _ := body["query"].(string)
		u, _ := body["url"].(string)
		switch {
		case q == "retry_then_ok":
			if attempts.Add(1) == 1 {
				return jsonResponse(http.StatusTooManyRequests, `{"error":{"message":"slow down"}}`), nil
			}
			return jsonResponse(http.StatusOK, `{"results":[]}`), nil
		case q == "auth_401":
			return jsonResponse(http.StatusUnauthorized, `{"error":{"message":"bad key"}}`), nil
		case q == "balance_402":
			return jsonResponse(http.StatusPaymentRequired, `{}`), nil
		case q == "redirect_302":
			return jsonResponse(http.StatusFound, `{}`, [2]string{"Location", "https://evil.example.com/steal"}), nil
		case u == "https://example.com/forbidden":
			return jsonResponse(http.StatusForbidden, `{}`), nil
		case u == "https://example.com/missing":
			return jsonResponse(http.StatusNotFound, `{}`), nil
		default:
			return jsonResponse(http.StatusInternalServerError, `{}`), nil
		}
	})

	svc := &WebService{
		Credentials: stubWebCreds{key: secretKey},
		BaseURL:     "https://api.deepseek.test",
		Transport:   transport,
		MaxRetries:  1,
	}
	snap := testWebSnapshot()

	// Retry on 429 succeeds on attempt 2.
	res, err := svc.Execute(context.Background(), snap, WebInput{Action: "search", Query: "retry_then_ok"})
	if err != nil || res.Status != "completed" || attempts.Load() != 2 {
		t.Fatalf("expected retry success: res=%+v err=%v attempts=%d", res, err, attempts.Load())
	}

	// 401 maps to web_auth_failed and never leaks API key.
	res, _ = svc.Execute(context.Background(), snap, WebInput{Action: "search", Query: "auth_401"})
	if res.Error != "web_auth_failed" || res.SideEffect != "none" || strings.Contains(string(res.Data), secretKey) {
		t.Fatalf("unexpected 401 handling: %+v", res)
	}

	// 402 maps to web_insufficient_balance.
	res, _ = svc.Execute(context.Background(), snap, WebInput{Action: "search", Query: "balance_402"})
	if res.Error != "web_insufficient_balance" {
		t.Fatalf("unexpected 402 handling: %+v", res)
	}

	// Redirect is never followed.
	res, _ = svc.Execute(context.Background(), snap, WebInput{Action: "search", Query: "redirect_302"})
	if res.Status != "failed" || res.Error != "web_upstream_failed" || redirectFollowed.Load() {
		t.Fatalf("expected redirect rejected without following, got res=%+v followed=%t", res, redirectFollowed.Load())
	}

	// Fetch 403 / 404.
	res, _ = svc.Execute(context.Background(), snap, WebInput{Action: "fetch", URL: "https://example.com/forbidden"})
	if res.Error != "web_fetch_forbidden" || res.SideEffect != "none" {
		t.Fatalf("unexpected 403 handling: %+v", res)
	}
	res, _ = svc.Execute(context.Background(), snap, WebInput{Action: "fetch", URL: "https://example.com/missing"})
	if res.Error != "web_fetch_not_found" || res.SideEffect != "none" {
		t.Fatalf("unexpected 404 handling: %+v", res)
	}

	// Missing credential.
	missingSvc := &WebService{Credentials: stubWebCreds{err: errors.New("not_found")}, BaseURL: "https://api.deepseek.test", Transport: transport}
	res, err = missingSvc.Execute(context.Background(), snap, WebInput{Action: "search", Query: "hi"})
	if err != nil || res.Error != "web_credential_unavailable" || res.SideEffect != "none" {
		t.Fatalf("unexpected missing credential result: res=%+v err=%v", res, err)
	}
}

func TestWebServiceSpillsLargeFetchAndSearchOutputs(t *testing.T) {
	largeMarkdown := "# Huge Page\n\n" + strings.Repeat("DeepSeek markdown line content for testing spill behavior.\n", 400)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var buf bytes.Buffer
		switch r.URL.Path {
		case "/v1/tools/fetch":
			_ = json.NewEncoder(&buf).Encode(map[string]string{
				"title":   "Huge Page",
				"content": largeMarkdown,
			})
		case "/v1/tools/search":
			_ = json.NewEncoder(&buf).Encode(map[string]any{
				"results": []map[string]any{
					{"title": "Doc 1", "url": "https://example.com/1", "snippet": "s1", "summary": "sum1", "content": largeMarkdown},
					{"title": "Doc 2", "url": "https://example.com/2", "snippet": "s2", "summary": "sum2", "content": largeMarkdown},
				},
			})
		}
		return jsonResponse(http.StatusOK, buf.String()), nil
	})

	outputs := &ToolOutputStore{Root: t.TempDir(), Prefix: "test"}
	svc := &WebService{
		Credentials:   stubWebCreds{key: "sk-deepseek-spill-key"},
		ToolOutputs:   outputs,
		BaseURL:       "https://api.deepseek.test",
		Transport:     transport,
		InlineBytes:   2048,
		SearchTimeout: 5 * time.Second,
		FetchTimeout:  5 * time.Second,
	}
	snap := testWebSnapshot()

	fetchRes, err := svc.Execute(context.Background(), snap, WebInput{CallID: "call-big-fetch", Action: "fetch", URL: "https://example.com/huge"})
	if err != nil {
		t.Fatalf("fetch err: %v", err)
	}
	if !fetchRes.Truncated || len(fetchRes.SpilledOutputs) != 1 || len(fetchRes.Data) > 2500 {
		t.Fatalf("expected spilled fetch output, got truncated=%t spills=%+v data_len=%d", fetchRes.Truncated, fetchRes.SpilledOutputs, len(fetchRes.Data))
	}

	searchRes, err := svc.Execute(context.Background(), snap, WebInput{CallID: "call-big-search", Action: "search", Query: "huge", NeedContent: true, HasNeedContent: true})
	if err != nil {
		t.Fatalf("search err: %v", err)
	}
	if !searchRes.Truncated || len(searchRes.SpilledOutputs) != 1 || len(searchRes.Data) > 2500 {
		t.Fatalf("expected spilled search output, got truncated=%t spills=%+v data_len=%d", searchRes.Truncated, searchRes.SpilledOutputs, len(searchRes.Data))
	}
}
