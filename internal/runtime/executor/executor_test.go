package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type plannerFake struct{ calls int }

func (p *plannerFake) Prepare(context.Context, run.Snapshot) (run.Prepared, error) {
	p.calls++
	return run.Prepared{}, nil
}

type modelFake struct {
	reply run.Reply
	err   error
	calls int
}

func (m *modelFake) Call(context.Context, run.Snapshot, run.Prepared) (run.Reply, error) {
	m.calls++
	return m.reply, m.err
}

type toolFake struct{ calls int }

func (t *toolFake) DispatchAndRecord(context.Context, run.Snapshot, run.Call) error {
	t.calls++
	return nil
}

type controlFake struct{ err error }

func (c controlFake) Check(context.Context) error { return c.err }
func TestConsumerContracts(t *testing.T) {
	for _, tc := range []struct {
		name            string
		reply           run.Reply
		err, stop, want error
		toolCalls       int
	}{
		{name: "text", reply: run.Reply{ResponseEventID: "completed", FinishReason: "stop"}},
		{name: "failed model", err: run.ErrProtocol, want: run.ErrProtocol},
		{name: "wrong response source", reply: run.Reply{ResponseEventID: "completed", Message: run.Message{ToolCalls: []run.Call{{ResponseEventID: "other"}}}}, want: run.ErrProtocol},
		{name: "step budget", reply: run.Reply{ResponseEventID: "completed", Message: run.Message{ToolCalls: []run.Call{{ResponseEventID: "completed"}}}}, want: run.ErrBudget, toolCalls: 1},
		{name: "cancelled", stop: run.ErrCancelled, want: run.ErrCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, m, tools := &plannerFake{}, &modelFake{reply: tc.reply, err: tc.err}, &toolFake{}
			e := Executor{Planner: p, Model: m, Tools: tools, Control: controlFake{tc.stop}}
			out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 1}})
			if !errors.Is(err, tc.want) || tools.calls != tc.toolCalls {
				t.Fatal(out, err, tools.calls)
			}
			if tc.stop != nil && (p.calls != 0 || m.calls != 0) {
				t.Fatal("work after stop")
			}
			if tc.want == nil && (out.Status != "succeeded" || out.FinalResponseEventID != "completed") {
				t.Fatal(out)
			}
		})
	}
}

type compactingPlannerFake struct {
	prepareCalls int
	compactCalls int
	compactErr   error
}

func (p *compactingPlannerFake) Prepare(context.Context, run.Snapshot) (run.Prepared, error) {
	p.prepareCalls++
	return run.Prepared{ID: "initial", WireBytes: 10000}, nil
}
func (p *compactingPlannerFake) EmergencyCompact(_ context.Context, _ run.Snapshot, failed run.Prepared) (run.Prepared, error) {
	p.compactCalls++
	if p.compactErr != nil {
		return run.Prepared{}, p.compactErr
	}
	return run.Prepared{ID: "compacted-from-" + failed.ID, WireBytes: 4000}, nil
}

type scriptedModelFake struct {
	calls   []run.Prepared
	results []struct {
		reply run.Reply
		err   error
	}
}

func (m *scriptedModelFake) Call(_ context.Context, _ run.Snapshot, p run.Prepared) (run.Reply, error) {
	idx := len(m.calls)
	m.calls = append(m.calls, p)
	return m.results[idx].reply, m.results[idx].err
}

func TestExecutorReactiveOverflowRecovery(t *testing.T) {
	t.Run("summary mode recovers once", func(t *testing.T) {
		p := &compactingPlannerFake{}
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{err: run.ErrOverflow},
			{reply: run.Reply{ResponseEventID: "recovered", FinishReason: "stop"}},
		}}
		e := Executor{Planner: p, Model: m, Tools: &toolFake{}, Control: controlFake{}}
		out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 2, Compression: "summary"}})
		if err != nil || out.Status != "succeeded" || out.FinalResponseEventID != "recovered" {
			t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
		}
		if p.prepareCalls != 1 || p.compactCalls != 1 || len(m.calls) != 2 || m.calls[1].ID != "compacted-from-initial" {
			t.Fatalf("unexpected calls: prepare=%d compact=%d modelCalls=%+v", p.prepareCalls, p.compactCalls, m.calls)
		}
	})

	t.Run("reject mode does not compact", func(t *testing.T) {
		p := &compactingPlannerFake{}
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{{err: run.ErrOverflow}}}
		e := Executor{Planner: p, Model: m, Tools: &toolFake{}, Control: controlFake{}}
		_, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 2, Compression: "reject"}})
		if !errors.Is(err, run.ErrOverflow) || p.compactCalls != 0 || len(m.calls) != 1 {
			t.Fatalf("reject mode should fail directly: err=%v compact=%d calls=%d", err, p.compactCalls, len(m.calls))
		}
	})

	t.Run("bounded to single recovery per step", func(t *testing.T) {
		p := &compactingPlannerFake{}
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{err: run.ErrOverflow},
			{err: run.ErrOverflow},
		}}
		e := Executor{Planner: p, Model: m, Tools: &toolFake{}, Control: controlFake{}}
		_, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 2, Compression: "summary"}})
		if !errors.Is(err, run.ErrOverflow) || p.compactCalls != 1 || len(m.calls) != 2 {
			t.Fatalf("expected single bounded recovery then ErrOverflow: err=%v compact=%d calls=%d", err, p.compactCalls, len(m.calls))
		}
	})
}

type concurrencyTrackingTool struct {
	mu       sync.Mutex
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	barrier  chan struct{}
	failID   string
	failErr  error
	order    []string
}

func (t *concurrencyTrackingTool) DispatchAndRecord(ctx context.Context, _ run.Snapshot, call run.Call) error {
	cur := t.inFlight.Add(1)
	defer t.inFlight.Add(-1)
	for {
		prev := t.maxSeen.Load()
		if cur <= prev || t.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	t.mu.Lock()
	t.order = append(t.order, call.ID)
	t.mu.Unlock()
	if t.failID != "" && call.ID == t.failID {
		return t.failErr
	}
	if t.barrier != nil {
		if cur >= 2 {
			select {
			case <-t.barrier:
			default:
				close(t.barrier)
			}
		} else {
			select {
			case <-t.barrier:
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(2 * time.Second):
			}
		}
	}
	return nil
}

func TestExecutorParallelReadOnlySubagentsAndSerialWorkspace(t *testing.T) {
	t.Run("consecutive read_only subagents execute in parallel", func(t *testing.T) {
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{reply: run.Reply{
				ResponseEventID: "step1",
				FinishReason:    "tool_calls",
				Message: run.Message{ToolCalls: []run.Call{
					{ID: "c1", Name: run.SubagentTool, Arguments: `{"task":"a"}`, ResponseEventID: "step1"},
					{ID: "c2", Name: run.SubagentTool, Arguments: `{"task":"b","mode":"read_only"}`, ResponseEventID: "step1"},
				}},
			}},
			{reply: run.Reply{ResponseEventID: "step2", FinishReason: "stop"}},
		}}
		tools := &concurrencyTrackingTool{barrier: make(chan struct{})}
		e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
		out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 3}})
		if err != nil || out.Status != "succeeded" {
			t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
		}
		if tools.maxSeen.Load() < 2 {
			t.Fatalf("expected concurrent execution of read_only subagents, max in-flight=%d", tools.maxSeen.Load())
		}
	})

	t.Run("workspace subagents stay serial", func(t *testing.T) {
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{reply: run.Reply{
				ResponseEventID: "step1",
				FinishReason:    "tool_calls",
				Message: run.Message{ToolCalls: []run.Call{
					{ID: "w1", Name: run.SubagentTool, Arguments: `{"task":"a","mode":"workspace"}`, ResponseEventID: "step1"},
					{ID: "w2", Name: run.SubagentTool, Arguments: `{"task":"b","mode":"workspace"}`, ResponseEventID: "step1"},
				}},
			}},
			{reply: run.Reply{ResponseEventID: "step2", FinishReason: "stop"}},
		}}
		tools := &concurrencyTrackingTool{}
		e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
		out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 3}})
		if err != nil || out.Status != "succeeded" {
			t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
		}
		if tools.maxSeen.Load() != 1 {
			t.Fatalf("workspace subagents ran concurrently: max in-flight=%d", tools.maxSeen.Load())
		}
	})

	t.Run("fatal error cancels sibling read_only subagents", func(t *testing.T) {
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{reply: run.Reply{
				ResponseEventID: "step1",
				FinishReason:    "tool_calls",
				Message: run.Message{ToolCalls: []run.Call{
					{ID: "slow", Name: run.SubagentTool, Arguments: `{"task":"a"}`, ResponseEventID: "step1"},
					{ID: "boom", Name: run.SubagentTool, Arguments: `{"task":"b"}`, ResponseEventID: "step1"},
				}},
			}},
		}}
		tools := &concurrencyTrackingTool{barrier: make(chan struct{}), failID: "boom", failErr: run.ErrPermission}
		e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
		_, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 2}})
		if !errors.Is(err, run.ErrPermission) {
			t.Fatalf("expected ErrPermission, got %v", err)
		}
		if tools.inFlight.Load() != 0 {
			t.Fatalf("leaked goroutines after error: inFlight=%d", tools.inFlight.Load())
		}
	})

	t.Run("resume_id and default-mode named subagents stay serial", func(t *testing.T) {
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{reply: run.Reply{
				ResponseEventID: "step1",
				FinishReason:    "tool_calls",
				Message: run.Message{ToolCalls: []run.Call{
					{ID: "r1", Name: run.SubagentTool, Arguments: `{"task":"a","resume_id":"abcdef2345672345"}`, ResponseEventID: "step1"},
					{ID: "r2", Name: run.SubagentTool, Arguments: `{"task":"b","resume_id":"abcdef2345672345"}`, ResponseEventID: "step1"},
					{ID: "n1", Name: run.SubagentTool, Arguments: `{"task":"c","subagent":"coder"}`, ResponseEventID: "step1"},
					{ID: "n2", Name: run.SubagentTool, Arguments: `{"task":"d","subagent":"coder"}`, ResponseEventID: "step1"},
				}},
			}},
			{reply: run.Reply{ResponseEventID: "step2", FinishReason: "stop"}},
		}}
		tools := &concurrencyTrackingTool{}
		e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
		out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 3}})
		if err != nil || out.Status != "succeeded" {
			t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
		}
		if tools.maxSeen.Load() != 1 {
			t.Fatalf("expected serial execution, max in-flight=%d", tools.maxSeen.Load())
		}
	})

	t.Run("named subagents with explicit read_only run in parallel", func(t *testing.T) {
		m := &scriptedModelFake{results: []struct {
			reply run.Reply
			err   error
		}{
			{reply: run.Reply{
				ResponseEventID: "step1",
				FinishReason:    "tool_calls",
				Message: run.Message{ToolCalls: []run.Call{
					{ID: "p1", Name: run.SubagentTool, Arguments: `{"task":"a","subagent":"reviewer","mode":"read_only"}`, ResponseEventID: "step1"},
					{ID: "p2", Name: run.SubagentTool, Arguments: `{"task":"b","subagent":"auditor","mode":"read_only"}`, ResponseEventID: "step1"},
				}},
			}},
			{reply: run.Reply{ResponseEventID: "step2", FinishReason: "stop"}},
		}}
		tools := &concurrencyTrackingTool{barrier: make(chan struct{})}
		e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
		out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 3}})
		if err != nil || out.Status != "succeeded" {
			t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
		}
		if tools.maxSeen.Load() < 2 {
			t.Fatalf("expected concurrent execution for explicit read_only named subagents, max in-flight=%d", tools.maxSeen.Load())
		}
	})
}

type limitRecordingTool struct {
	mu       sync.Mutex
	executed []string
	rejected map[string]run.ToolLimitRejection
}

func (t *limitRecordingTool) DispatchAndRecord(ctx context.Context, _ run.Snapshot, call run.Call) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rej, ok := run.RejectToolLimit(ctx); ok {
		if t.rejected == nil {
			t.rejected = map[string]run.ToolLimitRejection{}
		}
		t.rejected[call.ID] = rej
		return nil
	}
	t.executed = append(t.executed, call.ID)
	return nil
}

func TestExecutorMarksToolCallsBeyondPerStepLimit(t *testing.T) {
	calls := make([]run.Call, 0, run.MaxToolCallsPerStep+2)
	for i := 1; i <= run.MaxToolCallsPerStep+1; i++ {
		calls = append(calls, run.Call{
			ID:              fmt.Sprintf("c%d", i),
			Name:            "read_file",
			Arguments:       `{}`,
			ResponseEventID: "step1",
		})
	}
	calls = append(calls, run.Call{
		ID:              fmt.Sprintf("c%d", run.MaxToolCallsPerStep+2),
		Name:            run.AskUserTool,
		Arguments:       `{}`,
		ResponseEventID: "step1",
	})
	m := &scriptedModelFake{results: []struct {
		reply run.Reply
		err   error
	}{
		{reply: run.Reply{ResponseEventID: "step1", FinishReason: "tool_calls", Message: run.Message{ToolCalls: calls}}},
		{reply: run.Reply{ResponseEventID: "step2", FinishReason: "stop"}},
	}}
	tools := &limitRecordingTool{}
	e := Executor{Planner: &plannerFake{}, Model: m, Tools: tools, Control: controlFake{}}
	out, err := e.Execute(context.Background(), run.Snapshot{Definition: run.Definition{MaxSteps: 3}})
	if err != nil || out.Status != "succeeded" {
		t.Fatalf("unexpected outcome: out=%+v err=%v", out, err)
	}
	if len(tools.executed) != run.MaxToolCallsPerStep {
		t.Fatalf("executed count = %d, want %d", len(tools.executed), run.MaxToolCallsPerStep)
	}
	if len(tools.rejected) != 2 {
		t.Fatalf("rejected count = %d, want 2 (%+v)", len(tools.rejected), tools.rejected)
	}
	for _, want := range []struct {
		id      string
		ordinal int
	}{
		{fmt.Sprintf("c%d", run.MaxToolCallsPerStep+1), run.MaxToolCallsPerStep + 1},
		{fmt.Sprintf("c%d", run.MaxToolCallsPerStep+2), run.MaxToolCallsPerStep + 2},
	} {
		got, ok := tools.rejected[want.id]
		if !ok || got.Ordinal != want.ordinal || got.Total != run.MaxToolCallsPerStep+2 || got.Limit != run.MaxToolCallsPerStep {
			t.Fatalf("unexpected rejection for %s: %+v (ok=%v)", want.id, got, ok)
		}
	}
}
