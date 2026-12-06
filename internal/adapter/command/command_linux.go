//go:build linux && !android

package command

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

type bwrapProfile struct {
	bin       string
	useUserNS bool
	mountProc bool
}

type platformState struct {
	probeOnce   sync.Once
	profile     bwrapProfile
	probeErr    error
	probeFn     func() (bwrapProfile, error)
	detectEnvFn func() LinuxRuntimeEnv
}

func (r *Runner) closePlatform() error { return nil }

func (r *Runner) detectLinuxEnv() LinuxRuntimeEnv {
	if r != nil && r.platform.detectEnvFn != nil {
		return r.platform.detectEnvFn()
	}
	return DetectLinuxRuntimeEnv()
}

func (r *Runner) executePlatform(ctx context.Context, workspace, name string, args []string, opts resource.CommandOptions, maxOutput int) (resource.CommandOutput, error) {
	var out resource.CommandOutput
	mode, err := ResolveLinuxSandboxMode(r.cfg.LinuxSandbox)
	if err != nil {
		return out, err
	}

	path, err := exec.LookPath(name)
	if err != nil {
		return out, err
	}
	program, err := filepath.EvalSymlinks(path)
	if err != nil {
		return out, err
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return out, err
	}
	if !filepath.IsAbs(path) || !filepath.IsAbs(workspace) {
		return out, errors.New("command and workspace must resolve to absolute paths")
	}

	prep, err := prepareRunEnv(opts)
	if err != nil {
		return out, err
	}
	defer prep.cleanup()

	if mode == LinuxSandboxNone {
		r.warnOnce.Do(func() {
			r.logger().Warn("Linux run_command sandbox explicitly disabled; running child processes without bubblewrap isolation",
				"linux_sandbox", LinuxSandboxNone,
				"runtime_env", string(r.detectLinuxEnv()))
		})
		return runDirect(ctx, workspace, path, args, prep.env, maxOutput, opts)
	}

	profile, err := r.probeBwrap()
	if err != nil {
		env := r.detectLinuxEnv()
		// Explicit auto mode only degrades inside a container/Kubernetes Pod;
		// bare Linux hosts stay fail-closed unless linux_sandbox=none is set explicitly.
		if mode == LinuxSandboxAuto && env.IsContainer() {
			r.warnOnce.Do(func() {
				r.logger().Warn("Linux run_command sandbox unavailable in container; degrading to unsandboxed execution (explicit auto mode)",
					"linux_sandbox", LinuxSandboxAuto,
					"runtime_env", string(env),
					"reason", err.Error())
			})
			return runDirect(ctx, workspace, path, args, prep.env, maxOutput, opts)
		}
		return out, err
	}

	if !profile.mountProc {
		r.warnOnce.Do(func() {
			r.logger().Warn("Linux run_command sandbox running in mount-only mode without /proc or PID namespace (procfs mount restricted)",
				"linux_sandbox", mode,
				"runtime_env", string(r.detectLinuxEnv()),
				"user_ns", profile.useUserNS)
		})
	}

	pathEnv := os.Getenv("PATH")
	roDirs := append(append([]string(nil), prep.readOnlyDirs...), prep.dataReadOnlyDirs...)
	argv := buildBwrapArgs(workspace, prep.tmp, program, pathEnv, profile, roDirs...)
	argv = append(argv, "--", path)
	argv = append(argv, args...)

	cmd := exec.CommandContext(ctx, profile.bin, argv...)
	cmd.Dir = workspace
	cmd.Env = prep.env
	return runCommandProcessWithOptions(ctx, cmd, maxOutput, opts)
}

func runDirect(ctx context.Context, workspace, path string, args, env []string, maxOutput int, opts resource.CommandOptions) (resource.CommandOutput, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = workspace
	cmd.Env = env
	return runCommandProcessWithOptions(ctx, cmd, maxOutput, opts)
}

func (r *Runner) probeBwrap() (bwrapProfile, error) {
	r.platform.probeOnce.Do(func() {
		if r.platform.probeFn != nil {
			r.platform.profile, r.platform.probeErr = r.platform.probeFn()
			return
		}
		r.platform.profile, r.platform.probeErr = probeBwrapHost(r.detectLinuxEnv())
	})
	return r.platform.profile, r.platform.probeErr
}

func buildBwrapProbeArgs(trueBin string, userNS, mountProc bool) []string {
	probeArgs := []string{
		"--ro-bind", "/", "/",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
	}
	if userNS {
		probeArgs = append(probeArgs, "--unshare-user")
	}
	if mountProc {
		probeArgs = append(probeArgs, "--unshare-pid", "--proc", "/proc")
	}
	probeArgs = append(probeArgs,
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--", trueBin,
	)
	return probeArgs
}

func probeBwrapHost(env LinuxRuntimeEnv) (bwrapProfile, error) {
	bin, err := exec.LookPath("bwrap")
	if err != nil {
		return bwrapProfile{}, formatBwrapMissingError(env)
	}
	trueBin := "/bin/true"
	if resolved, err := exec.LookPath("true"); err == nil {
		trueBin = resolved
	}
	tryProbe := func(userNS, mountProc bool) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probeArgs := buildBwrapProbeArgs(trueBin, userNS, mountProc)
		out, err := exec.CommandContext(ctx, bin, probeArgs...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	type attempt struct {
		userNS    bool
		mountProc bool
		rootOnly  bool
	}
	// Tier 1: Full isolation (--unshare-pid + --proc /proc), preferring unprivileged userns.
	// Tier 2: Mount-only isolation without /proc or PID namespace (works in restricted containers
	// where procMount=Default blocks mounting a fresh procfs while mount namespaces still work).
	attempts := []attempt{
		{userNS: true, mountProc: true},
		{userNS: false, mountProc: true, rootOnly: true},
		{userNS: true, mountProc: false},
		{userNS: false, mountProc: false, rootOnly: true},
	}

	isRoot := os.Geteuid() == 0
	var firstDetail string
	var firstErr error
	for _, a := range attempts {
		if a.rootOnly && !isRoot {
			continue
		}
		out, probeErr := tryProbe(a.userNS, a.mountProc)
		if probeErr == nil {
			return bwrapProfile{bin: bin, useUserNS: a.userNS, mountProc: a.mountProc}, nil
		}
		if firstDetail == "" && out != "" {
			firstDetail = out
		}
		if firstErr == nil {
			firstErr = probeErr
		}
	}
	detail := firstDetail
	if detail == "" && firstErr != nil {
		detail = firstErr.Error()
	}
	return bwrapProfile{}, formatBwrapUnavailableError(env, detail)
}

func buildBwrapArgs(workspace, tmp, program, pathEnv string, profile bwrapProfile, readOnlyDirs ...string) []string {
	args := []string{
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
	}
	if profile.useUserNS {
		args = append(args, "--unshare-user")
	}
	if profile.mountProc {
		args = append(args, "--unshare-pid", "--proc", "/proc")
	}
	args = append(args,
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	)

	workspaceParent := filepath.Clean(filepath.Dir(workspace))
	seen := map[string]bool{}
	roBindTry := func(p string) {
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) || p == "/" || seen[p] {
			return
		}
		// Never mount the shared workspace parent (holds sibling sessions, .sessions, .skill-cache).
		if p == workspaceParent || strings.HasPrefix(p, workspaceParent+string(filepath.Separator)) {
			return
		}
		seen[p] = true
		args = append(args, "--ro-bind-try", p, p)
	}

	// Minimal read-only OS and TLS runtime layout. Preserve merged-usr symlinks
	// (/bin -> usr/bin, /lib -> usr/lib, etc.) when present on the host.
	for _, usrLink := range []string{"/bin", "/sbin", "/lib", "/lib64", "/lib32"} {
		if info, err := os.Lstat(usrLink); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(usrLink); err == nil {
				seen[usrLink] = true
				args = append(args, "--symlink", target, usrLink)
				continue
			}
		}
		roBindTry(usrLink)
	}
	for _, sysPath := range []string{
		"/usr",
		"/etc/ssl", "/etc/ca-certificates", "/etc/pki",
		"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf",
		"/etc/passwd", "/etc/group", "/etc/localtime",
		"/etc/alternatives", "/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
	} {
		roBindTry(sysPath)
	}

	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		cleaned := filepath.Clean(dir)
		if cleaned != "/" {
			roBindTry(cleaned)
			if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != "/" {
				roBindTry(resolved)
			}
		}
	}
	for _, root := range toolchainRoots(pathEnv) {
		roBindTry(root)
	}
	roBindTry(program)

	// Read-write session workspace and ephemeral temp/HOME directory.
	args = append(args,
		"--bind", workspace, workspace,
		"--chdir", workspace,
		"--bind", tmp, tmp,
	)

	// Read-only bound skill directories (exempt from workspaceParent filter).
	for _, dir := range readOnlyDirs {
		cleaned := filepath.Clean(dir)
		if filepath.IsAbs(cleaned) && cleaned != "/" {
			args = append(args, "--ro-bind", cleaned, cleaned)
		}
	}
	return args
}
