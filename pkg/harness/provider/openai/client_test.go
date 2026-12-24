package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenAIClientStreamTextToolsAndUsage(t *testing.T) {
	var seenIncludeUsage bool
	var seenAuth string

	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"role":"assistant","reasoning_content":"think "}}]}`,
		`data: {"choices":[{"delta":{"content":"hello "}}]}`,
		`data: {"choices":[{"delta":{"content":"world","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.txt\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":10}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	client := &Client{
		Credentials: func(context.Context) (string, string, error) {
			return "sk-test", "https://api.example.test/v1", nil
		},
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenAuth = r.Header.Get("Authorization")
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			if opts, ok := body["stream_options"].(map[string]any); ok {
				seenIncludeUsage, _ = opts["include_usage"].(bool)
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/event-stream")
			hdr.Set("X-Request-Id", "req-123")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		}),
	}
	var streamed strings.Builder
	reply, err := client.Stream(context.Background(), core.ModelRequest{
		Model: core.ModelConfig{ModelID: "gpt-test", MaxOutputTokens: 256, Temperature: 0.2},
		Messages: []core.Message{
			{Role: "user", Content: "hi"},
		},
		IncludeUsage: true,
	}, func(d core.TextDelta) error {
		streamed.WriteString(d.Text)
		return nil
	})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	if !seenIncludeUsage {
		t.Fatal("expected stream_options.include_usage=true")
	}
	if seenAuth != "Bearer sk-test" {
		t.Fatalf("unexpected auth header %q", seenAuth)
	}
	if streamed.String() != "hello world" || reply.Message.Content != "hello world" {
		t.Fatalf("unexpected text: streamed=%q content=%q", streamed.String(), reply.Message.Content)
	}
	if reply.FinishReason != "tool_calls" || len(reply.Message.ToolCalls) != 1 {
		t.Fatalf("unexpected tool calls: %+v", reply)
	}
	if reply.Message.ToolCalls[0].Arguments != `{"path":"a.txt"}` {
		t.Fatalf("unexpected args: %q", reply.Message.ToolCalls[0].Arguments)
	}
	if reply.Usage.Input == nil || *reply.Usage.Input != 120 || reply.Usage.CacheRead == nil || *reply.Usage.CacheRead != 40 || reply.Usage.ReasoningTokens == nil || *reply.Usage.ReasoningTokens != 10 {
		t.Fatalf("unexpected usage: %+v", reply.Usage)
	}
	if reply.Trace.ProviderRequestID != "req-123" || reply.Trace.Reasoning == nil || *reply.Trace.Reasoning != "think " {
		t.Fatalf("unexpected trace: %+v", reply.Trace)
	}
}

func TestOpenAIClientErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		body   string
		check  func(error) bool
	}{
		{429, `{"error":{"message":"rate limit"}}`, func(err error) bool {
			var mf *core.ModelFailure
			return errors.As(err, &mf) && mf.Retryable && mf.Status == 429
		}},
		{400, `{"error":{"code":"context_length_exceeded","message":"too many tokens"}}`, func(err error) bool {
			return errors.Is(err, core.ErrOverflow)
		}},
		{400, `{"error":{"message":"model does not support vision"}}`, func(err error) bool {
			return errors.Is(err, core.ErrVisionUnsupported)
		}},
		{400, `{"error":{"type":"invalid_request_error","code":"invalid_param","message":"bad field with Bearer tok-secret-123"}}`, func(err error) bool {
			var mf *core.ModelFailure
			return errors.As(err, &mf) && !mf.Retryable && mf.Status == 400 && mf.Code == "model_http_400" &&
				strings.Contains(mf.Detail, "invalid_param") &&
				!strings.Contains(mf.Detail, "tok-secret-123") &&
				strings.Contains(err.Error(), "http 400")
		}},
	}
	for _, tc := range cases {
		client := &Client{
			Credentials: func(context.Context) (string, string, error) { return "k", "https://api.example.test/v1", nil },
			Base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewBufferString(tc.body)),
				}, nil
			}),
		}
		_, err := client.Stream(context.Background(), core.ModelRequest{
			Model:    core.ModelConfig{ModelID: "m"},
			Messages: []core.Message{{Role: "user", Content: "hi"}},
		}, nil)
		if !tc.check(err) {
			t.Fatalf("status=%d body=%s unexpected err=%v", tc.status, tc.body, err)
		}
	}
	if got := maxResponseBodyBytesFor(32000); got != 64<<20 {
		t.Fatalf("maxResponseBodyBytesFor(32000) = %d, want %d", got, 64<<20)
	}
	if got := maxResponseBodyBytesFor(128000); got != 128000*1024 {
		t.Fatalf("maxResponseBodyBytesFor(128000) = %d, want %d", got, 128000*1024)
	}
	if got := maxResponseBodyBytesFor(1_000_000); got != 256<<20 {
		t.Fatalf("maxResponseBodyBytesFor(1_000_000) = %d, want cap %d", got, 256<<20)
	}
}

func TestBuildMessagesReasoningContentForwarding(t *testing.T) {
	msgs := []core.Message{
		{Role: "user", Content: "hello"},
		{
			Role:    "assistant",
			Content: "calling tool",
			Native:  json.RawMessage(`{"role":"assistant","content":"calling tool","reasoning_content":"intra-turn thought","tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]}`),
		},
		{
			Role:    "assistant",
			Content: "prior turn stripped",
			Native:  json.RawMessage(`{"role":"assistant","content":"prior turn stripped"}`),
		},
	}
	wire, hasImages, err := buildMessages(context.Background(), msgs, nil)
	if err != nil {
		t.Fatalf("buildMessages failed: %v", err)
	}
	if hasImages {
		t.Fatal("expected hasImages=false")
	}
	if len(wire) != 3 {
		t.Fatalf("expected 3 wire messages, got %d", len(wire))
	}
	intra, ok := wire[1].(map[string]any)
	if !ok {
		t.Fatalf("unexpected wire[1] type %T", wire[1])
	}
	if intra["reasoning_content"] != "intra-turn thought" {
		t.Fatalf("expected reasoning_content forwarded, got %#v", intra)
	}
	stripped, ok := wire[2].(map[string]any)
	if !ok {
		t.Fatalf("unexpected wire[2] type %T", wire[2])
	}
	if _, exists := stripped["reasoning_content"]; exists {
		t.Fatalf("expected reasoning_content omitted when absent from Native, got %#v", stripped)
	}
}
