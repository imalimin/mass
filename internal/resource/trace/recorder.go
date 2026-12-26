package trace

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type Usage struct {
	InputTokens       int64 `json:"input_tokens"`
	InputCachedTokens int64 `json:"input_cached_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	ReasoningTokens   int64 `json:"reasoning_tokens"`
}

type Model struct {
	ID           string               `json:"id"`
	Status       string               `json:"status"`
	HTTPStatus   int                  `json:"http_status"`
	DurationMS   int64                `json:"duration_ms"`
	FirstTextMS  *int64               `json:"first_text_ms"`
	FinishReason string               `json:"finish_reason"`
	Text         string               `json:"text"`
	Reasoning    *string              `json:"reasoning"`
	ToolCalls    []run.NativeToolCall `json:"tool_calls"`
	Usage        *Usage               `json:"usage"`
	Error        string               `json:"error"`
}

type Tool struct {
	CallID       string          `json:"call_id"`
	NativeCallID string          `json:"native_tool_call_id"`
	Name         string          `json:"name"`
	Arguments    json.RawMessage `json:"arguments"`
	Status       string          `json:"status"`
	DurationMS   *int64          `json:"duration_ms"`
	Result       json.RawMessage `json:"result,omitempty"`
	ResultRef    string          `json:"result_ref,omitempty"`
}

type ModelStep struct {
	Type      string    `json:"type"`
	RunID     string    `json:"run_id"`
	Step      int       `json:"step"`
	AttemptID string    `json:"attempt_id"`
	RetryOf   string    `json:"retry_of,omitempty"`
	Purpose   string    `json:"purpose"`
	StartedAt time.Time `json:"started_at"`
	Model     Model     `json:"model"`
	Tools     []Tool    `json:"tools"`
}

type RunFinished struct {
	Type       string             `json:"type"`
	RunID      string             `json:"run_id"`
	Status     string             `json:"status"`
	StartedAt  *time.Time         `json:"started_at"`
	FinishedAt time.Time          `json:"finished_at"`
	DurationMS *int64             `json:"duration_ms"`
	Error      string             `json:"error"`
	Failure    *run.FailureDetail `json:"failure_detail,omitempty"`
	SnapshotID *string            `json:"snapshot_id"`
}

type SubagentStep struct {
	Step              int             `json:"step"`
	AttemptID         string          `json:"attempt_id"`
	RetryOf           string          `json:"retry_of,omitempty"`
	Purpose           string          `json:"purpose"`
	StartedAt         time.Time       `json:"started_at"`
	StartID           string          `json:"start_event_id"`
	EventID           string          `json:"event_id"`
	MessageID         string          `json:"message_id"`
	ProjectionEventID string          `json:"projection_event_id"`
	Component         string          `json:"component,omitempty"`
	Context           *run.Prepared   `json:"context,omitempty"`
	NativeMessage     json.RawMessage `json:"native_message,omitempty"`
	Model             Model           `json:"model"`
	Tools             []Tool          `json:"tools"`
}

type SubagentSummary struct {
	AfterSteps int                `json:"after_steps"`
	EventID    string             `json:"event_id"`
	ContentID  string             `json:"content_id"`
	Summary    run.ContextSummary `json:"summary"`
}

type SubagentRecord struct {
	UserEventID      string            `json:"user_event_id"`
	SubagentID       string            `json:"subagent_id"`
	ParentCallID     string            `json:"parent_call_id"`
	ParentSubagentID string            `json:"parent_subagent_id,omitempty"`
	Depth            int               `json:"depth"`
	Role             string            `json:"subagent_role,omitempty"`
	AgentAlias       string            `json:"agent_alias,omitempty"`
	AgentID          string            `json:"agent_id,omitempty"`
	VersionID        string            `json:"version_id,omitempty"`
	ResumedFrom      string            `json:"resumed_from,omitempty"`
	Mode             string            `json:"mode"`
	Tools            []string          `json:"tools"`
	Task             string            `json:"task"`
	Instructions     string            `json:"instructions,omitempty"`
	StartedAt        time.Time         `json:"started_at"`
	FinishedAt       time.Time         `json:"finished_at"`
	DurationMS       int64             `json:"duration_ms"`
	Status           string            `json:"status"`
	Error            string            `json:"error,omitempty"`
	SideEffect       string            `json:"side_effect"`
	StepsUsed        int               `json:"steps_used"`
	FinalEventID     string            `json:"final_event_id,omitempty"`
	TouchedFiles     []string          `json:"touched_files,omitempty"`
	Usage            *Usage            `json:"usage,omitempty"`
	Steps            []SubagentStep    `json:"steps"`
	Summaries        []SubagentSummary `json:"summaries,omitempty"`
}

type SubagentHistoryTurn struct {
	UserEventID string
	Summaries   []SubagentSummary
	Task        string
	Steps       []SubagentStep
}

type SubagentHistory struct {
	SubagentID   string
	Role         string
	Mode         string
	Tools        []string
	Instructions string
	AgentAlias   string
	AgentID      string
	VersionID    string
	Turns        []SubagentHistoryTurn
}

type Recorder struct {
	mu        sync.Mutex
	runs      map[string][]*ModelStep
	subagents map[string][]SubagentRecord
}

func (r *Recorder) Start(s run.Snapshot, attempt, previous, purpose string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[string][]*ModelStep)
	}
	steps := r.runs[s.ID]
	step := s.StepsCompleted + 1
	if len(steps) > 0 {
		step = steps[len(steps)-1].Step
		if previous == "" {
			step++
		}
	}
	r.runs[s.ID] = append(steps, &ModelStep{
		Type: "model_step", RunID: s.ID, Step: step, AttemptID: attempt, RetryOf: previous, Purpose: purpose, StartedAt: at,
		Model: Model{ID: s.Definition.Model.ModelID, Status: "running", ToolCalls: []run.NativeToolCall{}}, Tools: []Tool{},
	})
}

// RawArguments wraps tool call arguments as valid JSON for trace serialization.
// Valid JSON is preserved verbatim; malformed JSON is encoded as a JSON string
// so marshaling trace records never fails while retaining the raw payload.
func RawArguments(raw string) json.RawMessage {
	if json.Valid([]byte(raw)) {
		return json.RawMessage(raw)
	}
	encoded, _ := json.Marshal(raw)
	return json.RawMessage(encoded)
}

// DecodeArguments reverses RawArguments for reconstructing raw tool call strings.
func DecodeArguments(raw json.RawMessage) string {
	var quoted string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &quoted) == nil {
		return quoted
	}
	return string(raw)
}

func (r *Recorder) ModelDone(id string, reply run.Reply, status, code string, elapsed time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	steps := r.runs[id]
	if len(steps) == 0 {
		return
	}
	step := steps[len(steps)-1]
	completeModel(step, reply, status, code, elapsed)
	if status == "succeeded" {
		for _, call := range reply.Message.ToolCalls {
			step.Tools = append(step.Tools, Tool{CallID: call.ID, NativeCallID: call.NativeID, Name: call.Name, Arguments: RawArguments(call.Arguments), Status: "not_started"})
		}
	}
}

func completeModel(step *ModelStep, reply run.Reply, status, code string, elapsed time.Duration) {
	m := &step.Model
	m.Status, m.Error, m.DurationMS = status, code, elapsed.Milliseconds()
	m.Text, m.Reasoning, m.FinishReason = reply.Message.Content, reply.Trace.Reasoning, reply.FinishReason
	if reply.Observation != nil {
		m.DurationMS, m.FirstTextMS, m.HTTPStatus = reply.Observation.DurationMS, reply.Observation.FirstTokenMS, reply.Observation.HTTPStatus
	}
	m.ToolCalls = reply.Trace.ToolCalls
	if m.ToolCalls == nil {
		m.ToolCalls = []run.NativeToolCall{}
		for _, call := range reply.Message.ToolCalls {
			id := call.NativeID
			if id == "" {
				id = call.ID
			}
			m.ToolCalls = append(m.ToolCalls, run.NativeToolCall{ID: id, Type: "function", Function: run.NativeFunctionCall{Name: call.Name, Arguments: call.Arguments}})
		}
	}
	u := reply.Usage
	if reply.Trace.UsagePresent || u.Input != nil || u.Output != nil || u.CacheRead != nil || u.CacheWrite != nil || reply.Trace.ReasoningTokens != nil {
		m.Usage = &Usage{value(u.Input), value(u.CacheRead), value(u.Output), value(reply.Trace.ReasoningTokens)}
	}
}

func value(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func (r *Recorder) Tool(id, callID, status string, elapsed *int64, result json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	steps := r.runs[id]
	for i := len(steps) - 1; i >= 0; i-- {
		for j := range steps[i].Tools {
			tool := &steps[i].Tools[j]
			if tool.CallID == callID {
				tool.Status, tool.DurationMS, tool.Result = status, elapsed, result
				return
			}
		}
	}
}

// ToolResult returns the validated result bytes shared with the next model call.
func (r *Recorder) ToolResult(runID, callID string) json.RawMessage {
	return r.ToolState(runID, callID).Result
}

func (r *Recorder) ToolState(runID, callID string) Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, step := range r.runs[runID] {
		for _, tool := range step.Tools {
			if tool.CallID == callID {
				return tool
			}
		}
	}
	return Tool{}
}

func (r *Recorder) Steps(id string) []ModelStep {
	r.mu.Lock()
	defer r.mu.Unlock()
	steps := make([]ModelStep, 0, len(r.runs[id]))
	for _, step := range r.runs[id] {
		copy := *step
		copy.Tools = append([]Tool{}, step.Tools...)
		steps = append(steps, copy)
	}
	return steps
}

func (r *Recorder) AddSubagent(runID string, rec SubagentRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subagents == nil {
		r.subagents = make(map[string][]SubagentRecord)
	}
	r.subagents[runID] = append(r.subagents[runID], rec)
}

func (r *Recorder) Subagents(runID string) []SubagentRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := r.subagents[runID]
	if len(items) == 0 {
		return nil
	}
	out := make([]SubagentRecord, len(items))
	copy(out, items)
	return out
}

// SpilledOutputs collects all spilled tool outputs recorded so far for runID
// (including completed subagent steps).
func (r *Recorder) SpilledOutputs(runID string) []run.SpilledOutput {
	if r == nil || runID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []run.SpilledOutput
	seen := map[string]bool{}
	collect := func(tools []Tool) {
		for _, tl := range tools {
			if len(tl.Result) == 0 {
				continue
			}
			var tr run.ToolResult
			if json.Unmarshal(tl.Result, &tr) != nil {
				continue
			}
			for _, sp := range tr.SpilledOutputs {
				if sp.Path != "" && !seen[sp.Path] {
					seen[sp.Path] = true
					out = append(out, sp)
				}
			}
		}
	}
	for _, step := range r.runs[runID] {
		collect(step.Tools)
	}
	for _, sub := range r.subagents[runID] {
		for _, step := range sub.Steps {
			collect(step.Tools)
		}
	}
	return out
}

func (r *Recorder) Forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.runs, id)
	delete(r.subagents, id)
}
