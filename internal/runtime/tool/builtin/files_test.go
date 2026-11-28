package builtin

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type stubDir struct {
	resource.WorkspaceDir
	root *os.Root
}

func (s stubDir) Root() *os.Root { return s.root }

type stubCommandWorkspace struct{ dir string }

func (s stubCommandWorkspace) With(_ context.Context, _, _ string, fn func(resource.WorkspaceDir) error) error {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fn(stubDir{root: root})
}

func TestRunCommandShellDefaultAndExplicitArgs(t *testing.T) {
	var gotName string
	var gotArgs []string
	svc := &resource.CommandService{
		Workspaces: stubCommandWorkspace{dir: t.TempDir()},
		ExecuteWithEnv: func(_ context.Context, _ string, name string, args []string, _ []string, _ int) (resource.CommandOutput, error) {
			gotName = name
			gotArgs = slices.Clone(args)
			code := 0
			return resource.CommandOutput{Started: true, ExitCode: &code, Stdout: "ok"}, nil
		},
	}
	h := &Handler{Command: svc}
	snap := run.Snapshot{Definition: run.Definition{ToolPolicy: run.ToolPolicy{TimeoutMS: 5000, MaxLogBytes: 4096}}}

	// 1. Default mode executes via sh -c.
	res, err := h.Execute(context.Background(), snap, run.Call{ID: "c1", Name: run.CommandTool}, map[string]any{
		"command": "echo hi | tr a-z A-Z",
	})
	if err != nil || res.Status != "completed" || gotName != "sh" || !slices.Equal(gotArgs, []string{"-c", "echo hi | tr a-z A-Z"}) {
		t.Fatalf("shell mode mismatch: err=%v status=%s got=%s %v", err, res.Status, gotName, gotArgs)
	}

	// 2. Explicit args mode invokes executable directly from PATH.
	res, err = h.Execute(context.Background(), snap, run.Call{ID: "c2", Name: run.CommandTool}, map[string]any{
		"command": "my-cli",
		"args":    []any{"--version"},
	})
	if err != nil || res.Status != "completed" || gotName != "my-cli" || !slices.Equal(gotArgs, []string{"--version"}) {
		t.Fatalf("explicit args mode mismatch: err=%v status=%s got=%s %v", err, res.Status, gotName, gotArgs)
	}

	// 3. Explicit args mode rejects slash paths.
	if _, err = h.Execute(context.Background(), snap, run.Call{ID: "c3", Name: run.CommandTool}, map[string]any{
		"command": "./outside",
		"args":    []any{},
	}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for slash command with args, got %v", err)
	}
}

type stubFiles struct {
	gotGlob resource.GlobInput
	gotGrep resource.GrepInput
}

func (s *stubFiles) Read(context.Context, run.Snapshot, resource.ReadFileInput) (run.ToolResult, error) {
	return run.ToolResult{Status: "completed"}, nil
}
func (s *stubFiles) Write(context.Context, run.Snapshot, resource.WriteFileInput) (run.ToolResult, error) {
	return run.ToolResult{Status: "completed"}, nil
}
func (s *stubFiles) Edit(context.Context, run.Snapshot, resource.EditInput) (run.ToolResult, error) {
	return run.ToolResult{Status: "completed"}, nil
}
func (s *stubFiles) Glob(_ context.Context, _ run.Snapshot, in resource.GlobInput) (run.ToolResult, error) {
	s.gotGlob = in
	return run.ToolResult{Status: "completed"}, nil
}
func (s *stubFiles) Grep(_ context.Context, _ run.Snapshot, in resource.GrepInput) (run.ToolResult, error) {
	s.gotGrep = in
	return run.ToolResult{Status: "completed"}, nil
}

func TestBuiltinDispatchesGlobAndGrep(t *testing.T) {
	files := &stubFiles{}
	h := &Handler{Files: files}
	snap := run.Snapshot{}

	if res, err := h.Execute(context.Background(), snap, run.Call{ID: "g1", Name: "glob"}, map[string]any{
		"pattern": "**/*.go",
		"path":    "internal",
		"limit":   float64(25),
	}); err != nil || res.Status != "completed" {
		t.Fatalf("glob dispatch failed: err=%v res=%+v", err, res)
	}
	if files.gotGlob.Pattern != "**/*.go" || files.gotGlob.Path != "internal" || files.gotGlob.Limit != 25 {
		t.Fatalf("unexpected glob input: %+v", files.gotGlob)
	}

	if res, err := h.Execute(context.Background(), snap, run.Call{ID: "g2", Name: "grep"}, map[string]any{
		"pattern":        "TODO",
		"path":           "src",
		"include":        "*.ts",
		"case_sensitive": false,
		"literal":        true,
		"context_lines":  float64(2),
		"limit":          float64(40),
	}); err != nil || res.Status != "completed" {
		t.Fatalf("grep dispatch failed: err=%v res=%+v", err, res)
	}
	if files.gotGrep.Pattern != "TODO" || files.gotGrep.Path != "src" || files.gotGrep.Include != "*.ts" ||
		files.gotGrep.CaseSensitive == nil || *files.gotGrep.CaseSensitive != false ||
		!files.gotGrep.Literal || files.gotGrep.ContextLines != 2 || files.gotGrep.Limit != 40 {
		t.Fatalf("unexpected grep input: %+v", files.gotGrep)
	}
}
