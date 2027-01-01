package resource

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
)

type CleanupStore interface {
	journal.Repository
	ContentRepository
	SnapshotRepository
	State(context.Context) (run.View, *run.CleanupPlan, error)
	SavePlan(context.Context, run.CleanupPlan) error
}
type Finisher struct {
	DiagnosticLog *diagnostic.Store
	Scope         func(run.Snapshot) CleanupStore
	Content       *ContentStore
	Workspaces    Workspaces
	RunWorkspaces *RunWorkspaces
	Timeout       time.Duration
}

func stableID(runID, label string) string {
	if id, err := uuid.Parse(runID); err == nil {
		return uuid.NewSHA1(id, []byte(label)).String()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(runID+":"+label)).String()
}
func SaveForRun(s run.Snapshot, at time.Time, finish *journal.Proposed) SaveRequest {
	return SaveRequest{SpaceID: s.SpaceID, SessionID: s.SessionID, RunID: s.ID, SnapshotID: stableID(s.ID, "snapshot"), ArchiveID: stableID(s.ID, "archive"), ManifestID: stableID(s.ID, "manifest"), EventID: stableID(s.ID, "snapshot.event"), AppendKey: stableID(s.ID, "finish.batch"), OccurredAt: at, Finish: finish}
}
func SaveForWait(s run.Snapshot, callID string, at time.Time, waiting *journal.Proposed) SaveRequest {
	return SaveRequest{
		SpaceID: s.SpaceID, SessionID: s.SessionID, RunID: s.ID,
		SnapshotID: stableID(s.ID, "snapshot:wait:"+callID),
		ArchiveID:  stableID(s.ID, "archive:wait:"+callID),
		ManifestID: stableID(s.ID, "manifest:wait:"+callID),
		EventID:    stableID(s.ID, "snapshot.event:wait:"+callID),
		AppendKey:  stableID(s.ID, "wait.batch:"+callID),
		OccurredAt: at, Finish: waiting,
	}
}
func (f *Finisher) Finish(ctx context.Context, s run.Snapshot, plan run.CleanupPlan) error {
	repo := f.Scope(s)
	j := &journal.Journal{Repo: repo}
	current, oldPlan, err := repo.State(ctx)
	if err != nil {
		return err
	}
	if run.Terminal(current.Status) || (current.Status == "waiting_input" && plan.Outcome.Status == "waiting_input") {
		return nil
	}
	if oldPlan != nil {
		plan = *oldPlan
	}
	plan.WorkspaceDirty = plan.WorkspaceDirty || current.WorkspaceDirty || s.WorkspaceCleanup
	if plan.At.IsZero() {
		plan.At = time.Now().UTC().Truncate(time.Microsecond)
	}
	if current.CancelRequested {
		plan.Outcome = run.Outcome{Status: "cancelled", Error: "run_cancelled"}
	}
	if plan.Outcome.Status == "waiting_input" && plan.Outcome.PendingInteraction != nil {
		interaction := *plan.Outcome.PendingInteraction
		if interaction.PausedAt.IsZero() {
			interaction.PausedAt = plan.At
		}
		timeoutSec := s.InteractionTimeoutSeconds
		if timeoutSec <= 0 {
			timeoutSec = run.DefaultInteractionTimeoutSeconds
		}
		if interaction.ExpiresAt.IsZero() {
			interaction.ExpiresAt = interaction.PausedAt.Add(time.Duration(timeoutSec) * time.Second)
		}
		plan.Outcome.PendingInteraction = &interaction
	}
	logCtx := diagnostic.WithRun(ctx, f.DiagnosticLog, s)
	if plan.Outcome.Error != "" {
		diagnostic.Record(logCtx, "info", "run.finalizing", "status=%s workspace_ready=%t workspace_dirty=%t error=%s", plan.Outcome.Status, plan.WorkspaceReady, plan.WorkspaceDirty, plan.Outcome.Error)
	} else {
		diagnostic.Record(logCtx, "info", "run.finalizing", "status=%s workspace_ready=%t workspace_dirty=%t", plan.Outcome.Status, plan.WorkspaceReady, plan.WorkspaceDirty)
	}
	if err = repo.SavePlan(ctx, plan); err != nil {
		return err
	}
	// Close pending model attempts for the durable run usage view.
	history, err := RunHistory(ctx, j, s.ActorID, s.SpaceID, s.SessionID, s.ID, "model.attempt.started", "model.response.completed", "model.attempt.failed")
	if err != nil {
		return err
	}
	closed := map[string]bool{}
	for _, e := range history {
		if e.RunID != s.ID {
			continue
		}
		switch e.Type {
		case "model.response.completed":
			var d journal.ResponseData
			journal.Decode(e.Data, &d)
			closed[d.AttemptID] = true
		case "model.attempt.failed":
			var d journal.AttemptFailedData
			journal.Decode(e.Data, &d)
			closed[d.AttemptID] = true

		}
	}
	for _, e := range history {
		if e.RunID != s.ID {
			continue
		}
		var pending *journal.Proposed
		switch e.Type {
		case "model.attempt.started":
			var d journal.AttemptData
			journal.Decode(e.Data, &d)
			if !closed[d.ID] {
				v := journal.New(s.ActorID, "model.attempt.failed", s.ID, journal.AttemptFailedData{AttemptID: d.ID, MessageID: d.MessageID, Error: "interrupted"})
				v.OperationID = d.ID
				pending = &v
			}

		}
		if pending != nil {
			pending.EventID = stableID(s.ID, "reconcile:"+pending.OperationID)
			pending.OccurredAt = plan.At
			pending.Actor.Kind = "system"
			if _, err = AppendRun(ctx, j, s, *pending); err != nil {
				return err
			}
		}
	}
	content := *f.Content
	content.Repo = repo
	if inline, ok := repo.(InlineContent); ok {
		content.Inline = inline
	}
	snapshots := &SnapshotStore{Repo: repo, Content: &content, Journal: j, Workspaces: f.Workspaces, Timeout: f.Timeout, ActorKind: "system", DiagnosticLog: f.DiagnosticLog}
	if plan.Outcome.Status == "waiting_input" && plan.Outcome.PendingInteraction != nil {
		waiting := journal.New(s.ActorID, "run.waiting", s.ID, journal.WaitingData{
			Interaction:    *plan.Outcome.PendingInteraction,
			StepsCompleted: plan.Outcome.StepsCompleted,
		})
		waiting.EventID = stableID(s.ID, "waiting:"+plan.Outcome.PendingInteraction.CallID)
		waiting.OccurredAt = plan.At
		waiting.Actor.Kind = "system"
		waitReq := SaveForWait(s, plan.Outcome.PendingInteraction.CallID, plan.At, &waiting)
		waitReq.MissingLocalFiles = plan.MissingLocalFiles
		if plan.WorkspaceReady {
			saved, saveErr := snapshots.Save(ctx, s.ActorID, waitReq)
			err = saveErr
			if err == nil {
				f.RunWorkspaces.MarkSnapshot(s.SpaceID, s.SessionID, saved.ID)
				return nil
			}
			if errors.Is(err, run.ErrCancelled) {
				plan.Outcome = run.Outcome{Status: "cancelled", Error: "run_cancelled"}
				repo.SavePlan(ctx, plan)
			} else if errors.Is(err, run.ErrPermission) {
				plan.Outcome = run.Outcome{Status: "failed", Error: "permission_revoked"}
				repo.SavePlan(ctx, plan)
			} else {
				plan.Outcome = run.Outcome{Status: "failed", Error: "workspace_snapshot_failed"}
			}
		} else {
			plan.Outcome = run.Outcome{Status: "failed", Error: "workspace_snapshot_failed"}
		}
		// Fall through to terminal finish if pause snapshot could not be committed.
	}
	finish := journal.New(s.ActorID, "run.finished", s.ID, journal.FinishData{
		Status: plan.Outcome.Status, Error: plan.Outcome.Error, FinalResponseEventID: plan.Outcome.FinalResponseEventID,
		FailureDetail: plan.Outcome.FailureDetail,
	})
	finish.EventID = stableID(s.ID, "finished")
	finish.OccurredAt = plan.At
	finish.Actor.Kind = "system"
	request := SaveForRun(s, plan.At, &finish)
	request.MissingLocalFiles = plan.MissingLocalFiles

	preDecision := run.ResolveWorkspaceFinish(run.WorkspaceFinishInput{
		Status:           plan.Outcome.Status,
		Error:            plan.Outcome.Error,
		CancelRequested:  current.CancelRequested,
		WorkspaceReady:   plan.WorkspaceReady,
		WorkspaceDirty:   plan.WorkspaceDirty,
		WorkspaceCleanup: s.WorkspaceCleanup,
	})
	snapshotAttempted := false
	if preDecision.SaveSnapshot {
		snapshotAttempted = true
		saved, saveErr := snapshots.Save(ctx, s.ActorID, request)
		err = saveErr
		if errors.Is(err, run.ErrCancelled) {
			plan.Outcome = run.Outcome{Status: "cancelled", Error: "run_cancelled"}
			repo.SavePlan(ctx, plan)
			finish.Data, _ = json.Marshal(journal.FinishData{Status: "cancelled", Error: "run_cancelled"})
			request.Finish = &finish
			saved, err = snapshots.Save(ctx, s.ActorID, request)
		}
		if errors.Is(err, run.ErrPermission) {
			plan.Outcome = run.Outcome{Status: "failed", Error: "permission_revoked"}
			repo.SavePlan(ctx, plan)
			finish.Data, _ = json.Marshal(journal.FinishData{Status: "failed", Error: "permission_revoked"})
			request.Finish = &finish
			saved, err = snapshots.Save(ctx, s.ActorID, request)
		}
		if err == nil {
			f.RunWorkspaces.MarkSnapshot(s.SpaceID, s.SessionID, saved.ID)
			return nil
		}
	}
	current, _, stateErr := repo.State(ctx)
	if stateErr != nil {
		return errors.Join(err, stateErr)
	}
	if run.Terminal(current.Status) {
		return nil
	}
	decision := run.ResolveWorkspaceFinish(run.WorkspaceFinishInput{
		Status:            plan.Outcome.Status,
		Error:             plan.Outcome.Error,
		CancelRequested:   current.CancelRequested,
		WorkspaceReady:    plan.WorkspaceReady,
		WorkspaceDirty:    plan.WorkspaceDirty || current.WorkspaceDirty,
		WorkspaceCleanup:  s.WorkspaceCleanup,
		SnapshotAttempted: snapshotAttempted,
		SnapshotSucceeded: false,
	})
	var detail *run.FailureDetail
	if decision.PreserveDetail {
		detail = plan.Outcome.FailureDetail
	}
	finish.Data, _ = json.Marshal(journal.FinishData{
		Status:        decision.FinalStatus,
		Error:         decision.FinalError,
		SnapshotError: decision.SnapshotError,
		FailureDetail: detail,
	})
	if !decision.EmitSnapshotFailure {
		_, saveErr := AppendRun(ctx, j, s, finish)
		return saveErr
	}
	failure := journal.New(s.ActorID, "workspace.snapshot.failed", s.ID, journal.FailureData{Reason: decision.SnapshotError})
	failure.EventID = stableID(s.ID, "snapshot.failed")
	failure.OccurredAt = plan.At
	failure.Actor.Kind = "system"
	_, saveErr := AppendRun(ctx, j, s, failure, finish)
	return saveErr
}
func (f *Finisher) Retry(ctx context.Context, actor string, s run.Snapshot, plan run.CleanupPlan, snapshots *SnapshotStore) (storage.Snapshot, error) {
	request := SaveForRun(s, plan.At, nil)
	request.AppendKey = stableID(s.ID, "snapshot.retry")
	request.MissingLocalFiles = plan.MissingLocalFiles
	saved, err := snapshots.Save(ctx, actor, request)
	if err == nil {
		f.RunWorkspaces.MarkSnapshot(s.SpaceID, s.SessionID, saved.ID)
	}
	return saved, err
}
