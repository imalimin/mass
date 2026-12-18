package context

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
)

// EmergencyCompact trims the oldest context blocks below the target budget,
// archives the evicted messages via Environment.SaveSpill when available,
// persists an emergency ContextSummary, and re-projects cleanly.
func (p *Planner) EmergencyCompact(ctx context.Context, failed core.PreparedContext) (core.PreparedContext, error) {
	if len(failed.Meta.Blocks) < 2 {
		return core.PreparedContext{}, core.ErrOverflow
	}
	target := p.EmergencyTargetPercent
	if target <= 0 {
		target = p.Request.Budget.EmergencyTargetPercent
	}
	if target <= 0 {
		target = core.DefaultEmergencyTargetPercent
	}
	records, err := p.Store.LoadHistory(ctx, p.Request.SessionID)
	if err != nil {
		return core.PreparedContext{}, err
	}
	cal := Calibrate(records, failed.Meta.ModelSHA256).ForTrial()
	archiveID := "overflow-" + uuid.NewString()
	previewPath := core.ToolOutputDirName + "/" + archiveID + ".txt"

	cut, text := emergencyCut(failed, BudgetTokens(p.Request), target, cal, previewPath)
	if cut == 0 {
		return core.PreparedContext{}, core.ErrOverflow
	}
	summary, err := newSummary(failed, cut, core.EmergencyOverflow, text)
	if err != nil {
		return core.PreparedContext{}, err
	}

	var archive bytes.Buffer
	archive.WriteString("MASS context history (one message per line)\n")
	enc := json.NewEncoder(&archive)
	enc.SetEscapeHTML(false)
	for _, b := range summary.Blocks {
		if b.Reason == "overflow_notice" {
			continue
		}
		for _, msg := range failed.Messages[b.Start:b.End] {
			msg.Native = nil
			if err := enc.Encode(msg); err != nil {
				return core.PreparedContext{}, err
			}
		}
	}
	data := archive.Bytes()
	truncated := false
	limit := p.MaxSpillBytes
	if limit <= 0 {
		limit = core.DefaultToolMaxSpillBytes
	}
	if int64(len(data)) > limit {
		data = []byte(core.TruncateUTF8Prefix(string(data), int(limit)))
		truncated = true
	}

	if p.Env != nil {
		sp, spillErr := p.Env.SaveSpill(ctx, core.SpillReq{
			CallID:           archiveID,
			Field:            "",
			Data:             data,
			CaptureTruncated: truncated,
		})
		if spillErr == nil {
			summary.ArchivePath = sp.Path
			summary.ArchiveSHA256 = sp.SHA256
			summary.ArchiveBytes = sp.Bytes
			if p.OnArchive != nil {
				p.OnArchive(sp)
			}
		} else if !errors.Is(spillErr, core.ErrSpillUnsupported) {
			return core.PreparedContext{}, spillErr
		}
	}

	if err := p.saveSummary(ctx, summary); err != nil {
		return core.PreparedContext{}, err
	}
	return p.Prepare(ctx)
}

func emergencyCut(failed core.PreparedContext, budget, target int, cal *Calibration, path string) (int, string) {
	limit := min(budget/8, 16<<10)
	if limit <= 0 {
		return 0, ""
	}
	failedWeight := failed.Meta.WireBytes + 4*failed.Meta.ImageTokens
	upstream := failed.Meta.ID != ""
	empty := WireBytes(nil, nil)
	wire, images, count := failed.Meta.WireBytes, failed.Meta.ImageTokens, len(failed.Messages)
	notice := OverflowNotice(path)
	var skeleton strings.Builder
	skeleton.WriteString("Emergency history (abridged):\n")
	blocks := failed.Meta.Blocks
	for _, b := range blocks {
		if b.Reason == "overflow_notice" {
			wire -= WireBytes(failed.Messages[b.Start:b.End], nil) - empty + 1
			count -= b.End - b.Start
		}
	}
	fallbackCut, fallbackText := 0, ""
	for i, b := range blocks {
		if i == 0 || b.Reason == "overflow_notice" {
			continue
		}
		msgs := failed.Messages[b.Start:b.End]
		wire -= WireBytes(msgs, nil) - empty + 1
		images -= EstimateImageTokens(msgs)
		count -= len(msgs)
		appendSkeleton(&skeleton, msgs, b.Reason)
		if b.Sequence <= failed.Meta.SummaryThrough {
			continue
		}
		text := core.FormatHeadTailPreview(skeleton.String(), limit, 50, "\n...\n")
		added := []core.Message{SummaryMessage(text), notice}
		trialWire := wire + WireBytes(added, nil) - empty + 1
		trialWeight := trialWire + images*4
		tokens := EstimateNewEpoch(trialWire, images, count+len(added), cal)
		if tokens <= budget*target/100 && (!upstream || trialWeight*100 < failedWeight*target) {
			return i + 1, text
		}
		if fallbackCut == 0 && tokens <= budget && (!upstream || trialWeight < failedWeight) {
			fallbackCut, fallbackText = i+1, text
		}
	}
	return fallbackCut, fallbackText
}

func appendSkeleton(out *strings.Builder, msgs []core.Message, reason string) {
	calls := map[string]core.ToolCall{}
	for _, m := range msgs {
		switch m.Role {
		case "tool":
			call := calls[m.ToolCallID]
			var args struct{ Path, Pattern, Command string }
			_ = json.Unmarshal([]byte(call.Arguments), &args)
			var result struct {
				Status     string
				SideEffect string               `json:"side_effect"`
				Spilled    []core.SpilledOutput `json:"spilled_outputs"`
			}
			_ = json.Unmarshal([]byte(m.Content), &result)
			fmt.Fprintf(out, "tool %s", call.Name)
			for _, arg := range []struct{ name, value string }{{"path", args.Path}, {"pattern", args.Pattern}, {"command", args.Command}} {
				if arg.value != "" {
					fmt.Fprintf(out, " %s=%q", arg.name, core.TruncateUTF8Prefix(arg.value, 160))
				}
			}
			fmt.Fprintf(out, " status=%s side_effect=%s", result.Status, result.SideEffect)
			for _, sp := range result.Spilled {
				fmt.Fprintf(out, " %s", sp.Path)
			}
			out.WriteByte('\n')
		default:
			for _, c := range m.ToolCalls {
				id := c.NativeID
				if id == "" {
					id = c.ID
				}
				calls[id] = c
			}
			content, limit := m.Content, 4096
			if reason == "saved_summary" {
				limit = 16 << 10
			} else if m.Role == "assistant" {
				limit = 800
				var native struct {
					Reasoning string `json:"reasoning_content"`
				}
				if len(m.Native) > 0 && json.Unmarshal(m.Native, &native) == nil && native.Reasoning != "" {
					content = strings.TrimSpace(native.Reasoning + "\n" + content)
				}
			}
			if content != "" {
				fmt.Fprintf(out, "%s: %s\n", m.Role, core.FormatHeadTailPreview(content, limit, 50, " ... "))
			}
		}
	}
}
