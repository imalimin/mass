package archive

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/transport/agui"
)

func TestRemoteStreamIDIsDeterministicValidUUID(t *testing.T) {
	id1 := remoteStreamID("abcdefghijklmnop")
	id2 := remoteStreamID("abcdefghijklmnop")
	if id1 != id2 {
		t.Fatalf("remoteStreamID not deterministic: %q != %q", id1, id2)
	}
	if _, err := uuid.Parse(id1); err != nil {
		t.Fatalf("remoteStreamID %q is not a valid UUID: %v", id1, err)
	}
}

func TestIsStepProgressEvent(t *testing.T) {
	yes := []string{
		"run.started",
		"model.response.completed",
		"model.attempt.failed",
		"tool.execution.started",
		"tool.execution.completed",
		"plan.updated",
		"artifact.published",
		"run.cancel.requested",
	}
	for _, typ := range yes {
		if !isStepProgressEvent(typ) {
			t.Fatalf("expected %q to trigger step progress sync", typ)
		}
	}
	no := []string{"run.created", "run.waiting", "run.finished", "context.projected", "workspace.restored"}
	for _, typ := range no {
		if isStepProgressEvent(typ) {
			t.Fatalf("expected %q NOT to trigger step progress sync", typ)
		}
	}
}

func TestTrimStepStateTruncatesUTF8AndNormalizesSlices(t *testing.T) {
	bigText := strings.Repeat("你", maxProgressMessageBytes)
	bigArgs := strings.Repeat("a", maxProgressArgsBytes+100)
	bigRes := strings.Repeat("界", maxProgressResultBytes)

	out := trimStepState(agui.State{
		Status: "running",
		Messages: []agui.MessageState{
			{ID: "m1", Text: bigText, Closed: true},
		},
		Tools: []agui.ToolState{
			{ID: "t1", Name: "run_command", Arguments: bigArgs, Result: bigRes, Status: "completed"},
		},
	})
	if out.Artifacts == nil {
		t.Fatal("expected non-nil Artifacts slice")
	}
	if len(out.Messages[0].Text) > maxProgressMessageBytes || !utf8.ValidString(out.Messages[0].Text) {
		t.Fatalf("invalid truncated message len=%d valid=%v", len(out.Messages[0].Text), utf8.ValidString(out.Messages[0].Text))
	}
	if len(out.Tools[0].Arguments) != maxProgressArgsBytes {
		t.Fatalf("args len=%d, want %d", len(out.Tools[0].Arguments), maxProgressArgsBytes)
	}
	if len(out.Tools[0].Result) > maxProgressResultBytes || !utf8.ValidString(out.Tools[0].Result) {
		t.Fatalf("invalid truncated result len=%d valid=%v", len(out.Tools[0].Result), utf8.ValidString(out.Tools[0].Result))
	}
}
