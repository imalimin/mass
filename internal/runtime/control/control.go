// Package control enforces one run's limits independently of scheduler capacity.
package control

import (
	"context"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/journal"
)

type reservation struct {
	Kind    string
	Upper   int64
	Settled bool
	Digest  string
	Usage   run.Usage
}
type Control struct {
	DiagnosticContext   context.Context
	mu                  sync.Mutex
	parent              *Control
	namespace           string
	started             time.Time
	deadline            time.Time
	maxCalls, maxTools  int
	calls, tools        int
	maxTokens, charged  int64
	tokenBudgetExceeded bool
	items               map[string]reservation
}

func New(snapshot run.Snapshot, started time.Time) *Control {
	return &Control{started: started, deadline: started.Add(time.Duration(snapshot.Definition.TimeoutSeconds) * time.Second), maxCalls: snapshot.Definition.MaxSteps, calls: snapshot.StepsCompleted, maxTools: snapshot.Definition.MaxSteps * run.MaxToolCallsPerStep, maxTokens: int64(snapshot.Definition.MaxSteps) * int64(snapshot.Definition.MaxInputTokens+snapshot.Definition.OutputTokens), items: map[string]reservation{}}
}

// SpawnChild derives a child budget controller that tracks its own step and tool
// limits while inheriting the parent's run deadline and rolling all token
// reservations and settlements up into the parent's token budget.
func (c *Control) SpawnChild(namespace string, maxSteps int) *Control {
	c.mu.Lock()
	started, deadline, maxTokens := c.started, c.deadline, c.maxTokens
	c.mu.Unlock()
	if maxSteps < 1 {
		maxSteps = 1
	}
	return &Control{
		DiagnosticContext: c.DiagnosticContext,
		parent:            c,
		namespace:         namespace,
		started:           started,
		deadline:          deadline,
		maxCalls:          maxSteps,
		maxTools:          maxSteps * run.MaxToolCallsPerStep,
		maxTokens:         maxTokens,
		items:             map[string]reservation{},
	}
}

func (c *Control) TokenBudgetExceeded() bool {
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

func (c *Control) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if !time.Now().Before(c.deadline) {
		return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=execution_time elapsed_ms=%d max_ms=%d", time.Since(c.started).Milliseconds(), c.deadline.Sub(c.started).Milliseconds())
	}
	return nil
}
func (c *Control) Reserve(ctx context.Context, id, kind string, upper int64) error {
	if err := c.Check(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	if old, ok := c.items[id]; ok {
		c.mu.Unlock()
		if old.Kind != kind || old.Upper != upper {
			return run.ErrState
		}
		return nil
	}
	if upper < 0 {
		c.mu.Unlock()
		return run.ErrBudget
	}
	switch kind {
	case "model":
		if c.calls >= c.maxCalls {
			calls, maxCalls := c.calls, c.maxCalls
			c.mu.Unlock()
			return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=model_calls calls=%d max_calls=%d", calls, maxCalls)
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
					return run.ErrState
				}
				return nil
			}
			if c.calls >= c.maxCalls {
				calls, maxCalls := c.calls, c.maxCalls
				c.mu.Unlock()
				return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=model_calls calls=%d max_calls=%d", calls, maxCalls)
			}
		} else if upper > c.maxTokens-c.charged {
			c.tokenBudgetExceeded = true
			charged, maxTokens := c.charged, c.maxTokens
			c.mu.Unlock()
			return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=tokens stage=reserve charged=%d requested=%d max_tokens=%d", charged, upper, maxTokens)
		}
		c.calls++
		c.charged += upper
	case "tool":
		if c.tools >= c.maxTools {
			tools, maxTools := c.tools, c.maxTools
			c.mu.Unlock()
			return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=tool_calls calls=%d max_calls=%d", tools, maxTools)
		}
		c.tools++
	default:
		c.mu.Unlock()
		return run.ErrState
	}
	c.items[id] = reservation{Kind: kind, Upper: upper}
	c.mu.Unlock()
	return nil
}

func (c *Control) reserveChildTokens(ctx context.Context, id string, upper int64) error {
	if err := c.Check(ctx); err != nil {
		return err
	}
	if upper < 0 {
		return run.ErrBudget
	}
	c.mu.Lock()
	if old, ok := c.items[id]; ok {
		c.mu.Unlock()
		if old.Kind != "child_tokens" || old.Upper != upper {
			return run.ErrState
		}
		return nil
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
				return run.ErrState
			}
			return nil
		}
	} else if upper > c.maxTokens-c.charged {
		c.tokenBudgetExceeded = true
		charged, maxTokens := c.charged, c.maxTokens
		c.mu.Unlock()
		return diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=tokens stage=reserve charged=%d requested=%d max_tokens=%d", charged, upper, maxTokens)
	}
	c.charged += upper
	c.items[id] = reservation{Kind: "child_tokens", Upper: upper}
	c.mu.Unlock()
	return nil
}

func (c *Control) Settle(id string, u run.Usage) error {
	c.mu.Lock()
	old, ok := c.items[id]
	if !ok || old.Kind != "model" {
		c.mu.Unlock()
		return run.ErrState
	}
	digest := journal.Digest(u)
	if old.Settled {
		exceeded := c.charged > c.maxTokens
		parent, childKey := c.parent, c.namespace+":"+id
		c.mu.Unlock()
		if old.Digest != digest {
			return run.ErrState
		}
		if parent != nil {
			return parent.settleChildTokens(childKey, u)
		}
		if exceeded {
			return run.ErrBudget
		}
		return nil
	}
	if u.Input != nil && u.Output != nil {
		actual := *u.Input + *u.Output
		if *u.Input < 0 || *u.Output < 0 || actual < 0 {
			c.mu.Unlock()
			return run.ErrBudget
		}
		c.charged += actual - old.Upper
	}
	old.Settled = true
	old.Digest = digest
	old.Usage = u
	c.items[id] = old
	parent, childKey := c.parent, c.namespace+":"+id
	exceeded := c.parent == nil && c.charged > c.maxTokens
	if exceeded {
		c.tokenBudgetExceeded = true
	}
	charged, maxTokens, diagCtx := c.charged, c.maxTokens, c.DiagnosticContext
	c.mu.Unlock()
	if parent != nil {
		return parent.settleChildTokens(childKey, u)
	}
	if exceeded {
		return diagnostic.Failure(diagCtx, "run.limit_exceeded", run.ErrBudget, "limit=tokens stage=settle charged=%d max_tokens=%d", charged, maxTokens)
	}
	return nil
}

func (c *Control) settleChildTokens(id string, u run.Usage) error {
	c.mu.Lock()
	old, ok := c.items[id]
	if !ok || old.Kind != "child_tokens" {
		c.mu.Unlock()
		return run.ErrState
	}
	digest := journal.Digest(u)
	if old.Settled {
		exceeded := c.charged > c.maxTokens
		parent, childKey := c.parent, c.namespace+":"+id
		c.mu.Unlock()
		if old.Digest != digest {
			return run.ErrState
		}
		if parent != nil {
			return parent.settleChildTokens(childKey, u)
		}
		if exceeded {
			return run.ErrBudget
		}
		return nil
	}
	if u.Input != nil && u.Output != nil {
		actual := *u.Input + *u.Output
		if *u.Input < 0 || *u.Output < 0 || actual < 0 {
			c.mu.Unlock()
			return run.ErrBudget
		}
		c.charged += actual - old.Upper
	}
	old.Settled = true
	old.Digest = digest
	old.Usage = u
	c.items[id] = old
	parent, childKey := c.parent, c.namespace+":"+id
	exceeded := c.parent == nil && c.charged > c.maxTokens
	if exceeded {
		c.tokenBudgetExceeded = true
	}
	charged, maxTokens, diagCtx := c.charged, c.maxTokens, c.DiagnosticContext
	c.mu.Unlock()
	if parent != nil {
		return parent.settleChildTokens(childKey, u)
	}
	if exceeded {
		return diagnostic.Failure(diagCtx, "run.limit_exceeded", run.ErrBudget, "limit=tokens stage=settle charged=%d max_tokens=%d", charged, maxTokens)
	}
	return nil
}
