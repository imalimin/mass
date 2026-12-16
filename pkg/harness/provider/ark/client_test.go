package ark

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestActualProtocolMatrix(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"ep-test","choices":[{"index":0,"delta":{"role":"assistant","content":"hi "},"finish_reason":""}]}`,
		`data: {"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"ep-test","choices":[{"index":0,"delta":{"content":"ark"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	client := &Client{
		Credentials: func(context.Context) (string, string, error) {
			return "ark-key", "https://ark.example.test/api/v3", nil
		},
		Base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/event-stream")
			hdr.Set("X-Request-Id", "ark-req-1")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		}),
	}
	reply, err := client.Stream(context.Background(), core.ModelRequest{
		Model:    core.ModelConfig{ModelID: "ep-test", MaxOutputTokens: 128, Temperature: 0.1},
		Messages: []core.Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err != nil {
		t.Fatalf("ark stream failed: %v", err)
	}
	if reply.Message.Content != "hi ark" || reply.FinishReason != "stop" {
		t.Fatalf("unexpected reply: %+v", reply)
	}
	if reply.Usage.Input == nil || *reply.Usage.Input != 20 || reply.Usage.CacheRead == nil || *reply.Usage.CacheRead != 4 {
		t.Fatalf("unexpected usage: %+v", reply.Usage)
	}
}

type failAfterReader struct {
	prefix []byte
	err    error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	return 0, r.err
}

func TestStreamExceedsFormer8MiBAndPreservesUnderlyingError(t *testing.T) {
	if got := maxResponseBodyBytesFor(32000); got != 64<<20 {
		t.Fatalf("maxResponseBodyBytesFor(32000) = %d, want %d", got, 64<<20)
	}
	if got := maxResponseBodyBytesFor(128000); got != 128000*1024 {
		t.Fatalf("maxResponseBodyBytesFor(128000) = %d, want %d", got, 128000*1024)
	}
	if got := maxResponseBodyBytesFor(1_000_000); got != 256<<20 {
		t.Fatalf("maxResponseBodyBytesFor(1_000_000) = %d, want cap %d", got, 256<<20)
	}

	// Build an SSE stream > 9 MiB (would have tripped the former 8 MiB hard limit).
	var sse bytes.Buffer
	chunk := `data: {"id":"cmpl-big","object":"chat.completion.chunk","created":1,"model":"ep-test","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"` + strings.Repeat("r", 1024) + `"},"finish_reason":""}]}` + "\n\n"
	for sse.Len() < 9<<20 {
		sse.WriteString(chunk)
	}
	sse.WriteString(`data: {"id":"cmpl-big","object":"chat.completion.chunk","created":1,"model":"ep-test","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":26000}}` + "\n\n")
	sse.WriteString("data: [DONE]\n\n")

	client := &Client{
		Credentials: func(context.Context) (string, string, error) {
			return "ark-key", "https://ark.example.test/api/v3", nil
		},
		Base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(sse.Bytes())),
			}, nil
		}),
	}
	reply, err := client.Stream(context.Background(), core.ModelRequest{
		Model:    core.ModelConfig{ModelID: "ep-test", MaxOutputTokens: 32000, Temperature: 0.1},
		Messages: []core.Message{{Role: "user", Content: "write big file"}},
	}, nil)
	if err != nil {
		t.Fatalf("expected >9 MiB SSE stream to succeed, got %v", err)
	}
	if reply.Message.Content != "done" || reply.FinishReason != "stop" {
		t.Fatalf("unexpected reply: %+v", reply)
	}

	// Verify mid-stream underlying error is preserved (not swallowed as opaque model_stream_failed).
	errClient := &Client{
		Credentials: func(context.Context) (string, string, error) {
			return "ark-key", "https://ark.example.test/api/v3", nil
		},
		Base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/event-stream")
			prefix := `data: {"id":"cmpl-err","object":"chat.completion.chunk","created":1,"model":"ep-test","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":""}]}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(&failAfterReader{prefix: []byte(prefix), err: io.ErrUnexpectedEOF}),
			}, nil
		}),
	}
	_, err = errClient.Stream(context.Background(), core.ModelRequest{
		Model:    core.ModelConfig{ModelID: "ep-test", MaxOutputTokens: 32000},
		Messages: []core.Message{{Role: "user", Content: "ping"}},
	}, nil)
	if err == nil || !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "model_stream_failed") {
		t.Fatalf("expected wrapped model_stream_failed with io.ErrUnexpectedEOF, got %v", err)
	}
}
