package executor

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
)

type askUserTestPlanner struct{}

func (askUserTestPlanner) Prepare(context.Context, run.Snapshot) (run.Prepared, error) {
	return run.Prepared{}, nil
}

type askUserTestControl struct{}

func (askUserTestControl) Check(context.Context) error { return nil }

type askUserTestModel struct {
	replies []run.Reply
	idx     int
}

func (m *askUserTestModel) Call(context.Context, run.Snapshot, run.Prepared) (run.Reply, error) {
	r := m.replies[m.idx]
	m.idx++
	return r, nil
}

type askUserTestDispatcher struct {
	order    []string
	rejected []string
	pauseOn  string
}

func (d *askUserTestDispatcher) DispatchAndRecord(ctx context.Context, _ run.Snapshot, call run.Call) error {
	d.order = append(d.order, call.ID)
	if run.RejectAskUser(ctx) {
		d.rejected = append(d.rejected, call.ID)
		return nil
	}
	if call.ID == d.pauseOn {
		return &run.WaitingInputError{Interaction: run.PendingInteraction{
			CallID: call.ID,
			Questions: []run.Question{{
				ID: "q1", Prompt: "Proceed?", Type: "text", Required: true,
			}},
		}}
	}
	return nil
}

func TestExecutorRunsOtherToolsBeforeAskUserAndPauses(t *testing.T) {
	model := &askUserTestModel{replies: []run.Reply{{
		ResponseEventID: "resp-1",
		FinishReason:    "tool_calls",
		Message: run.Message{Role: "assistant", ToolCalls: []run.Call{
			{ID: "ask-1", Name: run.AskUserTool, ResponseEventID: "resp-1"},
			{ID: "read-1", Name: "read_file", ResponseEventID: "resp-1"},
		}},
	}}}
	disp := &askUserTestDispatcher{pauseOn: "ask-1"}
	exec := &Executor{Planner: askUserTestPlanner{}, Model: model, Tools: disp, Control: askUserTestControl{}}

	outcome, err := exec.Execute(context.Background(), run.Snapshot{
		Definition: run.Definition{MaxSteps: 5},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !slices.Equal(disp.order, []string{"read-1", "ask-1"}) {
		t.Fatalf("expected non-ask_user tools before ask_user, got %v", disp.order)
	}
	if outcome.Status != "waiting_input" || outcome.PendingInteraction == nil || outcome.PendingInteraction.CallID != "ask-1" || outcome.StepsCompleted != 1 {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
}

func TestExecutorRejectsMultipleAskUserCallsInSameStepAndRespectsStepBudget(t *testing.T) {
	model := &askUserTestModel{replies: []run.Reply{
		{
			ResponseEventID: "resp-1",
			FinishReason:    "tool_calls",
			Message: run.Message{Role: "assistant", ToolCalls: []run.Call{
				{ID: "ask-1", Name: run.AskUserTool, ResponseEventID: "resp-1"},
				{ID: "ask-2", Name: run.AskUserTool, ResponseEventID: "resp-1"},
			}},
		},
		{
			ResponseEventID: "resp-2",
			FinishReason:    "stop",
			Message:         run.Message{Role: "assistant", Content: "merged and done"},
		},
	}}
	disp := &askUserTestDispatcher{pauseOn: "ask-1"}
	exec := &Executor{Planner: askUserTestPlanner{}, Model: model, Tools: disp, Control: askUserTestControl{}}

	outcome, err := exec.Execute(context.Background(), run.Snapshot{
		Definition:     run.Definition{MaxSteps: 4},
		StepsCompleted: 2,
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !slices.Equal(disp.rejected, []string{"ask-1", "ask-2"}) {
		t.Fatalf("expected both ask_user calls marked rejected, got %v", disp.rejected)
	}
	if outcome.Status != "succeeded" || outcome.FinalResponseEventID != "resp-2" {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}

	// Exhausting remaining step budget returns ErrBudget.
	budgetModel := &askUserTestModel{replies: []run.Reply{{
		ResponseEventID: "resp-3",
		FinishReason:    "tool_calls",
		Message:         run.Message{Role: "assistant", ToolCalls: []run.Call{{ID: "r1", Name: "read_file", ResponseEventID: "resp-3"}}},
	}}}
	exec2 := &Executor{Planner: askUserTestPlanner{}, Model: budgetModel, Tools: &askUserTestDispatcher{}, Control: askUserTestControl{}}
	_, err = exec2.Execute(context.Background(), run.Snapshot{
		Definition:     run.Definition{MaxSteps: 3},
		StepsCompleted: 2,
	})
	if !errors.Is(err, run.ErrBudget) {
		t.Fatalf("expected ErrBudget when resumed steps reach MaxSteps, got %v", err)
	}
}
