package stdtools

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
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
