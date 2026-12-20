package context

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
)

// ToolResolver resolves the active ToolSpecs for a step.
type ToolResolver interface {
	Resolve(names []string) ([]core.ToolSpec, error)
}

// Planner loads history, projects contexts, and executes proactive/emergency compaction.
type Planner struct {
	Store                  core.RunStore
	Env                    core.Environment
	Observer               core.Observer
	Tools                  ToolResolver
	Projector              *Projector
	Request                core.RunRequest
	SubagentID             string
	EmergencyTargetPercent int
	MaxSpillBytes          int64
	OnArchive              func(core.SpilledOutput)

	mu           sync.Mutex
	lastPrepared *core.PreparedContext
}

func (p *Planner) obs() core.Observer {
	if p.Observer != nil {
		return p.Observer
	}
	return core.NopObserver{}
}

func (p *Planner) projector() *Projector {
	if p.Projector != nil {
		return p.Projector
	}
	return &Projector{
		ExcerptBytes:         p.Request.Budget.ContextExcerptBytes,
		SubagentExcerptBytes: core.SubagentResultExcerptBytes(p.Request.Budget.SubagentMaxSummary),
		MaxToolImages:        p.Request.Budget.MaxToolImages,
		ReasoningPolicy:      p.Request.Budget.ReasoningPolicy,
	}
}

// Prepare loads session history, projects it into a PreparedContext, and emits EventContextProjected.
func (p *Planner) Prepare(ctx context.Context) (core.PreparedContext, error) {
	records, err := p.Store.LoadHistory(ctx, p.Request.SessionID)
	if err != nil {
		return core.PreparedContext{}, err
	}
	var tools []core.ToolSpec
	if p.Tools != nil {
		tools, err = p.Tools.Resolve(p.Request.Tools)
		if err != nil {
			return core.PreparedContext{}, err
		}
	}
	prepared, err := p.projector().Project(ctx, p.Request, records, tools)
	if err != nil {
		return prepared, err
	}
	prepared.Meta.ID = uuid.NewString()
	prepared.Meta.EventID = uuid.NewString()

	p.mu.Lock()
	cp := prepared
	p.lastPrepared = &cp
	p.mu.Unlock()

	p.obs().Emit(ctx, core.Event{
		Kind:       core.EventContextProjected,
		Timestamp:  time.Now().UTC(),
		SessionID:  p.Request.SessionID,
		RunID:      p.Request.RunID,
		SubagentID: p.SubagentID,
		Projection: &cp,
	})
	return prepared, nil
}

// Compact executes a model-initiated compact_context call against the latest prepared projection.
func (p *Planner) Compact(ctx context.Context, call core.ToolCall, req core.CompactRequest) (core.ToolResult, error) {
	p.mu.Lock()
	base := p.lastPrepared
	p.mu.Unlock()
	if base == nil {
		return core.ToolResult{}, core.ErrIntegrity
	}
	blocks := base.Meta.Blocks
	cut := compactCut(blocks, req)
	summary, err := newSummary(*base, cut, req.Scope, req.Summary)
	if err != nil {
		return core.ToolResult{}, err
	}
	data := map[string]any{"scope": req.Scope, "compacted": false}
	if summary.Through <= base.Meta.SummaryThrough {
		data["reason"] = "nothing_to_compact"
	} else {
		summary.ProjectionID = base.Meta.ID
		summary.ResponseEventID = call.ResponseEventID
		summary.CallID = call.ID
		if err := p.saveSummary(ctx, summary); err != nil {
			return core.ToolResult{}, err
		}
		summaryChars := utf8.RuneCountInString(summary.Text)
		data["compacted"] = true
		data["summarized_blocks"] = cut - 1
		data["retained_blocks"] = len(blocks) - cut
		data["coverage_through"] = strconv.FormatInt(summary.Through, 10)
		data["summary_chars"] = summaryChars
		data["message"] = "Context compacted. The next step will run with the updated summary and retained recent context."
	}
	raw, _ := json.Marshal(data)
	return core.ToolResult{
		CallID:     call.ID,
		Status:     "completed",
		SideEffect: "none",
		Complete:   true,
		Data:       raw,
	}, nil
}

func (p *Planner) saveSummary(ctx context.Context, summary core.ContextSummary) error {
	evID := uuid.NewString()
	now := time.Now().UTC()
	if err := p.Store.Append(ctx, p.Request.SessionID, core.Record{
		EventID:        evID,
		RunID:          p.Request.RunID,
		OccurredAt:     now,
		Kind:           core.RecordContextSummary,
		ContextSummary: &core.ContextSummaryRecord{Summary: summary},
	}); err != nil {
		return err
	}
	kind := core.EventContextCompacted
	if summary.Scope == core.EmergencyOverflow {
		kind = core.EventContextEmergency
	}
	smCopy := summary
	p.obs().Emit(ctx, core.Event{
		Kind:       kind,
		Timestamp:  now,
		SessionID:  p.Request.SessionID,
		RunID:      p.Request.RunID,
		SubagentID: p.SubagentID,
		CallID:     summary.CallID,
		Summary:    &smCopy,
	})
	return nil
}

func compactCut(blocks []core.ContextBlock, req core.CompactRequest) int {
	if req.Scope == core.CompactAllPrior || (req.Scope == core.CompactRecentSteps && req.KeepRecentSteps == 0) {
		return len(blocks)
	}
	turns, steps := req.KeepRecentTurns, req.KeepRecentSteps
	for i := len(blocks) - 1; i > 0; i-- {
		switch blocks[i].Reason {
		case "accepted_user":
			turns--
			if req.Scope == core.CompactOlderTurns && turns == 0 {
				return i
			}
		case "complete_interaction", "fixed_result_excerpt":
			steps--
			if req.Scope == core.CompactRecentSteps && steps == 0 {
				return i
			}
		}
	}
	return 1
}

func newSummary(prepared core.PreparedContext, cut int, scope, text string) (core.ContextSummary, error) {
	if cut < 1 {
		cut = 1
	}
	if cut > len(prepared.Meta.Blocks) {
		cut = len(prepared.Meta.Blocks)
	}
	blocks := prepared.Meta.Blocks[1:cut]
	ids, coverage := core.SummaryCoverage(blocks)
	if prepared.SummarySources != nil && coverage > prepared.Meta.SummaryThrough {
		sources := ids[:0]
		var replayThrough int64
		seen := make(map[string]bool)
		for _, id := range ids {
			if seq, ok := prepared.SummarySources[id]; ok && !seen[id] {
				sources = append(sources, id)
				seen[id] = true
				replayThrough = max(replayThrough, seq)
			}
		}
		// Reject a cut that cannot cover the same history after replay.
		if replayThrough != coverage {
			return core.ContextSummary{}, core.ErrIntegrity
		}
		ids = sources
	}
	return core.ContextSummary{
		Text:           text,
		Scope:          scope,
		ProjectionID:   prepared.Meta.ID,
		Policy:         Policy,
		Blocks:         blocks,
		SourceEventIDs: ids,
		Through:        coverage,
	}, nil
}
