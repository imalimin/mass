package archive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/runtime/context/planner"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/internal/runtime/executor"
	"github.com/imalimin/mass/internal/runtime/modelgateway"
	"github.com/imalimin/mass/internal/runtime/tool/builtin"
	"github.com/imalimin/mass/internal/runtime/tool/dispatcher"
	"github.com/imalimin/mass/internal/runtime/tool/registry"
	"github.com/imalimin/mass/tests/fakes"
)

type compactTransport struct{ requests []run.Prepared }

func (*compactTransport) Source() string { return "fake" }
func (m *compactTransport) Stream(_ context.Context, _ run.Snapshot, p run.Prepared, _ string, _ func(string) error) (run.Reply, error) {
	m.requests = append(m.requests, p)
	if len(m.requests) == 1 {
		return run.Reply{FinishReason: "tool_calls", Message: run.Message{Role: "assistant", ToolCalls: []run.Call{
			{ID: "compact", Name: run.CompactContextTool, Arguments: `{"scope":"all_prior","summary":"  preserved goal  "}`},
		}}}, nil
	}
	return run.Reply{FinishReason: "stop", Message: run.Message{Role: "assistant", Content: "done"}}, nil
}

func TestCompactionLogRoundTrip(t *testing.T) {
	ctx := t.Context()
	space, session, id := storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	actor := uuid.NewString()
	now := time.Now().UTC()
	log := &sessionlog.Store{Root: t.TempDir(), Blobs: fakes.NewBlobs()}
	created := sessionlog.Created{Header: sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"}, SchemaVersion: 1, SessionID: session, SpaceID: space, AgentID: storage.NewShortID(),
		VersionID: uuid.NewString(), ActorID: actor, EventID: uuid.NewString(), CreatedAt: now,
		Definition: sessionlog.Definition{Platform: "system", MaxInputTokens: 8000, OutputTokens: 500, Compression: "summary", Limits: sessionlog.Limits{MaxSteps: 3, TimeoutSeconds: 30}}}
	accepted := sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: id}, ActorID: actor, EventID: uuid.NewString(), UserEventID: uuid.NewString(),
		MessageID: uuid.NewString(), AcceptedAt: now, Message: sessionlog.Message{Text: strings.Repeat("large request ", 1000)},
		Execution: sessionlog.Execution{Model: run.ModelConfig{ID: uuid.NewString(), ModelID: "test", ContextWindow: 16000}, Tools: run.ContextTools(nil, "summary")}}
	if err := log.Save(ctx, space, session, nil, created, accepted); err != nil {
		t.Fatal(err)
	}
	reg := &registry.Registry{}
	load := func(rt *Runtime, runID string) (*conversation, run.Snapshot, *planner.Planner) {
		t.Helper()
		conv, err := rt.lock(ctx, space, session)
		if err != nil {
			t.Fatal(err)
		}
		defer conv.Unlock()
		snap := conv.runs[runID].view.Snapshot
		j, c := rt.RunServices(snap, &resource.ContentStore{MaxBytes: 32 << 20})
		return conv, snap, &planner.Planner{Journal: j, Content: c, Tools: reg, Projector: &projector.Projector{Content: c, ToolResult: rt.ToolResult}, ToolOutputs: &resource.ToolOutputStore{Root: log.Root, Blobs: log.Blobs}}
	}
	rt := &Runtime{Log: log, Recorder: &trace.Recorder{}}
	conv, snap, p := load(rt, id)
	model := &compactTransport{}
	e := executor.Executor{Planner: p, Control: noopControl{},
		Model: &modelgateway.Gateway{Journal: p.Journal, Content: p.Content, Credentials: staticCreds{}, Control: noopControl{}, Trace: rt.Recorder, Transport: model},
		Tools: &dispatcher.Dispatcher{Registry: reg, Journal: p.Journal, Trace: rt.Recorder, Control: noopControl{}, Handler: &builtin.Handler{Compactor: p}}}
	outcome, err := e.Execute(ctx, snap)
	if err != nil || outcome.Status != "succeeded" {
		t.Fatal(outcome, err)
	}
	if len(model.requests) != 2 || model.requests[0].Spec.Blocks[2].Reason != "overflow_notice" || model.requests[1].Spec.Epoch != 3 {
		t.Fatal("unexpected overflow recovery sequence")
	}
	rows, final, seq, err := rt.collectStepRecords(conv, id, outcome.FinalResponseEventID)
	if err != nil || len(rows) != 4 || final == nil || *final != 6 {
		t.Fatal(err, len(rows), final)
	}
	emergency := rows[0].(sessionlog.Summary)
	active := rows[2].(sessionlog.Summary)
	if emergency.Summary.ArchivePath == "" || emergency.Summary.CallID != "" || active.Summary.Text != "preserved goal" || active.Summary.CallID == "" || active.Summary.PreviousRef.ObjectID != emergency.ContentID {
		t.Fatal(emergency, active)
	}
	rows = append(rows, sessionlog.Finished{Header: sessionlog.Header{Seq: seq + 1, Type: sessionlog.RunFinished, Role: "system", RunID: id}, Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now, FinalModelSeq: final})
	accepted.Seq, accepted.RunID = seq+2, storage.NewShortID()
	accepted.EventID, accepted.UserEventID, accepted.MessageID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	accepted.Message.Text = "continue"
	rows = append(rows, accepted)
	if err := log.Save(ctx, space, session, conv.records, rows...); err != nil {
		t.Fatal(err)
	}
	cold := &Runtime{Log: log, Recorder: &trace.Recorder{}}
	_, next, restored := load(cold, accepted.RunID)
	input, err := restored.Prepare(ctx, next)
	if err != nil || input.Spec.Epoch != 3 || input.Messages[1].Content != projector.SummaryMessage("preserved goal").Content || input.Messages[len(input.Messages)-1].Content != "continue" {
		t.Fatal(err, input.Spec)
	}
	if refs := cold.SpilledOutputs(space, session); len(refs) != 1 || refs[0].Path != emergency.Summary.ArchivePath || refs[0].SHA256 == "" || refs[0].Bytes < 14000 {
		t.Fatal(refs)
	}
}
