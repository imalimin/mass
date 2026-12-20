package model

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/pkg/harness/budget"
	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type fakeClient struct {
	fn func(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (core.ModelReply, error)
}

func (f fakeClient) Stream(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (core.ModelReply, error) {
	return f.fn(ctx, req, onDelta)
}

func TestGatewayRetryOnMalformedToolJSONAnd503(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	var attempts atomic.Int32
	ctrl := budget.New(budget.Config{MaxSteps: 5, Timeout: time.Minute, MaxInputTokens: 1000, MaxOutput: 500})

	gw := &Gateway{
		Client: fakeClient{fn: func(_ context.Context, _ core.ModelRequest, _ func(core.TextDelta) error) (core.ModelReply, error) {
			n := attempts.Add(1)
			if n == 1 {
				return core.ModelReply{}, &core.ModelFailure{Code: "model_http_failed", Status: 503, Retryable: true}
			}
			if n == 2 {
				return core.ModelReply{
					FinishReason: "tool_calls",
					Message: core.Message{
						Role:      "assistant",
						ToolCalls: []core.ToolCall{{ID: "tc1", Name: "read_file", Arguments: `{"path":`}}, // malformed JSON
					},
				}, nil
			}
			in, out := int64(50), int64(10)
			return core.ModelReply{
				FinishReason: "stop",
				Message:      core.Message{Role: "assistant", Content: "recovered"},
				Usage:        core.Usage{Input: &in, Output: &out},
			}, nil
		}},
		Store:     store,
		Budget:    ctrl,
		SessionID: "s1",
		RunID:     "r1",
		Model:     core.ModelConfig{ModelID: "m1", MaxOutputTokens: 100, MaxAttempts: 3},
	}

	reply, err := gw.Call(ctx, core.PreparedContext{
		Meta: core.ProjectionMeta{Purpose: "task", InputTokens: 50},
	})
	if err != nil {
		t.Fatalf("expected retry recovery, got err=%v", err)
	}
	if reply.Message.Content != "recovered" || attempts.Load() != 3 {
		t.Fatalf("unexpected reply=%+v attempts=%d", reply, attempts.Load())
	}
}

func TestGatewayImageCacheReusesBlobAcrossSteps(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	ref, err := store.PutBlob(ctx, core.BlobMeta{Kind: "image", MediaType: "image/png", Ext: ".png"}, []byte("imgdata"))
	if err != nil {
		t.Fatal(err)
	}

	gw := &Gateway{
		Client: fakeClient{fn: func(ctx context.Context, req core.ModelRequest, _ func(core.TextDelta) error) (core.ModelReply, error) {
			b, err := req.LoadImage(ctx, core.ImagePart{MediaType: "image/png", Ref: ref})
			if err != nil || string(b) != "imgdata" {
				return core.ModelReply{}, errors.New("load image failed")
			}
			return core.ModelReply{FinishReason: "stop", Message: core.Message{Role: "assistant", Content: "ok"}}, nil
		}},
		Store:     store,
		SessionID: "s1",
		RunID:     "r1",
		Model:     core.ModelConfig{ModelID: "m1", MaxOutputTokens: 100},
	}
	if _, err := gw.Call(ctx, core.PreparedContext{Meta: core.ProjectionMeta{Purpose: "task"}}); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if _, err := gw.Call(ctx, core.PreparedContext{Meta: core.ProjectionMeta{Purpose: "task"}}); err != nil {
		t.Fatalf("second call: %v", err)
	}
}

func TestGatewayFinishReasonLengthReturnsErrOutputTruncatedWithoutRetry(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	var attempts atomic.Int32
	ctrl := budget.New(budget.Config{MaxSteps: 5, Timeout: time.Minute, MaxInputTokens: 1000, MaxOutput: 64000})

	gw := &Gateway{
		Client: fakeClient{fn: func(_ context.Context, _ core.ModelRequest, _ func(core.TextDelta) error) (core.ModelReply, error) {
			attempts.Add(1)
			in, out := int64(100), int64(32000)
			return core.ModelReply{
				FinishReason: "length",
				Message: core.Message{
					Role: "assistant",
					ToolCalls: []core.ToolCall{{
						ID:        "tc1",
						Name:      "write_file",
						Arguments: `{"path":"suite.py","content":"unterminated`,
					}},
				},
				Usage: core.Usage{Input: &in, Output: &out},
			}, nil
		}},
		Store:     store,
		Budget:    ctrl,
		SessionID: "s1",
		RunID:     "r1",
		Model:     core.ModelConfig{ModelID: "m1", MaxOutputTokens: 32000, MaxAttempts: 3},
	}

	reply, err := gw.Call(ctx, core.PreparedContext{
		Meta: core.ProjectionMeta{Purpose: "task", InputTokens: 100},
	})
	if !errors.Is(err, core.ErrOutputTruncated) {
		t.Fatalf("expected ErrOutputTruncated, got %v", err)
	}
	if errors.Is(err, core.ErrProtocol) {
		t.Fatalf("expected ErrOutputTruncated distinct from ErrProtocol")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected no blind retry on length truncation, got attempts=%d", attempts.Load())
	}
	if len(reply.Message.ToolCalls) != 1 {
		t.Fatalf("expected truncated reply tool calls preserved for loop diagnostics, got %+v", reply)
	}
	recs, loadErr := store.LoadHistory(ctx, "s1")
	if loadErr != nil || len(recs) != 1 || recs[0].AssistantStep == nil {
		t.Fatalf("expected 1 failed assistant step persisted, got recs=%+v err=%v", recs, loadErr)
	}
	st := recs[0].AssistantStep
	if st.Status != "failed" || st.Error != "model_output_truncated" || st.FinishReason != "length" {
		t.Fatalf("unexpected persisted step: %+v", st)
	}
}
