package gates

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

func intPtr(v int) *int { return &v }

func TestValidateReadOnlyCommand(t *testing.T) {
	allowed := []string{
		"ls -la",
		"cat pkg/harness/loop/loop.go",
		"git status --short",
		"git diff HEAD~1",
		"git log -n 5 --oneline",
		"git branch --list",
		"grep -rn \"a > b\" pkg/",
		"rg foo src/ 2>&1 | head -n 20",
		"sed -n '1,20p' README.md",
		"find pkg -name '*.go'",
		"go list ./...",
	}
	for _, cmd := range allowed {
		if err := ValidateReadOnlyCommand(cmd); err != nil {
			t.Errorf("expected read-only command %q to be allowed, got %v", cmd, err)
		}
	}

	blocked := []string{
		"",
		"echo hi > out.txt",
		"echo hi >> out.txt",
		"cat foo | tee out.txt",
		"sed -i 's/a/b/g' file.go",
		"rm -rf /tmp/x",
		"mv a b",
		"cp a b",
		"touch newfile",
		"mkdir foo",
		"git checkout -- .",
		"git apply patch.diff",
		"git commit -m test",
		"git branch -D main",
		"echo $(whoami)",
		"echo `whoami`",
		"find . -delete",
		"find . -exec rm {} \\;",
		"python3 -c 'open(\"x\",\"w\").write(\"y\")'",
		"sh -c 'rm -f a'",
		"go test ./...",
		"xargs ls",
	}
	for _, cmd := range blocked {
		if err := ValidateReadOnlyCommand(cmd); err == nil {
			t.Errorf("expected mutating/unsafe command %q to be rejected", cmd)
		}
	}
}

func TestClassifyCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want commandKind
	}{
		{"pytest tests/", cmdKindTest},
		{"python3 -m pytest tests/test_a.py", cmdKindTest},
		{"python3 -m unittest discover", cmdKindTest},
		{"go test ./...", cmdKindTest},
		{"cargo test --all", cmdKindTest},
		{"npm test", cmdKindTest},
		{"make test", cmdKindTest},
		{"find /app -name '*.py'", cmdKindReadOnly},
		{"grep -rn foo /app", cmdKindReadOnly},
		{"git diff", cmdKindReadOnly},
		{"python3 -c \"import os; print(1)\"", cmdKindOtherExec},
		{"bash -c \"echo hi\"", cmdKindOtherExec},
		{"python3 /tmp/check.py", cmdKindOtherExec},
		{"./run_check", cmdKindOtherExec},
		{"sed -i 's/a/b/' src/app.py", cmdKindSourceWrite},
		{"echo x > src/app.py", cmdKindSourceWrite},
	}
	for _, tc := range cases {
		if got := classifyCommand(tc.cmd); got != tc.want {
			t.Errorf("classifyCommand(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestFactTrackerStep0ReadFilesAndChangeLog(t *testing.T) {
	// 1. Step 0 source edit must produce LastSourceEditStep=1 (never masked by 0 sentinel).
	ft0 := NewFactTracker(20, 128_000, 200_000, "edit at step 0")
	ft0.OnStepToolsCompleted(0, []ToolExecFact{{
		CallID: "e0", ToolName: core.EditFileTool, Status: "completed", TargetPath: "pkg/app.go",
		Args: map[string]any{
			"path": "pkg/app.go",
			"edits": []any{
				map[string]any{"old_text": "return 1", "new_text": "return 2"},
			},
		},
	}}, core.Usage{})
	s0 := ft0.Snapshot()
	if s0.Step != 1 || s0.LastSourceEditStep != 1 || !s0.HasSourceEdits() {
		t.Fatalf("expected 1-based LastSourceEditStep=1 for step 0 edit, got %+v", s0)
	}
	if len(s0.ChangeLog) != 1 || s0.ChangeLog[0].Step != 1 || !strings.Contains(s0.ChangeLog[0].Summary, "return 2") {
		t.Fatalf("expected edit_file ChangeRecord, got %+v", s0.ChangeLog)
	}

	// 2. Step 0 test run must produce LastVerifyStep=1 so step 1 edit does NOT falsely trigger blind_edit.
	ft1 := NewFactTracker(20, 128_000, 200_000, "test at step 0")
	ft1.OnStepToolsCompleted(0, []ToolExecFact{{
		CallID: "t0", ToolName: core.CommandTool, Status: "failed",
		Args: map[string]any{"command": "pytest tests/"}, ExitCode: intPtr(1),
	}}, core.Usage{})
	s1 := ft1.Snapshot()
	if s1.LastTestStep != 1 || s1.LastVerifyStep != 1 {
		t.Fatalf("expected 1-based LastTestStep=1 and LastVerifyStep=1, got test=%d verify=%d", s1.LastTestStep, s1.LastVerifyStep)
	}

	// 3. ReadOnlyStreak counts per step, ReadFiles deduplicates and caps at 30, neutral tools preserve streak.
	ft := NewFactTracker(50, 200_000, 200_000, "fix parser crash")
	reads := make([]ToolExecFact, 16)
	for i := range reads {
		reads[i] = ToolExecFact{CallID: fmt.Sprintf("r%d", i), ToolName: core.ReadFileTool, Status: "completed", TargetPath: fmt.Sprintf("pkg/f%02d.go", i)}
	}
	ft.OnStepToolsCompleted(0, reads, core.Usage{})
	if got := ft.Snapshot().ReadOnlyStreak; got != 1 {
		t.Fatalf("expected ReadOnlyStreak=1 after 16 parallel reads, got %d", got)
	}
	// Neutral compact_context preserves streak.
	ft.OnStepToolsCompleted(1, []ToolExecFact{{CallID: "c1", ToolName: core.CompactContextTool, Status: "completed"}}, core.Usage{})
	if got := ft.Snapshot().ReadOnlyStreak; got != 1 {
		t.Fatalf("expected neutral compact_context to preserve ReadOnlyStreak=1, got %d", got)
	}
	// Read 20 more files (16 + 20 = 36 > 30) -> ReadFiles capped at 30 keeping newest.
	moreReads := make([]ToolExecFact, 20)
	for i := range moreReads {
		moreReads[i] = ToolExecFact{CallID: fmt.Sprintf("r2_%d", i), ToolName: core.ReadFileTool, Status: "completed", TargetPath: fmt.Sprintf("pkg/f%02d.go", 16+i)}
	}
	ft.OnStepToolsCompleted(2, moreReads, core.Usage{})
	snap := ft.Snapshot()
	if len(snap.ReadFiles) != 30 || snap.ReadFiles[0] != "pkg/f06.go" || snap.ReadFiles[29] != "pkg/f35.go" {
		t.Fatalf("unexpected ReadFiles cap/order: len=%d first=%q last=%q", len(snap.ReadFiles), snap.ReadFiles[0], snap.ReadFiles[len(snap.ReadFiles)-1])
	}

	// 4. Write temp repro file does NOT pollute EditedSourceFiles or ChangeLog; write_file and cmdKindSourceWrite DO.
	ft.OnStepToolsCompleted(3, []ToolExecFact{{
		CallID: "wtmp", ToolName: core.WriteFileTool, Status: "completed", TargetPath: "/tmp/repro.py",
		Args: map[string]any{"path": "/tmp/repro.py", "content": "print(1)"},
	}}, core.Usage{})
	if snap := ft.Snapshot(); snap.HasSourceEdits() || len(snap.ChangeLog) != 0 || len(snap.EditedTestFiles) != 1 {
		t.Fatalf("temp file must not count as source edit: %+v", snap)
	}

	ft.OnStepToolsCompleted(4, []ToolExecFact{
		{
			CallID: "wsrc", ToolName: core.WriteFileTool, Status: "completed", TargetPath: "pkg/new.go",
			Args: map[string]any{"path": "pkg/new.go", "content": "package pkg\nfunc New() {}\n"},
		},
		{
			CallID: "csed", ToolName: core.CommandTool, Status: "completed",
			Args: map[string]any{"command": "sed -i 's/old/new/' pkg/other.go"}, ExitCode: intPtr(0),
		},
	}, core.Usage{})
	snap = ft.Snapshot()
	if len(snap.ChangeLog) != 2 || snap.ChangeLog[0].Tool != core.WriteFileTool || snap.ChangeLog[1].Tool != core.CommandTool {
		t.Fatalf("expected write_file + run_command ChangeLog entries, got %+v", snap.ChangeLog)
	}

	// 5. NormalizeErrorHash ignores timestamps, hex pointers, and line numbers.
	h1 := NormalizeErrorHash("2026-12-16T10:00:01Z panic at 0xdeadbeef foo.go:42")
	h2 := NormalizeErrorHash("2026-12-16T10:05:99Z panic at 0x12345678 foo.go:88")
	if h1 != h2 {
		t.Fatalf("expected normalized hashes to match, got %s vs %s", h1, h2)
	}
}

func TestBuiltinEngineeringGateRoutingAndConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Enabled || cfg.Budget.MaxRunOutputTokens != 200_000 || cfg.MaxTotalStopBlocks != 4 || cfg.DiffReview.MinSteps != 4 {
		t.Fatalf("unexpected DefaultConfig: %+v", cfg)
	}
	if cfg.FreshContextAudit.SubAgentMaxSteps != 14 || cfg.FreshContextAudit.SubAgentMaxOutput != 20_000 {
		t.Fatalf("unexpected FreshContextAudit defaults: %+v", cfg.FreshContextAudit)
	}
	if HasEngineeringToolNames([]string{core.ReadFileTool, core.GrepTool, "web_search"}) {
		t.Fatal("read-only tools must not enable engineering gates")
	}
	if len(BuildBuiltinGates(cfg, false)) != 2 {
		t.Fatalf("expected only 2 budget gates for non-engineering agent, got %d", len(BuildBuiltinGates(cfg, false)))
	}
	if !HasEngineeringToolNames([]string{core.ReadFileTool, core.EditFileTool}) {
		t.Fatal("edit_file must enable engineering gates")
	}
	// Engineering agent gets 6 builtin gates (BudgetHardStop, BudgetWindDown, FreshContextAudit, RedBeforeGreen, DiffReview, ExplorationStall).
	if len(BuildBuiltinGates(cfg, true)) != 6 {
		t.Fatalf("expected 6 builtin gates for engineering agent, got %d", len(BuildBuiltinGates(cfg, true)))
	}
}

func TestRedBeforeGreenGate(t *testing.T) {
	ctx := context.Background()
	gate := NewRedBeforeGreenGate(6)

	// 1. Running any exit-0 command before source edits returns ActionNoop (false_positive_repro removed).
	act, err := gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:               1,
		LastVerifyStep:     1,
		LastVerifyExitCode: intPtr(0),
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop for exit-0 command before edits, got %+v err=%v", act, err)
	}

	// 2. First blind edit (LastVerifyStep==0) fires once, second does not.
	act, err = gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:               2,
		StepHadSourceEdit:  true,
		LastSourceEditStep: 2,
		LastVerifyStep:     0,
		EditedSourceFiles:  []string{"app.go"},
	}, nil)
	if err != nil || act.Type != ActionInjectReminder || act.Metadata["trigger"] != "blind_edit" {
		t.Fatalf("expected blind_edit reminder, got %+v err=%v", act, err)
	}
	act, err = gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:               3,
		StepHadSourceEdit:  true,
		LastSourceEditStep: 3,
		LastVerifyStep:     0,
		EditedSourceFiles:  []string{"app.go"},
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected second blind_edit to be ActionNoop, got %+v err=%v", act, err)
	}

	// 3. BeforeStop blocks unverified edit (including step 1 / 0-based step 0) and failing verify; passes after exit-0 verify.
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               2,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 1,
		LastVerifyStep:     0,
	}, nil)
	if err != nil || act.Type != ActionBlockStop || act.FailOnStopLimit {
		t.Fatalf("expected ActionBlockStop for unverified step-1 edit, got %+v err=%v", act, err)
	}
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               3,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 1,
		LastVerifyStep:     2,
		LastVerifyExitCode: intPtr(1),
	}, nil)
	if err != nil || act.Type != ActionBlockStop {
		t.Fatalf("expected ActionBlockStop when latest verify failed, got %+v err=%v", act, err)
	}
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               4,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 1,
		LastVerifyStep:     3,
		LastVerifyExitCode: intPtr(0),
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop after passing verify, got %+v err=%v", act, err)
	}
}

func TestFreshContextAuditGate(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	gate := NewFreshContextAuditGate(cfg)
	if gate.CooldownSteps() != 10 {
		t.Fatalf("expected CooldownSteps=10, got %d", gate.CooldownSteps())
	}

	// 1. High LastPromptTokens alone must NOT trigger audit (high_context_without_progress removed).
	act, err := gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:             15,
		MaxContextWindow: 128_000,
		LastPromptTokens: 100_000,
		MainOutputTokens: 5_000,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop for high prompt tokens without stall, got %+v err=%v", act, err)
	}

	// 2. repeated_same_error triggers and injects ReadFiles into prompt.
	act, err = gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:              5,
		StepHadError:      true,
		RecentErrorHashes: []string{"err1", "err1", "err1"},
		ReadFiles:         []string{"pkg/a.go", "pkg/b.go"},
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || act.SubAgentSpec == nil {
		t.Fatalf("expected ActionSpawnSubAgent on repeated_same_error, got %+v err=%v", act, err)
	}
	if act.SubAgentSpec.MaxSteps != 14 || act.SubAgentSpec.MaxOutputTokens != 20_000 {
		t.Fatalf("unexpected subagent limits: %+v", act.SubAgentSpec)
	}
	if !strings.Contains(act.SubAgentSpec.Prompt, "Files Inspected by Main Agent") || !strings.Contains(act.SubAgentSpec.Prompt, "pkg/a.go") {
		t.Fatalf("expected ReadFiles in audit prompt, got:\n%s", act.SubAgentSpec.Prompt)
	}

	// 3. high_output_without_progress does NOT fire if source was edited via shell command (HasSourceEdits).
	act, err = gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:               16,
		MainOutputTokens:   45_000,
		LastSourceEditStep: 10,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop when shell source edit occurred, got %+v err=%v", act, err)
	}
	// Without any source edit, high_output_without_progress triggers.
	act, err = gate.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:             16,
		MainOutputTokens: 45_000,
		ReadFiles:        []string{"pkg/c.go"},
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || act.Metadata["trigger"] != "high_output_without_progress" {
		t.Fatalf("expected high_output_without_progress audit, got %+v err=%v", act, err)
	}
}

func TestDiffReviewGateAndPerGateStopBlocks(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	gate := NewDiffReviewGate(cfg)

	// 1. No source edits -> ActionNoop.
	act, err := gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{Step: 6}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop without source edits, got %+v err=%v", act, err)
	}

	// 2. Below MinSteps (default 4) -> ActionNoop (lightweight threshold skips trivial edits).
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               3,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 2,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop below MinSteps=4, got %+v err=%v", act, err)
	}

	// 3. Global stop-block cap reached -> pre-check returns ActionNoop without burning MaxReviews!
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               5,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 2,
		StopBlockCount:     4,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop when StopBlockCount >= MaxTotalStopBlocks, got %+v err=%v", act, err)
	}

	// 4. Valid trigger (works even for shell-only source edits without git!) embeds ChangeLog & ReadFiles.
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:                5,
		OriginalInstruction: "Fix off-by-one bug",
		LastSourceEditStep:  3,
		ReadFiles:           []string{"pkg/calc.go"},
		ChangeLog: []ChangeRecord{
			{Step: 3, Tool: core.CommandTool, Summary: "sed -i 's/<=/</' pkg/calc.go"},
		},
		LastVerifyStep:     4,
		LastVerifyExitCode: intPtr(0),
		StopBlockCount:     2,
		StopBlocksByGate:   map[string]int{"red_before_green": 2},
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || act.FailOnStopLimit || act.SubAgentSpec == nil || act.SubAgentSpec.Mode != SubAgentVerdict {
		t.Fatalf("expected DiffReviewGate ActionSpawnSubAgent(verdict), got %+v err=%v", act, err)
	}
	if !strings.Contains(act.SubAgentSpec.Prompt, "sed -i 's/<=/</' pkg/calc.go") || !strings.Contains(act.SubAgentSpec.Prompt, "pkg/calc.go") {
		t.Fatalf("expected ChangeLog and ReadFiles in diff review prompt, got:\n%s", act.SubAgentSpec.Prompt)
	}

	// 5. Verify per-gate StopBlocksByGate: RedBeforeGreenGate using 2 blocks does NOT starve DiffReviewGate's block!
	eng := NewEngine(BuildBuiltinGates(cfg, true), EngineOption{
		GlobalCooldownSteps: cfg.GlobalCooldownSteps,
		MaxStopBlocks:       cfg.RedBeforeGreen.MaxStopBlocks,
		MaxTotalStopBlocks:  cfg.MaxTotalStopBlocks,
	})
	blockAct := GateAction{
		Type:            ActionBlockStop,
		GateName:        "diff_review",
		Priority:        55,
		FailOnStopLimit: false,
		Evidence:        "missed edge case",
	}
	resAct := eng.ApplyStopBreaker(blockAct, &RunSnapshot{
		StopBlockCount:   2,
		StopBlocksByGate: map[string]int{"red_before_green": 2},
	}, "hash-1")
	if resAct.Type != ActionBlockStop {
		t.Fatalf("expected DiffReviewGate block to survive despite 2 red_before_green blocks, got %+v", resAct)
	}

	// 6. Second call on same DiffReviewGate exceeds MaxReviews=1 -> ActionNoop.
	act, err = gate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               7,
		EditedSourceFiles:  []string{"app.go"},
		LastSourceEditStep: 6,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop after MaxReviews=1, got %+v err=%v", act, err)
	}
}

func TestCommandClassificationFixesHeredocStderrAndDataRedirects(t *testing.T) {
	// 1. Read-only inline python heredoc containing `>` and `->` must NOT be classified as source write.
	heredocCalc := "python3 - <<'EOF'\nfor k, v in {'a': 1}.items():\n    if v>0: print(f'{k} -> {v}')\nEOF"
	if got := classifyCommand(heredocCalc); got == cmdKindSourceWrite {
		t.Fatalf("inline heredoc calculation misclassified as cmdKindSourceWrite")
	}

	// 2. Real emitters writing code, no-extension scripts, or project configs MUST be classified as cmdKindSourceWrite.
	for _, writeCmd := range []string{
		"cat <<'EOF' > app.py\nprint('hello')\nEOF",
		"cat <<'EOF' > bin/mytool\n#!/bin/sh\necho hi\nEOF",
		`jq '.version="2.0.0"' pkg.tmp > package.json`,
	} {
		if got := classifyCommand(writeCmd); got != cmdKindSourceWrite {
			t.Fatalf("expected %q to be cmdKindSourceWrite, got %v", writeCmd, got)
		}
	}

	// 3. Program execution capturing stderr (2>e1) or stdout (even without extension or via tee) is cmdKindOtherExec, NOT cmdKindSourceWrite.
	for _, execCmd := range []string{
		`cd "$PWD" && python3 qtr_work/qtr_calc.py "$D" >/dev/null 2>qtr_work/e1 && python3 qtr_work/qtr_verify.py "$D" > qtr_work/verify_report`,
		`python3 fosun.py assets --account 990000000187 --currency USD > idle0200/assets_usd.json`,
		"python3 - <<'PY' | tee shared/snapshots/attribution.json\nprint('{}')\nPY",
	} {
		if got := classifyCommand(execCmd); got != cmdKindOtherExec {
			t.Fatalf("expected %q to be cmdKindOtherExec, got %v", execCmd, got)
		}
	}

	// 4. Compound sequential clauses: `sed -i ... && pytest` records BOTH source edit AND post-edit verification.
	ft := NewFactTracker(20, 128_000, 200_000, "edit and test in one compound command")
	ft.OnStepToolsCompleted(0, []ToolExecFact{
		{CallID: "c1", ToolName: core.CommandTool, Status: "completed", Args: map[string]any{"command": "sed -i 's/old/new/' app.py && pytest"}, ExitCode: intPtr(0)},
	}, core.Usage{})
	snap := ft.Snapshot()
	if !snap.HasSourceEdits() || !snap.StepVerifiedAfterEdit || snap.LastTestStep != 1 || snap.LastVerifyStep != 1 {
		t.Fatalf("expected compound sed+pytest to record source edit AND verified state, got %+v", snap)
	}
	rbg := NewRedBeforeGreenGate(6)
	if act, err := rbg.Evaluate(context.Background(), EventBeforeStop, &snap, nil); err != nil || act.Type != ActionNoop {
		t.Fatalf("expected RedBeforeGreenGate ActionNoop after sed && pytest exit 0, got %+v err=%v", act, err)
	}

	// 5. Reverse order: `pytest && sed -i ...` leaves trailing edit UNVERIFIED so RedBeforeGreenGate blocks stop!
	ftUnverified := NewFactTracker(20, 128_000, 200_000, "test then trailing edit")
	ftUnverified.OnStepToolsCompleted(0, []ToolExecFact{
		{CallID: "c1", ToolName: core.CommandTool, Status: "completed", Args: map[string]any{"command": "pytest && sed -i 's/old/new/' app.py"}, ExitCode: intPtr(0)},
	}, core.Usage{})
	snapUnverified := ftUnverified.Snapshot()
	if !snapUnverified.HasSourceEdits() || snapUnverified.StepVerifiedAfterEdit {
		t.Fatalf("expected trailing sed after pytest to remain unverified, got %+v", snapUnverified)
	}
	if act, err := rbg.Evaluate(context.Background(), EventBeforeStop, &snapUnverified, nil); err != nil || act.Type != ActionBlockStop {
		t.Fatalf("expected RedBeforeGreenGate ActionBlockStop for trailing edit after pytest, got %+v err=%v", act, err)
	}
}

func TestFullPrecisionDiffReviewAndContextWatermark(t *testing.T) {
	ctx := context.Background()

	// 1. BudgetWindDownGate fires a one-shot context_watermark notice using the agent-aligned
	// ContextCompactThreshold (e.g. EmergencyTargetPercent of MaxInputTokens), without consuming
	// the 80% execution budget wind-down.
	windDown := NewBudgetWindDownGate(0.80)
	// Below threshold -> ActionNoop.
	act, err := windDown.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:                    4,
		MaxSteps:                200,
		MaxContextWindow:        100_000,
		ContextCompactThreshold: 80_000,
		LastPromptTokens:        75_000,
		CanCompactContext:       true,
		TotalOutputTokens:       10_000,
		MaxRunOutputTokens:      200_000,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop below ContextCompactThreshold, got %+v err=%v", act, err)
	}
	// At/above agent threshold -> fires context_watermark immediately regardless of step count.
	act, err = windDown.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:                    5,
		MaxSteps:                200,
		MaxContextWindow:        100_000,
		ContextCompactThreshold: 80_000,
		LastPromptTokens:        82_000,
		CanCompactContext:       true,
		TotalOutputTokens:       10_000,
		MaxRunOutputTokens:      200_000,
	}, nil)
	if err != nil || act.Type != ActionInjectReminder || act.Metadata["reason"] != "context_watermark" {
		t.Fatalf("expected context_watermark reminder at ContextCompactThreshold, got %+v err=%v", act, err)
	}
	// Subsequent step at 80% step budget STILL fires execution wind-down.
	act, err = windDown.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:                    160,
		MaxSteps:                200,
		MaxContextWindow:        100_000,
		ContextCompactThreshold: 80_000,
		LastPromptTokens:        85_000,
		CanCompactContext:       true,
		TotalOutputTokens:       20_000,
		MaxRunOutputTokens:      200_000,
	}, nil)
	if err != nil || act.Type != ActionInjectReminder || act.Metadata["reason"] != "steps" {
		t.Fatalf("expected execution budget wind-down to remain independent, got %+v err=%v", act, err)
	}

	// 2. DiffReviewGate preserves full 14-step / 20K output precision, NEVER skips review due to high token spend,
	// and generically excludes external $VAR/... virtual mounts from ReadFiles.
	cfg := DefaultConfig()
	if cfg.DiffReview.SubAgentMaxSteps != 14 || cfg.DiffReview.SubAgentMaxOutput != 20_000 {
		t.Fatalf("expected full-precision DiffReview defaults (14 / 20000), got %+v", cfg.DiffReview)
	}
	diffGate := NewDiffReviewGate(cfg)
	act, err = diffGate.Evaluate(ctx, EventBeforeStop, &RunSnapshot{
		Step:               30,
		EditedSourceFiles:  []string{"calc.py"},
		LastSourceEditStep: 25,
		ReadFiles:          []string{"$EXTERNAL_NOTES_DIR/NOTES.md", "calc.py"},
		TotalInputTokens:   2_500_000,
		TotalOutputTokens:  60_000,
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || act.SubAgentSpec == nil {
		t.Fatalf("expected DiffReviewGate to always review even at high token spend, got %+v err=%v", act, err)
	}
	if strings.Contains(act.SubAgentSpec.Prompt, "NOTES.md") || !strings.Contains(act.SubAgentSpec.Prompt, "calc.py") {
		t.Fatalf("expected external mount path excluded while workspace file retained, got:\n%s", act.SubAgentSpec.Prompt)
	}
}
