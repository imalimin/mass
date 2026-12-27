package evaluation

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func TestEvaluationEpisodeDrainBarrierAndMetricAggregation(t *testing.T) {
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	agentID := storage.NewShortID()
	versionID := uuid.NewString()
	parentSessionID := storage.NewShortID()
	turn1RunID := storage.NewShortID()
	turn2RunID := storage.NewShortID()
	epSessionID := storage.NewShortID()
	epRunID := storage.NewShortID()

	repo := &memoryRepository{
		dataset: Dataset{
			ID:      storage.NewShortID(),
			Version: 1,
			Name:    "companion-drain",
			Cases: []Case{{
				Turns: []Turn{
					{Content: []Part{{Type: "text", Text: "run background analysis"}}},
					{Content: []Part{{Type: "text", Text: "what was the secret code?"}}},
				},
			}},
		},
		experiments: map[string]Experiment{},
	}

	t0 := time.Now().UTC().Truncate(time.Second)
	var mu sync.Mutex
	var events []string
	epPollCount := 0
	deliveryPollCount := 0
	epStatus := "running"
	deliverySettled := false

	svc := &Service{
		Repo:         repo,
		pollInterval: 5 * time.Millisecond,
		callTimeout:  2 * time.Second,
		queueTimeout: 2 * time.Second,
		grace:        2 * time.Second,
		Calls: Calls{
			CheckAgent: func(context.Context, string, string, string, string) error { return nil },
			Create: func(_ context.Context, _, _ string, in sessionapp.CreateInput) (run.Session, error) {
				if !in.Hide {
					t.Errorf("expected eval session Hide=true")
				}
				return run.Session{ID: parentSessionID, SpaceID: spaceID, Hide: true, Kind: run.SessionKindStandard}, nil
			},
			Submit: func(_ context.Context, _, _, _ string, in sessionapp.SubmitInput) (run.View, error) {
				mu.Lock()
				defer mu.Unlock()
				if in.Text == "run background analysis" {
					events = append(events, "turn1_submit")
					return run.View{
						Snapshot: run.Snapshot{ID: turn1RunID, SessionID: parentSessionID, SpaceID: spaceID, CreatedAt: t0, Definition: run.Definition{TimeoutSeconds: 30}},
						Status:   "succeeded",
					}, nil
				}
				if !deliverySettled {
					t.Errorf("turn 2 submitted before background episode delivery settled")
				}
				events = append(events, "turn2_submit")
				return run.View{
					Snapshot: run.Snapshot{ID: turn2RunID, SessionID: parentSessionID, SpaceID: spaceID, CreatedAt: t0.Add(3 * time.Second), Definition: run.Definition{TimeoutSeconds: 30}},
					Status:   "succeeded",
				}, nil
			},
			Run: func(_ context.Context, _, _, id string) (run.View, error) {
				return run.View{Snapshot: run.Snapshot{ID: id}, Status: "succeeded"}, nil
			},
			Episodes: func(_ context.Context, _, _, _ string) ([]run.EpisodeView, error) {
				mu.Lock()
				defer mu.Unlock()
				epPollCount++
				if epPollCount >= 2 && epStatus == "running" {
					epStatus = "succeeded"
					events = append(events, "episode_succeeded")
				}
				started := t0.Add(100 * time.Millisecond)
				return []run.EpisodeView{{
					SessionID:       epSessionID,
					ParentSessionID: parentSessionID,
					RunID:           epRunID,
					Title:           "Background analysis",
					Status:          epStatus,
					CreatedAt:       t0,
					StartedAt:       &started,
					UpdatedAt:       t0.Add(2 * time.Second),
				}}, nil
			},
			EpisodesDelivered: func(_ context.Context, _, _ string, ids []string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				if len(ids) != 1 || ids[0] != epRunID {
					t.Errorf("unexpected episode delivery check ids: %v", ids)
				}
				deliveryPollCount++
				if deliveryPollCount >= 2 {
					deliverySettled = true
					events = append(events, "episode_delivered")
					return true, nil
				}
				return false, nil
			},
			StreamDiagnostics: func(_ context.Context, _, session string, _ []string, fn func(json.RawMessage) error) error {
				var recs []json.RawMessage
				switch session {
				case parentSessionID:
					recs = []json.RawMessage{
						mustJSON(t, sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, RunID: turn1RunID}, AcceptedAt: t0}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, RunID: turn1RunID}, Step: 1, Model: trace.Model{Usage: &trace.Usage{InputTokens: 100, InputCachedTokens: 20, OutputTokens: 30, ReasoningTokens: 5}}}),
						mustJSON(t, sessionlog.Finished{Header: sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, RunID: turn1RunID}, Status: "succeeded", FinishedAt: t0.Add(1 * time.Second)}),
						mustJSON(t, sessionlog.Accepted{Header: sessionlog.Header{Seq: 6, Type: sessionlog.RunAccepted, RunID: turn2RunID}, AcceptedAt: t0.Add(3 * time.Second)}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 7, Type: sessionlog.ModelStep, RunID: turn2RunID}, Step: 1, Model: trace.Model{Usage: &trace.Usage{InputTokens: 150, InputCachedTokens: 90, OutputTokens: 40, ReasoningTokens: 10}}}),
						mustJSON(t, sessionlog.Finished{Header: sessionlog.Header{Seq: 8, Type: sessionlog.RunFinished, RunID: turn2RunID}, Status: "succeeded", FinishedAt: t0.Add(4 * time.Second)}),
					}
				case epSessionID:
					// Intentionally reuse Seq=2,3,4 to verify cross-session deduplication uses (runID, seq).
					recs = []json.RawMessage{
						mustJSON(t, sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, RunID: epRunID}, AcceptedAt: t0.Add(100 * time.Millisecond)}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, RunID: epRunID}, Step: 1, Model: trace.Model{Usage: &trace.Usage{InputTokens: 500, InputCachedTokens: 100, OutputTokens: 200, ReasoningTokens: 50}}}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 4, Type: sessionlog.ModelStep, RunID: epRunID}, Step: 2, Model: trace.Model{Usage: &trace.Usage{InputTokens: 300, InputCachedTokens: 80, OutputTokens: 60, ReasoningTokens: 15}}}),
						mustJSON(t, sessionlog.Finished{Header: sessionlog.Header{Seq: 5, Type: sessionlog.RunFinished, RunID: epRunID}, Status: "succeeded", FinishedAt: t0.Add(2500 * time.Millisecond)}),
					}
				}
				for _, r := range recs {
					if err := fn(r); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}

	svc.Start(context.Background())
	defer func() { _ = svc.Close(context.Background()) }()

	exp, err := svc.CreateExperiment(context.Background(), actorID, spaceID, ExperimentInput{
		DatasetID:      repo.dataset.ID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		Concurrency:    1,
		Key:            "ep-drain-test",
	})
	if err != nil {
		t.Fatalf("CreateExperiment: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var final Experiment
	for time.Now().Before(deadline) {
		final, err = svc.Experiment(context.Background(), actorID, spaceID, exp.ID)
		if err != nil {
			t.Fatalf("Experiment: %v", err)
		}
		if final.Status == "completed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if final.Status != "completed" || final.Succeeded != 1 || final.Failed != 0 {
		t.Fatalf("unexpected experiment result: %+v", final)
	}

	wantOrder := []string{"turn1_submit", "episode_succeeded", "episode_delivered", "turn2_submit"}
	mu.Lock()
	gotEvents := append([]string{}, events...)
	mu.Unlock()
	if len(gotEvents) != len(wantOrder) {
		t.Fatalf("unexpected event order: got=%v want=%v", gotEvents, wantOrder)
	}
	for i := range wantOrder {
		if gotEvents[i] != wantOrder[i] {
			t.Fatalf("event[%d]=%s want %s (all=%v)", i, gotEvents[i], wantOrder[i], gotEvents)
		}
	}

	m := final.Result["1"].Metrics
	if m.InputTokens == nil || *m.InputTokens != 1050 ||
		m.InputCachedTokens == nil || *m.InputCachedTokens != 290 ||
		m.OutputTokens == nil || *m.OutputTokens != 330 ||
		m.ReasoningTokens == nil || *m.ReasoningTokens != 80 ||
		m.StepCount == nil || *m.StepCount != 4 ||
		m.DurationMS == nil || *m.DurationMS != 4000 {
		t.Fatalf("unexpected aggregated metrics: %+v", m)
	}
}

func TestEvaluationSingleTurnDurationExtendsToEpisodeFinish(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	parentSession := storage.NewShortID()
	epSession := storage.NewShortID()
	fgRun := storage.NewShortID()
	epRun := storage.NewShortID()

	svc := &Service{
		callTimeout: 2 * time.Second,
		Calls: Calls{
			Episodes: func(_ context.Context, _, _, _ string) ([]run.EpisodeView, error) {
				return []run.EpisodeView{{SessionID: epSession, RunID: epRun, Status: "succeeded"}}, nil
			},
			StreamDiagnostics: func(_ context.Context, _, session string, _ []string, fn func(json.RawMessage) error) error {
				var recs []json.RawMessage
				if session == parentSession {
					recs = []json.RawMessage{
						mustJSON(t, sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, RunID: fgRun}, AcceptedAt: t0}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, RunID: fgRun}, Step: 1, Model: trace.Model{Usage: &trace.Usage{InputTokens: 10, OutputTokens: 5}}}),
						mustJSON(t, sessionlog.Finished{Header: sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, RunID: fgRun}, Status: "succeeded", FinishedAt: t0.Add(1 * time.Second)}),
					}
				} else if session == epSession {
					recs = []json.RawMessage{
						mustJSON(t, sessionlog.Accepted{Header: sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, RunID: epRun}, AcceptedAt: t0.Add(200 * time.Millisecond)}),
						mustJSON(t, sessionlog.Step{Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, RunID: epRun}, Step: 1, Model: trace.Model{Usage: &trace.Usage{InputTokens: 40, OutputTokens: 15}}}),
						mustJSON(t, sessionlog.Finished{Header: sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, RunID: epRun}, Status: "succeeded", FinishedAt: t0.Add(7 * time.Second)}),
					}
				}
				for _, r := range recs {
					if err := fn(r); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}

	got := svc.metrics(&task{ctx: context.Background(), experiment: Experiment{SpaceID: storage.NewShortID()}}, []string{fgRun}, parentSession)
	if got.InputTokens == nil || *got.InputTokens != 50 || got.OutputTokens == nil || *got.OutputTokens != 20 || got.StepCount == nil || *got.StepCount != 2 || got.DurationMS == nil || *got.DurationMS != 7000 {
		t.Fatalf("expected end-to-end duration 7000ms and summed metrics, got %+v", got)
	}
}
