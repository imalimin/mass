package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

func TestReservationsAndUnknownUsage(t *testing.T) {
	s := run.Snapshot{Definition: run.Definition{MaxSteps: 2, MaxInputTokens: 100, OutputTokens: 10, TimeoutSeconds: 60}}
	c := New(s, time.Now())
	ctx := context.Background()
	if err := c.Reserve(ctx, "a", "model", 110); err != nil {
		t.Fatal(err)
	}
	if err := c.Reserve(ctx, "a", "model", 110); err != nil {
		t.Fatal("retry consumed capacity", err)
	}
	if !errors.Is(c.Reserve(ctx, "a", "model", 100), run.ErrState) {
		t.Fatal("changed reservation accepted")
	}
	if err := c.Settle("a", run.Usage{}); err != nil {
		t.Fatal(err)
	}
	if c.charged != 110 {
		t.Fatal("unknown usage treated as zero")
	}
	zero := int64(0)
	if !errors.Is(c.Settle("a", run.Usage{Input: &zero, Output: &zero}), run.ErrState) {
		t.Fatal("changed settlement accepted")
	}
	if err := c.Reserve(ctx, "b", "model", 110); err != nil {
		t.Fatal(err)
	}
	if err := c.Settle("b", run.Usage{Input: &zero, Output: &zero}); err != nil {
		t.Fatal(err)
	}
	if c.charged != 110 {
		t.Fatal("known zero not refunded")
	}
	if err := c.Settle("b", run.Usage{Input: &zero, Output: &zero}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.Reserve(ctx, "c", "model", 1), run.ErrBudget) {
		t.Fatal("call limit exceeded")
	}
	expired := New(s, time.Now().Add(-time.Hour))
	if !errors.Is(expired.Check(ctx), run.ErrBudget) {
		t.Fatal("deadline ignored")
	}
}

func TestActualUsageExceedingBudgetRemainsSettled(t *testing.T) {
	s := run.Snapshot{Definition: run.Definition{MaxSteps: 1, MaxInputTokens: 100, OutputTokens: 10, TimeoutSeconds: 60}}
	c := New(s, time.Now())
	if err := c.Reserve(context.Background(), "attempt", "model", 110); err != nil {
		t.Fatal(err)
	}
	input, output := int64(100), int64(20)
	usage := run.Usage{Input: &input, Output: &output}
	for i := 0; i < 2; i++ {
		if !errors.Is(c.Settle("attempt", usage), run.ErrBudget) {
			t.Fatal("over-budget settlement accepted")
		}
	}
	if c.charged != 120 {
		t.Fatal("settled twice", c.charged)
	}
}

func TestSpawnChildBudgetRollup(t *testing.T) {
	s := run.Snapshot{Definition: run.Definition{MaxSteps: 2, MaxInputTokens: 100, OutputTokens: 20, TimeoutSeconds: 60}}
	parent := New(s, time.Now())
	ctx := context.Background()

	// Parent takes 1 step (settled to 50 tokens out of 240).
	if err := parent.Reserve(ctx, "p1", "model", 100); err != nil {
		t.Fatal(err)
	}
	in, out := int64(40), int64(10)
	if err := parent.Settle("p1", run.Usage{Input: &in, Output: &out}); err != nil {
		t.Fatal(err)
	}

	child := parent.SpawnChild("sub1", 2)
	// Child takes 2 independent steps (does not consume parent's call count, but rolls tokens up).
	if err := child.Reserve(ctx, "c1", "model", 90); err != nil {
		t.Fatal(err)
	}
	cIn, cOut := int64(60), int64(20)
	if err := child.Settle("c1", run.Usage{Input: &cIn, Output: &cOut}); err != nil {
		t.Fatal(err)
	}
	if err := child.Reserve(ctx, "c2", "model", 90); err != nil {
		t.Fatal(err)
	}
	if err := child.Settle("c2", run.Usage{Input: &cIn, Output: &cOut}); err != nil {
		t.Fatal(err)
	}
	// Parent charged should be 50 + 80 + 80 = 210, remaining 30.
	if parent.charged != 210 {
		t.Fatalf("parent charged = %d, want 210", parent.charged)
	}
	// Child's 3rd step fails on child's own call limit (not parent token budget).
	if err := child.Reserve(ctx, "c3", "model", 10); !errors.Is(err, run.ErrBudget) {
		t.Fatalf("expected child call limit error, got %v", err)
	}
	if parent.TokenBudgetExceeded() {
		t.Fatal("parent token budget should not be marked exceeded on child step limit")
	}

	// Second child exceeds parent's remaining 30 tokens -> parent TokenBudgetExceeded becomes true.
	child2 := parent.SpawnChild("sub2", 2)
	if err := child2.Reserve(ctx, "d1", "model", 50); !errors.Is(err, run.ErrBudget) {
		t.Fatalf("expected parent token budget error, got %v", err)
	}
	if !parent.TokenBudgetExceeded() {
		t.Fatal("expected parent TokenBudgetExceeded to be true")
	}
}
