package archive

import (
	"context"
	"encoding/json"

	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

// LoadSubagentHistory reconstructs all completed turns of subagentID within the
// given (spaceID, sessionID), combining persisted session.jsonl records with any
// in-memory subagent records already completed in the active runID.
func (r *Runtime) LoadSubagentHistory(ctx context.Context, spaceID, sessionID, runID, subagentID string) (trace.SubagentHistory, bool, error) {
	if !storage.ValidShortID(spaceID) || !storage.ValidShortID(sessionID) || !storage.ValidShortID(subagentID) {
		return trace.SubagentHistory{}, false, nil
	}
	s, err := r.lock(ctx, spaceID, sessionID)
	if err != nil {
		return trace.SubagentHistory{}, false, err
	}
	records := append([]json.RawMessage(nil), s.records...)
	s.Unlock()

	var hist trace.SubagentHistory
	found := false
	seenParentCalls := map[string]bool{}
	summariesByCall := map[string][]trace.SubagentSummary{}
	stepsByCall := map[string][]trace.SubagentStep{}

	for _, raw := range records {
		var h sessionlog.Header
		if json.Unmarshal(raw, &h) != nil {
			continue
		}
		switch h.Type {
		case sessionlog.ModelStep:
			var step sessionlog.Step
			if json.Unmarshal(raw, &step) != nil || step.SubagentID != subagentID {
				continue
			}
			tools := make([]trace.Tool, 0, len(step.Tools))
			for _, t := range step.Tools {
				tools = append(tools, trace.Tool{
					CallID:       t.CallID,
					NativeCallID: t.ToolCallID,
					Name:         t.Name,
					Status:       t.Status,
					DurationMS:   t.DurationMS,
					Result:       t.Result,
				})
			}
			stepsByCall[step.ParentCallID] = append(stepsByCall[step.ParentCallID], trace.SubagentStep{
				Step:              step.Step,
				AttemptID:         step.AttemptID,
				RetryOf:           step.RetryOf,
				Purpose:           step.Purpose,
				StartedAt:         step.StartedAt,
				StartID:           step.StartID,
				EventID:           step.EventID,
				MessageID:         step.MessageID,
				ProjectionEventID: step.ProjectionEventID,
				Component:         step.Component,
				Context:           step.Context,
				NativeMessage:     step.NativeMessage,
				Model:             step.Model,
				Tools:             tools,
			})
		case sessionlog.ContextSummary:
			var sm sessionlog.Summary
			if json.Unmarshal(raw, &sm) != nil || sm.SubagentID != subagentID {
				continue
			}
			key := sm.ParentCallID
			summariesByCall[key] = append(summariesByCall[key], trace.SubagentSummary{AfterSteps: len(stepsByCall[key]), EventID: sm.EventID, ContentID: sm.ContentID, Summary: sm.Summary})
		case sessionlog.SubagentRun:
			var sub sessionlog.Subagent
			if json.Unmarshal(raw, &sub) != nil || sub.SubagentID != subagentID {
				continue
			}
			if !found {
				found = true
				hist = trace.SubagentHistory{
					SubagentID:   sub.SubagentID,
					Role:         sub.SubagentRole,
					Mode:         sub.Mode,
					Tools:        append([]string(nil), sub.Tools...),
					Instructions: sub.Instructions,
					AgentAlias:   sub.AgentAlias,
					AgentID:      sub.AgentID,
					VersionID:    sub.VersionID,
				}
			}
			seenParentCalls[sub.ParentCallID] = true
			hist.Turns = append(hist.Turns, trace.SubagentHistoryTurn{
				Task: sub.Task, UserEventID: sub.UserEventID, Summaries: summariesByCall[sub.ParentCallID],
				Steps: stepsByCall[sub.ParentCallID],
			})
		}
	}

	if r.Recorder != nil && runID != "" {
		for _, rec := range r.Recorder.Subagents(runID) {
			if rec.SubagentID != subagentID || seenParentCalls[rec.ParentCallID] {
				continue
			}
			if !found {
				found = true
				hist = trace.SubagentHistory{
					SubagentID:   rec.SubagentID,
					Role:         rec.Role,
					Mode:         rec.Mode,
					Tools:        append([]string(nil), rec.Tools...),
					Instructions: rec.Instructions,
					AgentAlias:   rec.AgentAlias,
					AgentID:      rec.AgentID,
					VersionID:    rec.VersionID,
				}
			}
			seenParentCalls[rec.ParentCallID] = true
			hist.Turns = append(hist.Turns, trace.SubagentHistoryTurn{
				Task: rec.Task, UserEventID: rec.UserEventID, Summaries: rec.Summaries,
				Steps: append([]trace.SubagentStep(nil), rec.Steps...),
			})
		}
	}
	return hist, found, nil
}
