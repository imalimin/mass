package evaluation

import (
	"context"
	"encoding/json"
	"time"

	"github.com/imalimin/mass/internal/resource/sessionlog"
)

func number(n int64) *int64 { return &n }

type recordKey struct {
	runID string
	seq   int64
}

type metricsAccumulator struct {
	ids        []string
	episodeIDs []string
	selected   map[string]bool
	input      int64
	cached     int64
	output     int64
	reasoning  int64
	steps      map[string]map[int]bool
	seen       map[recordKey]bool
	accepted   map[string]time.Time
	finished   map[string]time.Time
}

func newMetricsAccumulator(ids []string) *metricsAccumulator {
	selected := make(map[string]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	return &metricsAccumulator{
		ids:      ids,
		selected: selected,
		steps:    map[string]map[int]bool{},
		seen:     map[recordKey]bool{},
		accepted: map[string]time.Time{},
		finished: map[string]time.Time{},
	}
}

func (a *metricsAccumulator) AllowEpisode(runID string) {
	if runID == "" || a.selected[runID] {
		return
	}
	a.selected[runID] = true
	a.episodeIDs = append(a.episodeIDs, runID)
}

func (a *metricsAccumulator) Add(raw json.RawMessage) error {
	type record struct {
		sessionlog.Header
		Step       int       `json:"step"`
		AcceptedAt time.Time `json:"accepted_at"`
		FinishedAt time.Time `json:"finished_at"`
		Model      struct {
			Usage *struct {
				Input     int64 `json:"input_tokens"`
				Cached    int64 `json:"input_cached_tokens"`
				Output    int64 `json:"output_tokens"`
				Reasoning int64 `json:"reasoning_tokens"`
			} `json:"usage"`
		} `json:"model"`
	}
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return err
	}
	key := recordKey{runID: r.RunID, seq: r.Seq}
	if !a.selected[r.RunID] || a.seen[key] {
		return nil
	}
	a.seen[key] = true
	switch r.Type {
	case sessionlog.RunAccepted:
		a.accepted[r.RunID] = r.AcceptedAt
	case sessionlog.RunFinished:
		a.finished[r.RunID] = r.FinishedAt
	case sessionlog.ModelStep:
		if a.steps[r.RunID] == nil {
			a.steps[r.RunID] = map[int]bool{}
		}
		a.steps[r.RunID][r.Step] = true
		if u := r.Model.Usage; u != nil {
			a.input += u.Input
			a.cached += u.Cached
			a.output += u.Output
			a.reasoning += u.Reasoning
		}
	}
	return nil
}

func (a *metricsAccumulator) Result() Metrics {
	var count int64
	for _, set := range a.steps {
		count += int64(len(set))
	}
	m := Metrics{
		InputTokens:       number(a.input),
		InputCachedTokens: number(a.cached),
		OutputTokens:      number(a.output),
		ReasoningTokens:   number(a.reasoning),
		StepCount:         number(count),
	}
	if len(a.ids) > 0 {
		first, last := a.accepted[a.ids[0]], a.finished[a.ids[len(a.ids)-1]]
		for _, epID := range a.episodeIDs {
			if epFin := a.finished[epID]; !epFin.IsZero() && (last.IsZero() || epFin.After(last)) {
				last = epFin
			}
		}
		if !first.IsZero() && !last.IsZero() && !last.Before(first) {
			m.DurationMS = number(last.Sub(first).Milliseconds())
		}
	}
	return m
}

func Aggregate(records []json.RawMessage, ids []string) (Metrics, error) {
	acc := newMetricsAccumulator(ids)
	for _, raw := range records {
		if err := acc.Add(raw); err != nil {
			return Metrics{}, err
		}
	}
	return acc.Result(), nil
}

func (s *Service) collectSessionMetrics(ctx context.Context, space, session string, ids []string, acc *metricsAccumulator) error {
	if s.Calls.StreamDiagnostics != nil {
		return s.Calls.StreamDiagnostics(ctx, space, session, ids, acc.Add)
	}
	if s.Calls.Diagnostics != nil {
		records, err := s.Calls.Diagnostics(ctx, space, session, ids)
		if err != nil {
			return err
		}
		for _, raw := range records {
			if err := acc.Add(raw); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func (s *Service) metrics(t *task, ids []string, session string) Metrics {
	ctx, stop := context.WithTimeout(t.ctx, s.callTimeout)
	defer stop()
	if s.Calls.StreamDiagnostics == nil && s.Calls.Diagnostics == nil {
		return Metrics{}
	}
	acc := newMetricsAccumulator(ids)
	if err := s.collectSessionMetrics(ctx, t.experiment.SpaceID, session, ids, acc); err != nil {
		if s.Logger != nil && t.ctx.Err() == nil {
			s.Logger.Warn("evaluation metrics unavailable", "experiment_id", t.experiment.ID, "session_id", session, "error", err)
		}
		return Metrics{}
	}
	if s.Calls.Episodes != nil {
		episodes, err := s.Calls.Episodes(ctx, t.experiment.ActorID, t.experiment.SpaceID, session)
		if err != nil {
			if s.Logger != nil && t.ctx.Err() == nil {
				s.Logger.Warn("evaluation episode list unavailable for metrics", "experiment_id", t.experiment.ID, "session_id", session, "error", err)
			}
		} else {
			for _, ep := range episodes {
				if ep.SessionID == "" || ep.RunID == "" {
					continue
				}
				acc.AllowEpisode(ep.RunID)
				if err := s.collectSessionMetrics(ctx, t.experiment.SpaceID, ep.SessionID, []string{ep.RunID}, acc); err != nil {
					if s.Logger != nil && t.ctx.Err() == nil {
						s.Logger.Warn("evaluation episode metrics unavailable", "experiment_id", t.experiment.ID, "episode_session_id", ep.SessionID, "episode_run_id", ep.RunID, "error", err)
					}
				}
			}
		}
	}
	return acc.Result()
}
