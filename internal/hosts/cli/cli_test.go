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
	"github.com/imalimin/mass/pkg/harness/provider/openai"
)

func TestCLIEnvPreservesHomeStripsAPIKeyAndKeepsBackgroundDaemon(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	spillDir := t.TempDir()

	t.Setenv("MASS_API_KEY", "env-key-must-be-ignored")
	t.Setenv("MASS_BASE_URL", "https://env.example.test/v1")
	creds, err := NewStaticCredentials("secret-should-never-leak", "https://api.example.test/v1")
	if err != nil {
		t.Fatalf("new creds: %v", err)
	}
	if os.Getenv("MASS_API_KEY") != "" || os.Getenv("MASS_BASE_URL") != "" {
		t.Fatal("ambient MASS_API_KEY / MASS_BASE_URL should be scrubbed from process env")
	}
	k, u, _ := creds(ctx)
	if k != "secret-should-never-leak" || u != "https://api.example.test/v1" {
		t.Fatalf("unexpected credentials key=%q baseURL=%q", k, u)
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

func TestCLIEnvRejectsNonRegularFilesWithoutBlocking(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	wd := t.TempDir()
	env, err := NewEnv(EnvConfig{WorkDir: wd, SpillRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Create a named FIFO (blocking os.Open would hang until deadline) and a normal file alongside it.
	fifoPath := filepath.Join(wd, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	normalPath := filepath.Join(wd, "normal.txt")
	if err := os.WriteFile(normalPath, []byte("alpha\nneedle-ok\nomega\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	assertNotRegular := func(op string, err error) {
		t.Helper()
		var te *harness.ToolError
		if !errors.As(err, &te) || te.Code != "not_regular_file" {
			t.Fatalf("%s: expected ToolError(not_regular_file), got %T %v", op, err, err)
		}
	}

	// FIFO must be rejected immediately without blocking on ReadFile, EditFile, and direct Grep.
	_, err = env.ReadFile(ctx, harness.ReadFileReq{Path: "pipe.fifo"})
	assertNotRegular("ReadFile(fifo)", err)

	_, err = env.EditFile(ctx, harness.EditFileReq{
		Path:  "pipe.fifo",
		Edits: []harness.EditSpec{{OldText: "a", NewText: "b"}},
	})
	assertNotRegular("EditFile(fifo)", err)

	_, err = env.Grep(ctx, harness.GrepReq{Path: "pipe.fifo", Pattern: "needle"})
	assertNotRegular("Grep(fifo)", err)

	// Directory Grep must skip the FIFO without blocking and still match the regular file.
	grepResp, err := env.Grep(ctx, harness.GrepReq{Path: ".", Pattern: "needle-ok"})
	if err != nil {
		t.Fatalf("directory grep with FIFO failed: %v", err)
	}
	if len(grepResp.Matches) != 1 || grepResp.Matches[0].Path != "normal.txt" {
		t.Fatalf("unexpected directory grep matches: %+v", grepResp.Matches)
	}
	if grepResp.SkippedFiles < 1 {
		t.Fatalf("expected FIFO to be counted in SkippedFiles, got %+v", grepResp)
	}

	// /dev/zero (device file with Size() == 0) must also be rejected across all three tools.
	if _, statErr := os.Stat("/dev/zero"); statErr == nil {
		_, err = env.ReadFile(ctx, harness.ReadFileReq{Path: "/dev/zero"})
		assertNotRegular("ReadFile(/dev/zero)", err)

		_, err = env.EditFile(ctx, harness.EditFileReq{
			Path:  "/dev/zero",
			Edits: []harness.EditSpec{{OldText: "a", NewText: "b"}},
		})
		assertNotRegular("EditFile(/dev/zero)", err)

		_, err = env.Grep(ctx, harness.GrepReq{Path: "/dev/zero", Pattern: "needle"})
		assertNotRegular("Grep(/dev/zero)", err)
	}
}

func TestCLIEnvBoundedReadsAndLongNoNewlineFiles(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()
	env, err := NewEnv(EnvConfig{WorkDir: wd, SpillRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// 3 MiB single line without any newline, with a needle near the tail (within 4 MiB grep cap).
	longNoNL := strings.Repeat("a", (3<<20)-16) + "NEEDLE_TAIL_1234"
	if err := os.WriteFile(filepath.Join(wd, "long_line.txt"), []byte(longNoNL), 0o600); err != nil {
		t.Fatal(err)
	}
	// 5 MiB file exceeding both 4 MiB edit cap and 4 MiB grep cap.
	oversized := strings.Repeat("b", 5<<20)
	if err := os.WriteFile(filepath.Join(wd, "huge.txt"), []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Line-range ReadFile on a 3 MiB no-newline file stays strictly bounded to MaxPreviewBytes.
	startLine, endLine := 1, 5
	readResp, err := env.ReadFile(ctx, harness.ReadFileReq{
		Path:            "long_line.txt",
		Range:           &harness.Range{StartLine: &startLine, EndLine: &endLine},
		MaxPreviewBytes: 4096,
	})
	if err != nil {
		t.Fatalf("ReadFile line range on long no-newline file failed: %v", err)
	}
	if len(readResp.Content) != 4096 || !readResp.Truncated || readResp.Complete {
		t.Fatalf("expected bounded 4096-byte truncated preview, got len=%d truncated=%v complete=%v",
			len(readResp.Content), readResp.Truncated, readResp.Complete)
	}

	// 2. Byte-range ReadFile caps huge requested Length to DefaultPreviewBytes (64 KiB).
	off, hugeLen := int64(0), int64(10<<20)
	byteResp, err := env.ReadFile(ctx, harness.ReadFileReq{
		Path:  "long_line.txt",
		Range: &harness.Range{Offset: &off, Length: &hugeLen},
	})
	if err != nil {
		t.Fatalf("ReadFile byte range failed: %v", err)
	}
	if byteResp.Length != int64(harness.DefaultPreviewBytes) || !byteResp.Truncated {
		t.Fatalf("expected byte range capped at %d bytes, got len=%d truncated=%v",
			harness.DefaultPreviewBytes, byteResp.Length, byteResp.Truncated)
	}

	// 3. EditFile rejects files exceeding maxEditFileBytes (4 MiB).
	_, err = env.EditFile(ctx, harness.EditFileReq{
		Path:  "huge.txt",
		Edits: []harness.EditSpec{{OldText: "bbbb", NewText: "cccc"}},
	})
	var te *harness.ToolError
	if !errors.As(err, &te) || te.Code != "file_too_large" {
		t.Fatalf("expected ToolError(file_too_large) on 5 MiB EditFile, got %T %v", err, err)
	}

	// 4. Streaming Grep matches the needle at the tail of a 3 MiB single line and skips the 5 MiB file.
	grepResp, err := env.Grep(ctx, harness.GrepReq{Path: ".", Pattern: "NEEDLE_TAIL_1234"})
	if err != nil {
		t.Fatalf("Grep on long no-newline file failed: %v", err)
	}
	if len(grepResp.Matches) != 1 || grepResp.Matches[0].Path != "long_line.txt" || grepResp.Matches[0].Line != 1 {
		t.Fatalf("expected sliding-window match on long_line.txt:1, got %+v", grepResp.Matches)
	}
	if grepResp.SkippedFiles != 1 {
		t.Fatalf("expected 5 MiB huge.txt to be skipped, got SkippedFiles=%d", grepResp.SkippedFiles)
	}
}

func TestTrajectoryObserverStreamingFlushAndToolThrottling(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "trajectory.json")
	obs := NewTrajectoryObserver(outPath, "s-throttle", "v1", "gpt-test", "solve")
	obs.mu.Lock()
	obs.flushMinInterval = time.Hour
	obs.mu.Unlock()

	in1, out1 := int64(10), int64(5)
	obs.Emit(context.Background(), harness.Event{
		Kind:      harness.EventModelAttemptCompleted,
		Timestamp: time.Now().UTC(),
		Reply: &harness.ModelReply{
			Message: harness.Message{
				Role: "assistant",
				ToolCalls: []harness.ToolCall{{
					ID:        "call-1",
					Name:      harness.ReadFileTool,
					Arguments: `{"path":"a.go"}`,
				}},
			},
			Usage: harness.Usage{Input: &in1, Output: &out1},
		},
	})

	// Tool completion immediately after model attempt is throttled on disk, but visible in Snapshot().
	obs.Emit(context.Background(), harness.Event{
		Kind:      harness.EventToolCompleted,
		Timestamp: time.Now().UTC(),
		CallID:    "call-1",
		ToolResult: &harness.ToolResult{
			CallID: "call-1",
			Status: "completed",
		},
	})

	rawBefore, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read trajectory before explicit flush: %v", err)
	}
	var diskBefore ATIFTrajectory
	if err := json.Unmarshal(rawBefore, &diskBefore); err != nil {
		t.Fatalf("unmarshal trajectory before explicit flush: %v", err)
	}
	if len(diskBefore.Steps) != 2 || diskBefore.Steps[1].Observation != nil {
		t.Fatalf("expected EventToolCompleted disk write to be throttled, got steps=%+v", diskBefore.Steps)
	}
	snap := obs.Snapshot()
	if snap.Steps[1].Observation == nil || len(snap.Steps[1].Observation.Results) != 1 {
		t.Fatalf("expected Snapshot() to include buffered tool result immediately, got %+v", snap.Steps[1])
	}

	// Explicit Flush streams the buffered tool observation atomically to disk.
	if err := obs.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	rawAfter, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read trajectory after explicit flush: %v", err)
	}
	var diskAfter ATIFTrajectory
	if err := json.Unmarshal(rawAfter, &diskAfter); err != nil {
		t.Fatalf("unmarshal trajectory after explicit flush: %v", err)
	}
	if diskAfter.Steps[1].Observation == nil || len(diskAfter.Steps[1].Observation.Results) != 1 {
		t.Fatalf("expected flushed trajectory to contain tool observation, got %+v", diskAfter.Steps[1])
	}
}

func TestNewModelClientWithOptions(t *testing.T) {
	creds, err := NewStaticCredentials("sk-test", "https://api.example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewModelClientWithOptions("openai-responses", creds, ModelClientOptions{
		DisableEncryptedReasoning: true,
		ReasoningSummary:          "none",
	})
	if err != nil {
		t.Fatalf("NewModelClientWithOptions failed: %v", err)
	}
	rc, ok := client.(*openai.ResponsesClient)
	if !ok {
		t.Fatalf("expected *openai.ResponsesClient, got %T", client)
	}
	if !rc.DisableEncryptedReasoning || rc.ReasoningSummary != "none" {
		t.Fatalf("unexpected ResponsesClient options: DisableEncryptedReasoning=%v ReasoningSummary=%q",
			rc.DisableEncryptedReasoning, rc.ReasoningSummary)
	}
	if _, err := NewModelClientWithOptions("openai-responses", creds, ModelClientOptions{
		ReasoningSummary: "invalid-mode",
	}); err == nil {
		t.Fatal("expected error on invalid ReasoningSummary")
	}
}
