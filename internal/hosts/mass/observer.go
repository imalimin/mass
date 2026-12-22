package mass

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
)

// Observer bridges pkg/harness lifecycle events to MASS's journal, trace.Recorder,
// AG-UI LiveUI streaming deltas/subagents, and diagnostic logging.
type Observer struct {
	Snapshot           run.Snapshot
	Journal            *journal.Journal
	Content            *resource.ContentStore
	Recorder           *trace.Recorder
	DefaultSource      string
	State              *runState
	OnDelta            func(spaceID, runID, attemptID, text string)
	OnSubagentProgress func(run.SubagentProgress)
}

func (o *Observer) Emit(ctx context.Context, ev harness.Event) {
	switch ev.Kind {
	case harness.EventSubagentProgress:
		if ev.SubagentProgress != nil && o.OnSubagentProgress != nil {
			o.OnSubagentProgress(harnessSubagentProgressToRun(*ev.SubagentProgress))
		}
		return
	case harness.EventSubagentFinished:
		return
	case harness.EventGateAction:
		if ev.GateAudit != nil {
			level := "info"
			if ev.GateAudit.TerminationCode != "" {
				level = "warn"
			}
			diagnostic.Record(ctx, level, "gate.action", "event=%s gate=%s action=%s priority=%d termination=%s evidence=%s",
				ev.GateAudit.Event, ev.GateAudit.GateName, ev.GateAudit.Action, ev.GateAudit.Priority, ev.GateAudit.TerminationCode, ev.GateAudit.Evidence)
		}
		return
	case harness.EventDiagnostic:
		level := ev.Level
		if level == "" {
			level = "info"
		}
		eventName := ev.Purpose
		if eventName == "" {
			eventName = "harness.diagnostic"
		}
		diagnostic.Record(ctx, level, eventName, "%s", ev.Message)
		return
	}

	// Sub-agent internal events are isolated in memstore and persisted via SaveSubagentTurn.
	if ev.SubagentID != "" {
		return
	}

	switch ev.Kind {
	case harness.EventContextProjected:
		if ev.Projection == nil || o.Content == nil || o.Journal == nil {
			return
		}
		prepared := harnessPreparedToRun(o.Snapshot, *ev.Projection)
		// Strip large prompt payloads before inline persistence; session.jsonl and
		// history replay only consume ProjectionMeta headers, never Messages/Tools.
		prepared.Messages, prepared.Tools = nil, nil
		raw, _ := json.Marshal(prepared)
		obj, err := o.Content.Put(ctx, o.Snapshot.ActorID, o.Snapshot.SpaceID, uuid.NewString(), "context.projection", "application/json", bytes.NewReader(raw))
		if err != nil {
			if o.State != nil {
				o.State.setFatalErr(err)
			}
			return
		}
		e := journal.New(o.Snapshot.ActorID, "context.projected", o.Snapshot.ID, journal.ProjectionData{
			Purpose:            prepared.Spec.Purpose,
			ParentID:           prepared.Spec.ParentID,
			PrefixChangeReason: prepared.Spec.PrefixChangeReason,
			ID:                 prepared.ID,
			ContentID:          obj.ID,
			Fingerprint:        prepared.Fingerprint,
			Through:            prepared.Spec.Through,
			Counter:            prepared.Spec.Counter,
			Epoch:              prepared.Spec.Epoch,
		}, storage.Ref{Role: "projection", ObjectID: obj.ID, SHA256: obj.SHA256})
		if prepared.EventID != "" {
			e.EventID = prepared.EventID
		}
		if _, err := resource.AppendRun(ctx, o.Journal, o.Snapshot, e); err != nil {
			if o.State != nil {
				o.State.setFatalErr(err)
			}
		}

	case harness.EventModelAttemptStarted:
		if o.Journal == nil {
			return
		}
		projEventID := ""
		if ev.Projection != nil {
			projEventID = ev.Projection.Meta.EventID
		}
		purpose := ev.Purpose
		if purpose == "" {
			purpose = "task"
		}
		var rev int64
		if o.State != nil {
			rev = o.State.getCredRevision()
		}
		started := journal.New(o.Snapshot.ActorID, "model.attempt.started", o.Snapshot.ID, journal.AttemptData{
			RetryOf:            ev.RetryOf,
			ID:                 ev.AttemptID,
			ProjectionEventID:  projEventID,
			MessageID:          ev.MessageID,
			Purpose:            purpose,
			Source:             normalizeSource("", o.DefaultSource),
			CredentialRevision: rev,
		})
		started.CausationID = projEventID
		started.OperationID = ev.AttemptID
		if _, err := resource.AppendRun(ctx, o.Journal, o.Snapshot, started); err != nil {
			if o.State != nil {
				o.State.setFatalErr(err)
			}
			return
		}
		if o.State != nil {
			o.State.recordAttemptStart(ev.AttemptID, started.EventID, started.OccurredAt)
		}
		if o.Recorder != nil {
			o.Recorder.Start(o.Snapshot, ev.AttemptID, ev.RetryOf, purpose, started.OccurredAt)
		}
		if ev.RetryOf != "" {
			diagnostic.Record(ctx, "info", "model.attempt_started", "attempt_id=%s purpose=%s retry_of=%s", ev.AttemptID, purpose, ev.RetryOf)
		} else {
			diagnostic.Record(ctx, "info", "model.attempt_started", "attempt_id=%s purpose=%s", ev.AttemptID, purpose)
		}

	case harness.EventModelTextDelta:
		if o.OnDelta != nil && ev.Delta != "" {
			o.OnDelta(o.Snapshot.SpaceID, o.Snapshot.ID, ev.AttemptID, ev.Delta)
		}

	case harness.EventModelAttemptCompleted:
		if o.Recorder != nil && ev.Reply != nil {
			var elapsed time.Duration
			if o.State != nil {
				if _, at := o.State.getAttemptStart(ev.AttemptID); !at.IsZero() {
					elapsed = time.Since(at)
				}
			}
			o.Recorder.ModelDone(o.Snapshot.ID, harnessReplyToRun(*ev.Reply, o.DefaultSource), "succeeded", "", elapsed)
		}

	case harness.EventModelAttemptFailed:
		status := ev.Status
		if status == "" {
			status = "failed"
		}
		var httpStatus int
		var durMS int64
		var reqID string
		if ev.Reply != nil {
			if ev.Reply.Observation != nil {
				httpStatus = ev.Reply.Observation.HTTPStatus
				durMS = ev.Reply.Observation.DurationMS
			}
			reqID = ev.Reply.Trace.ProviderRequestID
			if o.Recorder != nil {
				var elapsed time.Duration
				if o.State != nil {
					if _, at := o.State.getAttemptStart(ev.AttemptID); !at.IsZero() {
						elapsed = time.Since(at)
					}
				}
				o.Recorder.ModelDone(o.Snapshot.ID, harnessReplyToRun(*ev.Reply, o.DefaultSource), status, ev.Error, elapsed)
			}
		}
		diagnostic.Record(ctx, "error", "model.attempt_failed", "attempt_id=%s purpose=%s status=%s code=%s http_status=%d duration_ms=%d request_id=%s detail=%s",
			ev.AttemptID, ev.Purpose, status, ev.Error, httpStatus, durMS, reqID, ev.Message)

	case harness.EventToolStarted:
		diagnostic.Record(ctx, "info", "tool.execution_started", "tool=%s call_id=%s", ev.ToolName, ev.CallID)
		if o.Recorder != nil {
			o.Recorder.Tool(o.Snapshot.ID, ev.CallID, "running", nil, nil)
		}

	case harness.EventToolWaitingInput:
		if o.Recorder != nil {
			o.Recorder.Tool(o.Snapshot.ID, ev.CallID, "waiting_input", ev.DurationMS, nil)
		}

	case harness.EventToolCompleted:
		if ev.ToolResult != nil && (ev.ToolResult.Error == "tool_failed" || ev.ToolResult.SideEffect == "unknown") {
			diagnostic.Record(ctx, "error", "tool.execution_failed", "stage=execute tool=%s call_id=%s side_effect=%s result_code=%s",
				ev.ToolName, ev.CallID, ev.ToolResult.SideEffect, ev.ToolResult.Error)
		}
	}
}

var _ harness.Observer = (*Observer)(nil)
