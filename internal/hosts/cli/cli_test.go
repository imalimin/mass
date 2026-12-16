package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/imalimin/mass/pkg/harness"
)

func TestCLIEnvPreservesHomeStripsAPIKeyAndKeepsBackgroundDaemon(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	spillDir := t.TempDir()

	t.Setenv("MASS_API_KEY", "secret-should-never-leak")
	creds, err := LoadAndScrubCredentials("https://api.example.test/v1")
	if err != nil {
		t.Fatalf("load creds: %v", err)
	}
	if os.Getenv("MASS_API_KEY") != "" {
		t.Fatal("MASS_API_KEY should be scrubbed from process env")
	}
	k, _, _ := creds(ctx)
	if k != "secret-should-never-leak" {
		t.Fatalf("unexpected key %q", k)
	}

	env, err := NewEnv(EnvConfig{WorkDir: wd, SpillRoot: spillDir})
	if err != nil {
		t.Fatal(err)
	}

	// Verify real HOME is preserved and MASS_API_KEY is absent in child process.
	resp, err := env.Exec(ctx, harness.ExecReq{
		Command:  `printf "HOME=%s|KEY=%s|SESS=%s" "$HOME" "$MASS_API_KEY" "$MASS_SESSION_DIR"`,
		UseShell: true,
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("exec env check: %v", err)
	}
	expectedHome := os.Getenv("HOME")
	if !strings.Contains(resp.Stdout, "HOME="+expectedHome+"|KEY=|SESS="+spillDir) {
		t.Fatalf("unexpected child env output: %q", resp.Stdout)
	}

	// Verify background daemon survives normal command exit.
	pidFile := filepath.Join(wd, "daemon.pid")
	resp, err = env.Exec(ctx, harness.ExecReq{
		Command:  `sleep 30 >/dev/null 2>&1 </dev/null & echo $! > "` + pidFile + `"`,
		UseShell: true,
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("start background daemon: %v", err)
	}
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected background daemon pid %d to survive normal exit, got %v", pid, err)
	}

	// Verify virtual spill path round-trip via SaveSpill + ReadFile + Grep.
	sp, err := env.SaveSpill(ctx, harness.SpillReq{CallID: "call1", Field: "stdout", Data: []byte("line1\nneedle-token\nline3\n")})
	if err != nil {
		t.Fatalf("save spill: %v", err)
	}
	vPath := "$" + harness.SessionDirEnv + "/" + sp.Path
	readResp, err := env.ReadFile(ctx, harness.ReadFileReq{Path: vPath})
	if err != nil || !strings.Contains(readResp.Content, "needle-token") {
		t.Fatalf("read spilled virtual path failed: resp=%+v err=%v", readResp, err)
	}
	grepResp, err := env.Grep(ctx, harness.GrepReq{Path: vPath, Pattern: "needle-token"})
	if err != nil || len(grepResp.Matches) != 1 || grepResp.Matches[0].Line != 2 {
		t.Fatalf("grep spilled virtual path failed: resp=%+v err=%v", grepResp, err)
	}

	// Verify timeout kills stuck process.
	_, err = env.Exec(ctx, harness.ExecReq{
		Command:  "sleep 10",
		UseShell: true,
		Timeout:  150 * time.Millisecond,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on timeout, got %v", err)
	}
}

func TestTrajectoryObserverIncrementalAtomicFlushAndSubagentUsage(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "trajectory.json")
	obs := NewTrajectoryObserver(outPath, "s1", "test-v1", "gpt-test", "solve task")

	in1, out1 := int64(100), int64(25)
	obs.Emit(context.Background(), harness.Event{
		Kind:      harness.EventModelAttemptCompleted,
		Timestamp: time.Now().UTC(),
		Reply: &harness.ModelReply{
			Message: harness.Message{Role: "assistant", Content: "main step"},
			Usage:   harness.Usage{Input: &in1, Output: &out1},
		},
	})
	in2, out2 := int64(50), int64(10)
	obs.Emit(context.Background(), harness.Event{
		Kind:      harness.EventSubagentFinished,
		Timestamp: time.Now().UTC(),
		SubagentTurn: &harness.SubagentTurn{
			SubagentID: "sub1",
			Usage:      harness.Usage{Input: &in2, Output: &out2},
		},
	})

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read trajectory: %v", err)
	}
	var got ATIFTrajectory
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal trajectory: %v", err)
	}
	if got.FinalMetrics.TotalPromptTokens != 150 || got.FinalMetrics.TotalCompletionTokens != 35 || got.FinalMetrics.SubagentTurns != 1 {
		t.Fatalf("unexpected trajectory metrics: %+v", got.FinalMetrics)
	}

	// Emit a gate termination audit event and verify ATIF extra fields flush cleanly.
	obs.Emit(context.Background(), harness.Event{
		Kind:      harness.EventGateAction,
		Timestamp: time.Now().UTC(),
		Step:      4,
		GateAudit: &harness.GateAuditRecord{
			Event:           "before_stop",
			GateName:        "declarative_verifier",
			Action:          "terminate",
			Priority:        90,
			TerminationCode: "verification_failed",
			Evidence:        "missing deliverable.txt",
		},
	})
	raw, err = os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read trajectory after gate action: %v", err)
	}
	var gotAfter ATIFTrajectory
	if err := json.Unmarshal(raw, &gotAfter); err != nil {
		t.Fatalf("unmarshal trajectory after gate action: %v", err)
	}
	if gotAfter.Extra["termination_reason"] != "verification_failed" || gotAfter.Extra["termination_evidence"] != "missing deliverable.txt" {
		t.Fatalf("expected ATIF termination fields, got extra=%+v", gotAfter.Extra)
	}
	events, ok := gotAfter.Extra["gate_events"].([]any)
	if !ok || len(events) != 1 {
		t.Fatalf("expected 1 gate_event in ATIF extra, got %+v", gotAfter.Extra["gate_events"])
	}
}
