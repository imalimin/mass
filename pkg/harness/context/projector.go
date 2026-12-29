// Package context projects canonical RunStore records into model-ready messages,
// calibrates token counts against provider usage anchors, and performs proactive
// and emergency history compaction.
package context

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/imalimin/mass/pkg/harness/core"
)

const (
	Policy = "tool-summary-v1"

	minValidRatio              = 0.15
	maxValidRatio              = 1.25
	deltaFloorRatio            = 0.35
	crossFloorRatio            = 0.30
	defaultMultimodalTextRatio = 0.50
	safetyFactor               = 1.15

	imagePatchSize       = 28
	imageMaxHighPixels   = 4014080
	imageMaxLowPixels    = 1048576
	imageMinPatchTokens  = 64
	imageFallbackTokens  = 1369
	imageFramingOverhead = 32
)

// Calibration captures the latest valid same-model task usage anchor observed
// in committed AssistantStep records.
type Calibration struct {
	AnchorTokens      int
	AnchorWireBytes   int
	AnchorImageTokens int
	AnchorEpoch       int
	Ratio             float64
}

func (c *Calibration) ForTrial() *Calibration {
	if c == nil {
		return nil
	}
	cp := *c
	cp.AnchorEpoch = 0
	return &cp
}

// BudgetTokens returns the effective input token ceiling for req.
func BudgetTokens(req core.RunRequest) int {
	maxIn := req.Budget.MaxInputTokens
	win := req.Model.ContextWindow - req.Model.MaxOutputTokens
	switch {
	case maxIn > 0 && win > 0:
		return min(maxIn, win)
	case maxIn > 0:
		return maxIn
	case win > 0:
		return win
	default:
		return 128000
	}
}

// SummaryMessage wraps a saved summary into the standard synthetic user message.
func SummaryMessage(text string) core.Message {
	return core.Message{Role: "user", Content: "[MASS saved history summary]\n" + text}
}

// OverflowNotice produces the synthetic notice pointing to an archived emergency history file.
func OverflowNotice(relPath string) core.Message {
	if core.ValidRelativeToolOutputPath(relPath) {
		relPath = "$" + core.SessionDirEnv + "/" + relPath
	}
	return core.Message{
		Role:    "user",
		Content: fmt.Sprintf("[MASS context notice: Earlier conversation history was automatically compacted due to context overflow. Full archived history is saved at %s — inspect it on demand with read_file or grep if needed.]", relPath),
	}
}

// Projector deterministically renders RunStore records into a PreparedContext.
type Projector struct {
	ExcerptBytes         int
	SubagentExcerptBytes int
	MaxToolImages        int
	ReasoningPolicy      string
}

func (p *Projector) effectiveReasoningPolicy(req core.RunRequest) string {
	policy := strings.ToLower(strings.TrimSpace(req.Budget.ReasoningPolicy))
	if policy == "" && p != nil {
		policy = strings.ToLower(strings.TrimSpace(p.ReasoningPolicy))
	}
	if policy == "" {
		return core.DefaultReasoningPolicy
	}
	return policy
}

func (p *Projector) maxToolImages(req core.RunRequest) int {
	if req.Budget.MaxToolImages > 0 {
		return req.Budget.MaxToolImages
	}
	if p != nil && p.MaxToolImages > 0 {
		return p.MaxToolImages
	}
	return core.DefaultMaxToolImages
}

func (p *Projector) excerptLimit() int {
	if p != nil && p.ExcerptBytes > 0 {
		return p.ExcerptBytes
	}
	return core.DefaultToolContextExcerptBytes
}

func (p *Projector) subagentExcerptLimit() int {
	if p != nil && p.SubagentExcerptBytes > 0 {
		return p.SubagentExcerptBytes
	}
	return core.SubagentResultExcerptBytes(0)
}

func configDigest(req core.RunRequest, tools []core.ToolSpec, reasoningPolicy string, maxToolImages int) string {
	return core.Digest(struct {
		Model           core.ModelConfig
		Prompt          string
		Input           int
		Output          int
		Compression     string
		ReasoningPolicy string
		MaxToolImages   int `json:",omitempty"`
		ToolsSHA        string
	}{
		Model:           req.Model,
		Prompt:          req.PlatformPrompt + "\n" + req.SystemPrompt,
		Input:           req.Budget.MaxInputTokens,
		Output:          req.Model.MaxOutputTokens,
		Compression:     req.Budget.Compression,
		ReasoningPolicy: reasoningPolicy,
		MaxToolImages:   maxToolImages,
		ToolsSHA:        core.Digest(tools),
	})
}

// Project builds a deterministic PreparedContext from records and checks the token budget.
func (p *Projector) Project(ctx context.Context, req core.RunRequest, records []core.Record, tools []core.ToolSpec) (core.PreparedContext, error) {
	if err := ctx.Err(); err != nil {
		return core.PreparedContext{}, err
	}
	var through int64
	if len(records) > 0 {
		through = records[len(records)-1].Sequence
		if through == 0 {
			through = int64(len(records))
		}
	}

	reasoningPolicy := p.effectiveReasoningPolicy(req)
	stripCrossTurn := reasoningPolicy != core.ReasoningPolicyPreserveAll
	maxToolImages := p.maxToolImages(req)

	modelSHA := core.Digest(req.Model)
	toolsSHA := core.Digest(tools)
	effSHA := configDigest(req, tools, reasoningPolicy, maxToolImages)

	meta := core.ProjectionMeta{
		Purpose:            "task",
		Through:            through,
		Epoch:              1,
		PrefixChangeReason: "initial",
		ModelSHA256:        modelSHA,
		ToolsSHA256:        toolsSHA,
		EffectiveConfigSHA: effSHA,
	}

	// Recover previous projection epoch/summary metadata from the latest AssistantStep.
	parentEpoch := 1
	lastPrevRunID := ""
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind == core.RecordAssistantStep && r.AssistantStep != nil && r.AssistantStep.Projection != nil {
			prev := r.AssistantStep.Projection
			lastPrevRunID = r.RunID
			meta.ParentID = prev.ID
			parentEpoch = max(1, prev.Epoch)
			meta.Epoch = parentEpoch
			meta.SummaryThrough = prev.SummaryThrough
			meta.PrefixChangeReason = "append"
			if prev.EffectiveConfigSHA != effSHA || prev.ToolsSHA256 != toolsSHA {
				meta.Epoch++
				meta.PrefixChangeReason = "configuration_changed"
			}
			break
		}
	}

	// Pick the latest ContextSummary covering beyond SummaryThrough.
	var activeSummary *core.Record
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind == core.RecordContextSummary && r.ContextSummary != nil {
			if r.ContextSummary.Summary.Through >= meta.SummaryThrough {
				activeSummary = &records[i]
				if r.ContextSummary.Summary.Through > meta.SummaryThrough {
					meta.SummaryThrough = r.ContextSummary.Summary.Through
					meta.Epoch = parentEpoch + 1
					meta.PrefixChangeReason = "history_compressed"
				}
			}
			break
		}
	}

	result := core.PreparedContext{
		Meta:     meta,
		Tools:    tools,
		Messages: []core.Message{},
	}

	system := buildSystemPrompt(req, tools)
	addBlock := func(msgs []core.Message, ids []string, seq int64, runID, reason string) {
		b := core.ContextBlock{
			Start:    len(result.Messages),
			End:      len(result.Messages) + len(msgs),
			EventIDs: ids,
			Digest:   core.Digest(msgs),
			Reason:   reason,
			RunID:    runID,
			Sequence: seq,
		}
		result.Messages = append(result.Messages, msgs...)
		result.Meta.Blocks = append(result.Meta.Blocks, b)
	}

	addBlock([]core.Message{{Role: "system", Content: system}}, nil, 0, "", "fixed_instructions")

	var noticeEventID, archivePath string
	if activeSummary != nil {
		sm := activeSummary.ContextSummary.Summary
		if sm.Scope == core.EmergencyOverflow {
			noticeEventID = activeSummary.EventID
			archivePath = sm.ArchivePath
		}
		addBlock([]core.Message{SummaryMessage(sm.Text)}, []string{activeSummary.EventID}, sm.Through, activeSummary.RunID, "saved_summary")
	}

	// Index ToolOutcome records by CallID for O(1) pairing with AssistantStep ToolCalls,
	// and pre-index ToolSuffix SystemNotices attached to specific CallIDs.
	outcomesByCall := make(map[string]core.Record)
	toolSuffixByCall := make(map[string][]core.Record)
	for idx, r := range records {
		seq := recordSeq(r, idx)
		if seq <= meta.SummaryThrough {
			continue
		}
		if r.Transient && result.SummarySources == nil {
			result.SummarySources = make(map[string]int64)
		}
		if r.Kind == core.RecordToolOutcome && r.ToolOutcome != nil {
			outcomesByCall[r.ToolOutcome.CallID] = r
		}
		if r.Kind == core.RecordSystemNotice && r.SystemNotice != nil && r.SystemNotice.AttachToCallID != "" {
			toolSuffixByCall[r.SystemNotice.AttachToCallID] = append(toolSuffixByCall[r.SystemNotice.AttachToCallID], r)
		}
	}

	var synthMsgs []syntheticToolImageMsg
	strippedPrevRun := false
	for idx, r := range records {
		if err := ctx.Err(); err != nil {
			return core.PreparedContext{}, err
		}
		seq := recordSeq(r, idx)
		if seq <= meta.SummaryThrough {
			continue
		}
		if result.SummarySources != nil && !r.Transient && r.EventID != "" {
			result.SummarySources[r.EventID] = seq
		}
		switch r.Kind {
		case core.RecordContextSummary:
			if r.EventID != "" && r.EventID == noticeEventID {
				addBlock([]core.Message{OverflowNotice(archivePath)}, []string{r.EventID}, seq, r.RunID, "overflow_notice")
			}
		case core.RecordSystemNotice:
			// Notices targeting a ToolCallID are rendered as ToolSuffix on that tool message
			// (or dropped automatically if that tool call was compacted out by SummaryThrough).
			if r.SystemNotice != nil && r.SystemNotice.AttachToCallID != "" {
				continue
			}
			if r.SystemNotice != nil && r.SystemNotice.Text != "" {
				reason := r.SystemNotice.Kind
				if reason == "" {
					reason = "system_notice"
				}
				addBlock([]core.Message{{Role: "user", Content: r.SystemNotice.Text}}, []string{r.EventID}, seq, r.RunID, reason)
			}
		case core.RecordUserTurn:
			if r.UserTurn == nil {
				continue
			}
			u := r.UserTurn
			text := u.Text
			if len(u.Attachments) > 0 {
				list, _ := json.Marshal(u.Attachments)
				text += "\n[MASS accepted attachments: " + string(list) + "]"
			}
			userMsg := core.Message{Role: "user", Content: text}
			if len(u.Images) > 0 {
				parts := make([]core.ContentPart, 0, len(u.Images)+1)
				if text != "" {
					parts = append(parts, core.ContentPart{Type: "text", Text: text})
				}
				for _, img := range u.Images {
					imgCopy := img
					parts = append(parts, core.ContentPart{Type: "image", Image: &imgCopy})
				}
				userMsg.Parts = parts
			}
			addBlock([]core.Message{userMsg}, []string{r.EventID}, seq, r.RunID, "accepted_user")
		case core.RecordAssistantStep:
			if r.AssistantStep == nil || r.AssistantStep.Status != "succeeded" {
				continue
			}
			step := r.AssistantStep
			msg := step.Message
			stepStripped := false
			if stripCrossTurn && req.RunID != "" && r.RunID != "" && r.RunID != req.RunID && len(msg.Native) > 0 {
				if stripped, changed := stripNativeReasoning(msg.Native); changed {
					msg.Native = stripped
					stepStripped = true
				}
			}
			msgs := []core.Message{msg}
			ids := []string{r.EventID}
			maxSeq := seq
			missing := false
			reason := "complete_interaction"
			var stepImages []toolImageEntry

			for _, call := range step.Message.ToolCalls {
				outRec, ok := outcomesByCall[call.ID]
				if !ok || outRec.ToolOutcome == nil {
					missing = true
					continue
				}
				out := outRec.ToolOutcome
				ids = append(ids, outRec.EventID)
				if outRec.Sequence > maxSeq {
					maxSeq = outRec.Sequence
				}
				for _, img := range out.Images {
					if core.IsImageMediaType(img.MediaType) && img.Ref.ID != "" && (img.Path == "" || core.ValidRelativeImagePath(img.Path)) {
						stepImages = append(stepImages, toolImageEntry{ToolName: call.Name, Image: img})
					}
				}
				rendered, truncated := p.renderToolOutcome(call.Name, *out)
				if truncated {
					reason = "fixed_result_excerpt"
				}
				if suffixes := toolSuffixByCall[call.ID]; len(suffixes) > 0 {
					var sb strings.Builder
					sb.WriteString(rendered)
					for _, sr := range suffixes {
						if sr.EventID != "" {
							ids = append(ids, sr.EventID)
						}
						if sr.Sequence > maxSeq {
							maxSeq = sr.Sequence
						}
						if sr.SystemNotice == nil {
							continue
						}
						text := strings.TrimSpace(sr.SystemNotice.Text)
						if text == "" {
							continue
						}
						sb.WriteString("\n\n")
						if strings.HasPrefix(text, "<system-reminder") {
							sb.WriteString(text)
						} else {
							sb.WriteString("<system-reminder>\n")
							sb.WriteString(text)
							sb.WriteString("\n</system-reminder>")
						}
					}
					rendered = sb.String()
				}
				nativeID := call.NativeID
				if nativeID == "" {
					nativeID = call.ID
				}
				msgs = append(msgs, core.Message{
					Role:       "tool",
					Content:    rendered,
					ToolCallID: nativeID,
				})
			}
			if missing {
				if r.RunID == req.RunID && len(step.Message.ToolCalls) > 0 {
					return core.PreparedContext{}, core.ErrProtocol
				}
				continue
			}
			if stepStripped && lastPrevRunID != "" && r.RunID == lastPrevRunID {
				strippedPrevRun = true
			}
			if len(stepImages) > 0 {
				msgs = append(msgs, buildToolImageMessage(stepImages))
			}
			blockIdx := len(result.Meta.Blocks)
			addBlock(msgs, ids, maxSeq, r.RunID, reason)
			if len(stepImages) > 0 {
				synthMsgs = append(synthMsgs, syntheticToolImageMsg{
					blockIdx: blockIdx,
					msgIdx:   len(result.Messages) - 1,
					entries:  stepImages,
				})
			}
		}
	}

	if strippedPrevRun && result.Meta.PrefixChangeReason == "append" {
		result.Meta.Epoch = parentEpoch + 1
		result.Meta.PrefixChangeReason = "reasoning_stripped"
	}

	if applyToolImageWindow(&result, synthMsgs, maxToolImages) && result.Meta.PrefixChangeReason == "append" {
		result.Meta.Epoch = parentEpoch + 1
		result.Meta.PrefixChangeReason = "tool_images_evicted"
	}
	cal := Calibrate(records, modelSHA)
	FinalizeWithCalibration(&result, cal)
	if result.Meta.InputTokens > BudgetTokens(req) {
		return result, core.ErrOverflow
	}
	return result, nil
}

func recordSeq(r core.Record, idx int) int64 {
	if r.Sequence > 0 {
		return r.Sequence
	}
	return int64(idx + 1)
}

func (p *Projector) renderToolOutcome(toolName string, out core.ToolOutcomeRecord) (string, bool) {
	tr := core.ToolResult{
		CallID:         out.CallID,
		Status:         out.Status,
		Data:           out.Data,
		Error:          out.Error,
		SideEffect:     out.SideEffect,
		Complete:       out.Complete,
		Truncated:      out.Truncated,
		SpilledOutputs: prefixSpilledOutputPaths(out.SpilledOutputs),
		Images:         out.Images,
	}
	raw, _ := json.Marshal(tr)
	limit := p.excerptLimit()
	if toolName == core.SubagentTool {
		limit = p.subagentExcerptLimit()
	}
	if len(raw) <= limit {
		return string(raw), false
	}
	excerptText := core.FormatHeadTailPreview(string(out.Data), limit, 50, fmt.Sprintf("\n... [omitted %d bytes] ...\n", max(0, len(out.Data)-limit)))
	fields := map[string]any{
		"status":      out.Status,
		"side_effect": out.SideEffect,
		"error":       out.Error,
		"complete":    out.Complete,
		"excerpt":     excerptText,
		"truncated":   true,
	}
	if len(tr.SpilledOutputs) > 0 {
		fields["spilled_outputs"] = tr.SpilledOutputs
	}
	excerpt, _ := json.Marshal(fields)
	return string(excerpt), true
}

func prefixSpilledOutputPaths(items []core.SpilledOutput) []core.SpilledOutput {
	if len(items) == 0 {
		return nil
	}
	out := make([]core.SpilledOutput, len(items))
	copy(out, items)
	for i := range out {
		if core.ValidRelativeToolOutputPath(out[i].Path) {
			out[i].Path = "$" + core.SessionDirEnv + "/" + out[i].Path
		}
	}
	return out
}

func buildSystemPrompt(req core.RunRequest, tools []core.ToolSpec) string {
	platform := req.PlatformPrompt
	if platform == "" {
		platform = core.FormatPlatformInstructions(req.Budget.ContextExcerptBytes)
	}
	system := platform
	if req.SystemPrompt != "" {
		system += "\n\n" + req.SystemPrompt
	}
	if hasTool(tools, core.CompactContextTool) {
		system += fmt.Sprintf("\n\nContext budget: ~%d input tokens. Use compact_context proactively at phase boundaries or when history becomes redundant, before reaching the limit. Call compact_context alone in its own step (do not batch it with other tool calls), and preserve the current goal and pending work.", BudgetTokens(req))
	}
	if len(req.Skills) > 0 {
		names := core.SkillMountNames(req.Skills)
		var b strings.Builder
		b.WriteString("\n\n<available_skills>\nUse read_file to read a skill's SKILL.md on demand")
		hasGlob := hasTool(tools, "glob")
		hasGrep := hasTool(tools, "grep")
		switch {
		case hasGlob && hasGrep:
			fmt.Fprintf(&b, ", glob/grep to discover files under \"$%s/<skill>\"", core.SkillsDirEnv)
		case hasGlob:
			fmt.Fprintf(&b, ", glob to discover files under \"$%s/<skill>\"", core.SkillsDirEnv)
		case hasGrep:
			fmt.Fprintf(&b, ", grep to search files under \"$%s/<skill>\"", core.SkillsDirEnv)
		}
		b.WriteString(", and run_command to execute skill scripts. Bound skill directories are read-only.")
		for i, skill := range req.Skills {
			mount := names[i]
			fmt.Fprintf(&b, "\n- name=%q version=%q entry=\"$%s/%s/%s\"", mount, skill.Version, core.SkillsDirEnv, mount, core.SkillDocumentPath)
			if skill.Description != "" {
				fmt.Fprintf(&b, "\n  description: %s", skill.Description)
			}
		}
		b.WriteString("\n</available_skills>")
		system += b.String()
	}
	if len(req.Subagents) > 0 && hasTool(tools, core.SubagentTool) {
		var b strings.Builder
		b.WriteString("\n\n<available_subagents>\nUse run_subagent with subagent=\"<alias>\" to delegate to a pre-configured Sub-Agent, or omit subagent for a general-purpose Sub-Agent. Pass resume_id=\"<subagent_id>\" to continue a previous Sub-Agent conversation in this session.")
		for _, sub := range req.Subagents {
			fmt.Fprintf(&b, "\n- alias=%q version=%q", sub.Alias, sub.Version)
			if len(sub.Tools) > 0 {
				fmt.Fprintf(&b, " tools=%q", strings.Join(sub.Tools, ","))
			}
			if sub.Description != "" {
				fmt.Fprintf(&b, "\n  description: %s", sub.Description)
			}
		}
		b.WriteString("\n</available_subagents>")
		system += b.String()
	}
	return system
}

func hasTool(tools []core.ToolSpec, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// Calibrate derives a dynamic token density anchor from the latest succeeded same-model AssistantStep.
func Calibrate(records []core.Record, modelSHA256 string) *Calibration {
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind != core.RecordAssistantStep || r.AssistantStep == nil || r.AssistantStep.Status != "succeeded" {
			continue
		}
		step := r.AssistantStep
		if step.Usage.Input == nil || *step.Usage.Input <= 0 || step.Projection == nil {
			return nil
		}
		prev := step.Projection
		if prev.ModelSHA256 != modelSHA256 || prev.WireBytes <= 0 {
			return nil
		}
		actualInput := int(*step.Usage.Input)
		if prev.ImageTokens == 0 {
			ratio := float64(actualInput) / float64(prev.WireBytes)
			if ratio < minValidRatio || ratio > maxValidRatio {
				return nil
			}
			return &Calibration{
				AnchorTokens:    actualInput,
				AnchorWireBytes: prev.WireBytes,
				AnchorEpoch:     prev.Epoch,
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
			ratio = findPriorTextRatio(records[:i], modelSHA256)
		}
		if ratio == 0 {
			ratio = defaultMultimodalTextRatio
		}
		return &Calibration{
			AnchorTokens:      actualInput,
			AnchorWireBytes:   prev.WireBytes,
			AnchorImageTokens: prev.ImageTokens,
			AnchorEpoch:       prev.Epoch,
			Ratio:             ratio,
		}
	}
	return nil
}

func findPriorTextRatio(records []core.Record, modelSHA256 string) float64 {
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		if r.Kind != core.RecordAssistantStep || r.AssistantStep == nil || r.AssistantStep.Status != "succeeded" {
			continue
		}
		step := r.AssistantStep
		if step.Usage.Input == nil || *step.Usage.Input <= 0 || step.Projection == nil {
			continue
		}
		if step.Projection.ModelSHA256 != modelSHA256 {
			return 0
		}
		if step.Projection.ImageTokens > 0 || step.Projection.WireBytes <= 0 {
			continue
		}
		ratio := float64(*step.Usage.Input) / float64(step.Projection.WireBytes)
		if ratio >= minValidRatio && ratio <= maxValidRatio {
			return ratio
		}
	}
	return 0
}

type toolImageEntry struct {
	ToolName string
	Image    core.ImagePart
}

type syntheticToolImageMsg struct {
	blockIdx int
	msgIdx   int
	entries  []toolImageEntry
}

func buildToolImageMessage(entries []toolImageEntry) core.Message {
	var header strings.Builder
	parts := make([]core.ContentPart, 0, len(entries)+1)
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
	parts = append(parts, core.ContentPart{Type: "text", Text: text})
	for _, entry := range entries {
		img := entry.Image
		parts = append(parts, core.ContentPart{Type: "image", Image: &img})
	}
	return core.Message{Role: "user", Content: text, Parts: parts}
}

func applyToolImageWindow(result *core.PreparedContext, synthMsgs []syntheticToolImageMsg, limit int) bool {
	if len(synthMsgs) == 0 || limit <= 0 {
		return false
	}
	total := 0
	for _, sm := range synthMsgs {
		total += len(sm.entries)
	}
	if total <= limit {
		return false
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
			b := &result.Meta.Blocks[bi]
			b.Digest = core.Digest(result.Messages[b.Start:b.End])
		}
		return true
	}
	newMsgs := make([]core.Message, 0, len(result.Messages)-len(removed))
	for bi := range result.Meta.Blocks {
		b := &result.Meta.Blocks[bi]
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
			b.Digest = core.Digest(newMsgs[b.Start:b.End])
		}
	}
	result.Messages = newMsgs
	return true
}

// EstimateImagePartTokens estimates visual input tokens using 28x28 dynamic patch scaling.
func EstimateImagePartTokens(img *core.ImagePart) int {
	if img == nil {
		return 0
	}
	if img.Width <= 0 || img.Height <= 0 {
		return imageFallbackTokens + imageFramingOverhead
	}
	w, h := float64(img.Width), float64(img.Height)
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
	return max(imageMinPatchTokens, patchesW*patchesH) + imageFramingOverhead
}

// EstimateImageTokens sums visual token estimates across all image parts.
func EstimateImageTokens(messages []core.Message) int {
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

type wireToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// stripNativeReasoning removes reasoning fields from a provider-native assistant
// message JSON payload while keeping role, content, tool_calls, and other fields intact.
func stripNativeReasoning(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, true
	}
	var proto string
	if pRaw, ok := obj["protocol"]; ok && json.Unmarshal(pRaw, &proto) == nil && proto == "responses" {
		itemsRaw, ok := obj["items"]
		if !ok {
			return raw, false
		}
		var items []json.RawMessage
		if err := json.Unmarshal(itemsRaw, &items); err != nil {
			return nil, true
		}
		kept := make([]json.RawMessage, 0, len(items))
		removed := false
		for _, item := range items {
			var meta struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(item, &meta) == nil && meta.Type == "reasoning" {
				removed = true
				continue
			}
			kept = append(kept, item)
		}
		if !removed {
			return raw, false
		}
		if len(kept) == 0 {
			return nil, true
		}
		stripped, err := json.Marshal(struct {
			Protocol string            `json:"protocol"`
			Items    []json.RawMessage `json:"items"`
		}{Protocol: "responses", Items: kept})
		if err != nil {
			return nil, true
		}
		return stripped, true
	}
	changed := false
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if _, ok := obj[key]; ok {
			delete(obj, key)
			changed = true
		}
	}
	if extraRaw, ok := obj["extra"]; ok {
		var extra map[string]json.RawMessage
		if err := json.Unmarshal(extraRaw, &extra); err == nil && extra != nil {
			extraChanged := false
			for _, key := range []string{"ark-reasoning-content", "reasoning_content"} {
				if _, exists := extra[key]; exists {
					delete(extra, key)
					extraChanged = true
				}
			}
			if extraChanged {
				changed = true
				if len(extra) == 0 {
					delete(obj, "extra")
				} else if enc, err := json.Marshal(extra); err == nil {
					obj["extra"] = enc
				}
			}
		}
	}
	if !changed {
		return raw, false
	}
	stripped, err := json.Marshal(obj)
	if err != nil {
		return nil, true
	}
	return stripped, true
}

// extractNativeReasoning extracts retained reasoning text from a provider-native
// message payload so WireBytes accounts for intra-turn reasoning sent over the wire.
func extractNativeReasoning(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Protocol         string            `json:"protocol"`
		Items            []json.RawMessage `json:"items"`
		ReasoningContent string            `json:"reasoning_content"`
		Reasoning        string            `json:"reasoning"`
		Extra            struct {
			ArkReasoningContent string `json:"ark-reasoning-content"`
			ReasoningContent    string `json:"reasoning_content"`
		} `json:"extra"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	if obj.Protocol == "responses" && len(obj.Items) > 0 {
		var b strings.Builder
		for _, item := range obj.Items {
			var rItem struct {
				Type             string `json:"type"`
				EncryptedContent string `json:"encrypted_content"`
				Summary          []struct {
					Text string `json:"text"`
				} `json:"summary"`
			}
			if json.Unmarshal(item, &rItem) != nil || rItem.Type != "reasoning" {
				continue
			}
			for _, s := range rItem.Summary {
				if s.Text != "" {
					b.WriteString(s.Text)
				}
			}
			if rItem.EncryptedContent != "" {
				b.WriteString(rItem.EncryptedContent)
			}
		}
		return b.String()
	}
	switch {
	case obj.ReasoningContent != "":
		return obj.ReasoningContent
	case obj.Reasoning != "":
		return obj.Reasoning
	case obj.Extra.ArkReasoningContent != "":
		return obj.Extra.ArkReasoningContent
	case obj.Extra.ReasoningContent != "":
		return obj.Extra.ReasoningContent
	default:
		return ""
	}
}

type wireMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type modelTool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// WireBytes measures canonical JSON wire bytes of text, retained reasoning, and tool definitions.
func WireBytes(messages []core.Message, tools []core.ToolSpec) int {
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
		wm := wireMessage{
			Role:             m.Role,
			Content:          content,
			ReasoningContent: extractNativeReasoning(m.Native),
			ToolCallID:       m.ToolCallID,
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				id := c.NativeID
				if id == "" {
					id = c.ID
				}
				wm.ToolCalls[j] = wireToolCall{ID: id, Name: c.Name, Arguments: core.SanitizeToolArguments(c.Arguments)}
			}
		}
		wireMsgs[i] = wm
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Messages []wireMessage
		Tools    []modelTool
	}{wireMsgs, wireTools})
	return max(0, buf.Len()-1)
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

// EstimateNewEpoch estimates input tokens for a changed prefix without same-epoch anchor reuse.
func EstimateNewEpoch(wire, images, messages int, cal *Calibration) int {
	if cal != nil && cal.Ratio >= minValidRatio && cal.Ratio <= maxValidRatio {
		rate := clampRatio(cal.Ratio*safetyFactor, crossFloorRatio, 1.0)
		return int(math.Ceil(float64(wire)*rate)) + messages*4 + 32 + images
	}
	return wire + messages*32 + 128 + images
}

// FinalizeWithCalibration computes WireBytes, ImageTokens, InputTokens, ContentDigest, and Fingerprint.
func FinalizeWithCalibration(p *core.PreparedContext, cal *Calibration) {
	tools := make([]modelTool, len(p.Tools))
	for i, t := range p.Tools {
		tools[i] = modelTool{t.Name, t.Description, t.Schema}
	}
	visible := struct {
		Messages []core.Message
		Tools    []modelTool
	}{p.Messages, tools}
	p.Meta.WireBytes = WireBytes(p.Messages, p.Tools)
	p.Meta.ImageTokens = EstimateImageTokens(p.Messages)
	if cal != nil && cal.Ratio >= minValidRatio && cal.Ratio <= maxValidRatio && cal.AnchorEpoch > 0 && p.Meta.Epoch == cal.AnchorEpoch && p.Meta.WireBytes >= cal.AnchorWireBytes && p.Meta.ImageTokens >= cal.AnchorImageTokens {
		delta := p.Meta.WireBytes - cal.AnchorWireBytes
		deltaImages := p.Meta.ImageTokens - cal.AnchorImageTokens
		rate := clampRatio(cal.Ratio*safetyFactor, deltaFloorRatio, 1.0)
		p.Meta.InputTokens = cal.AnchorTokens + int(math.Ceil(float64(delta)*rate)) + deltaImages
	} else {
		p.Meta.InputTokens = EstimateNewEpoch(p.Meta.WireBytes, p.Meta.ImageTokens, len(p.Messages), cal)
	}
	p.Meta.ContentDigest = core.Digest(visible)
	p.Meta.Fingerprint = core.Digest(struct {
		Meta     core.ProjectionMeta
		Messages []core.Message
		Tools    []core.ToolSpec
	}{p.Meta, p.Messages, p.Tools})
}
