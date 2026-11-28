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
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir = workspace
		cmd.Env = prep.env
		return runCommandProcess(ctx, cmd, maxOutput)
	}

	bwrapBin, useUserNS, err := r.probeBwrap()
	if err != nil {
		return out, err
	}

	pathEnv := os.Getenv("PATH")
	argv := buildBwrapArgs(workspace, prep.tmp, program, pathEnv, useUserNS, prep.readOnlyDirs...)
	argv = append(argv, "--", path)
	argv = append(argv, args...)

	cmd := exec.CommandContext(ctx, bwrapBin, argv...)
	cmd.Dir = workspace
	cmd.Env = prep.env
	return runCommandProcess(ctx, cmd, maxOutput)
}

func (r *Runner) probeBwrap() (string, bool, error) {
	r.platform.probeOnce.Do(func() {
		bin, err := exec.LookPath("bwrap")
		if err != nil {
			r.platform.probeErr = fmt.Errorf("Linux run_command sandbox requires bubblewrap (bwrap not found in PATH): install bubblewrap or explicitly set tools.command.linux_sandbox=%s (%s=%s) in restricted containers", LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
			return
		}
		trueBin := "/bin/true"
		if resolved, err := exec.LookPath("true"); err == nil {
			trueBin = resolved
		}
		tryProbe := func(userNS bool) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			probeArgs := []string{"--ro-bind", "/", "/", "--unshare-pid", "--die-with-parent"}
			if userNS {
				probeArgs = append(probeArgs, "--unshare-user")
			}
			probeArgs = append(probeArgs, "--", trueBin)
			out, err := exec.CommandContext(ctx, bin, probeArgs...).CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}

		// Prefer --unshare-user for unprivileged execution; fall back to root-only
		// namespace creation when running as UID 0 inside a container where nested
		// user namespaces are restricted.
		outUserNS, errUserNS := tryProbe(true)
		if errUserNS == nil {
			r.platform.bwrapBin = bin
			r.platform.useUserNS = true
			return
		}
		if os.Geteuid() == 0 {
			if _, errRoot := tryProbe(false); errRoot == nil {
				r.platform.bwrapBin = bin
				r.platform.useUserNS = false
				return
			}
		}
		detail := outUserNS
		if detail == "" {
			detail = errUserNS.Error()
		}
		r.platform.probeErr = fmt.Errorf("bubblewrap (bwrap) cannot start user/mount namespaces (%s): enable unprivileged user namespaces (Docker seccomp/userns or Ubuntu AppArmor) or explicitly set tools.command.linux_sandbox=%s (%s=%s)", detail, LinuxSandboxNone, LinuxSandboxEnv, LinuxSandboxNone)
	})
	return r.platform.bwrapBin, r.platform.useUserNS, r.platform.probeErr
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
