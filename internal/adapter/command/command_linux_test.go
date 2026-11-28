//go:build linux && !android

package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

func TestBuildBwrapArgsExcludesWorkspaceParent(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "space_sess")
	tmp := t.TempDir()
	skillDir := filepath.Join(root, ".skill-cache", "bound-sha")
	args := buildBwrapArgs(workspace, tmp, "/bin/sh", root+":/usr/bin", true, skillDir)
	joined := strings.Join(args, " ")

	if !strings.Contains(joined, "--unshare-user") || !strings.Contains(joined, "--unshare-pid") || !strings.Contains(joined, "--die-with-parent") {
		t.Fatalf("missing expected namespace flags: %s", joined)
	}
	if strings.Contains(joined, "--ro-bind-try "+root+" ") {
		t.Fatalf("workspace parent %s must not be mounted: %s", root, joined)
	}
	if !strings.Contains(joined, "--bind "+workspace+" "+workspace) {
		t.Fatalf("workspace bind missing: %s", joined)
	}
	if !strings.Contains(joined, "--ro-bind "+skillDir+" "+skillDir) {
		t.Fatalf("bound skill ro-bind missing: %s", joined)
	}
}

func TestCommandLinuxNoneMode(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(root, ".skill-cache", "bound-sha")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Linux Skill\n"), 0600); err != nil {
		t.Fatal(err)
	}

	runner := NewRunner(Config{LinuxSandbox: LinuxSandboxNone})
	defer runner.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", `pwd && cat "$MASS_SKILLS_DIR/demo/SKILL.md"`}, resource.CommandOptions{
		SkillDirs: map[string]string{"demo": skillDir},
	}, 4096)
	if err != nil {
		t.Fatalf("linux none mode failed: %v, stderr=%s", err, out.Stderr)
	}
	if !strings.Contains(out.Stdout, "# Linux Skill") {
		t.Fatalf("unexpected stdout: %q", out.Stdout)
	}
}

func TestCommandLinuxBwrap(t *testing.T) {
	runner := NewRunner(Config{LinuxSandbox: LinuxSandboxBwrap})
	defer runner.Close()
	if _, _, err := runner.probeBwrap(); err != nil {
		t.Skipf("bubblewrap unavailable in test environment: %v", err)
	}

	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "private")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(root, ".skill-cache", "bound-sha")
	unboundDir := filepath.Join(root, ".skill-cache", "unbound-sha")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unboundDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Rules\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unboundDir, "secret.txt"), []byte("top-secret"), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("workspace isolation and skills", func(t *testing.T) {
		t.Setenv("MASS_COMMAND_TEST_SECRET", "private")
		opts := resource.CommandOptions{SkillDirs: map[string]string{"rules": skillDir}}
		out, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", `printf ok > result.txt && cat result.txt && cat "$MASS_SKILLS_DIR/rules/SKILL.md"`}, opts, 4096)
		if err != nil {
			t.Fatalf("bwrap execution failed: %v, stderr=%s", err, out.Stderr)
		}
		if out.Stdout != "ok# Rules\n" {
			t.Fatalf("unexpected stdout: %q", out.Stdout)
		}
		// Writing to mounted skill must fail.
		out, err = runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", `echo bad > "$MASS_SKILLS_DIR/rules/SKILL.md"`}, opts, 2048)
		if err == nil || out.ExitCode == nil || *out.ExitCode == 0 {
			t.Fatalf("write to bound skill succeeded: %+v", out)
		}
		// Outside files and unbound skill cache must not be accessible.
		for _, target := range []string{outside, filepath.Join(unboundDir, "secret.txt")} {
			out, err = runner.ExecuteWithOptions(ctx, workspace, "cat", []string{target}, opts, 2048)
			if err == nil || out.ExitCode == nil || *out.ExitCode == 0 {
				t.Fatalf("outside read of %s succeeded: %+v", target, out)
			}
		}
		// Must not inherit host secrets.
		out, err = runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", `printf '%s' "$MASS_COMMAND_TEST_SECRET"`}, opts, 2048)
		if err != nil || out.Stdout != "" {
			t.Fatalf("command inherited host env: stdout=%q err=%v", out.Stdout, err)
		}
	})

	t.Run("timeout cleanup", func(t *testing.T) {
		deadline, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		defer stop()
		out, err := runner.ExecuteWithOptions(deadline, workspace, "sh", []string{"-c", "sleep 60 & echo $!; wait"}, resource.CommandOptions{}, 2048)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline exceeded, got %+v (%v)", out, err)
		}
		var child int
		if _, err := fmt.Sscan(out.Stdout, &child); err == nil && child > 1 {
			_ = syscall.Kill(child, 0)
		}
	})

	t.Run("installed toolchains", func(t *testing.T) {
		if _, err := exec.LookPath("python3"); err == nil {
			out, err := runner.ExecuteWithOptions(ctx, workspace, "python3", []string{"-c", `print("py-ok", end="")`}, resource.CommandOptions{}, 2048)
			if err != nil || out.Stdout != "py-ok" {
				t.Fatalf("python3 in bwrap failed: out=%+v err=%v", out, err)
			}
		}
	})
}
