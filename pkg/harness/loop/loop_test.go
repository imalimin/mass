package loop

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

type stubPreparer struct{}

func (stubPreparer) Prepare(context.Context) (core.PreparedContext, error) {
	return core.PreparedContext{Meta: core.ProjectionMeta{Purpose: "task"}}, nil
}

type seqModel struct {
	replies []core.ModelReply
	idx     int
}

func (m *seqModel) Call(context.Context, core.PreparedContext) (core.ModelReply, error) {
	r := m.replies[m.idx]
	m.idx++
	return r, nil
}

type recordDispatcher struct {
	mu    sync.Mutex
	order []string
	caps  map[string]core.ToolCapabilities
	fn    func(ctx context.Context, call core.ToolCall) (core.ToolResult, error)
}

func (d *recordDispatcher) Capabilities(name string) (core.ToolCapabilities, bool) {
	c, ok := d.caps[name]
	return c, ok
}

func (d *recordDispatcher) DispatchAndRecord(ctx context.Context, call core.ToolCall) (core.ToolResult, error) {
	d.mu.Lock()
	d.order = append(d.order, call.Name)
	d.mu.Unlock()
	if d.fn != nil {
		return d.fn(ctx, call)
	}
	return core.ToolResult{CallID: call.ID, Status: "completed", SideEffect: "none", Complete: true}, nil
}

func TestLoopSchedulesSuspendableToolsAfterRegularCalls(t *testing.T) {
	disp := &recordDispatcher{
		caps: map[string]core.ToolCapabilities{
			"custom_ask": {SuspendsRun: true},
			"read_file":  {ReadOnly: true},
		},
		fn: func(_ context.Context, call core.ToolCall) (core.ToolResult, error) {
			if call.Name == "custom_ask" {
				return core.ToolResult{}, &core.WaitingInputError{Interaction: core.PendingInteraction{CallID: call.ID}}
			}
			return core.ToolResult{CallID: call.ID, Status: "completed", SideEffect: "none", Complete: true}, nil
		},
	}
	exec := &Executor{
		Planner: stubPreparer{},
		Model: &seqModel{replies: []core.ModelReply{{
			ResponseEventID: "resp1",
			FinishReason:    "tool_calls",
			Message: core.Message{
				Role: "assistant",
				ToolCalls: []core.ToolCall{
					{ID: "c1", Name: "custom_ask", Arguments: `{}`, ResponseEventID: "resp1"},
					{ID: "c2", Name: "read_file", Arguments: `{}`, ResponseEventID: "resp1"},
				},
			},
		}}},
		Tools:    disp,
		MaxSteps: 5,
	}

	out, err := exec.Execute(context.Background(), 0)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if out.Status != "waiting_input" || out.StepsCompleted != 1 || out.PendingInteraction == nil || out.PendingInteraction.CallID != "c1" {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	if len(disp.order) != 2 || disp.order[0] != "read_file" || disp.order[1] != "custom_ask" {
		t.Fatalf("expected regular tool before suspendable tool, got order=%v", disp.order)
	}
}

func TestLoopReturnsBudgetExceededAtMaxSteps(t *testing.T) {
	exec := &Executor{
		Planner:  stubPreparer{},
		Model:    &seqModel{},
		Tools:    &recordDispatcher{},
		MaxSteps: 2,
	}
	_, err := exec.Execute(context.Background(), 2)
	if !errors.Is(err, core.ErrBudget) {
		t.Fatalf("expected ErrBudget, got %v", err)
	}
}
