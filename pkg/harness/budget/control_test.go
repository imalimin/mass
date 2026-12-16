package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

func i64(v int64) *int64 { return &v }

func TestReservationsAndUnknownUsage(t *testing.T) {
	ctx := context.Background()
	ctrl := New(Config{
		StartedAt:      time.Now(),
		Timeout:        time.Minute,
		MaxSteps:       2,
		MaxInputTokens: 100,
		MaxOutput:      50,
	})

	if err := ctrl.Reserve(ctx, "a1", "model", 100); err != nil {
		t.Fatalf("reserve a1: %v", err)
	}
	// Idempotent repeat succeeds.
	if err := ctrl.Reserve(ctx, "a1", "model", 100); err != nil {
		t.Fatalf("idempotent reserve a1: %v", err)
	}
	// Mismatched repeat conflicts.
	if err := ctrl.Reserve(ctx, "a1", "model", 120); !errors.Is(err, core.ErrState) {
		t.Fatalf("expected ErrState, got %v", err)
	}
	// Unknown usage retains reserved upper bound.
	if err := ctrl.Settle("a1", core.Usage{}); err != nil {
		t.Fatalf("settle unknown usage: %v", err)
	}
	if err := ctrl.Reserve(ctx, "a2", "model", 150); err != nil {
		t.Fatalf("reserve a2: %v", err)
	}
	if err := ctrl.Settle("a2", core.Usage{Input: i64(60), Output: i64(20)}); err != nil {
		t.Fatalf("settle a2: %v", err)
	}
	// Third model call hits MaxSteps=2.
	if err := ctrl.Reserve(ctx, "a3", "model", 10); !errors.Is(err, core.ErrBudget) {
		t.Fatalf("expected ErrBudget on max steps, got %v", err)
	}
	u := ctrl.Usage()
	if u.Input == nil || *u.Input != 60 || u.Output == nil || *u.Output != 20 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestChildBudgetTokenRollupAndExplicitMaxTotalTokens(t *testing.T) {
	ctx := context.Background()
	root := New(Config{
		StartedAt:      time.Now(),
		Timeout:        time.Minute,
		MaxSteps:       10,
		MaxInputTokens: 1000,
		MaxOutput:      500,
		MaxTotalTokens: 300,
	})
	child := root.SpawnChild("sub1", ChildOptions{MaxSteps: 5})

	if err := child.Reserve(ctx, "c1", "model", 200); err != nil {
		t.Fatalf("child reserve c1: %v", err)
	}
	if err := child.Settle("c1", core.Usage{Input: i64(180), Output: i64(40)}); err != nil {
		t.Fatalf("child settle c1: %v", err)
	}
	// Remaining root budget is 300 - 220 = 80; reserving 100 must fail and mark TokenBudgetExceeded.
	if err := child.Reserve(ctx, "c2", "model", 100); !errors.Is(err, core.ErrBudget) {
		t.Fatalf("expected ErrBudget on rolled-up token cap, got %v", err)
	}
	if !child.TokenBudgetExceeded() || !root.TokenBudgetExceeded() {
		t.Fatal("expected TokenBudgetExceeded on both child and root")
	}
	u := root.Usage()
	if u.Input == nil || *u.Input != 180 || u.Output == nil || *u.Output != 40 {
		t.Fatalf("expected child usage rolled up to root, got %+v", u)
	}
}

func TestCheckPropagatesCancelCause(t *testing.T) {
	sentinel := errors.New("permission_revoked")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(sentinel)

	ctrl := New(Config{MaxSteps: 2, Timeout: time.Minute})
	if err := ctrl.Check(ctx); !errors.Is(err, sentinel) {
		t.Fatalf("expected cancel cause %v, got %v", sentinel, err)
	}
}

func TestChildMaxRunOutputTokensDoesNotPoisonParent(t *testing.T) {
	ctx := context.Background()
	root := New(Config{
		StartedAt:          time.Now(),
		Timeout:            time.Minute,
		MaxSteps:           10,
		MaxInputTokens:     10000,
		MaxOutput:          5000,
		MaxRunOutputTokens: 200000,
	})
	child := root.SpawnChild("audit1", ChildOptions{
		MaxSteps:           8,
		MaxRunOutputTokens: 15000,
	})

	if err := child.Reserve(ctx, "c1", "model", 5000); err != nil {
		t.Fatalf("child reserve c1: %v", err)
	}
	// Child settles 15_000 output tokens -> exact boundary allowed on settle, next reserve hits cap.
	if err := child.Settle("c1", core.Usage{Input: i64(2000), Output: i64(15000)}); err != nil {
		t.Fatalf("child settle c1: %v", err)
	}
	if err := child.Reserve(ctx, "c2", "model", 1000); !errors.Is(err, core.ErrBudget) {
		t.Fatalf("expected ErrBudget on child MaxRunOutputTokens, got %v", err)
	}
	if !child.OutputBudgetExceeded() {
		t.Fatal("expected child OutputBudgetExceeded() == true")
	}
	if root.TokenBudgetExceeded() || root.OutputBudgetExceeded() {
		t.Fatal("child MaxRunOutputTokens must NOT mark parent tokenBudgetExceeded")
	}
	// Parent can still reserve normally.
	if err := root.Reserve(ctx, "p1", "model", 1000); err != nil {
		t.Fatalf("parent reserve after child output cap should succeed: %v", err)
	}
	// Usage still rolls up to parent.
	u := root.Usage()
	if u.Output == nil || *u.Output != 15000 {
		t.Fatalf("expected child output rolled up to root, got %+v", u)
	}
}
