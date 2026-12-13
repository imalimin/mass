// Package projector deterministically reads committed facts and immutable bytes.
package projector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
)

const Counter = "usage-calibrated-v3"
const LegacyCounter = "utf8-byte-upper-bound-v2"
const Renderer = "mass-context-v4"
const LegacyRendererV3 = "mass-context-v3"
const LegacyRenderer = "mass-context-v2"
const Policy = "tool-summary-v1"
const ExcerptBytes = run.DefaultToolContextExcerptBytes

const (
	minValidRatio              = 0.15
	maxValidRatio              = 1.25
	deltaFloorRatio            = 0.35
	crossFloorRatio            = 0.30
	defaultMultimodalTextRatio = 0.50
	safetyFactor               = 1.15

	imagePatchSize       = 28
	imageMaxHighPixels   = 4014080 // 5120 * 28 * 28 (Ark / Doubao high & auto pixel ceiling)
	imageMaxLowPixels    = 1048576 // 1024 * 1024 (Ark / Doubao low pixel ceiling)
	imageMinPatchTokens  = 64
	imageFallbackTokens  = 1369 // 1024x1024 equivalent when dimensions are unavailable
	imageFramingOverhead = 32
)

// Calibration captures the latest valid same-model task usage anchor observed
// in committed Journal events up to the projection boundary.
type Calibration struct {
	AnchorTokens      int
	AnchorWireBytes   int
	AnchorImageTokens int
	AnchorEpoch       int
	Ratio             float64
}

// ForTrial returns a copy that disables same-epoch anchor reuse, for estimating
// candidate slices (such as summary inputs or retained tails) with the same density.
func (c *Calibration) ForTrial() *Calibration {
	if c == nil {
		return nil
	}
	copy := *c
	copy.AnchorEpoch = 0
	return &copy
}

type Projector struct {
	Content              *resource.ContentStore
	Cache                Cache
	ToolResult           func(runID, callID string) json.RawMessage
	MissingLocalFiles    []string
	ExcerptBytes         int
	SubagentExcerptBytes int
	MaxToolImages        int
}

func (p *Projector) maxToolImages() int {
	if p != nil && p.MaxToolImages > 0 {
		return p.MaxToolImages
	}
	return run.DefaultMaxToolImages
}

func (p *Projector) excerptLimit(renderer string) int {
	if renderer != Renderer {
		return run.ToolResultExcerptBytes
	}
	if p != nil && p.ExcerptBytes > 0 {
		return p.ExcerptBytes
	}
	return run.DefaultToolContextExcerptBytes
}

func (p *Projector) Project(ctx context.Context, s run.Snapshot, events []journal.Event, through int64, tools []run.ToolSpec, ranges ...[]run.ContextRange) (run.Prepared, error) {
	spec := run.ProjectionSpec{Purpose: "task", Through: through, Counter: Counter, Renderer: Renderer, Parser: 1, Policy: Policy, Epoch: 1, PrefixChangeReason: "initial"}
	spec.MissingLocalFiles = p.MissingLocalFiles
	if len(ranges) > 0 {
		spec.AuditRanges = ranges[0]
	} else {
		var err error
		events, spec.AuditRanges, err = compactHistory(ctx, s, events, through)
		if err != nil {
			return run.Prepared{}, err
		}
	}
	parentEpoch := 1
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Sequence > through {
			continue
		}
		if e.Type != "context.projected" {
			continue
		}
		var d journal.ProjectionData
		if err := journal.Decode(e.Data, &d); err != nil {
			return run.Prepared{}, err
		}
		var parent run.Prepared
		if err := p.readJSON(ctx, s, d.ContentID, &parent); err != nil {
			return run.Prepared{}, err
		}
		spec.ParentID = parent.ID
		spec.BaseProjectionID = parent.Spec.BaseProjectionID
		parentEpoch = max(1, parent.Spec.Epoch)
		spec.Epoch = parentEpoch
		spec.SummaryRef = parent.Spec.SummaryRef
		spec.SummaryThrough = parent.Spec.SummaryThrough
		spec.PrefixChangeReason = "append"
		if parent.Spec.EffectiveConfigSHA256 != ConfigDigest(s) || parent.Spec.ToolsSHA256 != journal.Digest(tools) || parent.Spec.Policy != Policy || parent.Spec.Renderer != Renderer {
			spec.Epoch++
			spec.BaseProjectionID = ""
			spec.PrefixChangeReason = "configuration_changed"
		}
		break
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Sequence > through || e.Type != "context.summary.created" {
			continue
		}
		var d journal.SummaryData
		if err := journal.Decode(e.Data, &d); err != nil {
			return run.Prepared{}, err
		}
		if d.Through > spec.SummaryThrough {
			if len(e.Refs) != 1 || e.Refs[0].Role != "summary" || e.Refs[0].ObjectID != d.ContentID {
				return run.Prepared{}, storage.ErrIntegrity
			}
			ref := e.Refs[0]
			spec.SummaryRef = &ref
			spec.SummaryThrough = d.Through
			spec.Epoch = parentEpoch + 1
			spec.BaseProjectionID = d.ProjectionID
			spec.PrefixChangeReason = "history_compressed"
		}
		break
	}
	return p.Build(ctx, s, events, tools, spec)
}

func ConfigDigest(s run.Snapshot) string {
	return journal.Digest(struct {
		Model         run.ModelConfig
		Definition    string
		Input, Output int
		Compression   string
	}{s.Definition.Model, s.DefinitionRef.SHA256, s.Definition.MaxInputTokens, s.Definition.OutputTokens, s.Definition.Compression})
}
func (p *Projector) readJSON(ctx context.Context, s run.Snapshot, id string, v any) error {
	raw, err := p.Cache.Read(ctx, p.Content, s.ActorID, s.SpaceID, id, 32<<20)
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, v) != nil {
		return storage.ErrIntegrity
	}
	return nil
}

// Build uses explicit semantic inputs. It never writes, consults a mutable view,
// reads a clock, generates a summary, or calls a model.
func (p *Projector) Build(ctx context.Context, s run.Snapshot, events []journal.Event, tools []run.ToolSpec, spec run.ProjectionSpec) (run.Prepared, error) {
	result := run.Prepared{Spec: spec, Tools: tools, Messages: []run.Message{}}
	if spec.Through < 1 || spec.Policy != Policy || (spec.Renderer != Renderer && spec.Renderer != LegacyRendererV3 && spec.Renderer != LegacyRenderer) || spec.Parser != 1 || (spec.Counter != Counter && spec.Counter != LegacyCounter) || spec.Purpose != "task" || spec.Epoch < 1 {
		return result, storage.ErrSchema
	}
	if spec.Renderer == Renderer || spec.Renderer == LegacyRendererV3 {
		// Omitted audit facts are still subject to scope and schema validation
		// when the caller supplies a full replay, before range selection.
		for _, e := range events {
			if e.Sequence > spec.Through {
				break
			}
			if e.SpaceID != s.SpaceID || e.SessionID != s.SessionID {
				return result, storage.ErrIntegrity
			}
			if err := journal.Validate(e.Proposed); err != nil {
				return result, err
			}
		}
		var err error
		events, err = selectRanges(events, spec.AuditRanges, spec.Through)
		if err != nil {
			return result, err
		}
	} else if len(spec.AuditRanges) > 0 {
		return result, storage.ErrSchema
	}
	result.Spec.Blocks = nil
	result.Spec.SourceEventIDs = []string{}
	result.Spec.OmittedEventIDs = []string{}
	result.Spec.OutputTokens = s.Definition.OutputTokens
	result.Spec.DefinitionSHA256 = s.DefinitionRef.SHA256
	result.Spec.ModelSHA256 = journal.Digest(s.Definition.Model)
	result.Spec.ToolsSHA256 = journal.Digest(tools)
	result.Spec.EffectiveConfigSHA256 = ConfigDigest(s)
	object, err := p.Content.Object(ctx, s.ActorID, s.SpaceID, s.DefinitionRef.ObjectID)
	if err != nil {
		return result, err
	}
	if object.SHA256 != s.DefinitionRef.SHA256 {
		return result, storage.ErrIntegrity
	}
	var definition run.Definition
	if err := p.readJSON(ctx, s, s.DefinitionRef.ObjectID, &definition); err != nil {
		return result, err
	}
	system := definition.Platform + "\n\n" + definition.Instructions
	if hasToolSpec(tools, run.CompactContextTool) {
		system += fmt.Sprintf("\n\nContext budget: ~%d input tokens. Use compact_context proactively at phase boundaries or when history becomes redundant, before reaching the limit. Call compact_context alone in its own step (do not batch it with other tool calls), and preserve the current goal and pending work.", Budget(s))
	}
	if len(definition.Skills) > 0 {
		names := run.SkillMountNames(definition.Skills)
		var skillsBlock strings.Builder
		skillsBlock.WriteString("\n\n<available_skills>\nUse read_file to read a skill's SKILL.md or resources on demand, and run_command to execute skill scripts. Bound skill directories are read-only.")
		for i, skill := range definition.Skills {
			mount := names[i]
			fmt.Fprintf(&skillsBlock, "\n- name=%q version=%q entry=\"$%s/%s/%s\"", mount, skill.Version, resource.SkillsDirEnv, mount, resource.SkillDocumentPath)
			if skill.Description != "" {
				fmt.Fprintf(&skillsBlock, "\n  description: %s", skill.Description)
			}
			if len(skill.Resources) > 0 {
				skillsBlock.WriteString("\n  resources:")
				for _, res := range skill.Resources {
					fmt.Fprintf(&skillsBlock, "\n  - $%s/%s/%s (%d bytes)", resource.SkillsDirEnv, mount, res.Path, res.Size)
				}
			}
		}
		skillsBlock.WriteString("\n</available_skills>")
		system += skillsBlock.String()
	}
	if len(definition.Subagents) > 0 && hasToolSpec(tools, run.SubagentTool) {
		var subBlock strings.Builder
		subBlock.WriteString("\n\n<available_subagents>\nUse run_subagent with subagent=\"<alias>\" to delegate to a pre-configured Sub-Agent, or omit subagent for a general-purpose Sub-Agent. Pass resume_id=\"<subagent_id>\" to continue a previous Sub-Agent conversation in this session.")
		for _, sub := range definition.Subagents {
			toolNames := make([]string, 0, len(sub.Tools))
			for _, t := range sub.Tools {
				if t.Name != run.AskUserTool && t.Name != "update_plan" {
					toolNames = append(toolNames, t.Name)
				}
			}
			fmt.Fprintf(&subBlock, "\n- alias=%q version=%q", sub.Alias, sub.Version)
			if len(toolNames) > 0 {
				fmt.Fprintf(&subBlock, " tools=%q", strings.Join(toolNames, ","))
			}
			if sub.Description != "" {
				fmt.Fprintf(&subBlock, "\n  description: %s", sub.Description)
			}
		}
		subBlock.WriteString("\n</available_subagents>")
		system += subBlock.String()
	}
	add := func(messages []run.Message, sources []journal.Event, reason string) {
		b := run.ContextBlock{Start: len(result.Messages), End: len(result.Messages) + len(messages), Reason: reason, EventIDs: []string{}, Refs: []storage.Ref{}, Digest: journal.Digest(messages)}
		for _, e := range sources {
			b.EventIDs = append(b.EventIDs, e.EventID)
			b.Refs = append(b.Refs, e.Refs...)
			b.Sequence = max(b.Sequence, e.Sequence)
			if e.RunID != "" {
				b.RunID = e.RunID
			}
		}
		result.Messages = append(result.Messages, messages...)
		result.Spec.Blocks = append(result.Spec.Blocks, b)
		result.Spec.SourceEventIDs = append(result.Spec.SourceEventIDs, b.EventIDs...)
	}
	instructionSources := []journal.Event{}
	statuses := map[string]string{}
	purposes := map[string]string{}
	byID := map[string]journal.Event{}
	results := map[string]journal.Event{}
	var previous int64
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if e.Sequence > spec.Through {
			break
		}
		if (spec.Renderer == LegacyRenderer && e.Sequence <= previous) || e.SpaceID != s.SpaceID || e.SessionID != s.SessionID {
			return result, storage.ErrIntegrity
		}
		previous = e.Sequence
		if err := journal.Validate(e.Proposed); err != nil {
			return result, err
		}
		byID[e.EventID] = e
		switch e.Type {
		case "session.created":
			instructionSources = append(instructionSources, e)
		case "run.created":
			if e.RunID == s.ID {
				result.Spec.EffectiveConfigEventID = e.EventID
			}
		case "run.finished":
			var d journal.FinishData
			journal.Decode(e.Data, &d)
			statuses[e.RunID] = d.Status
		case "model.attempt.started":
			var d journal.AttemptData
			journal.Decode(e.Data, &d)
			purposes[d.ID] = d.Purpose
		case "tool.execution.completed":
			var d journal.ToolData
			journal.Decode(e.Data, &d)
			if _, ok := results[d.CallID]; ok {
				return result, run.ErrProtocol
			}
			results[d.CallID] = e
		}
	}
	if s.UserEventID != "" && len(instructionSources) != 1 {
		return result, storage.ErrIntegrity
	}
	add([]run.Message{{Role: "system", Content: system}}, instructionSources, "fixed_instructions")
	result.Spec.Blocks[0].Refs = []storage.Ref{s.DefinitionRef}

	var noticeID, archivePath string
	if spec.SummaryRef != nil {
		summary, source, err := p.loadSummary(ctx, s, *spec.SummaryRef, byID)
		if err != nil {
			return result, err
		}
		if summary.Through != spec.SummaryThrough {
			return result, storage.ErrIntegrity
		}
		if summary.Scope == run.EmergencyOverflow {
			noticeID, archivePath = source.EventID, summary.ArchivePath
		}
		add([]run.Message{SummaryMessage(summary.Text)}, []journal.Event{source}, "saved_summary")
		result.Spec.Blocks[1].Refs = []storage.Ref{*spec.SummaryRef}
		result.Spec.Blocks[1].Sequence = summary.Through
	} else if spec.SummaryThrough != 0 {
		return result, storage.ErrIntegrity
	}

	used := map[string]bool{}
	var synthMsgs []syntheticToolImageMsg
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if e.Sequence > spec.Through {
			break
		}
		if e.Sequence <= spec.SummaryThrough {
			result.Spec.OmittedEventIDs = append(result.Spec.OmittedEventIDs, e.EventID)
			continue
		}
		switch e.Type {
		case "context.summary.created":
			if e.EventID == noticeID {
				add([]run.Message{OverflowNotice(archivePath)}, []journal.Event{e}, "overflow_notice")
			}
		case "user.message.accepted":
			var d journal.UserMessageData
			journal.Decode(e.Data, &d)
			raw, err := p.Cache.Read(ctx, p.Content, s.ActorID, s.SpaceID, d.ContentID, 256<<10)
			if err != nil {
				return result, err
			}
			text := string(raw)
			var imageAttachments []run.Attachment
			var otherAttachments []run.Attachment
			for _, a := range d.Attachments {
				if run.IsImageMediaType(a.MediaType) {
					imageAttachments = append(imageAttachments, a)
				} else {
					otherAttachments = append(otherAttachments, a)
				}
			}
			if len(otherAttachments) > 0 {
				list, _ := json.Marshal(otherAttachments)
				text += "\n[MASS accepted attachments: " + string(list) + "]"
			}
			userMsg := run.Message{Role: "user", Content: text}
			if len(imageAttachments) > 0 {
				parts := make([]run.ContentPart, 0, len(imageAttachments)+1)
				if text != "" {
					parts = append(parts, run.ContentPart{Type: "text", Text: text})
				}
				for _, a := range imageAttachments {
					parts = append(parts, run.ContentPart{
						Type: "image",
						Image: &run.ImagePart{
							AttachmentID: a.ID,
							Name:         a.Name,
							MediaType:    a.MediaType,
							Path:         a.Path,
							Size:         a.Size,
							Width:        a.Width,
							Height:       a.Height,
							Ref:          a.Ref,
						},
					})
				}
				userMsg.Parts = parts
			}
			messages := []run.Message{}
			if e.EventID == s.UserEventID && len(spec.MissingLocalFiles) > 0 {
				list, _ := json.Marshal(spec.MissingLocalFiles)
				paths := string(list)
				if len(paths) > ExcerptBytes {
					paths = prefix(paths, ExcerptBytes) + "…"
				}
				notice := fmt.Sprintf("[MASS workspace: %d host-local file(s) unavailable. Relative paths: %s]", len(spec.MissingLocalFiles), paths)
				messages = append(messages, run.Message{Role: "user", Content: notice})
			}
			add(append(messages, userMsg), []journal.Event{e}, "accepted_user")
		case "model.response.completed":
			var d journal.ResponseData
			journal.Decode(e.Data, &d)
			if purposes[d.AttemptID] != "task" {
				return result, storage.ErrIntegrity
			}
			var reply run.Reply
			if err := p.readJSON(ctx, s, d.ContentID, &reply); err != nil {
				return result, err
			}
			messages := []run.Message{reply.Message}
			sources := []journal.Event{e}
			missing := false
			reason := "complete_interaction"
			var stepImages []toolImageEntry
			for _, call := range reply.Message.ToolCalls {
				terminal, durable := results[call.ID]
				var raw []byte
				var td journal.ToolData
				if durable {
					journal.Decode(terminal.Data, &td)
					if terminal.RunID != e.RunID || td.ResponseEventID != e.EventID || td.Name != call.Name || used[call.ID] {
						return result, run.ErrProtocol
					}
					used[call.ID] = true
					var err error
					raw, err = p.Cache.Read(ctx, p.Content, s.ActorID, s.SpaceID, td.ContentID, 4<<20)
					if err != nil {
						return result, err
					}
					sources = append(sources, terminal)
				} else if p.ToolResult != nil {
					raw = p.ToolResult(e.RunID, call.ID)
				}
				if len(raw) == 0 {
					missing = true
					continue
				}
				if spec.Purpose == "task" {
					stepImages = append(stepImages, extractToolImages(raw, call.Name)...)
				}
				text := string(raw)
				limit := p.excerptLimit(spec.Renderer)
				if call.Name == run.SubagentTool {
					if p.SubagentExcerptBytes > 0 {
						limit = p.SubagentExcerptBytes
					} else {
						limit = run.SubagentResultExcerptBytes(0)
					}
				}
				if len(raw) > limit {
					var tr run.ToolResult
					if json.Unmarshal(raw, &tr) != nil {
						return result, storage.ErrIntegrity
					}
					excerptText := prefix(string(tr.Data), limit)
					if spec.Renderer == Renderer {
						excerptText = resource.FormatHeadTailPreview(string(tr.Data), limit, 50, fmt.Sprintf("\n... [omitted %d bytes] ...\n", max(0, len(tr.Data)-limit)))
					}
					fields := map[string]any{"status": tr.Status, "side_effect": tr.SideEffect, "error": tr.Error, "complete": tr.Complete, "excerpt": excerptText, "truncated": true}
					if len(tr.SpilledOutputs) > 0 {
						if spec.Renderer == Renderer {
							fields["spilled_outputs"] = prefixSpilledOutputPaths(tr.SpilledOutputs)
						} else {
							fields["spilled_outputs"] = tr.SpilledOutputs
						}
					}
					if call.Name == "run_code" || call.Name == "run_code_js" || call.Name == "run_code_go" {
						var data struct {
							NetworkFailure *run.NetworkFailure `json:"network_failure"`
						}
						if json.Unmarshal(tr.Data, &data) == nil && data.NetworkFailure != nil {
							fields["network_failure"] = data.NetworkFailure
						}
					}
					if durable {
						fields["original_content_id"] = td.ContentID
					}
					excerpt, _ := json.Marshal(fields)
					text = string(excerpt)
					reason = "fixed_result_excerpt"
				} else if spec.Renderer == Renderer {
					if rendered, ok := renderSpilledToolResultForModel(raw); ok {
						text = rendered
					}
				}
				native := call.NativeID
				if native == "" {
					native = call.ID
				}
				messages = append(messages, run.Message{Role: "tool", Content: text, ToolCallID: native})
			}
			if missing {
				if e.RunID == s.ID && !run.Terminal(statuses[e.RunID]) && (p.ToolResult != nil || len(sources) > 1) {
					return result, run.ErrProtocol
				}
				continue
			}
			if len(stepImages) > 0 {
				messages = append(messages, buildToolImageMessage(stepImages))
			}
			blockIdx := len(result.Spec.Blocks)
			add(messages, sources, reason)
			if len(stepImages) > 0 {
				synthMsgs = append(synthMsgs, syntheticToolImageMsg{
					blockIdx: blockIdx,
					msgIdx:   len(result.Messages) - 1,
					entries:  stepImages,
				})
			}
		case "workspace.restored":
			var d journal.RestoreData
			journal.Decode(e.Data, &d)
			// Faithful startup restores add no model-visible text. Only rollback after
			// an unsaved run changes file-state semantics.
			var snapshotSeq int64
			lost := []journal.Event{}
			for _, prior := range events {
				if prior.Sequence >= e.Sequence {
					break
				}
				if prior.Type == "workspace.snapshot.created" {
					var snapshot storage.Snapshot
					journal.Decode(prior.Data, &snapshot)
					if snapshot.ID == d.SnapshotID {
						snapshotSeq = prior.Sequence
					}
				}
			}
			for _, prior := range events {
				if prior.Sequence >= e.Sequence {
					break
				}
				if prior.Sequence > snapshotSeq && prior.Type == "run.finished" {
					var finish journal.FinishData
					journal.Decode(prior.Data, &finish)
					if finish.SnapshotError != "" {
						lost = append(lost, prior)
					}
				}
			}
			if len(lost) == 0 {
				continue
			}
			add([]run.Message{{Role: "user", Content: "[MASS workspace restored from snapshot " + d.SnapshotID + "; reason=" + d.Reason + ". Unsaved changes from an interrupted run may be lost.]"}}, append(lost, e), "workspace_restore")
		case "run.finished":
			var d journal.FinishData
			journal.Decode(e.Data, &d)
			if d.Status != "succeeded" {
				add([]run.Message{{Role: "user", Content: "[MASS previous run " + d.Status + "; reason=" + d.Error + ".]"}}, []journal.Event{e}, "failed_run")
			}
		}
	}
	for id, e := range results {
		if e.Sequence > spec.SummaryThrough && !used[id] {
			return result, run.ErrProtocol
		}
	}
	applyToolImageWindow(&result, synthMsgs, p.maxToolImages())
	selected := map[string]bool{}
	for _, id := range result.Spec.SourceEventIDs {
		selected[id] = true
	}
	result.Spec.OmittedEventIDs = nil
	result.Spec.Omissions = nil
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if e.Sequence > spec.Through {
			break
		}
		if !selected[e.EventID] {
			result.Spec.OmittedEventIDs = append(result.Spec.OmittedEventIDs, e.EventID)
			reason := "audit_only"
			if spec.SummaryThrough > 0 && e.Sequence <= spec.SummaryThrough {
				switch e.Type {
				case "user.message.accepted", "model.response.completed", "tool.execution.completed", "workspace.restored", "run.finished":
					reason = "covered_by_saved_summary"
				}
			}
			result.Spec.Omissions = append(result.Spec.Omissions, run.ContextOmission{EventID: e.EventID, Reason: reason})
		}
	}
	ids := []string{}
	seenIDs := map[string]bool{}
	for _, id := range result.Spec.SourceEventIDs {
		if !seenIDs[id] {
			ids = append(ids, id)
			seenIDs[id] = true
		}
	}
	result.Spec.SourceEventIDs = ids
	var cal *Calibration
	if spec.Counter == Counter {
		cal = p.Calibrate(ctx, s, events, spec.Through, result.Spec.ModelSHA256)
	}
	FinalizeWithCalibration(&result, cal)
	if !Fits(result, s) {
		return result, run.ErrOverflow
	}
	return result, nil
}

// Calibrate deterministically derives a usage anchor from the latest committed
// same-model task response up to through. If the latest task response has no
// valid usage, changed models, or fails physical density bounds, nil is returned
// so callers fall back to the conservative wire-byte upper bound.
func (p *Projector) Calibrate(ctx context.Context, s run.Snapshot, events []journal.Event, through int64, modelSHA256 string) *Calibration {
	if p == nil || p.Content == nil {
		return nil
	}
	attemptProj := map[string]string{}
	attemptPurpose := map[string]string{}
	projections := map[string]journal.ProjectionData{}
	for _, e := range events {
		if e.Sequence > through {
			break
		}
		switch e.Type {
		case "context.projected":
			var d journal.ProjectionData
			if journal.Decode(e.Data, &d) == nil {
				projections[e.EventID] = d
			}
		case "model.attempt.started":
			var d journal.AttemptData
			if journal.Decode(e.Data, &d) == nil {
				attemptProj[d.ID] = d.ProjectionEventID
				attemptPurpose[d.ID] = d.Purpose
			}
		}
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Sequence > through || e.Type != "model.response.completed" {
			continue
		}
		var d journal.ResponseData
		if journal.Decode(e.Data, &d) != nil {
			continue
		}
		if attemptPurpose[d.AttemptID] != "task" {
			continue
		}
		// Only inspect the most recent task response so stale anchors are never reused.
		if d.Usage.Input == nil || *d.Usage.Input <= 0 {
			return nil
		}
		projEventID := attemptProj[d.AttemptID]
		projData, ok := projections[projEventID]
		if !ok || projData.ContentID == "" {
			return nil
		}
		var prev run.Prepared
		if err := p.readJSON(ctx, s, projData.ContentID, &prev); err != nil {
			return nil
		}
		if prev.Spec.ModelSHA256 != modelSHA256 || prev.WireBytes <= 0 {
			return nil
		}
		actualInput := int(*d.Usage.Input)
		if prev.ImageTokens == 0 {
			ratio := float64(actualInput) / float64(prev.WireBytes)
			if ratio < minValidRatio || ratio > maxValidRatio {
				return nil
			}
			return &Calibration{
				AnchorTokens:    actualInput,
				AnchorWireBytes: prev.WireBytes,
				AnchorEpoch:     prev.Spec.Epoch,
				Ratio:           ratio,
			}
		}
		minExpected := int(float64(prev.WireBytes) * minValidRatio)
		maxExpected := int(float64(prev.WireBytes)*maxValidRatio) + prev.ImageTokens*4 + 4096
		if actualInput < minExpected || actualInput > maxExpected {
			return nil
		}
		ratio := 0.0
		if impliedText := actualInput - prev.ImageTokens; impliedText > 0 {
			r := float64(impliedText) / float64(prev.WireBytes)
			if r >= minValidRatio && r <= maxValidRatio {
				ratio = r
			}
		}
		if ratio == 0 {
			ratio = p.findPriorTextRatio(ctx, s, events[:i], attemptPurpose, attemptProj, projections, modelSHA256)
		}
		if ratio == 0 {
			ratio = defaultMultimodalTextRatio
		}
		return &Calibration{
			AnchorTokens:      actualInput,
			AnchorWireBytes:   prev.WireBytes,
			AnchorImageTokens: prev.ImageTokens,
			AnchorEpoch:       prev.Spec.Epoch,
			Ratio:             ratio,
		}
	}
	return nil
}

func (p *Projector) findPriorTextRatio(ctx context.Context, s run.Snapshot, events []journal.Event, attemptPurpose, attemptProj map[string]string, projections map[string]journal.ProjectionData, modelSHA256 string) float64 {
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Type != "model.response.completed" {
			continue
		}
		var d journal.ResponseData
		if journal.Decode(e.Data, &d) != nil || attemptPurpose[d.AttemptID] != "task" {
			continue
		}
		if d.Usage.Input == nil || *d.Usage.Input <= 0 {
			continue
		}
		projData, ok := projections[attemptProj[d.AttemptID]]
		if !ok || projData.ContentID == "" {
			continue
		}
		var prev run.Prepared
		if err := p.readJSON(ctx, s, projData.ContentID, &prev); err != nil {
			continue
		}
		if prev.Spec.ModelSHA256 != modelSHA256 {
			return 0
		}
		if prev.ImageTokens > 0 || prev.WireBytes <= 0 {
			continue
		}
		r := float64(*d.Usage.Input) / float64(prev.WireBytes)
		if r >= minValidRatio && r <= maxValidRatio {
			return r
		}
	}
	return 0
}

func hasToolSpec(tools []run.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func prefixSpilledOutputPaths(items []run.SpilledOutput) []run.SpilledOutput {
	out := make([]run.SpilledOutput, len(items))
	copy(out, items)
	for i := range out {
		if run.ValidRelativeToolOutputPath(out[i].Path) {
			out[i].Path = "$" + run.SessionDirEnv + "/" + out[i].Path
		}
	}
	return out
}

func renderSpilledToolResultForModel(raw []byte) (string, bool) {
	if !bytes.Contains(raw, []byte(`"spilled_outputs"`)) {
		return "", false
	}
	var tr run.ToolResult
	if json.Unmarshal(raw, &tr) != nil || len(tr.SpilledOutputs) == 0 {
		return "", false
	}
	tr.SpilledOutputs = prefixSpilledOutputPaths(tr.SpilledOutputs)
	out, err := json.Marshal(tr)
	if err != nil {
		return "", false
	}
	return string(out), true
}

type toolImageEntry struct {
	ToolName string
	Image    run.ImagePart
}

type syntheticToolImageMsg struct {
	blockIdx int
	msgIdx   int
	entries  []toolImageEntry
}

func extractToolImages(raw []byte, toolName string) []toolImageEntry {
	if !bytes.Contains(raw, []byte(`"images"`)) {
		return nil
	}
	var tr struct {
		Images []run.ImagePart `json:"images"`
	}
	if json.Unmarshal(raw, &tr) != nil || len(tr.Images) == 0 {
		return nil
	}
	out := make([]toolImageEntry, 0, len(tr.Images))
	for _, img := range tr.Images {
		if !run.IsImageMediaType(img.MediaType) || !storage.ValidID(img.Ref.ObjectID) {
			continue
		}
		if img.Path != "" && !run.ValidRelativeImagePath(img.Path) {
			continue
		}
		out = append(out, toolImageEntry{ToolName: toolName, Image: img})
	}
	return out
}

func buildToolImageMessage(entries []toolImageEntry) run.Message {
	var header strings.Builder
	parts := make([]run.ContentPart, 0, len(entries)+1)
	for i, entry := range entries {
		if i > 0 {
			header.WriteByte('\n')
		}
		label := entry.Image.Name
		if label == "" {
			label = entry.ToolName
		}
		if entry.Image.Width > 0 && entry.Image.Height > 0 {
			fmt.Fprintf(&header, "[MASS tool image (%s): %s (%s, %dx%d)]", entry.ToolName, label, entry.Image.MediaType, entry.Image.Width, entry.Image.Height)
		} else {
			fmt.Fprintf(&header, "[MASS tool image (%s): %s (%s)]", entry.ToolName, label, entry.Image.MediaType)
		}
	}
	text := header.String()
	parts = append(parts, run.ContentPart{Type: "text", Text: text})
	for _, entry := range entries {
		img := entry.Image
		parts = append(parts, run.ContentPart{
			Type:  "image",
			Image: &img,
		})
	}
	return run.Message{
		Role:    "user",
		Content: text,
		Parts:   parts,
	}
}

func applyToolImageWindow(result *run.Prepared, synthMsgs []syntheticToolImageMsg, limit int) {
	if len(synthMsgs) == 0 || limit <= 0 {
		return
	}
	total := 0
	for _, sm := range synthMsgs {
		total += len(sm.entries)
	}
	if total <= limit {
		return
	}
	drop := total - limit
	removed := map[int]bool{}
	dirtyBlock := map[int]bool{}
	for _, sm := range synthMsgs {
		if drop <= 0 {
			break
		}
		if drop >= len(sm.entries) {
			removed[sm.msgIdx] = true
			dirtyBlock[sm.blockIdx] = true
			drop -= len(sm.entries)
		} else {
			result.Messages[sm.msgIdx] = buildToolImageMessage(sm.entries[drop:])
			dirtyBlock[sm.blockIdx] = true
			drop = 0
		}
	}
	if len(removed) == 0 {
		for bi := range dirtyBlock {
			b := &result.Spec.Blocks[bi]
			b.Digest = journal.Digest(result.Messages[b.Start:b.End])
		}
		return
	}
	newMsgs := make([]run.Message, 0, len(result.Messages)-len(removed))
	for bi := range result.Spec.Blocks {
		b := &result.Spec.Blocks[bi]
		newStart := len(newMsgs)
		changed := dirtyBlock[bi]
		for mi := b.Start; mi < b.End; mi++ {
			if removed[mi] {
				changed = true
				continue
			}
			newMsgs = append(newMsgs, result.Messages[mi])
		}
		b.Start = newStart
		b.End = len(newMsgs)
		if changed {
			b.Digest = journal.Digest(newMsgs[b.Start:b.End])
		}
	}
	result.Messages = newMsgs
}

func prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
func Budget(s run.Snapshot) int {
	return min(s.Definition.MaxInputTokens, s.Definition.Model.ContextWindow-s.Definition.OutputTokens)
}
func Fits(p run.Prepared, s run.Snapshot) bool { return p.InputTokens <= Budget(s) }

type wireToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type modelTool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// EstimateImagePartTokens estimates the visual input tokens for one image using
// dynamic-resolution 28x28 patch tokenization with aspect-ratio-preserving
// downscaling under the provider pixel ceiling.
func EstimateImagePartTokens(img *run.ImagePart) int {
	if img == nil {
		return 0
	}
	if img.Width <= 0 || img.Height <= 0 {
		return imageFallbackTokens + imageFramingOverhead
	}
	w := float64(img.Width)
	h := float64(img.Height)
	maxPixels := float64(imageMaxHighPixels)
	if strings.EqualFold(img.Detail, "low") {
		maxPixels = float64(imageMaxLowPixels)
	}
	if pixels := w * h; pixels > maxPixels {
		scale := math.Sqrt(maxPixels / pixels)
		w *= scale
		h *= scale
	}
	patchesW := max(1, int(math.Ceil(w/imagePatchSize)))
	patchesH := max(1, int(math.Ceil(h/imagePatchSize)))
	tokens := max(imageMinPatchTokens, patchesW*patchesH)
	return tokens + imageFramingOverhead
}

func EstimateImageTokens(messages []run.Message) int {
	total := 0
	for _, m := range messages {
		for _, part := range m.Parts {
			if part.Type == "image" && part.Image != nil {
				total += EstimateImagePartTokens(part.Image)
			}
		}
	}
	return total
}

// WireBytes measures the canonical JSON byte size of the text/tool payload
// actually sent to the model provider (deduplicating ToolCalls vs Native and
// excluding provider response metadata, extra fields, historical reasoning_content,
// and image binary/base64 payloads which are accounted for separately via ImageTokens).
func WireBytes(messages []run.Message, tools []run.ToolSpec) int {
	wireTools := make([]modelTool, len(tools))
	for i, t := range tools {
		wireTools[i] = modelTool{t.Name, t.Description, t.Schema}
	}
	wireMsgs := make([]wireMessage, len(messages))
	for i, m := range messages {
		content := m.Content
		if len(m.Parts) > 0 {
			var sb strings.Builder
			for _, part := range m.Parts {
				if part.Type == "text" {
					sb.WriteString(part.Text)
				}
			}
			content = sb.String()
		}
		wm := wireMessage{Role: m.Role, Content: content, ToolCallID: m.ToolCallID}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				id := c.NativeID
				if id == "" {
					id = c.ID
				}
				wm.ToolCalls[j] = wireToolCall{ID: id, Name: c.Name, Arguments: c.Arguments}
			}
		} else if len(m.Native) > 0 {
			var native struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
				ToolCalls  []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			}
			if json.Unmarshal(m.Native, &native) == nil {
				if wm.Role == "" {
					wm.Role = native.Role
				}
				if wm.Content == "" {
					wm.Content = native.Content
				}
				if wm.ToolCallID == "" {
					wm.ToolCallID = native.ToolCallID
				}
				if len(native.ToolCalls) > 0 {
					wm.ToolCalls = make([]wireToolCall, len(native.ToolCalls))
					for j, c := range native.ToolCalls {
						wm.ToolCalls[j] = wireToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments}
					}
				}
			}
		}
		wireMsgs[i] = wm
	}
	raw, _ := json.Marshal(struct {
		Messages []wireMessage
		Tools    []modelTool
	}{wireMsgs, wireTools})
	return len(raw)
}

func clampRatio(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// EstimateNewEpoch measures a changed prefix without reuse of a prior usage anchor.
func EstimateNewEpoch(wire, images, messages int, cal *Calibration) int {
	if cal != nil && cal.Ratio >= minValidRatio && cal.Ratio <= maxValidRatio {
		rate := clampRatio(cal.Ratio*safetyFactor, crossFloorRatio, 1.0)
		return int(math.Ceil(float64(wire)*rate)) + messages*4 + 32 + images
	}
	return wire + messages*32 + 128 + images
}

func Finalize(p *run.Prepared) { FinalizeWithCalibration(p, nil) }

func FinalizeWithCalibration(p *run.Prepared, cal *Calibration) {
	tools := make([]modelTool, len(p.Tools))
	for i, t := range p.Tools {
		tools[i] = modelTool{t.Name, t.Description, t.Schema}
	}
	visible := struct {
		Messages []run.Message
		Tools    []modelTool
	}{p.Messages, tools}
	p.WireBytes = WireBytes(p.Messages, p.Tools)
	p.ImageTokens = EstimateImageTokens(p.Messages)
	if p.Spec.Counter == LegacyCounter {
		raw, _ := json.Marshal(visible)
		p.InputTokens = len(raw) + len(p.Messages)*32 + 128 + p.ImageTokens
	} else if cal != nil && cal.Ratio >= minValidRatio && cal.Ratio <= maxValidRatio && cal.AnchorEpoch > 0 && p.Spec.Epoch == cal.AnchorEpoch && p.WireBytes >= cal.AnchorWireBytes && p.ImageTokens >= cal.AnchorImageTokens {
		delta := p.WireBytes - cal.AnchorWireBytes
		deltaImages := p.ImageTokens - cal.AnchorImageTokens
		rate := clampRatio(cal.Ratio*safetyFactor, deltaFloorRatio, 1.0)
		p.InputTokens = cal.AnchorTokens + int(math.Ceil(float64(delta)*rate)) + deltaImages
	} else {
		p.InputTokens = EstimateNewEpoch(p.WireBytes, p.ImageTokens, len(p.Messages), cal)
	}
	p.ContentDigest = journal.Digest(visible)
	p.Fingerprint = journal.Digest(struct {
		Spec     run.ProjectionSpec
		Messages []run.Message
		Tools    []run.ToolSpec
	}{p.Spec, p.Messages, p.Tools})
}
