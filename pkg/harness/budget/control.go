// Package budget enforces per-run step, wall-clock, tool, and token budgets
// with recursive parent-child accounting for nested Sub-Agents.
package budget

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

type reservation struct {
	Kind    string
	Upper   int64
	Settled bool
	Digest  string
	Usage   core.Usage
}

// Controller tracks and enforces execution budgets for a Run or Sub-Agent.
type Controller struct {
	mu                   sync.Mutex
	parent               *Controller
	namespace            string
	observer             core.Observer
	sessionID            string
	runID                string
	subagentID           string
	started              time.Time
	deadline             time.Time
	maxCalls, maxTools   int
	calls, tools         int
	maxTokens, charged   int64
	maxRunOutput         int64
	chargedOutput        int64
	tokenBudgetExceeded  bool
	outputBudgetExceeded bool
	items                map[string]reservation

	// Aggregated settled usage across this controller and its children.
	usageCalls int
	totals     [5]int64
	present    [5]bool
}

// Config configures a root budget Controller.
type Config struct {
	SessionID          string
	RunID              string
	StartedAt          time.Time
	Timeout            time.Duration
	MaxSteps           int
	StepsCompleted     int
	MaxInputTokens     int
	MaxOutput          int
	MaxTotalTokens     int64
	MaxRunOutputTokens int64
	Observer           core.Observer
}

// ChildOptions configures ceilings for a spawned child budget Controller.
type ChildOptions struct {
	MaxSteps           int
	MaxRunOutputTokens int64
}

// New creates a root budget Controller.
func New(cfg Config) *Controller {
	started := cfg.StartedAt
	if started.IsZero() {
		started = time.Now()
	}
	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 1
	}
	var deadline time.Time
	if cfg.Timeout > 0 {
		deadline = started.Add(cfg.Timeout)
	}
	maxTokens := cfg.MaxTotalTokens
	if maxTokens <= 0 {
		perStep := int64(cfg.MaxInputTokens + cfg.MaxOutput)
		if perStep <= 0 {
			perStep = 1 << 20
		}
		maxTokens = int64(maxSteps) * perStep
	}
	obs := cfg.Observer
	if obs == nil {
		obs = core.NopObserver{}
	}
	return &Controller{
		observer:     obs,
		sessionID:    cfg.SessionID,
		runID:        cfg.RunID,
		started:      started,
		deadline:     deadline,
		maxCalls:     maxSteps,
		calls:        cfg.StepsCompleted,
		maxTools:     maxSteps * core.MaxToolCallsPerStep,
		maxTokens:    maxTokens,
		maxRunOutput: cfg.MaxRunOutputTokens,
		items:        make(map[string]reservation),
	}
}

// SpawnChild derives a child budget controller with independent step/tool/output ceilings
// while inheriting the root deadline and rolling token charges up to the root.
func (c *Controller) SpawnChild(namespace string, opts ChildOptions) *Controller {
	c.mu.Lock()
	started, deadline, maxTokens := c.started, c.deadline, c.maxTokens
	obs, sess, runID := c.observer, c.sessionID, c.runID
	c.mu.Unlock()
	maxSteps := opts.MaxSteps
	if maxSteps < 1 {
		maxSteps = 1
	}
	return &Controller{
		parent:       c,
		namespace:    namespace,
		observer:     obs,
		sessionID:    sess,
		runID:        runID,
		subagentID:   namespace,
		started:      started,
		deadline:     deadline,
		maxCalls:     maxSteps,
		maxTools:     maxSteps * core.MaxToolCallsPerStep,
		maxTokens:    maxTokens,
		maxRunOutput: opts.MaxRunOutputTokens,
		items:        make(map[string]reservation),
	}
}

func (c *Controller) emitLimit(ctx context.Context, msg string) {
	if c.observer == nil {
		return
	}
	c.observer.Emit(ctx, core.Event{
		Kind:       core.EventDiagnostic,
		Timestamp:  time.Now().UTC(),
		SessionID:  c.sessionID,
		RunID:      c.runID,
		SubagentID: c.subagentID,
		Level:      "warn",
		Status:     "run.limit_exceeded",
		Message:    msg,
	})
}

// TokenBudgetExceeded reports whether this controller or any ancestor hit its token cap.
func (c *Controller) TokenBudgetExceeded() bool {
	c.mu.Lock()
	exceeded := c.tokenBudgetExceeded
	parent := c.parent
	c.mu.Unlock()
	if exceeded {
		return true
	}
	if parent != nil {
		return parent.TokenBudgetExceeded()
	}
	return false
}

// OutputBudgetExceeded reports whether this controller itself hit its cumulative output token cap.
func (c *Controller) OutputBudgetExceeded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.outputBudgetExceeded
}

func usageOutputTokens(u core.Usage) int64 {
	if u.Output != nil {
		return *u.Output
	}
	if u.ReasoningTokens != nil {
		return *u.ReasoningTokens
	}
	return 0
}

// Usage returns the aggregated settled token usage recorded through this controller.
func (c *Controller) Usage() core.Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.usageCalls == 0 {
		return core.Usage{}
	}
	var out core.Usage
	ptrs := []**int64{&out.Input, &out.Output, &out.CacheRead, &out.CacheWrite, &out.ReasoningTokens}
	for i, p := range ptrs {
		if c.present[i] {
			v := c.totals[i]
			*p = &v
		}
	}
	return out
}

func (c *Controller) addUsageLocked(u core.Usage) {
	c.usageCalls++
	vals := []*int64{u.Input, u.Output, u.CacheRead, u.CacheWrite, u.ReasoningTokens}
	for i, v := range vals {
		if v != nil {
			c.totals[i] += *v
			c.present[i] = true
		}
	}
}

// Check verifies context cancellation and execution wall-clock deadline.
func (c *Controller) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	if !c.deadline.IsZero() && !time.Now().Before(c.deadline) {
		c.emitLimit(ctx, fmt.Sprintf("limit=execution_time elapsed_ms=%d max_ms=%d",
			time.Since(c.started).Milliseconds(), c.deadline.Sub(c.started).Milliseconds()))
		return core.ErrBudget
	}
	return nil
}

// Reserve atomically reserves capacity for a model or tool call idempotently by id.
func (c *Controller) Reserve(ctx context.Context, id, kind string, upper int64) error {
	if err := c.Check(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	if old, ok := c.items[id]; ok {
		c.mu.Unlock()
		if old.Kind != kind || old.Upper != upper {
			return core.ErrState
		}
		return nil
	}
	if upper < 0 {
		c.mu.Unlock()
		return core.ErrBudget
	}
	switch kind {
	case "model":
		if c.calls >= c.maxCalls {
			calls, maxCalls := c.calls, c.maxCalls
			c.mu.Unlock()
			c.emitLimit(ctx, fmt.Sprintf("limit=model_calls calls=%d max_calls=%d", calls, maxCalls))
			return core.ErrBudget
		}
		if c.maxRunOutput > 0 && c.chargedOutput >= c.maxRunOutput {
			c.outputBudgetExceeded = true
			if c.parent == nil {
				c.tokenBudgetExceeded = true
			}
			chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
			c.mu.Unlock()
			c.emitLimit(ctx, fmt.Sprintf("limit=run_output_tokens stage=reserve charged_output=%d max_run_output=%d", chargedOut, maxOut))
			return core.ErrBudget
		}
		if c.parent != nil {
			parent, childKey := c.parent, c.namespace+":"+id
			c.mu.Unlock()
			if err := parent.reserveChildTokens(ctx, childKey, upper); err != nil {
				return err
			}
			c.mu.Lock()
			if old, ok := c.items[id]; ok {
				c.mu.Unlock()
				if old.Kind != kind || old.Upper != upper {
					return core.ErrState
				}
				return nil
			}
			if c.calls >= c.maxCalls {
				calls, maxCalls := c.calls, c.maxCalls
				c.mu.Unlock()
				c.emitLimit(ctx, fmt.Sprintf("limit=model_calls calls=%d max_calls=%d", calls, maxCalls))
				return core.ErrBudget
			}
			if c.maxRunOutput > 0 && c.chargedOutput >= c.maxRunOutput {
				c.outputBudgetExceeded = true
				chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
				c.mu.Unlock()
				c.emitLimit(ctx, fmt.Sprintf("limit=run_output_tokens stage=reserve charged_output=%d max_run_output=%d", chargedOut, maxOut))
				return core.ErrBudget
			}
		} else if upper > c.maxTokens-c.charged {
			c.tokenBudgetExceeded = true
			charged, maxTokens := c.charged, c.maxTokens
			c.mu.Unlock()
			c.emitLimit(ctx, fmt.Sprintf("limit=tokens stage=reserve charged=%d requested=%d max_tokens=%d", charged, upper, maxTokens))
			return core.ErrBudget
		}
		c.calls++
		c.charged += upper
	case "tool":
		if c.tools >= c.maxTools {
			tools, maxTools := c.tools, c.maxTools
			c.mu.Unlock()
			c.emitLimit(ctx, fmt.Sprintf("limit=tool_calls calls=%d max_calls=%d", tools, maxTools))
			return core.ErrBudget
		}
		c.tools++
	default:
		c.mu.Unlock()
		return core.ErrState
	}
	c.items[id] = reservation{Kind: kind, Upper: upper}
	c.mu.Unlock()
	return nil
}

func (c *Controller) reserveChildTokens(ctx context.Context, id string, upper int64) error {
	if err := c.Check(ctx); err != nil {
		return err
	}
	if upper < 0 {
		return core.ErrBudget
	}
	c.mu.Lock()
	if old, ok := c.items[id]; ok {
		c.mu.Unlock()
		if old.Kind != "child_tokens" || old.Upper != upper {
			return core.ErrState
		}
		return nil
	}
	if c.maxRunOutput > 0 && c.chargedOutput >= c.maxRunOutput {
		c.outputBudgetExceeded = true
		if c.parent == nil {
			c.tokenBudgetExceeded = true
		}
		chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
		c.mu.Unlock()
		c.emitLimit(ctx, fmt.Sprintf("limit=run_output_tokens stage=reserve charged_output=%d max_run_output=%d", chargedOut, maxOut))
		return core.ErrBudget
	}
	if c.parent != nil {
		parent, childKey := c.parent, c.namespace+":"+id
		c.mu.Unlock()
		if err := parent.reserveChildTokens(ctx, childKey, upper); err != nil {
			return err
		}
		c.mu.Lock()
		if old, ok := c.items[id]; ok {
			c.mu.Unlock()
			if old.Kind != "child_tokens" || old.Upper != upper {
				return core.ErrState
			}
			return nil
		}
		if c.maxRunOutput > 0 && c.chargedOutput >= c.maxRunOutput {
			c.outputBudgetExceeded = true
			chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
			c.mu.Unlock()
			c.emitLimit(ctx, fmt.Sprintf("limit=run_output_tokens stage=reserve charged_output=%d max_run_output=%d", chargedOut, maxOut))
			return core.ErrBudget
		}
	} else if upper > c.maxTokens-c.charged {
		c.tokenBudgetExceeded = true
		charged, maxTokens := c.charged, c.maxTokens
		c.mu.Unlock()
		c.emitLimit(ctx, fmt.Sprintf("limit=tokens stage=reserve charged=%d requested=%d max_tokens=%d", charged, upper, maxTokens))
		return core.ErrBudget
	}
	c.charged += upper
	c.items[id] = reservation{Kind: "child_tokens", Upper: upper}
	c.mu.Unlock()
	return nil
}

// Settle reconciles a reserved model call against actual provider usage.
func (c *Controller) Settle(id string, u core.Usage) error {
	c.mu.Lock()
	old, ok := c.items[id]
	if !ok || old.Kind != "model" {
		c.mu.Unlock()
		return core.ErrState
	}
	digest := core.Digest(u)
	if old.Settled {
		exceeded := c.charged > c.maxTokens
		outExceeded := c.maxRunOutput > 0 && c.chargedOutput > c.maxRunOutput
		parent, childKey := c.parent, c.namespace+":"+id
		c.mu.Unlock()
		if old.Digest != digest {
			return core.ErrState
		}
		if parent != nil {
			if err := parent.settleChildTokens(childKey, u); err != nil {
				return err
			}
			if outExceeded {
				return core.ErrBudget
			}
			return nil
		}
		if exceeded || outExceeded {
			return core.ErrBudget
		}
		return nil
	}
	if u.Input != nil && u.Output != nil {
		actual := *u.Input + *u.Output
		if *u.Input < 0 || *u.Output < 0 || actual < 0 {
			c.mu.Unlock()
			return core.ErrBudget
		}
		c.charged += actual - old.Upper
	}
	if outTok := usageOutputTokens(u); outTok > 0 {
		c.chargedOutput += outTok
	} else if outTok < 0 {
		c.mu.Unlock()
		return core.ErrBudget
	}
	c.addUsageLocked(u)
	old.Settled = true
	old.Digest = digest
	old.Usage = u
	c.items[id] = old
	parent, childKey := c.parent, c.namespace+":"+id
	exceeded := c.parent == nil && c.charged > c.maxTokens
	outExceeded := c.maxRunOutput > 0 && c.chargedOutput > c.maxRunOutput
	if outExceeded {
		c.outputBudgetExceeded = true
		if c.parent == nil {
			c.tokenBudgetExceeded = true
		}
	}
	if exceeded {
		c.tokenBudgetExceeded = true
	}
	charged, maxTokens := c.charged, c.maxTokens
	chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
	c.mu.Unlock()
	if parent != nil {
		if err := parent.settleChildTokens(childKey, u); err != nil {
			return err
		}
		if outExceeded {
			c.emitLimit(context.Background(), fmt.Sprintf("limit=run_output_tokens stage=settle charged_output=%d max_run_output=%d", chargedOut, maxOut))
			return core.ErrBudget
		}
		return nil
	}
	if exceeded {
		c.emitLimit(context.Background(), fmt.Sprintf("limit=tokens stage=settle charged=%d max_tokens=%d", charged, maxTokens))
		return core.ErrBudget
	}
	if outExceeded {
		c.emitLimit(context.Background(), fmt.Sprintf("limit=run_output_tokens stage=settle charged_output=%d max_run_output=%d", chargedOut, maxOut))
		return core.ErrBudget
	}
	return nil
}

func (c *Controller) settleChildTokens(id string, u core.Usage) error {
	c.mu.Lock()
	old, ok := c.items[id]
	if !ok || old.Kind != "child_tokens" {
		c.mu.Unlock()
		return core.ErrState
	}
	digest := core.Digest(u)
	if old.Settled {
		exceeded := c.charged > c.maxTokens
		outExceeded := c.maxRunOutput > 0 && c.chargedOutput > c.maxRunOutput
		parent, childKey := c.parent, c.namespace+":"+id
		c.mu.Unlock()
		if old.Digest != digest {
			return core.ErrState
		}
		if parent != nil {
			if err := parent.settleChildTokens(childKey, u); err != nil {
				return err
			}
			if outExceeded {
				return core.ErrBudget
			}
			return nil
		}
		if exceeded || outExceeded {
			return core.ErrBudget
		}
		return nil
	}
	if u.Input != nil && u.Output != nil {
		actual := *u.Input + *u.Output
		if *u.Input < 0 || *u.Output < 0 || actual < 0 {
			c.mu.Unlock()
			return core.ErrBudget
		}
		c.charged += actual - old.Upper
	}
	if outTok := usageOutputTokens(u); outTok > 0 {
		c.chargedOutput += outTok
	} else if outTok < 0 {
		c.mu.Unlock()
		return core.ErrBudget
	}
	c.addUsageLocked(u)
	old.Settled = true
	old.Digest = digest
	old.Usage = u
	c.items[id] = old
	parent, childKey := c.parent, c.namespace+":"+id
	exceeded := c.parent == nil && c.charged > c.maxTokens
	outExceeded := c.maxRunOutput > 0 && c.chargedOutput > c.maxRunOutput
	if outExceeded {
		c.outputBudgetExceeded = true
		if c.parent == nil {
			c.tokenBudgetExceeded = true
		}
	}
	if exceeded {
		c.tokenBudgetExceeded = true
	}
	charged, maxTokens := c.charged, c.maxTokens
	chargedOut, maxOut := c.chargedOutput, c.maxRunOutput
	c.mu.Unlock()
	if parent != nil {
		if err := parent.settleChildTokens(childKey, u); err != nil {
			return err
		}
		if outExceeded {
			c.emitLimit(context.Background(), fmt.Sprintf("limit=run_output_tokens stage=settle charged_output=%d max_run_output=%d", chargedOut, maxOut))
			return core.ErrBudget
		}
		return nil
	}
	if exceeded {
		c.emitLimit(context.Background(), fmt.Sprintf("limit=tokens stage=settle charged=%d max_tokens=%d", charged, maxTokens))
		return core.ErrBudget
	}
	if outExceeded {
		c.emitLimit(context.Background(), fmt.Sprintf("limit=run_output_tokens stage=settle charged_output=%d max_run_output=%d", chargedOut, maxOut))
		return core.ErrBudget
	}
	return nil
}
