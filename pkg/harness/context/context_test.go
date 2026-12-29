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

func TestStripNativeReasoning(t *testing.T) {
	t.Run("openai_and_ark_fields_stripped", func(t *testing.T) {
		raw := json.RawMessage(`{"role":"assistant","content":"answer","reasoning_content":"deep thought","reasoning":"alt","tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}],"extra":{"ark-reasoning-content":"ark thought","keep":"yes"}}`)
		stripped, changed := stripNativeReasoning(raw)
		if !changed {
			t.Fatal("expected changed=true")
		}
		var obj map[string]any
		if err := json.Unmarshal(stripped, &obj); err != nil {
			t.Fatalf("unmarshal stripped: %v", err)
		}
		if _, ok := obj["reasoning_content"]; ok {
			t.Fatalf("reasoning_content was not stripped: %s", stripped)
		}
		if _, ok := obj["reasoning"]; ok {
			t.Fatalf("reasoning was not stripped: %s", stripped)
		}
		if obj["content"] != "answer" || obj["role"] != "assistant" {
			t.Fatalf("role/content corrupted: %s", stripped)
		}
		if _, ok := obj["tool_calls"]; !ok {
			t.Fatalf("tool_calls dropped: %s", stripped)
		}
		extra, ok := obj["extra"].(map[string]any)
		if !ok || extra["keep"] != "yes" {
			t.Fatalf("expected non-reasoning extra field preserved: %s", stripped)
		}
		if _, ok := extra["ark-reasoning-content"]; ok {
			t.Fatalf("ark-reasoning-content not stripped: %s", stripped)
		}
	})

	t.Run("empty_extra_removed", func(t *testing.T) {
		raw := json.RawMessage(`{"role":"assistant","content":"ok","extra":{"ark-reasoning-content":"only reasoning"}}`)
		stripped, changed := stripNativeReasoning(raw)
		if !changed {
			t.Fatal("expected changed=true")
		}
		var obj map[string]any
		if err := json.Unmarshal(stripped, &obj); err != nil {
			t.Fatalf("unmarshal stripped: %v", err)
		}
		if _, ok := obj["extra"]; ok {
			t.Fatalf("expected empty extra object to be deleted: %s", stripped)
		}
	})

	t.Run("no_reasoning_unchanged", func(t *testing.T) {
		raw := json.RawMessage(`{"role":"assistant","content":"plain"}`)
		stripped, changed := stripNativeReasoning(raw)
		if changed {
			t.Fatalf("expected changed=false, got stripped=%s", stripped)
		}
		if string(stripped) != string(raw) {
			t.Fatalf("expected raw unchanged, got %s", stripped)
		}
	})
}

func TestProjectorCrossTurnReasoningStrippingAndWireBytes(t *testing.T) {
	ctx := context.Background()
	model := core.ModelConfig{ModelID: "m1", ContextWindow: 128000, MaxOutputTokens: 4096}
	proj := &Projector{}

	reasoning1 := strings.Repeat("chain-of-thought-run1 ", 40)
	native1 := json.RawMessage(`{"role":"assistant","content":"calling tool","reasoning_content":` + mustJSONString(reasoning1) + `,"extra":{"ark-reasoning-content":` + mustJSONString(reasoning1) + `},"tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}`)
	native1Backup := string(native1)

	reqRun1 := core.RunRequest{
		SessionID:    "s1",
		RunID:        "run-1",
		SystemPrompt: "Be concise.",
		Model:        model,
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}

	// Run 1 Step 1 projection (initial).
	recs := []core.Record{
		{Sequence: 1, EventID: "u1", RunID: "run-1", Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "turn 1"}},
	}
	p1Step1, err := proj.Project(ctx, reqRun1, recs, nil)
	if err != nil {
		t.Fatalf("run1 step1: %v", err)
	}
	p1Step1.Meta.ID = "proj-1-1"

	// Append Run 1 Step 1 assistant (with reasoning + tool call) and tool outcome.
	inTok1 := int64(200)
	recs = append(recs,
		core.Record{
			Sequence: 2,
			EventID:  "a1",
			RunID:    "run-1",
			Kind:     core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step:         1,
				Status:       "succeeded",
				FinishReason: "tool_calls",
				Message: core.Message{
					Role:    "assistant",
					Content: "calling tool",
					ToolCalls: []core.ToolCall{
						{ID: "c1", NativeID: "c1", Name: "read_file", Arguments: `{"path":"a.txt"}`},
					},
					Native: native1,
				},
				Usage:      core.Usage{Input: &inTok1},
				Projection: &p1Step1.Meta,
			},
		},
		core.Record{
			Sequence: 3,
			EventID:  "t1",
			RunID:    "run-1",
			Kind:     core.RecordToolOutcome,
			ToolOutcome: &core.ToolOutcomeRecord{
				CallID:          "c1",
				NativeCallID:    "c1",
				ResponseEventID: "a1",
				ToolName:        "read_file",
				Status:          "completed",
				SideEffect:      "none",
				Complete:        true,
				Data:            json.RawMessage(`{"content":"file data"}`),
			},
		},
	)

	// Run 1 Step 2 (intra-turn): reasoning MUST be preserved, Epoch unchanged, WireBytes includes reasoning.
	p1Step2, err := proj.Project(ctx, reqRun1, recs, nil)
	if err != nil {
		t.Fatalf("run1 step2: %v", err)
	}
	p1Step2.Meta.ID = "proj-1-2"
	if p1Step2.Meta.Epoch != 1 || p1Step2.Meta.PrefixChangeReason != "append" {
		t.Fatalf("intra-turn expected epoch=1 reason=append, got epoch=%d reason=%s", p1Step2.Meta.Epoch, p1Step2.Meta.PrefixChangeReason)
	}
	var intraAssistant core.Message
	for _, m := range p1Step2.Messages {
		if m.Role == "assistant" {
			intraAssistant = m
		}
	}
	if !strings.Contains(string(intraAssistant.Native), "chain-of-thought-run1") {
		t.Fatalf("expected intra-turn reasoning preserved, got native=%s", intraAssistant.Native)
	}
	wireWithoutReasoning := WireBytes([]core.Message{
		p1Step2.Messages[0],
		p1Step2.Messages[1],
		{Role: "assistant", Content: intraAssistant.Content, ToolCalls: intraAssistant.ToolCalls},
		p1Step2.Messages[3],
	}, nil)
	if p1Step2.Meta.WireBytes <= wireWithoutReasoning+len(reasoning1)-10 {
		t.Fatalf("expected WireBytes to include intra-turn reasoning: got %d, without=%d, reasoningLen=%d", p1Step2.Meta.WireBytes, wireWithoutReasoning, len(reasoning1))
	}

	// Finish Run 1 Step 2 and start Run 2 Step 1 (cross-turn).
	inTok2 := int64(500)
	recs = append(recs,
		core.Record{
			Sequence: 4,
			EventID:  "a2",
			RunID:    "run-1",
			Kind:     core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step:         2,
				Status:       "succeeded",
				FinishReason: "stop",
				Message: core.Message{
					Role:    "assistant",
					Content: "done run 1",
					Native:  json.RawMessage(`{"role":"assistant","content":"done run 1","reasoning_content":"final thought run1"}`),
				},
				Usage:      core.Usage{Input: &inTok2},
				Projection: &p1Step2.Meta,
			},
		},
		core.Record{Sequence: 5, EventID: "u2", RunID: "run-2", Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "turn 2"}},
	)

	reqRun2 := reqRun1
	reqRun2.RunID = "run-2"
	p2Step1, err := proj.Project(ctx, reqRun2, recs, nil)
	if err != nil {
		t.Fatalf("run2 step1: %v", err)
	}
	p2Step1.Meta.ID = "proj-2-1"
	if p2Step1.Meta.Epoch != 2 || p2Step1.Meta.PrefixChangeReason != "reasoning_stripped" {
		t.Fatalf("cross-turn expected epoch=2 reason=reasoning_stripped, got epoch=%d reason=%s", p2Step1.Meta.Epoch, p2Step1.Meta.PrefixChangeReason)
	}
	for _, m := range p2Step1.Messages {
		if m.Role == "assistant" {
			if strings.Contains(string(m.Native), "reasoning_content") || strings.Contains(string(m.Native), "ark-reasoning-content") {
				t.Fatalf("expected cross-turn reasoning stripped, got native=%s", m.Native)
			}
		}
	}
	// Verify stored record Native was NOT mutated in place.
	if string(recs[1].AssistantStep.Message.Native) != native1Backup {
		t.Fatalf("stored AssistantStep.Message.Native was mutated")
	}

	// Run 2 Step 2 (intra-turn in run-2): Epoch MUST remain 2 and PrefixChangeReason MUST return to "append".
	inTok3 := int64(320)
	recs = append(recs,
		core.Record{
			Sequence: 6,
			EventID:  "a3",
			RunID:    "run-2",
			Kind:     core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step:         1,
				Status:       "succeeded",
				FinishReason: "tool_calls",
				Message: core.Message{
					Role:    "assistant",
					Content: "run2 tool",
					ToolCalls: []core.ToolCall{
						{ID: "c2", NativeID: "c2", Name: "read_file", Arguments: `{"path":"b.txt"}`},
					},
					Native: json.RawMessage(`{"role":"assistant","content":"run2 tool","reasoning_content":"run2 intra thought","tool_calls":[{"id":"c2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.txt\"}"}}]}`),
				},
				Usage:      core.Usage{Input: &inTok3},
				Projection: &p2Step1.Meta,
			},
		},
		core.Record{
			Sequence: 7,
			EventID:  "t2",
			RunID:    "run-2",
			Kind:     core.RecordToolOutcome,
			ToolOutcome: &core.ToolOutcomeRecord{
				CallID:          "c2",
				NativeCallID:    "c2",
				ResponseEventID: "a3",
				ToolName:        "read_file",
				Status:          "completed",
				SideEffect:      "none",
				Complete:        true,
				Data:            json.RawMessage(`{"content":"b data"}`),
			},
		},
	)
	p2Step2, err := proj.Project(ctx, reqRun2, recs, nil)
	if err != nil {
		t.Fatalf("run2 step2: %v", err)
	}
	if p2Step2.Meta.Epoch != 2 || p2Step2.Meta.PrefixChangeReason != "append" {
		t.Fatalf("run2 step2 expected epoch=2 reason=append, got epoch=%d reason=%s", p2Step2.Meta.Epoch, p2Step2.Meta.PrefixChangeReason)
	}
	foundRun2Reasoning := false
	for _, m := range p2Step2.Messages {
		if m.Role == "assistant" {
			if strings.Contains(string(m.Native), "chain-of-thought-run1") {
				t.Fatalf("run1 reasoning should remain stripped in run2 step2")
			}
			if strings.Contains(string(m.Native), "run2 intra thought") {
				foundRun2Reasoning = true
			}
		}
	}
	if !foundRun2Reasoning {
		t.Fatalf("expected run2 intra-turn reasoning preserved in run2 step2")
	}

	// Policy=preserve_all keeps prior-run reasoning intact.
	reqPreserve := reqRun2
	reqPreserve.Budget.ReasoningPolicy = core.ReasoningPolicyPreserveAll
	pPreserve, err := proj.Project(ctx, reqPreserve, recs[:5], nil)
	if err != nil {
		t.Fatalf("preserve_all project: %v", err)
	}
	foundRun1Reasoning := false
	for _, m := range pPreserve.Messages {
		if m.Role == "assistant" && strings.Contains(string(m.Native), "chain-of-thought-run1") {
			foundRun1Reasoning = true
		}
	}
	if !foundRun1Reasoning {
		t.Fatalf("expected preserve_all policy to keep prior-run reasoning")
	}
	if pPreserve.Meta.PrefixChangeReason != "configuration_changed" {
		t.Fatalf("expected switching reasoning_policy to trigger configuration_changed, got %s", pPreserve.Meta.PrefixChangeReason)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestProjectorToolImagesDefaultDisabledAndOptInEviction(t *testing.T) {
	ctx := context.Background()
	model := core.ModelConfig{ModelID: "m1", ContextWindow: 128000, MaxOutputTokens: 4096}
	req := core.RunRequest{
		SessionID:    "s-img",
		RunID:        "run-1",
		SystemPrompt: "Inspect screenshots.",
		Model:        model,
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}

	countToolImages := func(msgs []core.Message) int {
		n := 0
		for _, m := range msgs {
			for _, part := range m.Parts {
				if part.Type == "image" && part.Image != nil {
					n++
				}
			}
		}
		return n
	}

	recs := []core.Record{
		{Sequence: 1, EventID: "u1", RunID: "run-1", Kind: core.RecordUserTurn, UserTurn: &core.UserTurnRecord{Text: "check app"}},
	}

	proj := &Projector{}
	prev, err := proj.Project(ctx, req, recs, nil)
	if err != nil {
		t.Fatalf("initial project: %v", err)
	}
	prev.Meta.ID = "proj-0"

	// Default (MaxToolImages=0): appending 6 screenshot steps keeps all 6 images intact,
	// preserves every historical block digest, keeps Epoch=1 and PrefixChangeReason="append".
	seq := int64(2)
	for step := 1; step <= 6; step++ {
		aid := "a" + string(rune('0'+step))
		cid := "c" + string(rune('0'+step))
		tid := "t" + string(rune('0'+step))
		prevMeta := prev.Meta
		inTok := int64(prevMeta.InputTokens)
		recs = append(recs,
			core.Record{
				Sequence: seq,
				EventID:  aid,
				RunID:    "run-1",
				Kind:     core.RecordAssistantStep,
				AssistantStep: &core.AssistantStepRecord{
					Step:         step,
					Status:       "succeeded",
					FinishReason: "tool_calls",
					Message: core.Message{
						Role:      "assistant",
						ToolCalls: []core.ToolCall{{ID: cid, NativeID: cid, Name: "read_file", Arguments: `{"path":"screen.jpg"}`, ResponseEventID: aid}},
					},
					Usage:      core.Usage{Input: &inTok},
					Projection: &prevMeta,
				},
			},
			core.Record{
				Sequence: seq + 1,
				EventID:  tid,
				RunID:    "run-1",
				Kind:     core.RecordToolOutcome,
				ToolOutcome: &core.ToolOutcomeRecord{
					CallID:          cid,
					NativeCallID:    cid,
					ResponseEventID: aid,
					ToolName:        "read_file",
					Status:          "completed",
					SideEffect:      "none",
					Complete:        true,
					Data:            json.RawMessage(`{"ok":true}`),
					Images: []core.ImagePart{{
						Name:      "screen-" + string(rune('0'+step)) + ".jpg",
						MediaType: "image/jpeg",
						Width:     720,
						Height:    1600,
						Path:      "images/screen_" + string(rune('0'+step)) + ".jpg",
						Ref:       core.BlobRef{ID: "blob-" + string(rune('0'+step)), SHA256: strings.Repeat("a", 64)},
					}},
				},
			},
		)
		seq += 2

		next, err := proj.Project(ctx, req, recs, nil)
		if err != nil {
			t.Fatalf("step %d project: %v", step, err)
		}
		next.Meta.ID = "proj-" + string(rune('0'+step))
		if got := countToolImages(next.Messages); got != step {
			t.Fatalf("step %d tool image count = %d, want %d (default eviction must be disabled)", step, got, step)
		}
		if next.Meta.Epoch != 1 || next.Meta.PrefixChangeReason != "append" {
			t.Fatalf("step %d expected epoch=1 reason=append, got epoch=%d reason=%q", step, next.Meta.Epoch, next.Meta.PrefixChangeReason)
		}
		for bi := range prev.Meta.Blocks {
			if next.Meta.Blocks[bi].Digest != prev.Meta.Blocks[bi].Digest {
				t.Fatalf("step %d mutated historical block %d digest", step, bi)
			}
		}
		prev = next
	}

	// Compaction (compact_context) removes all historical tool images through SummaryThrough.
	compactedRecs := append(slices.Clone(recs), core.Record{
		Sequence: seq,
		EventID:  "sum-img",
		RunID:    "run-1",
		Kind:     core.RecordContextSummary,
		ContextSummary: &core.ContextSummaryRecord{
			Summary: core.ContextSummary{
				Scope:   core.CompactRecentSteps,
				Text:    "Summarized earlier screenshots.",
				Through: seq - 3, // keeps only step 6 (seq-2, seq-1)
			},
		},
	})
	compacted, err := proj.Project(ctx, req, compactedRecs, nil)
	if err != nil {
		t.Fatalf("compacted project: %v", err)
	}
	if got := countToolImages(compacted.Messages); got != 1 {
		t.Fatalf("post-compaction tool image count = %d, want 1", got)
	}
	if compacted.Meta.Epoch != 2 || compacted.Meta.PrefixChangeReason != "history_compressed" {
		t.Fatalf("post-compaction meta = (epoch=%d, reason=%q), want (2, history_compressed)", compacted.Meta.Epoch, compacted.Meta.PrefixChangeReason)
	}

	// Opt-in MaxToolImages > 0: when exceeding limit, evicts oldest images, bumps Epoch,
	// and reports PrefixChangeReason = "tool_images_evicted".
	reqLimited := req
	reqLimited.Budget.MaxToolImages = 3
	// Seed a baseline projection under MaxToolImages=3 with 3 images so configDigest matches.
	base3Recs := slices.Clone(recs[:7]) // u1 + 3 steps (6 records)
	p3, err := proj.Project(ctx, reqLimited, base3Recs, nil)
	if err != nil {
		t.Fatalf("limited 3-image project: %v", err)
	}
	p3.Meta.ID = "proj-lim-3"
	step4Recs := append(base3Recs, recs[7], recs[8])
	step4Recs[7].AssistantStep = &core.AssistantStepRecord{
		Step:         step4Recs[7].AssistantStep.Step,
		Status:       step4Recs[7].AssistantStep.Status,
		FinishReason: step4Recs[7].AssistantStep.FinishReason,
		Message:      step4Recs[7].AssistantStep.Message,
		Usage:        step4Recs[7].AssistantStep.Usage,
		Projection:   &p3.Meta,
	}
	p4, err := proj.Project(ctx, reqLimited, step4Recs, nil)
	if err != nil {
		t.Fatalf("limited 4-image project: %v", err)
	}
	if got := countToolImages(p4.Messages); got != 3 {
		t.Fatalf("limited tool image count = %d, want 3", got)
	}
	if p4.Meta.Epoch != p3.Meta.Epoch+1 || p4.Meta.PrefixChangeReason != "tool_images_evicted" {
		t.Fatalf("eviction meta = (epoch=%d, reason=%q), want (epoch=%d, tool_images_evicted)", p4.Meta.Epoch, p4.Meta.PrefixChangeReason, p3.Meta.Epoch+1)
	}
}

func TestAvailableSkillsProgressiveDisclosure(t *testing.T) {
	req := core.RunRequest{
		PlatformPrompt: "platform",
		SystemPrompt:   "system",
		Skills: []core.SkillMeta{
			{
				ID:          "sk-1",
				Name:        "afinn-fosun",
				Version:     "v1",
				Description: "Brokerage market and portfolio CLI.",
				Resources: []core.SkillResourceMeta{
					{Path: "scripts/fosun.py", Size: 12000},
					{Path: "references/trade.openapi.yaml", Size: 117331},
				},
			},
		},
	}

	fullTools := []core.ToolSpec{{Name: "read_file"}, {Name: "glob"}, {Name: "grep"}, {Name: "run_command"}}
	prompt := buildSystemPrompt(req, fullTools)
	if !strings.Contains(prompt, `entry="$MASS_SKILLS_DIR/afinn-fosun/SKILL.md"`) {
		t.Fatalf("expected skill entry path in system prompt, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "description: Brokerage market and portfolio CLI.") {
		t.Fatalf("expected skill description in system prompt, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, `glob/grep to discover files under "$MASS_SKILLS_DIR/<skill>"`) {
		t.Fatalf("expected glob/grep discovery guidance, got:\n%s", prompt)
	}
	for _, forbidden := range []string{"resources:", "scripts/fosun.py", "references/trade.openapi.yaml"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("system prompt must not expand skill resource %q upfront, got:\n%s", forbidden, prompt)
		}
	}

	minimalPrompt := buildSystemPrompt(req, []core.ToolSpec{{Name: "read_file"}, {Name: "run_command"}})
	if strings.Contains(minimalPrompt, "glob") || strings.Contains(minimalPrompt, "grep") {
		t.Fatalf("minimal toolset prompt should not mention unavailable glob/grep tools, got:\n%s", minimalPrompt)
	}
}
