package trace

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
)

func TestRecorderModelDoneWithoutStartDoesNotPanic(t *testing.T) {
	r := &Recorder{}
	runID := uuid.NewString()

	// Should silently ignore when no step was started (e.g. Observer failed before Recorder.Start).
	r.ModelDone(runID, run.Reply{}, "failed", "model_http_failed", 50*time.Millisecond)
	if steps := r.Steps(runID); len(steps) != 0 {
		t.Fatalf("expected 0 steps when Start was not called, got %d", len(steps))
	}

	// Subsequent normal lifecycle still works.
	s := run.Snapshot{ID: runID, Definition: run.Definition{Model: run.ModelConfig{ModelID: "gpt-5"}}}
	r.Start(s, uuid.NewString(), "", "task", time.Now().UTC())
	r.ModelDone(runID, run.Reply{Message: run.Message{Content: "ok"}, FinishReason: "stop"}, "succeeded", "", 100*time.Millisecond)
	steps := r.Steps(runID)
	if len(steps) != 1 || steps[0].Model.Status != "succeeded" || steps[0].Model.Text != "ok" {
		t.Fatalf("unexpected steps after normal Start/ModelDone: %+v", steps)
	}
}
