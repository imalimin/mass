package stdtools

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type stubEnv struct {
	readResp core.ReadFileResp
	execResp core.ExecResp
	spilled  []core.SpillReq
}

func (e *stubEnv) ReadFile(_ context.Context, _ core.ReadFileReq) (core.ReadFileResp, error) {
	return e.readResp, nil
}
func (e *stubEnv) WriteFile(_ context.Context, req core.WriteFileReq) (core.WriteFileResp, error) {
	return core.WriteFileResp{Path: req.Path, Size: int64(len(req.Content))}, nil
}
func (e *stubEnv) EditFile(_ context.Context, req core.EditFileReq) (core.EditFileResp, error) {
	return core.EditFileResp{Path: req.Path, Replacements: len(req.Edits)}, nil
}
func (e *stubEnv) Glob(_ context.Context, req core.GlobReq) (core.GlobResp, error) {
	return core.GlobResp{Path: req.Path, Pattern: req.Pattern, Matches: []string{"a.go"}}, nil
}
func (e *stubEnv) Grep(_ context.Context, req core.GrepReq) (core.GrepResp, error) {
	return core.GrepResp{Path: req.Path, Pattern: req.Pattern}, nil
}
func (e *stubEnv) Exec(_ context.Context, _ core.ExecReq) (core.ExecResp, error) {
	return e.execResp, nil
}
func (e *stubEnv) SaveSpill(_ context.Context, req core.SpillReq) (core.SpilledOutput, error) {
	e.spilled = append(e.spilled, req)
	return core.SpilledOutput{
		Field: req.Field,
		Path:  "tool-outputs/" + req.CallID + "." + req.Field + ".txt",
		Bytes: int64(len(req.Data)),
	}, nil
}

func TestReadFileImageNormalizationAndPutBlob(t *testing.T) {
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	store := memstore.New()
	env := &stubEnv{
		readResp: core.ReadFileResp{
			Path:         "shot.png",
			IsImage:      true,
			ImageMedia:   "image/png",
			RawImageData: buf.Bytes(),
		},
	}
	var reader core.ToolHandler
	for _, h := range All(env, store, Options{}) {
		if h.Spec().Name == core.ReadFileTool {
			reader = h
		}
	}
	res, err := reader.Execute(context.Background(), core.ToolCall{ID: "c1"}, map[string]any{"path": "shot.png"})
	if err != nil {
		t.Fatalf("read image: %v", err)
	}
	if len(res.Images) != 1 || res.Images[0].Width != 4 || !core.ValidRelativeImagePath(res.Images[0].Path) {
		t.Fatalf("unexpected image result: %+v", res)
	}
}

func TestRunCommandSpillsLargeOutput(t *testing.T) {
	zero := 0
	env := &stubEnv{
		execResp: core.ExecResp{
			ExitCode: &zero,
			Started:  true,
			Stdout:   strings.Repeat("x", 4096),
		},
	}
	var cmdTool core.ToolHandler
	for _, h := range All(env, memstore.New(), Options{InlineBytes: 512, StderrReserveBytes: 128}) {
		if h.Spec().Name == core.CommandTool {
			cmdTool = h
		}
	}
	res, err := cmdTool.Execute(context.Background(), core.ToolCall{ID: "cmd1"}, map[string]any{"command": "echo big"})
	if err != nil {
		t.Fatalf("run_command: %v", err)
	}
	if !res.Truncated || len(res.SpilledOutputs) != 1 || len(env.spilled) != 1 {
		t.Fatalf("expected spilled output, got res=%+v spilled=%d", res, len(env.spilled))
	}
}

type captureExecEnv struct {
	stubEnv
	reqs []core.ExecReq
}

func (e *captureExecEnv) Exec(_ context.Context, req core.ExecReq) (core.ExecResp, error) {
	e.reqs = append(e.reqs, req)
	zero := 0
	return core.ExecResp{ExitCode: &zero, Started: true, Stdout: "ok"}, nil
}

func TestRunCommandShellDefaultAndExplicitArgs(t *testing.T) {
	env := &captureExecEnv{}
	var cmdTool core.ToolHandler
	for _, h := range All(env, memstore.New(), Options{}) {
		if h.Spec().Name == core.CommandTool {
			cmdTool = h
		}
	}
	if _, err := cmdTool.Execute(context.Background(), core.ToolCall{ID: "c1"}, map[string]any{"command": "echo hi"}); err != nil {
		t.Fatalf("shell command failed: %v", err)
	}
	if _, err := cmdTool.Execute(context.Background(), core.ToolCall{ID: "c2"}, map[string]any{"command": "echo", "args": []any{"hi"}}); err != nil {
		t.Fatalf("explicit args command failed: %v", err)
	}
	if len(env.reqs) != 2 || !env.reqs[0].UseShell || env.reqs[1].UseShell || len(env.reqs[1].Args) != 1 || env.reqs[1].Args[0] != "hi" {
		t.Fatalf("unexpected ExecReq dispatch: %+v", env.reqs)
	}
}

type commandImageEnv struct {
	stubEnv
	creates  bool
	executes int
}

func (e *commandImageEnv) ReadFile(ctx context.Context, req core.ReadFileReq) (core.ReadFileResp, error) {
	if !e.readResp.IsImage {
		return core.ReadFileResp{}, fs.ErrNotExist
	}
	return e.stubEnv.ReadFile(ctx, req)
}

func (e *commandImageEnv) Exec(ctx context.Context, req core.ExecReq) (core.ExecResp, error) {
	e.executes++
	e.readResp.IsImage = e.creates
	return e.stubEnv.Exec(ctx, req)
}

func TestRunCommandAttachesOnlyNewImage(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	zero := 0
	for _, tc := range []struct {
		name            string
		exists, creates bool
	}{
		{name: "created", creates: true},
		{name: "already exists", exists: true},
		{name: "missing after success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &commandImageEnv{
				creates: tc.creates,
				stubEnv: stubEnv{
					execResp: core.ExecResp{Started: true, ExitCode: &zero, Stdout: "gesture completed"},
					readResp: core.ReadFileResp{
						Path: "shot.png", IsImage: tc.exists, ImageMedia: "image/png", RawImageData: buf.Bytes(),
					},
				},
			}
			tool := runCommandTool{env: env, store: memstore.New()}
			res, err := tool.Execute(t.Context(), core.ToolCall{ID: "cmd"}, map[string]any{
				"command": "example", "image_output": "shot.png",
			})
			if tc.exists {
				if err == nil || err.Error() != "image_output_exists" || env.executes != 0 {
					t.Fatalf("existing output did not prevent execution: %v, executions=%d", err, env.executes)
				}
				return
			}
			if err != nil || env.executes != 1 || res.SideEffect != "committed" {
				t.Fatalf("unexpected result: %+v, %v", res, err)
			}
			if tc.creates {
				if len(res.Images) != 1 || res.Images[0].Width != 4 {
					t.Fatalf("missing expected image: %+v", res.Images)
				}
			} else if len(res.Images) != 0 || !strings.Contains(string(res.Data), "image_output_error") {
				t.Fatalf("missing output error: %+v", res)
			}
		})
	}
}

func TestReadFileSameRunDedupCompactionAndOutlineTip(t *testing.T) {
	body := strings.Repeat("line of markdown text\n", 100) // > 1024 bytes
	env := &stubEnv{
		readResp: core.ReadFileResp{
			Path:       "docs/notes.md",
			Content:    body,
			SHA256:     "sha-v1",
			Size:       int64(len(body) * 3),
			TotalLines: 300,
			Complete:   false,
			Truncated:  true,
			Outline:    []string{"L1: # Intro", "L150: ## Details"},
		},
	}
	var reader core.ToolHandler
	for _, h := range All(env, memstore.New(), Options{}) {
		if h.Spec().Name == core.ReadFileTool {
			reader = h
		}
	}

	runCtx := core.WithToolExecScope(context.Background(), core.ToolExecScope{
		SessionID:      "sess-1",
		RunID:          "run-1",
		SummaryThrough: 0,
	})

	// 1. First read returns full content + outline + tip.
	r1, err := reader.Execute(runCtx, core.ToolCall{ID: "c1"}, map[string]any{"path": "docs/notes.md"})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	var m1 map[string]any
	if err := json.Unmarshal(r1.Data, &m1); err != nil {
		t.Fatal(err)
	}
	if m1["content"] != body || m1["deduplicated"] != nil {
		t.Fatalf("expected full content on first read, got %v", m1)
	}
	if tip, _ := m1["tip"].(string); !strings.Contains(tip, "outline") {
		t.Fatalf("expected outline tip on truncated unranged read, got %q", tip)
	}

	// 2. Second identical read in the same run+epoch returns compact deduplicated stub.
	r2, err := reader.Execute(runCtx, core.ToolCall{ID: "c2"}, map[string]any{"path": "docs/notes.md"})
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(r2.Data, &m2); err != nil {
		t.Fatal(err)
	}
	if m2["deduplicated"] != true || m2["unchanged"] != true || m2["content"] != nil {
		t.Fatalf("expected compact deduplicated result, got %v", m2)
	}

	// 3. Different range is NOT deduplicated.
	r3, err := reader.Execute(runCtx, core.ToolCall{ID: "c3"}, map[string]any{
		"path":  "docs/notes.md",
		"range": map[string]any{"start_line": float64(150), "end_line": float64(200)},
	})
	if err != nil {
		t.Fatalf("ranged read: %v", err)
	}
	var m3 map[string]any
	_ = json.Unmarshal(r3.Data, &m3)
	if m3["content"] != body || m3["deduplicated"] != nil {
		t.Fatalf("expected ranged read to return full content, got %v", m3)
	}

	// 4. After compaction (SummaryThrough advances), identical read returns full content again.
	postCompactCtx := core.WithToolExecScope(context.Background(), core.ToolExecScope{
		SessionID:      "sess-1",
		RunID:          "run-1",
		SummaryThrough: 10,
	})
	r4, err := reader.Execute(postCompactCtx, core.ToolCall{ID: "c4"}, map[string]any{"path": "docs/notes.md"})
	if err != nil {
		t.Fatalf("post-compact read: %v", err)
	}
	var m4 map[string]any
	_ = json.Unmarshal(r4.Data, &m4)
	if m4["content"] != body || m4["deduplicated"] != nil {
		t.Fatalf("expected post-compaction read to bypass stale dedup, got %v", m4)
	}

	// 5. Subagent with different SubagentID is isolated from parent dedup cache.
	subCtx := core.WithToolExecScope(context.Background(), core.ToolExecScope{
		SessionID:      "sess-1",
		RunID:          "sub-1",
		SubagentID:     "sub-1",
		SummaryThrough: 0,
	})
	r5, err := reader.Execute(subCtx, core.ToolCall{ID: "c5"}, map[string]any{"path": "docs/notes.md"})
	if err != nil {
		t.Fatalf("subagent read: %v", err)
	}
	var m5 map[string]any
	_ = json.Unmarshal(r5.Data, &m5)
	if m5["content"] != body || m5["deduplicated"] != nil {
		t.Fatalf("expected subagent read to be isolated from parent, got %v", m5)
	}

	// 6. When file sha256 changes, identical read returns updated content.
	env.readResp.SHA256 = "sha-v2"
	r6, err := reader.Execute(runCtx, core.ToolCall{ID: "c6"}, map[string]any{"path": "docs/notes.md"})
	if err != nil {
		t.Fatalf("modified read: %v", err)
	}
	var m6 map[string]any
	_ = json.Unmarshal(r6.Data, &m6)
	if m6["content"] != body || m6["deduplicated"] != nil {
		t.Fatalf("expected modified sha256 to return fresh content, got %v", m6)
	}
}
