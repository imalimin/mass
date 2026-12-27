package evaluation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func businessError(err error) bool {
	for _, e := range []error{identity.ErrForbidden, identity.ErrNotFound, identity.ErrInvalid, identity.ErrCapability, identity.ErrConflict, ErrImageFetch, catalog.ErrConfig, catalog.ErrDraft, catalog.ErrVersion, storage.ErrInvalid, storage.ErrActive, storage.ErrConflict, storage.ErrWorkspace, run.ErrState, run.ErrCancelled} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

func turnParts(turn Turn) (text string, imageURLs []string) {
	texts := make([]string, 0, len(turn.Content))
	for _, part := range turn.Content {
		switch part.Type {
		case "text":
			if strings.TrimSpace(part.Text) != "" {
				texts = append(texts, part.Text)
			}
		case "image_url":
			if part.ImageURL != nil {
				imageURLs = append(imageURLs, part.ImageURL.URL)
			}
		}
	}
	return strings.Join(texts, "\n"), imageURLs
}
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func call[T any](s *Service, parent context.Context, fn func(context.Context) (T, error)) (v T, err error) {
	for attempt := 0; attempt < 3; attempt++ {
		if err = context.Cause(parent); err != nil {
			return
		}
		ctx, stop := context.WithTimeout(parent, s.callTimeout)
		v, err = fn(ctx)
		stop()
		if err == nil {
			return
		}
		if cause := context.Cause(parent); cause != nil {
			return v, cause
		}
		if businessError(err) || errors.Is(err, run.ErrUnavailable) || errors.Is(err, run.ErrPermission) {
			return
		}
		if attempt < 2 {
			if sleep(parent, s.pollInterval) != nil {
				return v, context.Cause(parent)
			}
		}
	}
	return
}
func (s *Service) record(t *task, key string, p Progress) {
	s.mu.Lock()
	t.progress[key] = p
	s.mu.Unlock()
}
func (s *Service) failed(t *task, key string, p Progress, stage string, err error) {
	p.Status, p.FailureStage, p.FailureCode = "failed", stage, err.Error()
	s.mu.Lock()
	switch {
	case t.ctx.Err() != nil:
		s.mu.Unlock()
		return
	case errors.Is(err, identity.ErrForbidden) || errors.Is(err, run.ErrPermission):
		p.FailureCode = run.ErrPermission.Error()
		if t.writeCtx.Err() == nil {
			t.stopWrites(run.ErrPermission)
			for i := range t.dataset.Cases {
				k := fmt.Sprint(i + 1)
				if _, ok := t.progress[k]; !ok {
					t.progress[k] = Progress{Status: "failed", RunIDs: []string{}, FailureStage: "create_session", FailureCode: p.FailureCode}
				}
			}
		}
	case !businessError(err):
		t.interrupted = true
		t.cancel()
		s.mu.Unlock()
		if s.Logger != nil {
			s.Logger.Warn("evaluation interrupted", "experiment_id", t.experiment.ID, "error", err)
		}
		return
	}
	t.progress[key] = p
	s.mu.Unlock()
	if p.SessionID != "" {
		p.Metrics = s.metrics(t, p.RunIDs, p.SessionID)
		s.record(t, key, p)
	}
}
func (s *Service) runCase(t *task, index int) {
	defer s.wg.Done()
	defer func() { s.mu.Lock(); t.active--; s.mu.Unlock(); s.notify() }()
	e := t.experiment
	key := fmt.Sprint(index + 1)
	p := Progress{Status: "active", RunIDs: []string{}}
	session, err := call(s, t.writeCtx, func(ctx context.Context) (run.Session, error) {
		nonInteractive := false
		return s.Calls.Create(ctx, e.ActorID, e.SpaceID, sessionapp.CreateInput{Key: fmt.Sprintf("eval.%s.%d.session", e.ID, index+1), AgentID: e.AgentID, VersionID: e.AgentVersionID, Hide: true, Interactive: &nonInteractive})
	})
	if err != nil {
		s.failed(t, key, p, "create_session", err)
		return
	}
	p.SessionID = session.ID
	s.record(t, key, p)
	deliveredEpisodes := map[string]bool{}
	for turnIndex, turn := range t.dataset.Cases[index].Turns {
		text, imageURLs := turnParts(turn)
		var attachmentIDs []string
		if len(imageURLs) > 0 {
			if s.Calls.UploadAttachment == nil {
				s.failed(t, key, p, "submit_run", identity.ErrCapability)
				return
			}
			attachmentIDs = make([]string, 0, len(imageURLs))
			for _, rawURL := range imageURLs {
				att, attachErr := call(s, t.writeCtx, func(ctx context.Context) (run.Attachment, error) {
					name, mediaType, data, loadErr := s.loadTurnImage(ctx, e.SpaceID, rawURL)
					if loadErr != nil {
						return run.Attachment{}, loadErr
					}
					return s.Calls.UploadAttachment(ctx, e.ActorID, e.SpaceID, p.SessionID, name, mediaType, bytes.NewReader(data))
				})
				if attachErr != nil {
					s.failed(t, key, p, "submit_run", attachErr)
					return
				}
				attachmentIDs = append(attachmentIDs, att.ID)
			}
		}
		v, err := call(s, t.writeCtx, func(ctx context.Context) (run.View, error) {
			return s.Calls.Submit(ctx, e.ActorID, e.SpaceID, p.SessionID, sessionapp.SubmitInput{
				Key:         fmt.Sprintf("eval.%s.%d.%d", e.ID, index+1, turnIndex+1),
				Text:        text,
				Attachments: attachmentIDs,
			})
		})
		if err != nil {
			s.failed(t, key, p, "submit_run", err)
			return
		}
		p.RunIDs = append(p.RunIDs, v.ID)
		s.record(t, key, p)
		for !run.Terminal(v.Status) {
			now := time.Now()
			expired := now.Sub(v.CreatedAt) > s.queueTimeout
			if v.StartedAt != nil {
				expired = now.Sub(*v.StartedAt) > time.Duration(v.Definition.TimeoutSeconds)*time.Second+s.SnapshotTimeout+s.grace
			}
			if expired {
				s.failed(t, key, p, "run", errors.New("evaluation run wait deadline exceeded"))
				return
			}
			if err = sleep(t.ctx, s.pollInterval); err != nil {
				return
			}
			v, err = call(s, t.ctx, func(ctx context.Context) (run.View, error) {
				return s.Calls.Run(ctx, e.SpaceID, p.SessionID, p.RunIDs[len(p.RunIDs)-1])
			})
			if err != nil {
				s.failed(t, key, p, "run", err)
				return
			}
		}
		if v.Status != "succeeded" {
			p.Status, p.FailureStage, p.FailureCode = "failed", "run", v.Error
			p.Metrics = s.metrics(t, p.RunIDs, p.SessionID)
			s.record(t, key, p)
			return
		}
		if err = s.drainEpisodes(t, p.SessionID, v, deliveredEpisodes); err != nil {
			s.failed(t, key, p, "episode_drain", err)
			return
		}
	}
	p.Status = "succeeded"
	p.Metrics = s.metrics(t, p.RunIDs, p.SessionID)
	s.record(t, key, p)
}

// drainEpisodes waits for any background_episode runs spawned by an evaluation
// case session to reach terminal state and settle their proactive_delivery
// records into the parent session before the next turn or final metric rollup.
// It is invoked exclusively inside evaluation runCase and never affects live
// user conversations.
func (s *Service) drainEpisodes(t *task, sessionID string, fgRun run.View, delivered map[string]bool) error {
	if s.Calls.Episodes == nil {
		return nil
	}
	e := t.experiment
	epTimeout := time.Duration(fgRun.Definition.TimeoutSeconds) * time.Second
	if epTimeout <= 0 {
		epTimeout = 10 * time.Minute
	}
	for {
		episodes, err := call(s, t.ctx, func(ctx context.Context) ([]run.EpisodeView, error) {
			return s.Calls.Episodes(ctx, e.ActorID, e.SpaceID, sessionID)
		})
		if err != nil {
			return err
		}
		if len(episodes) == 0 {
			return nil
		}
		active := false
		now := time.Now()
		for _, ep := range episodes {
			if run.Terminal(ep.Status) {
				continue
			}
			active = true
			expired := now.Sub(ep.CreatedAt) > s.queueTimeout
			if ep.StartedAt != nil {
				expired = now.Sub(*ep.StartedAt) > epTimeout+s.SnapshotTimeout+s.grace
			}
			if expired {
				return errors.New("evaluation background episode wait deadline exceeded")
			}
		}
		if active {
			if err := sleep(t.ctx, s.pollInterval); err != nil {
				return err
			}
			continue
		}

		var needDelivery []string
		for _, ep := range episodes {
			if ep.Status == "cancelled" || ep.RunID == "" || delivered[ep.RunID] {
				continue
			}
			needDelivery = append(needDelivery, ep.RunID)
		}
		if len(needDelivery) == 0 || s.Calls.EpisodesDelivered == nil {
			for _, id := range needDelivery {
				delivered[id] = true
			}
			return nil
		}

		settleTimeout := 15 * time.Second
		if s.grace > 0 && s.grace < settleTimeout {
			settleTimeout = s.grace
		}
		settleStart := time.Now()
		for {
			ok, err := call(s, t.ctx, func(ctx context.Context) (bool, error) {
				return s.Calls.EpisodesDelivered(ctx, e.SpaceID, sessionID, needDelivery)
			})
			if err != nil {
				return err
			}
			if ok {
				for _, id := range needDelivery {
					delivered[id] = true
				}
				return nil
			}
			if time.Since(settleStart) >= settleTimeout {
				if s.Logger != nil && t.ctx.Err() == nil {
					s.Logger.Warn("evaluation episode delivery settle timed out", "experiment_id", e.ID, "session_id", sessionID, "episode_run_ids", needDelivery)
				}
				for _, id := range needDelivery {
					delivered[id] = true
				}
				return nil
			}
			if err := sleep(t.ctx, s.pollInterval); err != nil {
				return err
			}
		}
	}
}
