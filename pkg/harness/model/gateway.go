// Package model orchestrates model calls with protocol validation, bounded retries,
// budget reservation/settlement, per-run 64 MiB image LRU caching, and observability.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
)

const maxRunImageCacheBytes = 64 << 20

// BudgetController abstracts budget enforcement for Gateway.
type BudgetController interface {
	Check(context.Context) error
	Reserve(ctx context.Context, id, kind string, upper int64) error
	Settle(id string, u core.Usage) error
}

// Gateway wraps a raw core.ModelClient with kernel governance.
type Gateway struct {
	Client     core.ModelClient
	Store      core.RunStore
	Budget     BudgetController
	Observer   core.Observer
	SessionID  string
	RunID      string
	SubagentID string
	Model      core.ModelConfig

	stepMu     sync.Mutex
	stepCount  int
	imageMu    sync.Mutex
	imageCache map[string][]byte
	imageOrder []string
	imageBytes int
}

// SetInitialStep sets the step counter base (used when resuming from waiting_input).
func (g *Gateway) SetInitialStep(stepsCompleted int) {
	g.stepMu.Lock()
	g.stepCount = stepsCompleted
	g.stepMu.Unlock()
}

func (g *Gateway) nextStep(isRetry bool) int {
	g.stepMu.Lock()
	defer g.stepMu.Unlock()
	if !isRetry || g.stepCount == 0 {
		g.stepCount++
	}
	return g.stepCount
}

func (g *Gateway) obs() core.Observer {
	if g.Observer != nil {
		return g.Observer
	}
	return core.NopObserver{}
}

func (g *Gateway) loadImage(ctx context.Context, img core.ImagePart) ([]byte, error) {
	if g.Store == nil || img.Ref.ID == "" {
		return nil, core.ErrIntegrity
	}
	key := img.Ref.ID + "/" + img.Ref.SHA256
	g.imageMu.Lock()
	if cached, ok := g.imageCache[key]; ok {
		out := append([]byte(nil), cached...)
		g.imageMu.Unlock()
		return out, nil
	}
	g.imageMu.Unlock()

	raw, err := g.Store.GetBlob(ctx, img.Ref)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || int64(len(raw)) > core.MaxImageBytes {
		return nil, core.ErrIntegrity
	}

	g.imageMu.Lock()
	if g.imageCache == nil {
		g.imageCache = make(map[string][]byte)
	}
	if _, ok := g.imageCache[key]; !ok {
		for len(g.imageOrder) > 0 && g.imageBytes+len(raw) > maxRunImageCacheBytes {
			old := g.imageOrder[0]
			g.imageOrder = g.imageOrder[1:]
			g.imageBytes -= len(g.imageCache[old])
			delete(g.imageCache, old)
		}
		if len(raw) <= maxRunImageCacheBytes {
			g.imageCache[key] = append([]byte(nil), raw...)
			g.imageOrder = append(g.imageOrder, key)
			g.imageBytes += len(raw)
		}
	}
	g.imageMu.Unlock()
	return raw, nil
}

type attemptState struct {
	id       string
	retryOf  string
	recorded bool
	partial  bool
}

type retryableProtocol struct {
	reason string
}

func (e retryableProtocol) Error() string {
	if e.reason != "" {
		return fmt.Sprintf("%s: %s", core.ErrProtocol.Error(), e.reason)
	}
	return core.ErrProtocol.Error()
}
func (retryableProtocol) Unwrap() error { return core.ErrProtocol }

func retryable(err error) bool {
	var failure *core.ModelFailure
	if errors.As(err, &failure) {
		return failure.Retryable
	}
	var protocol retryableProtocol
	return errors.As(err, &protocol)
}

// Call executes one logical model step with bounded retries and appends the
// resulting AssistantStep record to RunStore.
func (g *Gateway) Call(ctx context.Context, prepared core.PreparedContext) (core.ModelReply, error) {
	maxAttempts := min(3, max(1, g.Model.MaxAttempts))
	previous := ""
	for ordinal := 0; ordinal < maxAttempts; ordinal++ {
		state := &attemptState{id: uuid.NewString(), retryOf: previous}
		reply, err := g.callOnce(ctx, prepared, state)
		if err == nil || !state.recorded || state.partial || !retryable(err) || ordinal+1 >= maxAttempts {
			return reply, err
		}
		previous = state.id
		timer := time.NewTimer(time.Duration(ordinal+1) * 250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			if cause := context.Cause(ctx); cause != nil {
				return reply, cause
			}
			return reply, ctx.Err()
		case <-timer.C:
		}
	}
	return core.ModelReply{}, fmt.Errorf("%w: model call exhausted attempts", core.ErrProtocol)
}

func (g *Gateway) callOnce(ctx context.Context, prepared core.PreparedContext, state *attemptState) (reply core.ModelReply, err error) {
	if g.Budget != nil {
		if err = g.Budget.Check(ctx); err != nil {
			return reply, err
		}
	}
	purpose := prepared.Meta.Purpose
	if purpose == "" {
		purpose = "task"
	}
	if purpose != "task" {
		return reply, fmt.Errorf("%w: unsupported purpose %q", core.ErrProtocol, purpose)
	}
	attemptID, messageID := state.id, uuid.NewString()
	stepNum := g.nextStep(state.retryOf != "")

	if g.Budget != nil {
		upper := int64(prepared.Meta.InputTokens + g.Model.MaxOutputTokens)
		if err = g.Budget.Reserve(ctx, attemptID, "model", upper); err != nil {
			return reply, err
		}
	}

	startedAt := time.Now().UTC()
	g.obs().Emit(ctx, core.Event{
		Kind:       core.EventModelAttemptStarted,
		Timestamp:  startedAt,
		SessionID:  g.SessionID,
		RunID:      g.RunID,
		SubagentID: g.SubagentID,
		Step:       stepNum,
		AttemptID:  attemptID,
		RetryOf:    state.retryOf,
		MessageID:  messageID,
		Purpose:    purpose,
		Projection: &prepared,
	})

	var text bytes.Buffer
	completed := false
	defer func() {
		if reply.Message.Content == "" {
			reply.Message.Content = text.String()
		}
		if completed {
			replyCopy := reply
			g.obs().Emit(ctx, core.Event{
				Kind:       core.EventModelAttemptCompleted,
				Timestamp:  time.Now().UTC(),
				SessionID:  g.SessionID,
				RunID:      g.RunID,
				SubagentID: g.SubagentID,
				Step:       stepNum,
				AttemptID:  attemptID,
				RetryOf:    state.retryOf,
				MessageID:  messageID,
				Purpose:    purpose,
				Status:     "succeeded",
				Reply:      &replyCopy,
			})
			return
		}
		if err != nil {
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			code := "model_failed"
			if errors.Is(err, core.ErrOutputTruncated) {
				code = "model_output_truncated"
			} else if errors.Is(err, core.ErrProtocol) {
				code = "model_protocol_error"
			} else if errors.Is(err, core.ErrOverflow) {
				code = "context_overflow"
			} else if errors.Is(err, core.ErrVisionUnsupported) {
				code = "model_vision_unsupported"
			}
			if ctx.Err() != nil {
				code = "model_interrupted"
			}
			status := "failed"
			if errors.Is(ctx.Err(), context.Canceled) {
				status = "cancelled"
			}
			reply.MessageID = messageID
			reply.AttemptID = attemptID
			replyCopy := reply
			g.obs().Emit(closeCtx, core.Event{
				Kind:       core.EventModelAttemptFailed,
				Timestamp:  time.Now().UTC(),
				SessionID:  g.SessionID,
				RunID:      g.RunID,
				SubagentID: g.SubagentID,
				Step:       stepNum,
				AttemptID:  attemptID,
				RetryOf:    state.retryOf,
				MessageID:  messageID,
				Purpose:    purpose,
				Status:     status,
				Error:      code,
				Message:    sanitizeFailureDetail(err),
				Reply:      &replyCopy,
			})
			var saveErr error
			if g.Store != nil {
				projMeta := prepared.Meta
				saveErr = g.Store.Append(closeCtx, g.SessionID, core.Record{
					EventID:    uuid.NewString(),
					RunID:      g.RunID,
					OccurredAt: time.Now().UTC(),
					Kind:       core.RecordAssistantStep,
					AssistantStep: &core.AssistantStepRecord{
						Step:              stepNum,
						AttemptID:         attemptID,
						RetryOf:           state.retryOf,
						MessageID:         messageID,
						ProjectionEventID: prepared.Meta.EventID,
						Purpose:           purpose,
						Status:            status,
						Error:             code,
						FinishReason:      reply.FinishReason,
						Message:           reply.Message,
						Reasoning:         reply.Trace.Reasoning,
						Usage:             reply.Usage,
						Observation:       reply.Observation,
						Projection:        &projMeta,
					},
				})
				err = errors.Join(err, saveErr)
			}
			var settleErr error
			if g.Budget != nil {
				settleErr = g.Budget.Settle(attemptID, reply.Usage)
				err = errors.Join(err, settleErr)
			}
			state.recorded = saveErr == nil && settleErr == nil
		}
	}()

	if g.Budget != nil {
		if err = g.Budget.Check(ctx); err != nil {
			return reply, err
		}
	}

	reply, err = g.Client.Stream(ctx, core.ModelRequest{
		Model:        g.Model,
		Messages:     prepared.Messages,
		Tools:        prepared.Tools,
		Purpose:      purpose,
		CacheKey:     g.SessionID,
		IncludeUsage: true,
		LoadImage:    g.loadImage,
	}, func(d core.TextDelta) error {
		if !utf8.ValidString(d.Text) || !utf8.ValidString(d.Reasoning) {
			return fmt.Errorf("%w: invalid utf-8 in stream delta", core.ErrProtocol)
		}
		if d.Text != "" {
			state.partial = true
			text.WriteString(d.Text)
		}
		if d.Text != "" || d.Reasoning != "" {
			g.obs().Emit(ctx, core.Event{
				Kind:       core.EventModelTextDelta,
				Timestamp:  time.Now().UTC(),
				SessionID:  g.SessionID,
				RunID:      g.RunID,
				SubagentID: g.SubagentID,
				Step:       stepNum,
				AttemptID:  attemptID,
				MessageID:  messageID,
				Delta:      d.Text,
				Reasoning:  d.Reasoning,
			})
		}
		return nil
	})
	if err != nil {
		return reply, err
	}

	if reply.FinishReason == "length" {
		return reply, core.ErrOutputTruncated
	}
	if !utf8.ValidString(reply.Message.Content) {
		return reply, fmt.Errorf("%w: invalid utf-8 in assistant content", core.ErrProtocol)
	}
	if reply.FinishReason != "stop" && reply.FinishReason != "tool_calls" {
		return reply, fmt.Errorf("%w: unexpected finish_reason %q", core.ErrProtocol, reply.FinishReason)
	}
	if (len(reply.Message.ToolCalls) > 0) != (reply.FinishReason == "tool_calls") {
		return reply, fmt.Errorf("%w: finish_reason %q inconsistent with tool_calls count %d", core.ErrProtocol, reply.FinishReason, len(reply.Message.ToolCalls))
	}
	if len(reply.Message.ToolCalls) > core.MaxProtocolToolCallsPerStep {
		return reply, fmt.Errorf("%w: tool_calls count %d exceeds limit %d", core.ErrProtocol, len(reply.Message.ToolCalls), core.MaxProtocolToolCallsPerStep)
	}
	if reply.FinishReason == "stop" && reply.Message.Content == "" {
		return reply, fmt.Errorf("%w: empty assistant content on stop", core.ErrProtocol)
	}

	reply.MessageID = messageID
	reply.AttemptID = attemptID
	reply.ResponseEventID = uuid.NewString()

	seen := map[string]bool{}
	for i, c := range reply.Message.ToolCalls {
		if c.ID == "" {
			return reply, fmt.Errorf("%w: empty tool call id at index %d (tool %q)", core.ErrProtocol, i, c.Name)
		}
		if len(c.ID) > 128 {
			return reply, fmt.Errorf("%w: tool call id too long (%d bytes) at index %d", core.ErrProtocol, len(c.ID), i)
		}
		if !utf8.ValidString(c.ID) {
			return reply, fmt.Errorf("%w: invalid utf-8 tool call id at index %d", core.ErrProtocol, i)
		}
		if seen[c.ID] {
			return reply, fmt.Errorf("%w: duplicate tool call id %q", core.ErrProtocol, c.ID)
		}
		if len(c.Arguments) > 2<<20 {
			return reply, fmt.Errorf("%w: tool call arguments exceed 2MiB for tool %q", core.ErrProtocol, c.Name)
		}
		if !json.Valid([]byte(c.Arguments)) {
			return reply, retryableProtocol{reason: fmt.Sprintf("invalid tool call arguments json for tool %q", c.Name)}
		}
		seen[c.ID] = true
		reply.Message.ToolCalls[i].NativeID = c.ID
		reply.Message.ToolCalls[i].ID = uuid.NewString()
		reply.Message.ToolCalls[i].ResponseEventID = reply.ResponseEventID
	}

	if g.Store != nil {
		projMeta := prepared.Meta
		if err = g.Store.Append(ctx, g.SessionID, core.Record{
			EventID:    reply.ResponseEventID,
			RunID:      g.RunID,
			OccurredAt: time.Now().UTC(),
			Kind:       core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step:              stepNum,
				AttemptID:         attemptID,
				RetryOf:           state.retryOf,
				MessageID:         messageID,
				ProjectionEventID: prepared.Meta.EventID,
				Purpose:           purpose,
				Status:            "succeeded",
				FinishReason:      reply.FinishReason,
				Message:           reply.Message,
				Reasoning:         reply.Trace.Reasoning,
				Usage:             reply.Usage,
				Observation:       reply.Observation,
				Projection:        &projMeta,
			},
		}); err != nil {
			return reply, err
		}
	}

	completed = true
	if g.Budget != nil {
		err = g.Budget.Settle(attemptID, reply.Usage)
	}
	return reply, err
}

func sanitizeFailureDetail(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 512 {
		s = core.TruncateUTF8Prefix(s, 512) + "…"
	}
	return s
}
