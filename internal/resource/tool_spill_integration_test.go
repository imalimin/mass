package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func TestCommandSpillAndReadGrepRecallWithTOSCache(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	sessionRoot := t.TempDir()
	blobs := newCountingBlobs()
	store := &ToolOutputStore{
		Root:          sessionRoot,
		Prefix:        "mass",
		Blobs:         blobs,
		MaxSpillBytes: 16 << 20,
		CacheTTL:      time.Hour,
	}
	space := storage.NewShortID()
	session := storage.NewShortID()
	snap := run.Snapshot{
		ID:        storage.NewShortID(),
		SpaceID:   space,
		SessionID: session,
		ActorID:   "actor-1",
		Definition: run.Definition{
			ToolPolicy: run.ToolPolicy{TimeoutMS: 5000, MaxLogBytes: 65536},
		},
	}

	// Simulate a large stdout (30 KiB) + concise stderr ("FATAL: test failed")
	// exceeding inlineBytes (4 KiB).
	var bigOut strings.Builder
	bigOut.WriteString("START_BANNER\n")
	for i := 1; i <= 600; i++ {
		if i == 350 {
			bigOut.WriteString("LINE_350_NEEDLE_ERROR: something broke in module X\n")
			continue
		}
		fmt.Fprintf(&bigOut, "log line %04d: %s\n", i, strings.Repeat("a", 40))
	}
	bigOut.WriteString("END_SUMMARY: 1 failed\n")

	cmdSvc := &CommandService{
		Workspaces:         stubCommandWorkspace{dir: wsDir},
		ToolOutputs:        store,
		InlineBytes:        4096,
		StderrReserveBytes: 1024,
		MaxSpillBytes:      16 << 20,
		ExecuteWithOptions: func(_ context.Context, _ string, _ string, _ []string, opts CommandOptions, _ int) (CommandOutput, error) {
			if opts.ToolOutputDir == "" {
				t.Fatal("expected ToolOutputDir to be populated")
			}
			code := 1
			return CommandOutput{
				Started:  true,
				ExitCode: &code,
				Stdout:   bigOut.String(),
				Stderr:   "FATAL: unit test failed on pkg/foo\n",
			}, errors.New("exit status 1")
		},
	}

	res, err := cmdSvc.RunCall(ctx, snap, "call-cmd-1", "sh", []string{"-c", "go test ./..."})
	if err != nil {
		t.Fatalf("RunCall failed: %v", err)
	}
	if !res.Truncated || res.Complete {
		t.Fatalf("expected truncated=true complete=false, got %+v", res)
	}
	if len(res.SpilledOutputs) != 1 {
		t.Fatalf("expected 1 spilled output, got %+v", res.SpilledOutputs)
	}
	sp := res.SpilledOutputs[0]
	if sp.Field != "stdout" || sp.Path != "tool-outputs/call-cmd-1.stdout.txt" {
		t.Fatalf("unexpected spilled output metadata: %+v", sp)
	}
	modelPath := "$" + run.SessionDirEnv + "/" + sp.Path
	var out CommandOutput
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode == nil || *out.ExitCode != 1 {
		t.Fatalf("expected exit_code=1 preserved, got %+v", out)
	}
	if !strings.Contains(out.Stderr, "FATAL: unit test failed") {
		t.Fatalf("expected stderr preserved with dedicated budget, got %q", out.Stderr)
	}
	if !strings.Contains(out.Stdout, "START_BANNER") || !strings.Contains(out.Stdout, "END_SUMMARY") {
		t.Fatalf("expected head+tail in stdout preview, got %q", out.Stdout)
	}
	if !strings.Contains(out.Stdout, "$MASS_SESSION_DIR/"+sp.Path) {
		t.Fatalf("expected $MASS_SESSION_DIR path hint in stdout preview, got %q", out.Stdout)
	}

	// Verify read_file + grep recall (cache hit -> 0 TOS opens).
	fileSvc := &FileService{
		Workspaces:       stubCommandWorkspace{dir: wsDir},
		ToolOutputs:      store,
		ReadPreviewBytes: 16384,
		InlineBytes:      4096,
		MaxBytes:         1 << 20,
		Check:            func(context.Context, run.Snapshot) error { return nil },
	}
	startLine, endLine := 349, 351
	readRes, err := fileSvc.Read(ctx, snap, ReadFileInput{
		Path:  "$MASS_SESSION_DIR/" + sp.Path,
		Range: &run.Range{StartLine: &startLine, EndLine: &endLine},
	})
	if err != nil {
		t.Fatalf("read_file explicit $MASS_SESSION_DIR failed: %v", err)
	}
	if !strings.Contains(string(readRes.Data), "LINE_350_NEEDLE_ERROR") {
		t.Fatalf("expected line 350 content, got %s", readRes.Data)
	}
	if blobs.openCount.Load() != 0 {
		t.Fatalf("expected local cache hit (0 TOS opens), got %d", blobs.openCount.Load())
	}

	// Bare relative path "tool-outputs/..." must NOT leak into spilled outputs
	// (strict workspace namespace isolation).
	if _, err := fileSvc.Read(ctx, snap, ReadFileInput{Path: sp.Path}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected bare relative path to resolve only in workspace (ENOENT), got %v", err)
	}
	if _, err := fileSvc.Grep(ctx, snap, GrepInput{Pattern: "LINE_350_NEEDLE_ERROR", Path: sp.Path}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected bare relative path grep to resolve only in workspace (ENOENT), got %v", err)
	}

	// Clear local cache -> explicit $MASS_SESSION_DIR/... hydrates from TOS once.
	localPath, _, _ := store.Paths(space, session, sp.Path)
	if err := os.Remove(localPath); err != nil {
		t.Fatal(err)
	}
	hydratedRes, err := fileSvc.Read(ctx, snap, ReadFileInput{
		Path:  modelPath,
		Range: &run.Range{StartLine: &startLine, EndLine: &endLine},
	})
	if err != nil {
		t.Fatalf("read_file via AccessPath after cache clear failed: %v", err)
	}
	if !strings.Contains(string(hydratedRes.Data), "LINE_350_NEEDLE_ERROR") {
		t.Fatalf("expected line 350 after TOS hydrate, got %s", hydratedRes.Data)
	}
	if blobs.openCount.Load() != 1 {
		t.Fatalf("expected 1 TOS open on cache miss, got %d", blobs.openCount.Load())
	}

	// grep on spilled file hits hydrated local cache (still 1 TOS open).
	grepRes, err := fileSvc.Grep(ctx, snap, GrepInput{
		Pattern: "LINE_350_NEEDLE_ERROR",
		Path:    "$MASS_SESSION_DIR/" + sp.Path,
	})
	if err != nil {
		t.Fatalf("grep on spilled output failed: %v", err)
	}
	if !strings.Contains(string(grepRes.Data), "LINE_350_NEEDLE_ERROR") {
		t.Fatalf("expected grep hit on spilled output, got %s", grepRes.Data)
	}
	if blobs.openCount.Load() != 1 {
		t.Fatalf("expected grep to hit local cache, opens=%d", blobs.openCount.Load())
	}

	// write_file / edit_file must reject $MASS_SESSION_DIR paths as read-only.
	if _, err := fileSvc.Write(ctx, snap, WriteFileInput{Path: "$MASS_SESSION_DIR/" + sp.Path, Content: "x"}); err == nil || !strings.Contains(err.Error(), "tool_output_read_only") {
		t.Fatalf("expected tool_output_read_only from Write, got %v", err)
	}
	if _, err := fileSvc.Edit(ctx, snap, EditInput{Path: "$MASS_SESSION_DIR/" + sp.Path, Edits: []Edit{{Old: "a", New: "b"}}}); err == nil || !strings.Contains(err.Error(), "tool_output_read_only") {
		t.Fatalf("expected tool_output_read_only from Edit, got %v", err)
	}
}

func TestGrepAndGlobSpillAndLargeSpilledFileGrep(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	sessionRoot := t.TempDir()
	blobs := newCountingBlobs()
	store := &ToolOutputStore{
		Root:          sessionRoot,
		Prefix:        "mass",
		Blobs:         blobs,
		MaxSpillBytes: 16 << 20,
	}
	space := storage.NewShortID()
	session := storage.NewShortID()
	snap := run.Snapshot{SpaceID: space, SessionID: session, ActorID: "actor-1"}

	// Create 120 files with long names so glob exceeds 2 KiB inline limit,
	// and a file with 200 matching lines so grep exceeds 2 KiB inline limit.
	sub := filepath.Join(wsDir, "very_long_directory_name_for_testing_glob_spill")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 120; i++ {
		name := filepath.Join(sub, fmt.Sprintf("generated_module_component_item_%03d.txt", i))
		if err := os.WriteFile(name, []byte("ok\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var grepBody strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&grepBody, "MATCH_TOKEN line %03d payload %s\n", i, strings.Repeat("z", 40))
	}
	if err := os.WriteFile(filepath.Join(wsDir, "big.log"), []byte(grepBody.String()), 0600); err != nil {
		t.Fatal(err)
	}

	fileSvc := &FileService{
		Workspaces:       stubCommandWorkspace{dir: wsDir},
		ToolOutputs:      store,
		ReadPreviewBytes: 16384,
		InlineBytes:      2048,
		Check:            func(context.Context, run.Snapshot) error { return nil },
	}

	// 1. Glob spills oversized match list.
	globRes, err := fileSvc.Glob(ctx, snap, GlobInput{CallID: "call-glob-1", Pattern: "**/*.txt", Limit: 200})
	if err != nil {
		t.Fatalf("Glob failed: %v", err)
	}
	if !globRes.Truncated || len(globRes.SpilledOutputs) != 1 {
		t.Fatalf("expected glob spilled output, got truncated=%v spilled=%+v", globRes.Truncated, globRes.SpilledOutputs)
	}
	if globRes.SpilledOutputs[0].Path != "tool-outputs/call-glob-1.matches.txt" {
		t.Fatalf("unexpected glob spill path: %+v", globRes.SpilledOutputs[0])
	}
	// Can read spilled glob file back via read_file using $MASS_SESSION_DIR/<path>.
	startLine, endLine := 115, 120
	globRead, err := fileSvc.Read(ctx, snap, ReadFileInput{
		Path:  "$" + run.SessionDirEnv + "/" + globRes.SpilledOutputs[0].Path,
		Range: &run.Range{StartLine: &startLine, EndLine: &endLine},
	})
	if err != nil || !strings.Contains(string(globRead.Data), "item_119.txt") {
		t.Fatalf("expected tail glob match via read_file, err=%v data=%s", err, globRead.Data)
	}

	// 2. Grep spills oversized match list.
	grepRes, err := fileSvc.Grep(ctx, snap, GrepInput{CallID: "call-grep-1", Pattern: "MATCH_TOKEN", Path: "big.log", Limit: 200})
	if err != nil {
		t.Fatalf("Grep failed: %v", err)
	}
	if !grepRes.Truncated || len(grepRes.SpilledOutputs) != 1 {
		t.Fatalf("expected grep spilled output, got truncated=%v spilled=%+v", grepRes.Truncated, grepRes.SpilledOutputs)
	}
	if grepRes.SpilledOutputs[0].Path != "tool-outputs/call-grep-1.matches.txt" {
		t.Fatalf("unexpected grep spill path: %+v", grepRes.SpilledOutputs[0])
	}

	// 3. Grep can search a >2 MiB spilled output file (beyond normal maxGrepFileBytes=2 MiB).
	largeLog := strings.Repeat("filler line padding\n", 130000) + "UNIQUE_END_NEEDLE_3MB\n"
	largeSpill, err := store.SaveBytes(ctx, space, session, "call-big-3mb", "stdout", []byte(largeLog), false)
	if err != nil {
		t.Fatalf("SaveBytes 3MB failed: %v", err)
	}
	if largeSpill.Bytes <= 2<<20 {
		t.Fatalf("expected >2 MiB file, got %d", largeSpill.Bytes)
	}
	hitRes, err := fileSvc.Grep(ctx, snap, GrepInput{
		Pattern: "UNIQUE_END_NEEDLE_3MB",
		Path:    "$" + run.SessionDirEnv + "/" + largeSpill.Path,
	})
	if err != nil {
		t.Fatalf("grep on >2 MiB spilled file failed: %v", err)
	}
	if !strings.Contains(string(hitRes.Data), "UNIQUE_END_NEEDLE_3MB") {
		t.Fatalf("expected grep to find needle in >2 MiB spilled file, got %s", hitRes.Data)
	}
}
