package evaluation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func TestEvaluationStreamMetricsMatchesAggregateAndConcurrencyCap(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	t1 := t0.Add(2500 * time.Millisecond)

	records := []json.RawMessage{
		mustJSON(t, sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: "run1"},
			AcceptedAt: t0,
		}),
		mustJSON(t, sessionlog.Step{
			Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: "run1"},
			Step:   1,
			Model: trace.Model{
				Status: "succeeded",
				Usage:  &trace.Usage{InputTokens: 100, InputCachedTokens: 40, OutputTokens: 25, ReasoningTokens: 10},
			},
		}),
		mustJSON(t, sessionlog.Finished{
			Header:     sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, Role: "system", RunID: "run1"},
			Status:     "succeeded",
			FinishedAt: t1,
		}),
	}

	want, err := Aggregate(records, []string{"run1"})
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}

	streamed := false
	svc := &Service{
		callTimeout: 5 * time.Second,
		Calls: Calls{
			StreamDiagnostics: func(_ context.Context, _, _ string, _ []string, fn func(json.RawMessage) error) error {
				streamed = true
				for _, r := range records {
					if err := fn(r); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}
	got := svc.metrics(&task{ctx: context.Background(), experiment: Experiment{SpaceID: "sp1"}}, []string{"run1"}, "sess1")
	if !streamed {
		t.Fatal("expected StreamDiagnostics to be used")
	}
	if *got.InputTokens != *want.InputTokens || *got.InputCachedTokens != *want.InputCachedTokens ||
		*got.OutputTokens != *want.OutputTokens || *got.ReasoningTokens != *want.ReasoningTokens ||
		*got.StepCount != *want.StepCount || *got.DurationMS != *want.DurationMS {
		t.Fatalf("streamed metrics mismatch: got=%+v want=%+v", got, want)
	}

	// Verify experiment concurrency cap (1..64).
	in := ExperimentInput{
		DatasetID:      storage.NewShortID(),
		AgentID:        storage.NewShortID(),
		AgentVersionID: uuid.NewString(),
		Key:            "cap-check",
		Concurrency:    MaxExperimentConcurrency,
	}
	if err := validateExperiment(in); err != nil {
		t.Fatalf("expected Concurrency=%d to pass, got %v", MaxExperimentConcurrency, err)
	}
	in.Concurrency = MaxExperimentConcurrency + 1
	if err := validateExperiment(in); err == nil {
		t.Fatalf("expected Concurrency=%d to be rejected", in.Concurrency)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
