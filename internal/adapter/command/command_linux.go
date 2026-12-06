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
	"sync"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

type platformState struct {
	probeOnce sync.Once
	bwrapBin  string
	useUserNS bool
	probeErr  error
	probeFn   func() (string, bool, error)
}

func (r *Runner) closePlatform() error { return nil }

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
				"linux_sandbox", LinuxSandboxNone)
		})
		return runDirect(ctx, workspace, path, args, prep.env, maxOutput, opts)
	}

	bwrapBin, useUserNS, err := r.probeBwrap()
	if err != nil {
		if mode == LinuxSandboxAuto {
			r.warnOnce.Do(func() {
				r.logger().Warn("Linux run_command sandbox unavailable; degrading to unsandboxed execution",
					"linux_sandbox", LinuxSandboxAuto,
					"reason", err.Error())
			})
			return runDirect(ctx, workspace, path, args, prep.env, maxOutput, opts)
		}
		return out, err
	}

	pathEnv := os.Getenv("PATH")
	roDirs := append(append([]string(nil), prep.readOnlyDirs...), prep.dataReadOnlyDirs...)
	argv := buildBwrapArgs(workspace, prep.tmp, program, pathEnv, useUserNS, roDirs...)
	argv = append(argv, "--", path)
	argv = append(argv, args...)

	cmd := exec.CommandContext(ctx, bwrapBin, argv...)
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

func (r *Runner) probeBwrap() (string, bool, error) {
	r.platform.probeOnce.Do(func() {
		if r.platform.probeFn != nil {
			r.platform.bwrapBin, r.platform.useUserNS, r.platform.probeErr = r.platform.probeFn()
			return
		}
		r.platform.bwrapBin, r.platform.useUserNS, r.platform.probeErr = probeBwrapHost()
	})
	return r.platform.bwrapBin, r.platform.useUserNS, r.platform.probeErr
}

func buildBwrapProbeArgs(trueBin string, userNS bool) []string {
	probeArgs := []string{
		"--ro-bind", "/", "/",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
	}
	if userNS {
		probeArgs = append(probeArgs, "--unshare-user")
	}
	probeArgs = append(probeArgs,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
		"--", trueBin,
	)
	return probeArgs
}

func probeBwrapHost() (string, bool, error) {
	bin, err := exec.LookPath("bwrap")
	if err != nil {
		return "", false, fmt.Errorf("Linux run_command sandbox requires bubblewrap (bwrap not found in PATH): install bubblewrap or set tools.command.linux_sandbox=%s/%s (%s=%s)", LinuxSandboxAuto, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxAuto)
	}
	trueBin := "/bin/true"
	if resolved, err := exec.LookPath("true"); err == nil {
		trueBin = resolved
	}
	tryProbe := func(userNS bool) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probeArgs := buildBwrapProbeArgs(trueBin, userNS)
		out, err := exec.CommandContext(ctx, bin, probeArgs...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	// Prefer --unshare-user for unprivileged execution; fall back to root-only
	// namespace creation when running as UID 0 inside a container where nested
	// user namespaces are restricted.
	outUserNS, errUserNS := tryProbe(true)
	if errUserNS == nil {
		return bin, true, nil
	}
	var outRoot string
	if os.Geteuid() == 0 {
		var errRoot error
		outRoot, errRoot = tryProbe(false)
		if errRoot == nil {
			return bin, false, nil
		}
	}
	detail := outUserNS
	if detail == "" {
		detail = outRoot
	}
	if detail == "" {
		detail = errUserNS.Error()
	}
	return "", false, fmt.Errorf("bubblewrap (bwrap) cannot start user/mount/proc namespaces (%s): enable unprivileged user namespaces and proc mounting (e.g. procMount: Unmasked) or use tools.command.linux_sandbox=%s/%s (%s=%s)", detail, LinuxSandboxAuto, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxAuto)
}

func buildBwrapArgs(workspace, tmp, program, pathEnv string, useUserNS bool, readOnlyDirs ...string) []string {
	args := []string{
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
	}
	if useUserNS {
		args = append(args, "--unshare-user")
	}
	args = append(args,
		"--proc", "/proc",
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
