package run

import "testing"

func TestResolveWorkspaceFinish(t *testing.T) {
	t.Run("startup_failure_clean_workspace_does_not_lock", func(t *testing.T) {
		d := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:         "failed",
			Error:          "execution_failed",
			WorkspaceReady: false,
			WorkspaceDirty: false,
		})
		if d.SaveSnapshot || d.EmitSnapshotFailure || d.SnapshotError != "" {
			t.Fatalf("clean startup failure must not save or emit snapshot error: %+v", d)
		}
		if d.FinalStatus != "failed" || d.FinalError != "execution_failed" || !d.PreserveDetail {
			t.Fatalf("unexpected final status/error: %+v", d)
		}
	})

	t.Run("startup_failure_with_cancel_requested_clears_detail_without_locking", func(t *testing.T) {
		d := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:          "failed",
			Error:           "execution_failed",
			CancelRequested: true,
			WorkspaceReady:  false,
			WorkspaceDirty:  false,
		})
		if d.EmitSnapshotFailure || d.SnapshotError != "" {
			t.Fatalf("clean cancelled startup must not lock workspace: %+v", d)
		}
		if d.FinalStatus != "cancelled" || d.FinalError != "run_cancelled" || d.PreserveDetail {
			t.Fatalf("unexpected cancelled decision: %+v", d)
		}
	})

	t.Run("dirty_workspace_ready_attempts_save_first", func(t *testing.T) {
		pre := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:         "failed",
			Error:          "execution_failed",
			WorkspaceReady: true,
			WorkspaceDirty: true,
		})
		if !pre.SaveSnapshot {
			t.Fatalf("dirty ready workspace must attempt snapshot save: %+v", pre)
		}

		post := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:            "failed",
			Error:             "execution_failed",
			WorkspaceReady:    true,
			WorkspaceDirty:    true,
			SnapshotAttempted: true,
			SnapshotSucceeded: false,
		})
		if !post.EmitSnapshotFailure || post.SnapshotError != WorkspaceSnapshotFailedError {
			t.Fatalf("failed dirty snapshot save must emit workspace_snapshot_failed: %+v", post)
		}
		if post.FinalStatus != "failed" || post.FinalError != "execution_failed" {
			t.Fatalf("unexpected post-failure outcome: %+v", post)
		}
	})

	t.Run("dirty_crashed_remote_without_local_workspace_locks_session", func(t *testing.T) {
		d := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:         "failed",
			Error:          "interrupted",
			WorkspaceReady: false,
			WorkspaceDirty: true,
		})
		if d.SaveSnapshot || !d.EmitSnapshotFailure || d.SnapshotError != WorkspaceSnapshotFailedError {
			t.Fatalf("dirty remote crash must emit workspace_snapshot_failed without local save: %+v", d)
		}
	})

	t.Run("cleanup_run_without_snapshot_keeps_session_locked", func(t *testing.T) {
		d := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:           "failed",
			Error:            "workspace_unavailable",
			WorkspaceReady:   false,
			WorkspaceDirty:   false,
			WorkspaceCleanup: true,
		})
		if !d.EmitSnapshotFailure || d.SnapshotError != WorkspaceSnapshotFailedError {
			t.Fatalf("failed cleanup run must keep session locked: %+v", d)
		}
	})

	t.Run("succeeded_run_without_snapshot_downgrades_and_locks", func(t *testing.T) {
		d := ResolveWorkspaceFinish(WorkspaceFinishInput{
			Status:            "succeeded",
			WorkspaceReady:    true,
			WorkspaceDirty:    false,
			SnapshotAttempted: true,
			SnapshotSucceeded: false,
		})
		if !d.EmitSnapshotFailure || d.FinalStatus != "failed" || d.FinalError != WorkspaceSnapshotFailedError || d.SnapshotError != WorkspaceSnapshotFailedError {
			t.Fatalf("succeeded run with failed snapshot must downgrade to failed + lock: %+v", d)
		}
	})
}

func TestNextSessionWorkspaceError(t *testing.T) {
	if got := NextSessionWorkspaceError("", "run.finished", "", false, false); got != "" {
		t.Fatalf("clean failure should keep workspace unlocked, got %q", got)
	}
	if got := NextSessionWorkspaceError("", "run.finished", WorkspaceSnapshotFailedError, false, false); got != WorkspaceSnapshotFailedError {
		t.Fatalf("snapshot error should lock workspace, got %q", got)
	}
	if got := NextSessionWorkspaceError(WorkspaceSnapshotFailedError, "run.finished", "", false, true); got != WorkspaceSnapshotFailedError {
		t.Fatalf("unsaved cleanup finish must preserve existing lock, got %q", got)
	}
	if got := NextSessionWorkspaceError(WorkspaceSnapshotFailedError, "run.finished", "", true, true); got != "" {
		t.Fatalf("saved cleanup finish must clear lock, got %q", got)
	}
	if got := NextSessionWorkspaceError(WorkspaceSnapshotFailedError, "workspace.restored", "", false, false); got != "" {
		t.Fatalf("workspace.restored must clear lock, got %q", got)
	}
	if got := NextSessionWorkspaceError(WorkspaceSnapshotFailedError, "workspace.snapshot.attached", "", true, false); got != "" {
		t.Fatalf("workspace.snapshot.attached must clear lock, got %q", got)
	}
}
