package archive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/tests/fakes"
)

type compactModelClient struct {
	requests []harness.ModelRequest
}

func (*compactModelClient) Source() string { return "fake" }

func (m *compactModelClient) Stream(_ context.Context, req harness.ModelRequest, _ func(harness.TextDelta) error) (harness.ModelReply, error) {
	m.requests = append(m.requests, req)
	if len(m.requests) == 1 {
		return harness.ModelReply{
			FinishReason: "tool_calls",
			Source:       "fake",
			Message: harness.Message{
				Role: "assistant",
				ToolCalls: []harness.ToolCall{
					{ID: "compact", Name: run.CompactContextTool, Arguments: `{"scope":"all_prior","summary":"  preserved goal  "}`},
				},
			},
		}, nil
	}
	return harness.ModelReply{
		FinishReason: "stop",
		Source:       "fake",
		Message:      harness.Message{Role: "assistant", Content: "done"},
	}, nil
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

	rt := &Runtime{Log: log, Recorder: &trace.Recorder{}}
	conv, err := rt.lock(ctx, space, session)
	if err != nil {
		t.Fatal(err)
	}
	snap := conv.runs[id].view.Snapshot
	conv.Unlock()

	j, c := rt.RunServices(snap, &resource.ContentStore{MaxBytes: 32 << 20})
	toolOutputs := &resource.ToolOutputStore{Root: log.Root, Blobs: log.Blobs}
	model := &compactModelClient{}

	runner := mass.NewRunner(mass.RunnerConfig{
		Snapshot:         snap,
		StartedAt:        now,
		Journal:          j,
		Content:          c,
		Recorder:         rt.Recorder,
		ToolOutputs:      toolOutputs,
		ToolResultLookup: rt.ToolResult,
		ModelClient:      model,
		ModelSource:      "fake",
	})

	outcome, err := runner.Execute(ctx, snap)
	if err != nil || outcome.Status != "succeeded" {
		t.Fatal(outcome, err)
	}
	if len(model.requests) != 2 {
		t.Fatalf("expected 2 model calls, got %d", len(model.requests))
	}
	if !strings.Contains(model.requests[0].Messages[2].Content, "automatically compacted due to context overflow") {
		t.Fatalf("expected overflow notice in first request, got %+v", model.requests[0].Messages)
	}

	rows, final, seq, err := rt.collectStepRecords(conv, id, outcome.FinalResponseEventID)
	if err != nil || len(rows) != 4 || final == nil || *final != 6 {
		t.Fatal(err, len(rows), final)
	}
	emergency := rows[0].(sessionlog.Summary)
	active := rows[2].(sessionlog.Summary)
	if emergency.Summary.ArchivePath == "" || emergency.Summary.CallID != "" || active.Summary.Text != "preserved goal" || active.Summary.CallID == "" || active.Summary.PreviousRef == nil || active.Summary.PreviousRef.ObjectID != emergency.ContentID {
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
	coldConv, err := cold.lock(ctx, space, session)
	if err != nil {
		t.Fatal(err)
	}
	next := coldConv.runs[accepted.RunID].view.Snapshot
	coldConv.Unlock()
	coldJ, coldC := cold.RunServices(next, &resource.ContentStore{MaxBytes: 32 << 20})
	coldStore := &mass.Store{
		Snapshot:         next,
		Journal:          coldJ,
		Content:          coldC,
		Recorder:         cold.Recorder,
		ToolResultLookup: cold.ToolResult,
	}
	coldPlanner := &hcontext.Planner{
		Store: coldStore,
		Request: harness.RunRequest{
			SessionID:      next.SessionID,
			RunID:          next.ID,
			PlatformPrompt: "system",
			Model:          harness.ModelConfig{ModelID: "test", ContextWindow: 16000, MaxOutputTokens: 500},
			Budget:         harness.BudgetConfig{MaxInputTokens: 8000, Compression: "summary"},
		},
	}
	input, err := coldPlanner.Prepare(ctx)
	if err != nil || input.Meta.Epoch < 2 || input.Messages[1].Content != hcontext.SummaryMessage("preserved goal").Content || input.Messages[len(input.Messages)-1].Content != "continue" {
		t.Fatal(err, input.Meta, input.Messages)
	}
	if refs := cold.SpilledOutputs(space, session); len(refs) != 1 || refs[0].Path != emergency.Summary.ArchivePath || refs[0].SHA256 == "" || refs[0].Bytes < 14000 {
		t.Fatal(refs)
	}
}
