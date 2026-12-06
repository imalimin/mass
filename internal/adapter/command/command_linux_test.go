//go:build linux && !android

package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

func TestBuildBwrapProbeArgsIncludesProcAndNamespaces(t *testing.T) {
	withUserNS := strings.Join(buildBwrapProbeArgs("/bin/true", true, true), " ")
	for _, want := range []string{
		"--ro-bind / /",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
		"--unshare-user",
		"--proc /proc",
		"--dev /dev",
		"--tmpfs /tmp",
		"-- /bin/true",
	} {
		if !strings.Contains(withUserNS, want) {
			t.Fatalf("probe args missing %q: %s", want, withUserNS)
		}
	}

	withoutUserNS := strings.Join(buildBwrapProbeArgs("/bin/true", false, true), " ")
	if strings.Contains(withoutUserNS, "--unshare-user") {
		t.Fatalf("root probe args must not include --unshare-user: %s", withoutUserNS)
	}
	if !strings.Contains(withoutUserNS, "--proc /proc") {
		t.Fatalf("root probe args missing --proc /proc: %s", withoutUserNS)
	}

	mountOnly := strings.Join(buildBwrapProbeArgs("/bin/true", true, false), " ")
	if strings.Contains(mountOnly, "--proc /proc") || strings.Contains(mountOnly, "--unshare-pid") {
		t.Fatalf("mount-only probe args must omit --proc and --unshare-pid: %s", mountOnly)
	}
	if !strings.Contains(mountOnly, "--unshare-user") || !strings.Contains(mountOnly, "--die-with-parent") {
		t.Fatalf("mount-only probe args missing isolation flags: %s", mountOnly)
	}
}

func TestCommandLinuxDefaultFailsClosedWhenBwrapUnavailable(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv(LinuxSandboxEnv, "")
	runner := NewRunner(Config{})
	defer runner.Close()
	runner.platform.detectEnvFn = func() LinuxRuntimeEnv { return LinuxEnvKubernetes }
	runner.platform.probeFn = func() (bwrapProfile, error) {
		return bwrapProfile{}, errors.New("bwrap: Can't mount proc on /newroot/proc: Operation not permitted")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", "echo ok"}, resource.CommandOptions{}, 1024)
	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("expected default mode to fail closed even in k8s, got %v", err)
	}
}

func TestCommandLinuxAutoDegradesOnlyInContainerAndFailsClosedOnHost(t *testing.T) {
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

	// Bare Linux host must NOT degrade even in explicit auto mode.
	hostRunner := NewRunner(Config{LinuxSandbox: LinuxSandboxAuto})
	defer hostRunner.Close()
	hostRunner.platform.detectEnvFn = func() LinuxRuntimeEnv { return LinuxEnvHost }
	hostRunner.platform.probeFn = func() (bwrapProfile, error) {
		return bwrapProfile{}, errors.New("bwrap unavailable on host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := hostRunner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", "echo ok"}, resource.CommandOptions{}, 1024); err == nil || !strings.Contains(err.Error(), "bwrap unavailable on host") {
		t.Fatalf("expected auto mode on bare Linux host to fail closed, got %v", err)
	}

	// Inside a Kubernetes Pod / container, explicit auto mode degrades with a single warning.
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	runner := NewRunner(Config{
		LinuxSandbox: LinuxSandboxAuto,
		Logger:       logger,
	})
	defer runner.Close()
	runner.platform.detectEnvFn = func() LinuxRuntimeEnv { return LinuxEnvKubernetes }

	var probeCalls atomic.Int32
	runner.platform.probeFn = func() (bwrapProfile, error) {
		probeCalls.Add(1)
		return bwrapProfile{}, errors.New("bwrap: Can't mount proc on /newroot/proc: Operation not permitted")
	}

	t.Setenv("MASS_COMMAND_TEST_SECRET", "private")

	opts := resource.CommandOptions{SkillDirs: map[string]string{"demo": skillDir}}
	out, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{
		"-c",
		`printf ok > result.txt && cat result.txt && cat "$MASS_SKILLS_DIR/demo/SKILL.md" && printf 'secret=%s' "$MASS_COMMAND_TEST_SECRET"`,
	}, opts, 4096)
	if err != nil {
		t.Fatalf("linux container auto fallback failed: %v, stderr=%s", err, out.Stderr)
	}
	if out.Stdout != "ok# Linux Skill\nsecret=" {
		t.Fatalf("unexpected stdout: %q", out.Stdout)
	}
	if out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("unexpected exit code: %+v", out.ExitCode)
	}

	// Second call must reuse cached probe result and warn only once.
	if _, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", "true"}, resource.CommandOptions{}, 1024); err != nil {
		t.Fatalf("second linux container auto fallback failed: %v", err)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("probeFn called %d times, want 1", got)
	}
	logOutput := logs.String()
	if strings.Count(logOutput, "degrading to unsandboxed execution") != 1 {
		t.Fatalf("expected one degradation warning, got logs:\n%s", logOutput)
	}
}

func TestCommandLinuxStrictBwrapFailsWhenProbeFails(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}

	runner := NewRunner(Config{LinuxSandbox: LinuxSandboxBwrap})
	defer runner.Close()
	runner.platform.probeFn = func() (bwrapProfile, error) {
		return bwrapProfile{}, errors.New("bwrap unavailable")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := runner.ExecuteWithOptions(ctx, workspace, "sh", []string{"-c", "echo ok"}, resource.CommandOptions{}, 1024)
	if err == nil || !strings.Contains(err.Error(), "bwrap unavailable") {
		t.Fatalf("expected strict bwrap mode to fail on probe error, got %v", err)
	}
}

func TestBuildBwrapArgsExcludesWorkspaceParent(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "space_sess")
	tmp := t.TempDir()
	skillDir := filepath.Join(root, ".skill-cache", "bound-sha")
	args := buildBwrapArgs(workspace, tmp, "/bin/sh", root+":/usr/bin", bwrapProfile{useUserNS: true, mountProc: true}, skillDir)
	joined := strings.Join(args, " ")

	if !strings.Contains(joined, "--unshare-user") || !strings.Contains(joined, "--unshare-pid") || !strings.Contains(joined, "--proc /proc") || !strings.Contains(joined, "--die-with-parent") {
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

	// Tier 2 mount-only profile must omit --proc /proc and --unshare-pid while keeping mount isolation.
	mountOnly := strings.Join(buildBwrapArgs(workspace, tmp, "/bin/sh", root+":/usr/bin", bwrapProfile{useUserNS: true, mountProc: false}, skillDir), " ")
	if strings.Contains(mountOnly, "--proc /proc") || strings.Contains(mountOnly, "--unshare-pid") {
		t.Fatalf("mount-only args must not include proc/pid flags: %s", mountOnly)
	}
	if !strings.Contains(mountOnly, "--unshare-user") || !strings.Contains(mountOnly, "--bind "+workspace+" "+workspace) {
		t.Fatalf("mount-only args missing mount isolation: %s", mountOnly)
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
	if _, err := runner.probeBwrap(); err != nil {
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
