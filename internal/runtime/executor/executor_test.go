package executor

import (
	"context"
	"errors"
	"github.com/imalimin/mass/internal/domain/run"
	"testing"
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
func (p *compactingPlannerFake) ForceCompact(_ context.Context, _ run.Snapshot, failed run.Prepared) (run.Prepared, error) {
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
