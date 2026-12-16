package gates

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeProbe struct {
	files map[string]string
	execs map[string]struct {
		stdout   string
		stderr   string
		exitCode int
		err      error
	}
}

func (p *fakeProbe) ReadFile(_ context.Context, path string) (string, error) {
	if c, ok := p.files[path]; ok {
		return c, nil
	}
	return "", errors.New("file not found")
}

func (p *fakeProbe) ExecReadOnly(_ context.Context, cmd string) (string, string, int, error) {
	if err := ValidateReadOnlyCommand(cmd); err != nil {
		return "", "", -1, err
	}
	if res, ok := p.execs[cmd]; ok {
		return res.stdout, res.stderr, res.exitCode, res.err
	}
	return "", "", 0, nil
}

func TestParseSubAgentVerdict(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantVerdict string
		wantEvSub   string
	}{
		{"plain_pass", `{"verdict":"PASS","evidence":"all checks ok"}`, "PASS", "all checks ok"},
		{"fenced_fail", "Here is my verdict:\n```json\n{\"verdict\":\"fail\",\"evidence\":\"missing output file\"}\n```", "FAIL", "missing output file"},
		{"blocked_empty", "   ", "BLOCKED", "empty"},
		{"unparseable", "looks fine to me", "BLOCKED", "unparseable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseSubAgentVerdict(tc.input)
			if got.Verdict != tc.wantVerdict || !strings.Contains(strings.ToLower(got.Evidence), strings.ToLower(tc.wantEvSub)) {
				t.Fatalf("ParseSubAgentVerdict(%q) = %+v, want verdict=%s evidence~=%q", tc.input, got, tc.wantVerdict, tc.wantEvSub)
			}
		})
	}
}

func TestDeclarativeVerifierGateAndHonestDegradation(t *testing.T) {
	ctx := context.Background()
	probe := &fakeProbe{
		files: map[string]string{
			"output.txt": "hello world",
		},
		execs: map[string]struct {
			stdout   string
			stderr   string
			exitCode int
			err      error
		}{
			"git status --short": {stdout: "M app.go\n", exitCode: 0},
		},
	}

	verifier := NewDeclarativeVerifierGate("task_checks",
		DeclarativeRule{Name: "output_exists", Kind: RuleFileExists, Path: "output.txt"},
		DeclarativeRule{Name: "output_content", Kind: RuleFileContains, Path: "output.txt", Contains: "expected_token"},
		DeclarativeRule{Name: "no_forbidden_edits", Kind: RuleForbiddenPathEdit, ForbiddenPrefixes: []string{"tests/"}},
		DeclarativeRule{Name: "git_status_ok", Kind: RuleReadOnlyCommand, Command: "git status --short", ExpectExitCode: 0},
	)
	eng := NewEngine([]Gate{verifier}, EngineOption{MaxStopBlocks: 2})

	snap := &RunSnapshot{
		Step:              5,
		EditedSourceFiles: []string{"app.go"},
		EditedTestFiles:   []string{"tests/grade_test.go"},
	}

	// First stop attempt -> ActionBlockStop with FailOnStopLimit=true.
	act1, err := eng.Evaluate(ctx, EventBeforeStop, snap, probe)
	if err != nil || act1.Type != ActionBlockStop || !act1.FailOnStopLimit {
		t.Fatalf("expected ActionBlockStop (FailOnStopLimit=true), got %+v err=%v", act1, err)
	}
	if !strings.Contains(act1.Evidence, "output_content") || !strings.Contains(act1.Evidence, "no_forbidden_edits") {
		t.Fatalf("expected both failing rules in evidence, got %q", act1.Evidence)
	}

	// Second stop attempt with identical failure hash -> immediate escalation to ActionTerminate("verification_failed").
	vHash, _ := act1.Metadata["verifier_hash"].(string)
	snap.StopBlockCount = 1
	snap.RecentVerifierHashes = []string{vHash}
	act2, err := eng.Evaluate(ctx, EventBeforeStop, snap, probe)
	if err != nil || act2.Type != ActionTerminate || act2.TerminationCode != "verification_failed" {
		t.Fatalf("expected repeated-failure escalation to verification_failed, got %+v err=%v", act2, err)
	}

	// Once fixed, verifier returns ActionNoop (PASS).
	probe.files["output.txt"] = "hello expected_token"
	snap.EditedTestFiles = nil
	snap.StopBlockCount = 0
	snap.RecentVerifierHashes = nil
	act3, err := eng.Evaluate(ctx, EventBeforeStop, snap, probe)
	if err != nil || act3.Type != ActionNoop {
		t.Fatalf("expected ActionNoop after fixing assertions, got %+v err=%v", act3, err)
	}
}
