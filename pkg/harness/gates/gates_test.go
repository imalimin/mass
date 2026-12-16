package gates

import (
	"context"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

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

func TestFactTrackerSeparatesTestFilesFromSourceFilesAndTracksReadOnlyStreak(t *testing.T) {
	ft := NewFactTracker(50, 200_000, 200_000, "fix parser crash")

	// Step 0: 16 parallel read_file calls count as 1 read-only step (not 16!).
	reads := make([]ToolExecFact, 16)
	for i := range reads {
		reads[i] = ToolExecFact{CallID: "r" + string(rune('a'+i)), ToolName: core.ReadFileTool, Status: "completed", TargetPath: "a.go"}
	}
	ft.OnStepToolsCompleted(0, reads, core.Usage{})
	snap := ft.Snapshot()
	if snap.ReadOnlyStreak != 1 {
		t.Fatalf("expected ReadOnlyStreak=1 after 16 parallel read_file calls, got %d", snap.ReadOnlyStreak)
	}

	// Step 1: compact_context is neutral (does not increment or reset ReadOnlyStreak).
	ft.OnStepToolsCompleted(1, []ToolExecFact{{CallID: "c1", ToolName: core.CompactContextTool, Status: "completed"}}, core.Usage{})
	if got := ft.Snapshot().ReadOnlyStreak; got != 1 {
		t.Fatalf("expected neutral compact_context to preserve ReadOnlyStreak=1, got %d", got)
	}

	// Step 2: writing /tmp/repro.py resets ReadOnlyStreak, goes to EditedTestFiles, does NOT pollute EditedSourceFiles.
	ft.OnStepToolsCompleted(2, []ToolExecFact{{
		CallID: "w1", ToolName: core.WriteFileTool, Status: "completed", TargetPath: "/tmp/repro.py",
	}}, core.Usage{})
	snap = ft.Snapshot()
	if snap.ReadOnlyStreak != 0 || len(snap.EditedSourceFiles) != 0 || len(snap.EditedTestFiles) != 1 {
		t.Fatalf("unexpected snap after temp repro write: streak=%d src=%v test=%v", snap.ReadOnlyStreak, snap.EditedSourceFiles, snap.EditedTestFiles)
	}

	// Step 3: running python3 /tmp/repro.py fails with exit 1 -> sets HasFailingRepro=true!
	ft.OnStepToolsCompleted(3, []ToolExecFact{{
		CallID: "cmd1", ToolName: core.CommandTool, Status: "failed",
		Args: map[string]any{"command": "python3 /tmp/repro.py"}, ExitCode: intPtr(1),
		Stderr: "2026-12-16 10:00:01 AssertionError at 0x7fff1234 line:42",
	}}, core.Usage{})
	snap = ft.Snapshot()
	if !snap.HasFailingRepro || !snap.StepHadTestFail || snap.LastTestStep != 3 || snap.LastTestExitCode == nil || *snap.LastTestExitCode != 1 {
		t.Fatalf("expected HasFailingRepro=true after failing repro, got %+v", snap)
	}

	// Step 4: edit source file -> LastSourceEditStep=4, EditedSourceFiles=["pkg/parser.go"].
	ft.OnStepToolsCompleted(4, []ToolExecFact{{
		CallID: "e1", ToolName: core.EditFileTool, Status: "completed", TargetPath: "pkg/parser.go",
	}}, core.Usage{})
	snap = ft.Snapshot()
	if snap.LastSourceEditStep != 4 || !snap.StepHadSourceEdit || len(snap.EditedSourceFiles) != 1 {
		t.Fatalf("unexpected snap after source edit: %+v", snap)
	}

	// Verify NormalizeErrorHash ignores timestamps, hex pointers, and line numbers.
	h1 := NormalizeErrorHash("2026-12-16T10:00:01Z panic at 0xdeadbeef foo.go:42")
	h2 := NormalizeErrorHash("2026-12-16T10:05:99Z panic at 0x12345678 foo.go:88")
	if h1 != h2 {
		t.Fatalf("expected normalized hashes to match, got %s vs %s", h1, h2)
	}
}

func TestBuiltinEngineeringGateRoutingAndConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Enabled || cfg.Budget.MaxRunOutputTokens != 200_000 || cfg.FreshContextAudit.MinStepForContextRot != 10 {
		t.Fatalf("unexpected DefaultConfig: %+v", cfg)
	}
	if DeriveContextRotAuditTokens(1_000_000) != 80_000 {
		t.Fatalf("expected 80_000 cap, got %d", DeriveContextRotAuditTokens(1_000_000))
	}
	if DeriveContextRotAuditTokens(128_000) != 64_000 {
		t.Fatalf("expected 64_000 (50%% of 128K), got %d", DeriveContextRotAuditTokens(128_000))
	}

	// Non-engineering (pure chat / read-only) agent gets ONLY budget gates.
	if HasEngineeringToolNames([]string{core.ReadFileTool, core.GrepTool, "web_search"}) {
		t.Fatal("read-only tools must not enable engineering gates")
	}
	nonEng := BuildBuiltinGates(cfg, false)
	if len(nonEng) != 2 {
		t.Fatalf("expected only 2 budget gates for non-engineering agent, got %d", len(nonEng))
	}

	// Engineering agent gets all 5 builtin gates.
	if !HasEngineeringToolNames([]string{core.ReadFileTool, core.EditFileTool}) {
		t.Fatal("edit_file must enable engineering gates")
	}
	eng := BuildBuiltinGates(cfg, true)
	if len(eng) != 5 {
		t.Fatalf("expected 5 builtin gates for engineering agent, got %d", len(eng))
	}
}

func TestEngineArbitrationCooldownsAndStopBreaker(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	eng := NewEngine(BuildBuiltinGates(cfg, true), EngineOption{
		GlobalCooldownSteps: cfg.GlobalCooldownSteps,
		MaxStopBlocks:       cfg.RedBeforeGreen.MaxStopBlocks,
	})

	// 1. BeforeModelCall hard stop on MaxRunOutputTokens=200_000.
	act, err := eng.Evaluate(ctx, EventBeforeModelCall, &RunSnapshot{
		Step:               5,
		MaxSteps:           100,
		TotalOutputTokens:  200_000,
		MaxRunOutputTokens: 200_000,
	}, nil)
	if err != nil || act.Type != ActionTerminate || act.TerminationCode != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded ActionTerminate, got %+v err=%v", act, err)
	}

	// 2. ExplorationStallGate fires at ReadOnlyStreak=12, then respects single-gate + global cooldown.
	act, err = eng.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:           12,
		MaxSteps:       100,
		ReadOnlyStreak: 12,
	}, nil)
	if err != nil || act.Type != ActionInjectReminder || act.GateName != "exploration_stall" {
		t.Fatalf("expected exploration_stall reminder, got %+v err=%v", act, err)
	}
	// Next step (13) is within cooldown -> ActionNoop.
	act, err = eng.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:           13,
		MaxSteps:       100,
		ReadOnlyStreak: 13,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected cooldown ActionNoop at step 13, got %+v err=%v", act, err)
	}

	// 3. RedBeforeGreenGate blocks stop up to MaxStopBlocks (2) when edits are unverified,
	// then releases stop (FailOnStopLimit=false) without terminating the run.
	snapUnverified := &RunSnapshot{
		Step:               20,
		MaxSteps:           100,
		EditedSourceFiles:  []string{"main.go"},
		LastSourceEditStep: 19,
		LastTestStep:       10,
		LastTestExitCode:   intPtr(0),
	}
	act, err = eng.Evaluate(ctx, EventBeforeStop, snapUnverified, nil)
	if err != nil || act.Type != ActionBlockStop || act.FailOnStopLimit {
		t.Fatalf("expected non-fatal ActionBlockStop on first unverified stop, got %+v err=%v", act, err)
	}
	snapUnverified.StopBlockCount = 2
	act, err = eng.Evaluate(ctx, EventBeforeStop, snapUnverified, nil)
	if err != nil || act.Type != ActionNoop || act.Metadata["stop_limit_released"] != true {
		t.Fatalf("expected RedBeforeGreenGate to release stop after MaxStopBlocks, got %+v err=%v", act, err)
	}

	// 4. FreshContextAuditGate triggers on 3 identical tail error hashes (Priority 80 > RedBeforeGreen 60).
	eng2 := NewEngine(BuildBuiltinGates(cfg, true), EngineOption{GlobalCooldownSteps: 2, MaxStopBlocks: 2})
	act, err = eng2.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:              5,
		MaxSteps:          100,
		StepHadError:      true,
		RecentErrorHashes: []string{"abc", "abc", "abc"},
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || act.SubAgentSpec == nil || act.SubAgentSpec.Mode != SubAgentAdvisory {
		t.Fatalf("expected FreshContextAuditGate advisory subagent, got %+v err=%v", act, err)
	}
	if act.SubAgentSpec.MaxSteps != 8 || act.SubAgentSpec.MaxOutputTokens != 15_000 || act.SubAgentSpec.EnableReadOnlyExec {
		t.Fatalf("unexpected audit subagent spec: %+v", act.SubAgentSpec)
	}

	// 5. High context without MinStepForContextRot (step < 10) must NOT trigger FreshContextAuditGate.
	eng3 := NewEngine(BuildBuiltinGates(cfg, true), EngineOption{GlobalCooldownSteps: 2, MaxStopBlocks: 2})
	act, err = eng3.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:             3,
		MaxSteps:         100,
		MaxContextWindow: 128_000,
		LastPromptTokens: 70_000,
	}, nil)
	if err != nil || act.Type != ActionNoop {
		t.Fatalf("expected ActionNoop before MinStepForContextRot=10, got %+v err=%v", act, err)
	}
	// At step 10 it triggers.
	act, err = eng3.Evaluate(ctx, EventAfterStep, &RunSnapshot{
		Step:             10,
		MaxSteps:         100,
		MaxContextWindow: 128_000,
		LastPromptTokens: 70_000,
	}, nil)
	if err != nil || act.Type != ActionSpawnSubAgent || !strings.Contains(act.SubAgentSpec.Prompt, "high_context_without_progress") {
		t.Fatalf("expected high_context_without_progress audit at step 10, got %+v err=%v", act, err)
	}
}
