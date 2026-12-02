// Package command runs installed programs in a platform workspace sandbox.
package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

const (
	LinuxSandboxAuto  = "auto"
	LinuxSandboxBwrap = "bwrap"
	LinuxSandboxNone  = "none"
	LinuxSandboxEnv   = "MASS_LINUX_SANDBOX"
)

// Config configures the platform command runner.
type Config struct {
	WorkspaceRoot string
	LinuxSandbox  string
	Logger        *slog.Logger

	// Android QEMU VM settings (used on GOOS=android).
	AndroidNativeLibDir string
	AndroidVMDir        string
	AndroidVMMemoryMB   int
	AndroidVMIdle       time.Duration
}

// Runner executes commands inside the current platform's sandbox and manages
// any long-lived sandbox resources (such as the Android Alpine Linux VM).
type Runner struct {
	cfg Config

	warnOnce sync.Once
	platform platformState
}

var defaultRunner = NewRunner(Config{})

func NewRunner(cfg Config) *Runner {
	return &Runner{cfg: cfg}
}

func Execute(ctx context.Context, workspace, name string, args []string, maxOutput int) (resource.CommandOutput, error) {
	return defaultRunner.ExecuteWithOptions(ctx, workspace, name, args, resource.CommandOptions{}, maxOutput)
}

func ExecuteWithEnv(ctx context.Context, workspace, name string, args []string, extraEnv []string, maxOutput int) (resource.CommandOutput, error) {
	return defaultRunner.ExecuteWithOptions(ctx, workspace, name, args, resource.CommandOptions{Env: extraEnv}, maxOutput)
}

func ExecuteWithOptions(ctx context.Context, workspace, name string, args []string, opts resource.CommandOptions, maxOutput int) (resource.CommandOutput, error) {
	return defaultRunner.ExecuteWithOptions(ctx, workspace, name, args, opts, maxOutput)
}

func (r *Runner) ExecuteWithOptions(ctx context.Context, workspace, name string, args []string, opts resource.CommandOptions, maxOutput int) (resource.CommandOutput, error) {
	if r == nil {
		return defaultRunner.ExecuteWithOptions(ctx, workspace, name, args, opts, maxOutput)
	}
	return r.executePlatform(ctx, workspace, name, args, opts, maxOutput)
}

func (r *Runner) Close() error {
	if r == nil {
		return nil
	}
	return r.closePlatform()
}

func (r *Runner) logger() *slog.Logger {
	if r != nil && r.cfg.Logger != nil {
		return r.cfg.Logger
	}
	return slog.Default()
}

// ResolveLinuxSandboxMode resolves the Linux sandbox mode from explicit config,
// environment variable MASS_LINUX_SANDBOX, or default ("auto").
func ResolveLinuxSandboxMode(configured string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(configured))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv(LinuxSandboxEnv)))
	}
	if mode == "" {
		return LinuxSandboxAuto, nil
	}
	if mode != LinuxSandboxAuto && mode != LinuxSandboxBwrap && mode != LinuxSandboxNone {
		return "", fmt.Errorf("invalid linux sandbox mode %q: must be %q, %q, or %q", mode, LinuxSandboxAuto, LinuxSandboxBwrap, LinuxSandboxNone)
	}
	return mode, nil
}

type preparedRun struct {
	tmp          string
	skillsDir    string
	readOnlyDirs []string
	env          []string
	cleanup      func()
}

func prepareRunEnv(opts resource.CommandOptions) (preparedRun, error) {
	tmp, err := os.MkdirTemp("", "mass-command-")
	if err != nil {
		return preparedRun{}, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	resolvedTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		cleanup()
		return preparedRun{}, err
	}
	tmp = resolvedTmp

	env := append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmp,
		"TMPDIR=" + tmp,
		"LANG=en_US.UTF-8",
	}, opts.Env...)

	var skillsDir string
	var readOnlyDirs []string
	if len(opts.SkillDirs) > 0 {
		skillsDir = filepath.Join(tmp, "skills")
		if err := os.Mkdir(skillsDir, 0700); err != nil {
			cleanup()
			return preparedRun{}, err
		}
		names := make([]string, 0, len(opts.SkillDirs))
		for skillName := range opts.SkillDirs {
			names = append(names, skillName)
		}
		sort.Strings(names)
		for _, skillName := range names {
			target, err := filepath.EvalSymlinks(opts.SkillDirs[skillName])
			if err != nil || !filepath.IsAbs(target) {
				cleanup()
				return preparedRun{}, errors.New("bound skill directory must resolve to an absolute path")
			}
			if err := os.Symlink(target, filepath.Join(skillsDir, skillName)); err != nil {
				cleanup()
				return preparedRun{}, err
			}
			readOnlyDirs = append(readOnlyDirs, target)
		}
		env = append(env, resource.SkillsDirEnv+"="+skillsDir)
	}

	return preparedRun{
		tmp:          tmp,
		skillsDir:    skillsDir,
		readOnlyDirs: readOnlyDirs,
		env:          env,
		cleanup:      cleanup,
	}, nil
}

type outputBuffer struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	n := min(len(p), max(0, b.limit-b.buffer.Len()))
	b.truncated = b.truncated || n < len(p)
	_, _ = b.buffer.Write(p[:n])
	return len(p), nil
}
