package ark

import (
	"context"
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
