package loop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/gates"
	"github.com/imalimin/mass/pkg/harness/memstore"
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

type seqModelWithErr struct {
	steps []struct {
		reply core.ModelReply
		err   error
	}
	idx int
}

func (m *seqModelWithErr) Call(context.Context, core.PreparedContext) (core.ModelReply, error) {
	s := m.steps[m.idx]
	m.idx++
	return s.reply, s.err
}

type captureObserver struct {
	events []core.Event
}

func (o *captureObserver) Emit(_ context.Context, ev core.Event) {
	o.events = append(o.events, ev)
}

func TestLoopRecoversFromOutputTruncatedWithNotice(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	obs := &captureObserver{}
	outTokens := int64(32000)
	model := &seqModelWithErr{
		steps: []struct {
			reply core.ModelReply
			err   error
		}{
			{
				reply: core.ModelReply{
					FinishReason: "length",
					Message: core.Message{
						Role:      "assistant",
						ToolCalls: []core.ToolCall{{ID: "tc1", Name: "write_file", Arguments: `{"path":"big.py"`}},
					},
					Usage: core.Usage{Output: &outTokens},
				},
				err: core.ErrOutputTruncated,
			},
			{
				reply: core.ModelReply{
					ResponseEventID: "resp2",
					FinishReason:    "stop",
					Message:         core.Message{Role: "assistant", Content: "split cleanly"},
				},
			},
		},
	}
	exec := &Executor{
		Planner:   stubPreparer{},
		Model:     model,
		Tools:     &recordDispatcher{},
		Store:     store,
		Observer:  obs,
		SessionID: "s1",
		RunID:     "r1",
		MaxSteps:  5,
	}

	out, err := exec.Execute(ctx, 0)
	if err != nil {
		t.Fatalf("expected recovery, got err=%v", err)
	}
	if out.Status != "succeeded" || out.FinalText != "split cleanly" || out.StepsCompleted != 2 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	recs, err := store.LoadHistory(ctx, "s1")
	if err != nil || len(recs) != 1 || recs[0].Kind != core.RecordSystemNotice || recs[0].SystemNotice == nil {
		t.Fatalf("expected 1 system notice record, got %+v err=%v", recs, err)
	}
	n := recs[0].SystemNotice
	if n.Kind != "output_truncated" || n.AttachToCallID != "" || !strings.Contains(n.Text, "edit_file") {
		t.Fatalf("unexpected notice: %+v", n)
	}
	foundDiag := false
	for _, ev := range obs.events {
		if ev.Kind == core.EventDiagnostic && ev.Purpose == "loop.output_truncated_recovery" {
			foundDiag = true
		}
	}
	if !foundDiag {
		t.Fatalf("expected diagnostic event for output_truncated_recovery, got %+v", obs.events)
	}
}

func TestLoopFailsAfterOutputTruncatedRecoveryLimit(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	trunc := struct {
		reply core.ModelReply
		err   error
	}{
		reply: core.ModelReply{FinishReason: "length", Message: core.Message{Role: "assistant", Content: "partial"}},
		err:   core.ErrOutputTruncated,
	}
	model := &seqModelWithErr{
		steps: []struct {
			reply core.ModelReply
			err   error
		}{trunc, trunc, trunc, trunc},
	}
	exec := &Executor{
		Planner:   stubPreparer{},
		Model:     model,
		Tools:     &recordDispatcher{},
		Store:     store,
		SessionID: "s1",
		RunID:     "r1",
		MaxSteps:  6,
	}

	_, err := exec.Execute(ctx, 0)
	if !errors.Is(err, core.ErrOutputTruncated) {
		t.Fatalf("expected ErrOutputTruncated after limit, got %v", err)
	}
	if model.idx != maxOutputTruncateRecoveries+1 {
		t.Fatalf("expected %d model calls, got %d", maxOutputTruncateRecoveries+1, model.idx)
	}
}

func TestLoopDoesNotRecoverOutputTruncatedOnLastStep(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	model := &seqModelWithErr{
		steps: []struct {
			reply core.ModelReply
			err   error
		}{{
			reply: core.ModelReply{FinishReason: "length"},
			err:   core.ErrOutputTruncated,
		}},
	}
	exec := &Executor{
		Planner:   stubPreparer{},
		Model:     model,
		Tools:     &recordDispatcher{},
		Store:     store,
		SessionID: "s1",
		RunID:     "r1",
		MaxSteps:  1,
	}
	_, err := exec.Execute(ctx, 0)
	if !errors.Is(err, core.ErrOutputTruncated) {
		t.Fatalf("expected ErrOutputTruncated on last step, got %v", err)
	}
	recs, _ := store.LoadHistory(ctx, "s1")
	if len(recs) != 0 {
		t.Fatalf("expected no recovery notice on last step, got %+v", recs)
	}
}

type stubGateSpawner struct {
	calls    int
	verdicts []string
}

func (s *stubGateSpawner) SpawnGateSubAgent(_ context.Context, _ string, _ gates.SubAgentRequest) (gates.SubAgentResult, error) {
	v := s.verdicts[s.calls]
	s.calls++
	return gates.SubAgentResult{
		SubagentID: "rev1",
		Status:     "succeeded",
		FinalText:  v,
		StepsUsed:  2,
	}, nil
}

func TestLoopFinalDeliveryInterceptedBeforeSendingUntilVerifiedAndReviewed(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	deliveredTexts := []string{}

	disp := &recordDispatcher{
		caps: map[string]core.ToolCapabilities{
			core.WriteFileTool: {},
			core.CommandTool:   {},
			"publish_report":   {FinalDelivery: true},
		},
		fn: func(callCtx context.Context, call core.ToolCall) (core.ToolResult, error) {
			if pre, rejected := core.RejectPreDelivery(callCtx); rejected {
				return core.ToolResult{
					CallID:     call.ID,
					Status:     "failed",
					Error:      "pre_delivery_verification_failed",
					SideEffect: "none",
					Complete:   true,
					Data:       []byte(`{"blocked_by_gate":"` + pre.GateName + `"}`),
				}, nil
			}
			switch call.Name {
			case "publish_report":
				deliveredTexts = append(deliveredTexts, call.Arguments)
			case core.CommandTool:
				return core.ToolResult{
					CallID:     call.ID,
					Status:     "completed",
					SideEffect: "none",
					Complete:   true,
					Data:       []byte(`{"exit_code":0}`),
				}, nil
			}
			return core.ToolResult{CallID: call.ID, Status: "completed", SideEffect: "committed", Complete: true}, nil
		},
	}

	cfg := gates.DefaultConfig()
	cfg.DiffReview.MinSteps = 1
	gateEngine := gates.NewEngine(gates.BuildBuiltinGates(cfg, true), gates.EngineOption{
		GlobalCooldownSteps: cfg.GlobalCooldownSteps,
		MaxStopBlocks:       cfg.RedBeforeGreen.MaxStopBlocks,
		MaxTotalStopBlocks:  cfg.MaxTotalStopBlocks,
	})
	facts := gates.NewFactTracker(20, 128_000, 200_000, "compute quarterly report")
	spawner := &stubGateSpawner{
		verdicts: []string{`{"verdict":"FAIL","evidence":"missing CAGR calculation"}`},
	}

	model := &seqModel{
		replies: []core.ModelReply{
			// Step 0: write calc.py (unverified) and immediately try to publish_report -> blocked by red_before_green!
			{
				ResponseEventID: "r1",
				FinishReason:    "tool_calls",
				Message: core.Message{
					Role: "assistant",
					ToolCalls: []core.ToolCall{
						{ID: "c1", Name: core.WriteFileTool, Arguments: `{"path":"calc.py","content":"pass"}`, ResponseEventID: "r1"},
						{ID: "c2", Name: "publish_report", Arguments: `{"level":"normal","text":"wrong draft"}`, ResponseEventID: "r1"},
					},
				},
			},
			// Step 1: run verification (exit 0) and try publish_report -> blocked by diff_review FAIL before sending!
			{
				ResponseEventID: "r2",
				FinishReason:    "tool_calls",
				Message: core.Message{
					Role: "assistant",
					ToolCalls: []core.ToolCall{
						{ID: "c3", Name: core.CommandTool, Arguments: `{"command":"python3 calc.py > out.json"}`, ResponseEventID: "r2"},
						{ID: "c4", Name: "publish_report", Arguments: `{"level":"normal","text":"still missing CAGR"}`, ResponseEventID: "r2"},
					},
				},
			},
			// Step 2: fix calc.py, re-verify, and publish corrected report -> succeeds!
			{
				ResponseEventID: "r3",
				FinishReason:    "tool_calls",
				Message: core.Message{
					Role: "assistant",
					ToolCalls: []core.ToolCall{
						{ID: "c5", Name: core.WriteFileTool, Arguments: `{"path":"calc.py","content":"cagr=0.04"}`, ResponseEventID: "r3"},
						{ID: "c6", Name: core.CommandTool, Arguments: `{"command":"python3 calc.py > out.json 2>err.log"}`, ResponseEventID: "r3"},
						{ID: "c7", Name: "publish_report", Arguments: `{"level":"normal","text":"accurate final report"}`, ResponseEventID: "r3"},
					},
				},
			},
			// Step 3: stop cleanly with zero duplicate diff_review spawn.
			{
				ResponseEventID: "r4",
				FinishReason:    "stop",
				Message:         core.Message{Role: "assistant", Content: "Done."},
			},
		},
	}

	exec := &Executor{
		Planner:       stubPreparer{},
		Model:         model,
		Tools:         disp,
		Store:         store,
		SessionID:     "s1",
		RunID:         "run1",
		MaxSteps:      10,
		Gates:         gateEngine,
		Facts:         facts,
		SubAgentSpawn: spawner,
	}

	out, err := exec.Execute(ctx, 0)
	if err != nil || out.Status != "succeeded" {
		t.Fatalf("expected succeeded outcome, got out=%+v err=%v", out, err)
	}
	if len(deliveredTexts) != 1 || !strings.Contains(deliveredTexts[0], "accurate final report") {
		t.Fatalf("expected ONLY the accurate final report to be delivered (no premature wrong deliveries), got %v", deliveredTexts)
	}
	if spawner.calls != 1 {
		t.Fatalf("expected DiffReviewGate subagent to run once (pre-delivery), got %d", spawner.calls)
	}
}
