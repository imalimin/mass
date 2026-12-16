// Package command runs installed programs in a platform workspace sandbox.
package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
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
	AndroidSkillRoot    string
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
// environment variable MASS_LINUX_SANDBOX, or default ("bwrap", fail-closed).
func ResolveLinuxSandboxMode(configured string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(configured))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv(LinuxSandboxEnv)))
	}
	if mode == "" {
		return LinuxSandboxBwrap, nil
	}
	if mode != LinuxSandboxAuto && mode != LinuxSandboxBwrap && mode != LinuxSandboxNone {
		return "", fmt.Errorf("invalid linux sandbox mode %q: must be %q, %q, or %q", mode, LinuxSandboxBwrap, LinuxSandboxAuto, LinuxSandboxNone)
	}
	return mode, nil
}

type preparedRun struct {
	tmp              string
	skillsDir        string
	sessionDir       string
	readOnlyDirs     []string
	dataReadOnlyDirs []string
	env              []string
	cleanup          func()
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

	var sessionDir string
	var dataReadOnlyDirs []string
	if opts.ToolOutputDir != "" {
		target, err := filepath.EvalSymlinks(opts.ToolOutputDir)
		if err != nil || !filepath.IsAbs(target) {
			cleanup()
			return preparedRun{}, errors.New("tool output directory must resolve to an absolute path")
		}
		sessionDir = filepath.Join(tmp, "session")
		if err := os.Mkdir(sessionDir, 0700); err != nil {
			cleanup()
			return preparedRun{}, err
		}
		if err := os.Symlink(target, filepath.Join(sessionDir, run.ToolOutputDirName)); err != nil {
			cleanup()
			return preparedRun{}, err
		}
		dataReadOnlyDirs = append(dataReadOnlyDirs, target)
		env = append(env, run.SessionDirEnv+"="+sessionDir)
	}

	return preparedRun{
		tmp:              tmp,
		skillsDir:        skillsDir,
		sessionDir:       sessionDir,
		readOnlyDirs:     readOnlyDirs,
		dataReadOnlyDirs: dataReadOnlyDirs,
		env:              env,
		cleanup:          cleanup,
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

// spillStreamBuffer keeps small outputs in memory (zero disk I/O) and
// transparently streams outputs exceeding inlineLimit into a temp file up to
// maxCapture bytes while retaining head and tail windows for preview generation.
type spillStreamBuffer struct {
	spillDir    string
	inlineLimit int
	maxCapture  int64

	mem              bytes.Buffer
	spilled          bool
	file             *os.File
	filePath         string
	hasher           hash.Hash
	written          int64
	lines            int
	lastByte         byte
	captureTruncated bool

	head    bytes.Buffer
	tailCap int
	tail    []byte
}

func newSpillStreamBuffer(maxCapture int64, spillDir string, inlineLimit int) *spillStreamBuffer {
	if maxCapture < int64(inlineLimit) {
		maxCapture = int64(inlineLimit)
	}
	return &spillStreamBuffer{
		spillDir:    spillDir,
		inlineLimit: inlineLimit,
		maxCapture:  maxCapture,
		tailCap:     inlineLimit,
	}
}

func (b *spillStreamBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !b.spilled {
		if b.mem.Len()+len(p) <= b.inlineLimit {
			_, _ = b.mem.Write(p)
			return len(p), nil
		}
		if err := b.startSpill(); err != nil {
			// Fallback to bounded in-memory capture if temp file creation fails.
			n := min(len(p), max(0, b.inlineLimit-b.mem.Len()))
			if n < len(p) {
				b.captureTruncated = true
			}
			_, _ = b.mem.Write(p[:n])
			return len(p), nil
		}
	}
	b.writeSpilled(p)
	return len(p), nil
}

func (b *spillStreamBuffer) startSpill() error {
	if err := os.MkdirAll(b.spillDir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(b.spillDir, ".stream-*.tmp")
	if err != nil {
		return err
	}
	b.file = f
	b.filePath = f.Name()
	b.hasher = sha256.New()
	b.spilled = true
	if b.mem.Len() > 0 {
		existing := b.mem.Bytes()
		b.writeSpilled(existing)
		b.mem.Reset()
	}
	return nil
}

func (b *spillStreamBuffer) writeSpilled(p []byte) {
	rem := b.maxCapture - b.written
	if rem <= 0 {
		b.captureTruncated = true
		return
	}
	chunk := p
	if int64(len(chunk)) > rem {
		chunk = chunk[:rem]
		b.captureTruncated = true
	}
	if b.file != nil {
		if _, err := b.file.Write(chunk); err != nil {
			b.captureTruncated = true
			return
		}
	}
	_, _ = b.hasher.Write(chunk)
	b.written += int64(len(chunk))
	b.lines += bytes.Count(chunk, []byte{'\n'})
	b.lastByte = chunk[len(chunk)-1]

	if b.head.Len() < b.inlineLimit {
		take := min(len(chunk), b.inlineLimit-b.head.Len())
		_, _ = b.head.Write(chunk[:take])
	}
	if b.tailCap > 0 {
		if len(chunk) >= b.tailCap {
			b.tail = append(b.tail[:0], chunk[len(chunk)-b.tailCap:]...)
		} else {
			if overflow := len(b.tail) + len(chunk) - b.tailCap; overflow > 0 {
				copy(b.tail, b.tail[overflow:])
				b.tail = b.tail[:len(b.tail)-overflow]
			}
			b.tail = append(b.tail, chunk...)
		}
	}
}

type spillResult struct {
	text             string
	spillFile        string
	head             string
	tail             string
	totalBytes       int64
	totalLines       int
	sha256Hex        string
	captureTruncated bool
}

func (b *spillStreamBuffer) finalize() spillResult {
	if !b.spilled {
		return spillResult{
			text:             b.mem.String(),
			totalBytes:       int64(b.mem.Len()),
			captureTruncated: b.captureTruncated,
		}
	}
	if b.file != nil {
		_ = b.file.Sync()
		_ = b.file.Close()
		b.file = nil
	}
	lines := b.lines
	if b.written > 0 && b.lastByte != '\n' {
		lines++
	}
	return spillResult{
		spillFile:        b.filePath,
		head:             b.head.String(),
		tail:             string(b.tail),
		totalBytes:       b.written,
		totalLines:       lines,
		sha256Hex:        hex.EncodeToString(b.hasher.Sum(nil)),
		captureTruncated: b.captureTruncated,
	}
}
