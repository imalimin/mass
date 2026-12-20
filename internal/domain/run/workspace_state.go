package run

const WorkspaceSnapshotFailedError = "workspace_snapshot_failed"

// WorkspaceFinishInput captures the complete workspace and outcome state of a run
// when finalizing, decoupling run execution phase from workspace dirty state.
type WorkspaceFinishInput struct {
	Status            string
	Error             string
	CancelRequested   bool
	WorkspaceReady    bool
	WorkspaceDirty    bool
	WorkspaceCleanup  bool
	SnapshotAttempted bool
	SnapshotSucceeded bool
}

// WorkspaceFinishDecision is the canonical, deterministic verdict used by Finisher
// to decide whether to save a snapshot, emit workspace.snapshot.failed, and compute
// the terminal run.finished payload.
type WorkspaceFinishDecision struct {
	SaveSnapshot        bool
	EmitSnapshotFailure bool
	FinalStatus         string
	FinalError          string
	SnapshotError       string
	PreserveDetail      bool
}

// ResolveWorkspaceFinish is the single source of truth for terminal workspace
// finalization rules across Supervisor startup failures, normal execution,
// workspace cleanup runs, and multi-node crash recovery.
func ResolveWorkspaceFinish(in WorkspaceFinishInput) WorkspaceFinishDecision {
	needsSnapshot := in.WorkspaceDirty || in.WorkspaceCleanup || in.Status == "succeeded" || in.Error == WorkspaceSnapshotFailedError

	if !needsSnapshot {
		status, code, preserveDetail := in.Status, in.Error, true
		if in.CancelRequested {
			status = "cancelled"
			code = "run_cancelled"
			preserveDetail = false
		}
		return WorkspaceFinishDecision{
			SaveSnapshot:        false,
			EmitSnapshotFailure: false,
			FinalStatus:         status,
			FinalError:          code,
			SnapshotError:       "",
			PreserveDetail:      preserveDetail,
		}
	}

	if !in.SnapshotAttempted && in.WorkspaceReady && in.Error != WorkspaceSnapshotFailedError {
		return WorkspaceFinishDecision{
			SaveSnapshot:   true,
			FinalStatus:    in.Status,
			FinalError:     in.Error,
			PreserveDetail: true,
		}
	}

	if in.SnapshotAttempted && in.SnapshotSucceeded {
		return WorkspaceFinishDecision{
			SaveSnapshot:        false,
			EmitSnapshotFailure: false,
			FinalStatus:         in.Status,
			FinalError:          in.Error,
			SnapshotError:       "",
			PreserveDetail:      true,
		}
	}

	// Snapshot was required (dirty workspace, cleanup run, or succeeded outcome) but
	// could not be saved (either local workspace unavailable or save failed).
	status, code, preserveDetail := in.Status, in.Error, true
	if status == "succeeded" {
		status = "failed"
		code = WorkspaceSnapshotFailedError
	}
	if in.CancelRequested {
		status = "cancelled"
		code = "run_cancelled"
		preserveDetail = false
	}
	return WorkspaceFinishDecision{
		SaveSnapshot:        false,
		EmitSnapshotFailure: true,
		FinalStatus:         status,
		FinalError:          code,
		SnapshotError:       WorkspaceSnapshotFailedError,
		PreserveDetail:      preserveDetail,
	}
}

// NextSessionWorkspaceError computes the session's next WorkspaceError from a
// workspace-relevant journal event. Both Archive and MariaDB reducers call this
// function so session workspace locking stays strictly identical across backends.
func NextSessionWorkspaceError(current, eventType, snapshotError string, hasSnapshot, workspaceCleanup bool) string {
	switch eventType {
	case "workspace.snapshot.created", "workspace.restored", "workspace.snapshot.attached":
		return ""
	case "workspace.snapshot.failed":
		if snapshotError != "" {
			return snapshotError
		}
		return WorkspaceSnapshotFailedError
	case "run.finished":
		if hasSnapshot {
			return ""
		}
		if snapshotError != "" {
			return snapshotError
		}
		if workspaceCleanup {
			return current
		}
		return current
	default:
		return current
	}
}
