package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/imalimin/mass/pkg/harness"
)

// ATIFTrajectory follows the Harbor Agent Trajectory Interchange Format (ATIF)
// and aggregates both main-agent and nested sub-agent steps & token metrics.
type ATIFTrajectory struct {
	SchemaVersion string         `json:"schema_version"`
	SessionID     string         `json:"session_id"`
	Agent         ATIFAgentInfo  `json:"agent"`
	Steps         []ATIFStep     `json:"steps"`
	FinalMetrics  ATIFMetrics    `json:"final_metrics"`
	Extra         map[string]any `json:"extra,omitempty"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

type ATIFAgentInfo struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	ModelName string `json:"model_name"`
}

type ATIFStep struct {
	StepID           int              `json:"step_id"`
	Timestamp        time.Time        `json:"timestamp"`
	Source           string           `json:"source"`
	SubagentID       string           `json:"subagent_id,omitempty"`
	Message          string           `json:"message,omitempty"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []ATIFToolCall   `json:"tool_calls,omitempty"`
	Observation      *ATIFObservation `json:"observation,omitempty"`
	Metrics          *ATIFStepMetrics `json:"metrics,omitempty"`
}

type ATIFToolCall struct {
	ToolCallID   string `json:"tool_call_id"`
	FunctionName string `json:"function_name"`
	Arguments    any    `json:"arguments,omitempty"`
}

type ATIFObservation struct {
	Results []ATIFToolResult `json:"results"`
}

type ATIFToolResult struct {
	SourceCallID string `json:"source_call_id"`
	Content      string `json:"content"`
}

type ATIFStepMetrics struct {
	PromptTokens     int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens int64 `json:"completion_tokens,omitempty"`
	CachedTokens     int64 `json:"cached_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
}

type ATIFMetrics struct {
	TotalPromptTokens     int64 `json:"total_prompt_tokens"`
	TotalCompletionTokens int64 `json:"total_completion_tokens"`
	TotalCachedTokens     int64 `json:"total_cached_tokens"`
	TotalReasoningTokens  int64 `json:"total_reasoning_tokens"`
	TotalSteps            int   `json:"total_steps"`
	SubagentTurns         int   `json:"subagent_turns,omitempty"`
}

// TrajectoryObserver records harness events into an ATIF trajectory and
// atomically flushes to disk after every step to survive hard container timeouts.
type TrajectoryObserver struct {
	mu       sync.Mutex
	path     string
	traj     ATIFTrajectory
	byCallID map[string]int // callID -> step index in traj.Steps
}

// NewTrajectoryObserver creates an incremental ATIF TrajectoryObserver.
func NewTrajectoryObserver(outputPath, sessionID, version, modelID, instruction string) *TrajectoryObserver {
	obs := &TrajectoryObserver{
		path:     outputPath,
		byCallID: make(map[string]int),
		traj: ATIFTrajectory{
			SchemaVersion: "ATIF-v1.2",
			SessionID:     sessionID,
			Agent: ATIFAgentInfo{
				Name:      "mass-bench",
				Version:   version,
				ModelName: modelID,
			},
			Steps: []ATIFStep{},
		},
	}
	if instruction != "" {
		obs.traj.Steps = append(obs.traj.Steps, ATIFStep{
			StepID:    1,
			Timestamp: time.Now().UTC(),
			Source:    "user",
			Message:   instruction,
		})
	}
	_ = obs.Flush()
	return obs
}

func (o *TrajectoryObserver) Emit(_ context.Context, ev harness.Event) {
	dirty := false
	o.mu.Lock()
	switch ev.Kind {
	case harness.EventModelAttemptCompleted:
		if ev.Reply != nil {
			step := ATIFStep{
				StepID:     len(o.traj.Steps) + 1,
				Timestamp:  ev.Timestamp,
				Source:     "agent",
				SubagentID: ev.SubagentID,
				Message:    ev.Reply.Message.Content,
			}
			if ev.Reply.Trace.Reasoning != nil {
				step.ReasoningContent = *ev.Reply.Trace.Reasoning
			}
			for _, tc := range ev.Reply.Message.ToolCalls {
				var parsed any
				if json.Unmarshal([]byte(tc.Arguments), &parsed) != nil {
					parsed = tc.Arguments
				}
				step.ToolCalls = append(step.ToolCalls, ATIFToolCall{
					ToolCallID:   tc.ID,
					FunctionName: tc.Name,
					Arguments:    parsed,
				})
			}
			sm := usageToStepMetrics(ev.Reply.Usage)
			if sm != nil {
				step.Metrics = sm
				o.traj.FinalMetrics.TotalPromptTokens += sm.PromptTokens
				o.traj.FinalMetrics.TotalCompletionTokens += sm.CompletionTokens
				o.traj.FinalMetrics.TotalCachedTokens += sm.CachedTokens
				o.traj.FinalMetrics.TotalReasoningTokens += sm.ReasoningTokens
			}
			idx := len(o.traj.Steps)
			o.traj.Steps = append(o.traj.Steps, step)
			for _, tc := range ev.Reply.Message.ToolCalls {
				o.byCallID[tc.ID] = idx
			}
			o.traj.FinalMetrics.TotalSteps = len(o.traj.Steps)
			dirty = true
		}
	case harness.EventToolCompleted:
		if ev.ToolResult != nil {
			if idx, ok := o.byCallID[ev.CallID]; ok && idx < len(o.traj.Steps) {
				raw, _ := json.Marshal(ev.ToolResult)
				st := &o.traj.Steps[idx]
				if st.Observation == nil {
					st.Observation = &ATIFObservation{}
				}
				st.Observation.Results = append(st.Observation.Results, ATIFToolResult{
					SourceCallID: ev.CallID,
					Content:      string(raw),
				})
				dirty = true
			}
		}
	case harness.EventGateAction:
		if ev.GateAudit != nil {
			if o.traj.Extra == nil {
				o.traj.Extra = map[string]any{}
			}
			var gateEvents []map[string]any
			if existing, ok := o.traj.Extra["gate_events"].([]map[string]any); ok {
				gateEvents = existing
			}
			entry := map[string]any{
				"timestamp": ev.Timestamp,
				"step":      ev.Step,
				"event":     ev.GateAudit.Event,
				"gate_name": ev.GateAudit.GateName,
				"action":    ev.GateAudit.Action,
				"priority":  ev.GateAudit.Priority,
			}
			if ev.GateAudit.TerminationCode != "" {
				entry["termination_code"] = ev.GateAudit.TerminationCode
				o.traj.Extra["termination_reason"] = ev.GateAudit.TerminationCode
			}
			if ev.GateAudit.Evidence != "" {
				entry["evidence"] = ev.GateAudit.Evidence
				if ev.GateAudit.TerminationCode != "" {
					o.traj.Extra["termination_evidence"] = ev.GateAudit.Evidence
				}
			}
			if len(ev.GateAudit.Metadata) > 0 {
				entry["metadata"] = ev.GateAudit.Metadata
			}
			o.traj.Extra["gate_events"] = append(gateEvents, entry)
			dirty = true
		}
	case harness.EventSubagentFinished:
		if ev.SubagentTurn != nil {
			o.traj.FinalMetrics.SubagentTurns++
			// Roll up subagent token usage and steps into ATIF trajectory.
			sm := usageToStepMetrics(ev.SubagentTurn.Usage)
			if sm != nil {
				o.traj.FinalMetrics.TotalPromptTokens += sm.PromptTokens
				o.traj.FinalMetrics.TotalCompletionTokens += sm.CompletionTokens
				o.traj.FinalMetrics.TotalCachedTokens += sm.CachedTokens
				o.traj.FinalMetrics.TotalReasoningTokens += sm.ReasoningTokens
			}
			for _, rec := range ev.SubagentTurn.Records {
				if rec.Kind == harness.RecordAssistantStep && rec.AssistantStep != nil && rec.AssistantStep.Status == "succeeded" {
					st := ATIFStep{
						StepID:     len(o.traj.Steps) + 1,
						Timestamp:  rec.OccurredAt,
						Source:     "agent",
						SubagentID: ev.SubagentTurn.SubagentID,
						Message:    rec.AssistantStep.Message.Content,
						Metrics:    usageToStepMetrics(rec.AssistantStep.Usage),
					}
					if rec.AssistantStep.Reasoning != nil {
						st.ReasoningContent = *rec.AssistantStep.Reasoning
					}
					o.traj.Steps = append(o.traj.Steps, st)
				}
			}
			o.traj.FinalMetrics.TotalSteps = len(o.traj.Steps)
			dirty = true
		}
	}
	o.mu.Unlock()
	if dirty {
		_ = o.Flush()
	}
}

// Flush atomically writes the current trajectory snapshot to disk (write-temp + rename).
func (o *TrajectoryObserver) Flush() error {
	if o == nil || o.path == "" {
		return nil
	}
	o.mu.Lock()
	o.traj.UpdatedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(o.traj, "", "  ")
	o.mu.Unlock()
	if err != nil {
		return err
	}
	dir := filepath.Dir(o.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".trajectory-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, o.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Snapshot returns a copy of the current ATIFTrajectory.
func (o *TrajectoryObserver) Snapshot() ATIFTrajectory {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := o.traj
	cp.Steps = append([]ATIFStep(nil), o.traj.Steps...)
	return cp
}

func usageToStepMetrics(u harness.Usage) *ATIFStepMetrics {
	if u.Input == nil && u.Output == nil && u.CacheRead == nil && u.ReasoningTokens == nil {
		return nil
	}
	m := &ATIFStepMetrics{}
	if u.Input != nil {
		m.PromptTokens = *u.Input
	}
	if u.Output != nil {
		m.CompletionTokens = *u.Output
	}
	if u.CacheRead != nil {
		m.CachedTokens = *u.CacheRead
	}
	if u.ReasoningTokens != nil {
		m.ReasoningTokens = *u.ReasoningTokens
	}
	return m
}

var _ harness.Observer = (*TrajectoryObserver)(nil)
