package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/projector"
)

func (p *Planner) EmergencyCompact(ctx context.Context, s run.Snapshot, failed run.Prepared) (recovered run.Prepared, err error) {
	trigger := "prepare"
	if failed.ID != "" {
		trigger = "upstream"
	}
	target := p.EmergencyTargetPercent
	if target == 0 {
		target = run.DefaultEmergencyTargetPercent
	}
	stage := "validate"
	defer func() {
		if err == nil || ctx.Err() != nil || diagnostic.Reported(err) {
			return
		}
		err = diagnostic.Failure(ctx, "context.emergency_compact_failed", err, "stage=%s trigger=%s target_percent=%d before_input=%d max_input=%d",
			stage, trigger, target, failed.InputTokens, projector.Budget(s))
	}()
	if len(failed.Spec.Blocks) < 2 {
		return run.Prepared{}, run.ErrOverflow
	}
	stage = "history"
	events, _, through, err := projector.ReadHistoryThrough(ctx, p.Journal, s, failed.Spec.Through)
	if err != nil {
		return run.Prepared{}, err
	}
	cal := p.Projector.Calibrate(ctx, s, events, through, failed.Spec.ModelSHA256).ForTrial()
	id := "overflow-" + uuid.NewString()
	path := resource.BuildToolOutputRelPath(id, "", ".txt")
	stage = "cut"
	cut, text := emergencyCut(failed, projector.Budget(s), target, cal, path)
	if cut == 0 {
		return run.Prepared{}, run.ErrOverflow
	}
	if p.ToolOutputs == nil {
		return run.Prepared{}, run.ErrUnavailable
	}
	summary := newSummary(failed, cut, run.EmergencyOverflow, text)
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
				return run.Prepared{}, err
			}
		}
	}
	data := archive.Bytes()
	truncated := false
	limit := p.ToolOutputs.MaxSpillBytes
	if limit <= 0 {
		limit = run.DefaultToolMaxSpillBytes
	}
	if int64(len(data)) > limit {
		data = []byte(resource.TruncateUTF8Prefix(string(data), int(limit)))
		truncated = true
	}
	stage = "archive"
	sp, err := p.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, id, "", data, truncated)
	if err != nil {
		return run.Prepared{}, err
	}
	summary.ArchivePath, summary.ArchiveSHA256, summary.ArchiveBytes = sp.Path, sp.SHA256, sp.Bytes
	stage = "persist"
	if err := p.saveSummary(ctx, s, summary); err != nil {
		return run.Prepared{}, err
	}
	if p.OnArchive != nil {
		p.OnArchive(sp)
	}
	stage = "prepare"
	recovered, err = p.Prepare(ctx, s)
	if err != nil {
		return run.Prepared{}, err
	}
	diagnostic.Record(ctx, "warn", "context.emergency_compacted",
		"trigger=%s target_percent=%d summarized_blocks=%d retained_blocks=%d coverage_through=%d before_input=%d after_input=%d max_input=%d epoch=%d archive_path=%s archive_bytes=%d archive_truncated=%t",
		trigger, target, cut-1, len(failed.Spec.Blocks)-cut, summary.Through, failed.InputTokens, recovered.InputTokens, projector.Budget(s), recovered.Spec.Epoch, sp.Path, sp.Bytes, sp.CaptureTruncated)
	return recovered, nil
}

// Measure the retained tail by subtraction so each original message is encoded
// only once. A nonempty block contributes one comma alongside its JSON bytes.
func emergencyCut(failed run.Prepared, budget, target int, cal *projector.Calibration, path string) (int, string) {
	limit := min(budget/8, 16<<10)
	if limit <= 0 {
		return 0, ""
	}
	failedWeight := failed.WireBytes + 4*failed.ImageTokens
	upstream := failed.ID != ""
	empty := projector.WireBytes(nil, nil)
	wire, images, count := failed.WireBytes, failed.ImageTokens, len(failed.Messages)
	notice := projector.OverflowNotice(path)
	var skeleton strings.Builder
	skeleton.WriteString("Emergency history (abridged):\n")
	blocks := failed.Spec.Blocks
	// The previous notice disappears when the replacement summary activates,
	// even if its sequence is beyond the new cut.
	for _, b := range blocks {
		if b.Reason == "overflow_notice" {
			wire -= projector.WireBytes(failed.Messages[b.Start:b.End], nil) - empty + 1
			count -= b.End - b.Start
		}
	}
	fallbackCut, fallbackText := 0, ""
	for i, b := range blocks {
		if i == 0 || b.Reason == "overflow_notice" {
			continue
		}
		msgs := failed.Messages[b.Start:b.End]
		wire -= projector.WireBytes(msgs, nil) - empty + 1
		images -= projector.EstimateImageTokens(msgs)
		count -= len(msgs)
		appendSkeleton(&skeleton, msgs, b.Reason)
		if b.Sequence <= failed.Spec.SummaryThrough {
			continue
		}
		text := resource.FormatHeadTailPreview(skeleton.String(), limit, 50, "\n...\n")
		added := []run.Message{projector.SummaryMessage(text), notice}
		trialWire := wire + projector.WireBytes(added, nil) - empty + 1
		trialWeight := trialWire + images*4
		tokens := projector.EstimateNewEpoch(trialWire, images, count+len(added), cal)
		if tokens <= budget*target/100 && (!upstream || trialWeight*100 < failedWeight*target) {
			return i + 1, text
		}
		if fallbackCut == 0 && tokens <= budget && (!upstream || trialWeight < failedWeight) {
			fallbackCut, fallbackText = i+1, text
		}
	}
	return fallbackCut, fallbackText
}

func appendSkeleton(out *strings.Builder, msgs []run.Message, reason string) {
	calls := map[string]run.Call{}
	for _, m := range msgs {
		switch m.Role {
		case "tool":
			call := calls[m.ToolCallID]
			var args struct{ Path, Pattern, Command string }
			_ = json.Unmarshal([]byte(call.Arguments), &args)
			var result struct {
				Status     string
				SideEffect string              `json:"side_effect"`
				Spilled    []run.SpilledOutput `json:"spilled_outputs"`
			}
			_ = json.Unmarshal([]byte(m.Content), &result)
			fmt.Fprintf(out, "tool %s", call.Name)
			for _, arg := range []struct{ name, value string }{{"path", args.Path}, {"pattern", args.Pattern}, {"command", args.Command}} {
				if arg.value != "" {
					fmt.Fprintf(out, " %s=%q", arg.name, resource.TruncateUTF8Prefix(arg.value, 160))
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
				fmt.Fprintf(out, "%s: %s\n", m.Role, resource.FormatHeadTailPreview(content, limit, 50, " ... "))
			}
		}
	}
}
