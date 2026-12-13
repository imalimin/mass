// Package planner persists projections and compacts model-visible history.
package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/projector"
)

type ToolResolver interface {
	Describe([]run.ToolSpec) ([]run.ToolSpec, error)
}
type Planner struct {
	Journal                *journal.Journal
	Content                *resource.ContentStore
	Projector              *projector.Projector
	Tools                  ToolResolver
	ToolOutputs            *resource.ToolOutputStore
	EmergencyTargetPercent int
	OnArchive              func(run.SpilledOutput)
}

func (p *Planner) Prepare(ctx context.Context, s run.Snapshot) (prepared run.Prepared, err error) {
	stage := "history"
	estimatedInput := 0
	defer func() {
		if err == nil || ctx.Err() != nil || diagnostic.Reported(err) {
			return
		}
		if errors.Is(err, run.ErrOverflow) && estimatedInput > 0 {
			err = diagnostic.Failure(ctx, "context.prepare_failed", err, "stage=%s estimated_input=%d max_input=%d reserved_output=%d", stage, estimatedInput, projector.Budget(s), s.Definition.OutputTokens)
		} else {
			err = diagnostic.Failure(ctx, "context.prepare_failed", err, "stage=%s", stage)
		}
	}()
	events, ranges, through, err := projector.ReadHistory(ctx, p.Journal, s)
	if err != nil {
		return run.Prepared{}, err
	}
	stage = "resolve_tools"
	tools, err := p.Tools.Describe(s.Definition.Tools)
	if err != nil {
		return run.Prepared{}, err
	}
	stage = "projection"
	prepared, err = p.Projector.Project(ctx, s, events, through, tools, ranges)
	estimatedInput = prepared.InputTokens
	if err != nil {
		return prepared, err
	}
	return p.save(ctx, s, prepared)
}

// Compact slices the already-saved projection seen by the caller so the in-flight
// response and any sibling tool calls stay outside the compacted prefix.
func (p *Planner) Compact(ctx context.Context, s run.Snapshot, call run.Call, req run.CompactRequest) (run.ToolResult, error) {
	facts, err := resource.RunHistory(ctx, p.Journal, s.ActorID, s.SpaceID, s.SessionID, s.ID, "context.projected", "model.response.completed")
	if err != nil {
		return run.ToolResult{}, err
	}
	var base journal.ProjectionData
	for i := len(facts) - 1; i >= 0; i-- {
		if facts[i].Type != "model.response.completed" || facts[i].EventID != call.ResponseEventID {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if facts[j].Type == "context.projected" {
				if err := journal.Decode(facts[j].Data, &base); err != nil {
					return run.ToolResult{}, err
				}
				break
			}
		}
		break
	}
	if base.ID == "" || base.ContentID == "" {
		return run.ToolResult{}, storage.ErrIntegrity
	}
	var prepared run.Prepared
	if err := resource.ReadJSON(ctx, p.Content, s.ActorID, s.SpaceID, base.ContentID, 32<<20, &prepared); err != nil {
		return run.ToolResult{}, err
	}
	blocks := prepared.Spec.Blocks
	cut := compactCut(blocks, req)
	summary := newSummary(prepared, cut, req.Scope, req.Summary)
	data := map[string]any{"scope": req.Scope, "compacted": false}
	if summary.Through <= prepared.Spec.SummaryThrough {
		data["reason"] = "nothing_to_compact"
		diagnostic.Record(ctx, "info", "context.compacted", "scope=%s call_id=%s compacted=false reason=nothing_to_compact", req.Scope, call.ID)
	} else {
		summary.ProjectionID = base.ID
		summary.ResponseEventID = call.ResponseEventID
		summary.CallID = call.ID
		if err := p.saveSummary(ctx, s, summary); err != nil {
			return run.ToolResult{}, err
		}
		summaryChars := utf8.RuneCountInString(summary.Text)
		diagnostic.Record(ctx, "info", "context.compacted", "scope=%s call_id=%s summarized_blocks=%d retained_blocks=%d coverage_through=%d summary_chars=%d",
			req.Scope, call.ID, cut-1, len(blocks)-cut, summary.Through, summaryChars)
		data["compacted"] = true
		data["summarized_blocks"] = cut - 1
		data["retained_blocks"] = len(blocks) - cut
		data["coverage_through"] = strconv.FormatInt(summary.Through, 10)
		data["summary_chars"] = summaryChars
		data["message"] = "Context compacted. The next step will run with the updated summary and retained recent context."
	}
	raw, _ := json.Marshal(data)
	return run.ToolResult{Status: "completed", SideEffect: "none", Complete: true, Data: raw, SourceRefs: []storage.Ref{}}, nil
}

func compactCut(blocks []run.ContextBlock, req run.CompactRequest) int {
	if req.Scope == run.CompactAllPrior || req.Scope == run.CompactRecentSteps && req.KeepRecentSteps == 0 {
		return len(blocks)
	}
	turns, steps := req.KeepRecentTurns, req.KeepRecentSteps
	for i := len(blocks) - 1; i > 0; i-- {
		switch blocks[i].Reason {
		case "accepted_user":
			turns--
			if req.Scope == run.CompactOlderTurns && turns == 0 {
				return i
			}
		case "complete_interaction", "fixed_result_excerpt":
			steps--
			if req.Scope == run.CompactRecentSteps && steps == 0 {
				return i
			}
		}
	}
	return 1
}

func newSummary(prepared run.Prepared, cut int, scope, text string) run.ContextSummary {
	blocks := prepared.Spec.Blocks[1:cut]
	ids, coverage := run.SummaryCoverage(blocks)
	return run.ContextSummary{Text: text, Scope: scope, ProjectionID: prepared.ID, Policy: projector.Policy,
		Blocks: blocks, SourceEventIDs: ids, Through: coverage, PreviousRef: prepared.Spec.SummaryRef}
}

func (p *Planner) saveSummary(ctx context.Context, s run.Snapshot, summary run.ContextSummary) error {
	raw, _ := json.Marshal(summary)
	obj, err := p.Content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "context.summary", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	ref := storage.Ref{Role: "summary", ObjectID: obj.ID, SHA256: obj.SHA256}
	event := journal.NewSummary(s.ActorID, s.ID, summary, ref)
	_, err = resource.AppendRun(ctx, p.Journal, s, event)
	return err
}

func (p *Planner) save(ctx context.Context, s run.Snapshot, prepared run.Prepared) (run.Prepared, error) {
	prepared.ID = uuid.NewString()
	event := journal.New(s.ActorID, "context.projected", s.ID, struct{}{})
	prepared.EventID = event.EventID
	stored := prepared
	stored.Messages = append([]run.Message{}, prepared.Messages...)
	for i := range stored.Messages {
		if stored.Messages[i].Role == "tool" {
			stored.Messages[i].Content = ""
		}
	}
	raw, _ := json.Marshal(stored)
	o, err := p.Content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "context.projection", "application/json", bytes.NewReader(raw))
	if err != nil {
		return prepared, err
	}
	data := journal.ProjectionData{ID: prepared.ID, ContentID: o.ID, Fingerprint: prepared.Fingerprint, Through: prepared.Spec.Through, Counter: prepared.Spec.Counter, Epoch: prepared.Spec.Epoch, Purpose: prepared.Spec.Purpose, ParentID: prepared.Spec.ParentID, PrefixChangeReason: prepared.Spec.PrefixChangeReason}
	event.Data, _ = json.Marshal(data)
	event.Refs = []storage.Ref{{Role: "projection", ObjectID: o.ID, SHA256: o.SHA256}}
	_, err = resource.AppendRun(ctx, p.Journal, s, event)
	return prepared, err
}
