package context

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type spillOnlyEnv struct {
	saved []core.SpillReq
}

func (e *spillOnlyEnv) ReadFile(context.Context, core.ReadFileReq) (core.ReadFileResp, error) {
	return core.ReadFileResp{}, nil
}
func (e *spillOnlyEnv) WriteFile(context.Context, core.WriteFileReq) (core.WriteFileResp, error) {
	return core.WriteFileResp{}, nil
}
func (e *spillOnlyEnv) EditFile(context.Context, core.EditFileReq) (core.EditFileResp, error) {
	return core.EditFileResp{}, nil
}
func (e *spillOnlyEnv) Glob(context.Context, core.GlobReq) (core.GlobResp, error) {
	return core.GlobResp{}, nil
}
func (e *spillOnlyEnv) Grep(context.Context, core.GrepReq) (core.GrepResp, error) {
	return core.GrepResp{}, nil
}
func (e *spillOnlyEnv) Exec(context.Context, core.ExecReq) (core.ExecResp, error) {
	return core.ExecResp{}, nil
}
func (e *spillOnlyEnv) SaveSpill(_ context.Context, req core.SpillReq) (core.SpilledOutput, error) {
	e.saved = append(e.saved, req)
	return core.SpilledOutput{Path: "tool-outputs/" + req.CallID + ".txt", Bytes: int64(len(req.Data))}, nil
}

func TestProjectionSystemNoticeCompactionAndEmergencyOverflow(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	env := &spillOnlyEnv{}

	_ = store.Append(ctx, "s1",
		core.Record{Kind: core.RecordSystemNotice, EventID: "restore-notice", Transient: true,
			SystemNotice: &core.SystemNoticeRecord{Kind: "workspace_restore", Text: "[MASS workspace restored]"}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: strings.Repeat("alpha ", 200)}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: strings.Repeat("beta ", 200)}},
		core.Record{Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "latest question"}},
	)

	req := core.RunRequest{
		SessionID:    "s1",
		RunID:        "r1",
		SystemPrompt: "Be concise.",
		Model:        core.ModelConfig{ModelID: "m1", ContextWindow: 4000, MaxOutputTokens: 200},
		Budget:       core.BudgetConfig{MaxInputTokens: 2500, Compression: core.CompressionSummary, EmergencyTargetPercent: 70},
	}
	pl := &Planner{Store: store, Env: env, Request: req}

	failed, err := pl.Prepare(ctx)
	if !errors.Is(err, core.ErrOverflow) {
		t.Fatalf("expected ErrOverflow on oversized history, got err=%v tokens=%d", err, failed.Meta.InputTokens)
	}

	recovered, err := pl.EmergencyCompact(ctx, failed)
	if err != nil {
		t.Fatalf("emergency compact failed: %v", err)
	}
	if len(env.saved) != 1 {
		t.Fatalf("expected archived spill saved once, got %d", len(env.saved))
	}
	if recovered.Meta.InputTokens > BudgetTokens(req) {
		t.Fatalf("expected recovered tokens <= budget, got %d > %d", recovered.Meta.InputTokens, BudgetTokens(req))
	}
	foundSummary, foundNotice := false, false
	for _, m := range recovered.Messages {
		if strings.Contains(m.Content, "[MASS saved history summary]") {
			foundSummary = true
		}
		if strings.Contains(m.Content, "$MASS_SESSION_DIR/tool-outputs/") {
			foundNotice = true
		}
	}
	if !foundSummary || !foundNotice {
		t.Fatalf("expected saved summary and overflow notice in recovered context: %+v", recovered.Messages)
	}
	records, err := store.LoadHistory(ctx, req.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	summary := records[len(records)-1].ContextSummary.Summary
	if !slices.Contains(summary.Blocks[0].EventIDs, "restore-notice") || slices.Contains(summary.SourceEventIDs, "restore-notice") {
		t.Fatalf("unexpected emergency summary provenance: %+v", summary)
	}
}

func TestProjectorToolSuffixInvariants(t *testing.T) {
	ctx := context.Background()
	req := core.RunRequest{
		SessionID:    "s1",
		RunID:        "r1",
		SystemPrompt: "Be empirical.",
		Model:        core.ModelConfig{ModelID: "m1", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}
	proj := &Projector{ExcerptBytes: 128}
	// First project initial user turn to grab real ProjectionMeta for Epoch=1 preservation check.
	baseRecords := []core.Record{
		{Sequence: 1, EventID: "u1", RunID: "r1", Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "fix bug"}},
	}
	p0, err := proj.Project(ctx, req, baseRecords, nil)
	if err != nil {
		t.Fatalf("initial project: %v", err)
	}

	largeData, _ := json.Marshal(map[string]string{"output": strings.Repeat("x", 500)})
	records := append(baseRecords,
		core.Record{
			Sequence: 2,
			EventID:  "a1",
			RunID:    "r1",
			Kind:     core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step:         1,
				Status:       "succeeded",
				FinishReason: "tool_calls",
				Message: core.Message{
					Role: "assistant",
					ToolCalls: []core.ToolCall{
						{ID: "call-1", NativeID: "native-1", Name: "run_command", Arguments: `{"command":"echo hi"}`, ResponseEventID: "a1"},
					},
				},
				Projection: &p0.Meta,
			},
		},
		core.Record{
			Sequence: 3,
			EventID:  "t1",
			RunID:    "r1",
			Kind:     core.RecordToolOutcome,
			ToolOutcome: &core.ToolOutcomeRecord{
				CallID:          "call-1",
				NativeCallID:    "native-1",
				ResponseEventID: "a1",
				ToolName:        "run_command",
				Status:          "completed",
				SideEffect:      "committed",
				Complete:        true,
				Data:            largeData,
			},
		},
		core.Record{
			Sequence: 4,
			EventID:  "gate-notice-1",
			RunID:    "r1",
			Kind:     core.RecordSystemNotice,
			SystemNotice: &core.SystemNoticeRecord{
				Kind:           "gate_reminder",
				Text:           "Stop reading and run a falsification experiment.",
				AttachToCallID: "call-1",
			},
		},
	)

	p1, err := proj.Project(ctx, req, records, nil)
	if err != nil {
		t.Fatalf("project with tool suffix: %v", err)
	}
	if p1.Meta.Epoch != 1 || p1.Meta.PrefixChangeReason != "append" {
		t.Fatalf("expected Epoch=1 and PrefixChangeReason=append, got epoch=%d reason=%s", p1.Meta.Epoch, p1.Meta.PrefixChangeReason)
	}
	// Verify no standalone user message was emitted for the attached notice.
	userCount := 0
	var toolMsg core.Message
	for _, m := range p1.Messages {
		if m.Role == "user" {
			userCount++
		}
		if m.Role == "tool" {
			toolMsg = m
		}
	}
	if userCount != 1 {
		t.Fatalf("expected exactly 1 user message (no duplicate/orphan user msg), got %d", userCount)
	}
	if !strings.Contains(toolMsg.Content, "<system-reminder>\nStop reading and run a falsification experiment.\n</system-reminder>") {
		t.Fatalf("expected tool suffix appended after truncation, got: %s", toolMsg.Content)
	}
	if !strings.Contains(toolMsg.Content, `"truncated":true`) {
		t.Fatalf("expected tool output itself to be truncated while preserving suffix, got: %s", toolMsg.Content)
	}
	// Verify EventID included in the interaction ContextBlock.
	foundEventID := false
	for _, b := range p1.Meta.Blocks {
		if slices.Contains(b.EventIDs, "gate-notice-1") {
			foundEventID = true
		}
	}
	if !foundEventID {
		t.Fatalf("expected gate-notice-1 in ContextBlock.EventIDs, got blocks=%+v", p1.Meta.Blocks)
	}

	// Verify compaction invariant: when SummaryThrough covers call-1 (seq 3) and notice is after (seq 4),
	// attached notice must be silently dropped rather than rendered as an orphan user message.
	compactedRecords := append(records[:3],
		core.Record{
			Sequence: 4,
			EventID:  "sum-1",
			RunID:    "r1",
			Kind:     core.RecordContextSummary,
			ContextSummary: &core.ContextSummaryRecord{
				Summary: core.ContextSummary{
					Scope:   core.CompactAllPrior,
					Text:    "Earlier work summarized.",
					Through: 3,
				},
			},
		},
		core.Record{
			Sequence: 5,
			EventID:  "gate-notice-orphan",
			RunID:    "r1",
			Kind:     core.RecordSystemNotice,
			SystemNotice: &core.SystemNoticeRecord{
				Kind:           "gate_reminder",
				Text:           "Should be dropped when call-1 is compacted.",
				AttachToCallID: "call-1",
			},
		},
	)
	p2, err := proj.Project(ctx, req, compactedRecords, nil)
	if err != nil {
		t.Fatalf("project compacted with orphan suffix: %v", err)
	}
	for _, m := range p2.Messages {
		if strings.Contains(m.Content, "Should be dropped") {
			t.Fatalf("orphan attached notice leaked into projected messages: %+v", p2.Messages)
		}
	}
}
