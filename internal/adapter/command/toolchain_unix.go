//go:build darwin || (linux && !android)

package command

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var toolchainCache struct {
	mu    sync.Mutex
	roots map[string][]string
}

func toolchainRoots(pathEnv string) []string {
	home := os.Getenv("HOME")
	key := pathEnv + "\x00" + home
	toolchainCache.mu.Lock()
	if cached, ok := toolchainCache.roots[key]; ok {
		toolchainCache.mu.Unlock()
		return cached
	}
	toolchainCache.mu.Unlock()

	roots := []string{}
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !isSafeToolchainRoot(p, home) || seen[p] {
			return
		}
		seen[p] = true
		roots = append(roots, p)
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			resolved = filepath.Clean(resolved)
			if isSafeToolchainRoot(resolved, home) && !seen[resolved] {
				seen[resolved] = true
				roots = append(roots, resolved)
			}
		}
	}
	addBinParent := func(binPath string) {
		for _, p := range []string{binPath, evalSymlinksOrEmpty(binPath)} {
			if p == "" {
				continue
			}
			binDir := filepath.Dir(p)
			if filepath.Base(binDir) == "bin" {
				parent := filepath.Dir(binDir)
				add(parent)
			}
		}
	}

	probeEnv := []string{
		"PATH=" + pathEnv,
		"HOME=" + home,
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GOTELEMETRY=off",
		"MISE_AUTO_INSTALL=0",
		"MISE_NOT_FOUND_AUTO_INSTALL=0",
		"UV_PYTHON_DOWNLOADS=never",
		"PYTHONNOUSERSITE=1",
		"PYTHONDONTWRITEBYTECODE=1",
		"NODE_DISABLE_COLORS=1",
	}

	// Go
	if goBin := findInPath(pathEnv, "go"); goBin != "" {
		for _, line := range probeLines(probeEnv, goBin, "env", "GOROOT") {
			add(line)
		}
		addBinParent(goBin)
	}

	// Python (python3 and python if distinct)
	seenPy := map[string]bool{}
	for _, name := range []string{"python3", "python"} {
		pyBin := findInPath(pathEnv, name)
		if pyBin == "" || isUninstalledApplePythonStub(pyBin) {
			continue
		}
		canonical := pyBin
		if resolved, err := filepath.EvalSymlinks(pyBin); err == nil {
			canonical = resolved
		}
		if seenPy[canonical] {
			continue
		}
		seenPy[canonical] = true
		const pyScript = `import sys; print("\n".join(dict.fromkeys([sys.prefix, sys.base_prefix, sys.exec_prefix, sys.base_exec_prefix])))`
		for _, line := range probeLines(probeEnv, pyBin, "-c", pyScript) {
			add(line)
		}
		addBinParent(pyBin)
	}

	// Node
	if nodeBin := findInPath(pathEnv, "node"); nodeBin != "" {
		for _, line := range probeLines(probeEnv, nodeBin, "-p", "process.execPath") {
			addNodeRoot(line, home, add)
		}
		addNodeRoot(nodeBin, home, add)
	}

	toolchainCache.mu.Lock()
	if toolchainCache.roots == nil {
		toolchainCache.roots = map[string][]string{}
	}
	toolchainCache.roots[key] = roots
	toolchainCache.mu.Unlock()
	return roots
}

func addNodeRoot(execPath, home string, add func(string)) {
	for _, p := range []string{execPath, evalSymlinksOrEmpty(execPath)} {
		if !filepath.IsAbs(p) {
			continue
		}
		binDir := filepath.Dir(p)
		if filepath.Base(binDir) != "bin" {
			continue
		}
		parent := filepath.Dir(binDir)
		if isSafeToolchainRoot(parent, home) {
			add(parent)
			continue
		}
		modules := filepath.Join(parent, "lib", "node_modules")
		if info, err := os.Stat(modules); err == nil && info.IsDir() {
			add(modules)
		}
	}
}

func isUninstalledApplePythonStub(pyBin string) bool {
	if runtime.GOOS != "darwin" || filepath.Clean(pyBin) != "/usr/bin/python3" {
		return false
	}
	if _, err := os.Stat("/Library/Developer/CommandLineTools/usr/bin/python3"); err == nil {
		return false
	}
	if devDir := os.Getenv("DEVELOPER_DIR"); devDir != "" {
		if _, err := os.Stat(filepath.Join(devDir, "usr", "bin", "python3")); err == nil {
			return false
		}
	}
	return true
}

func isSafeToolchainRoot(p, home string) bool {
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return false
	}
	blocked := []string{
		"/", "/usr", "/usr/local", "/opt", "/opt/homebrew",
		"/System", "/Library", "/Applications", "/Users",
		"/tmp", "/private/tmp", "/var", "/private/var",
		"/bin", "/sbin", "/lib", "/lib64", "/etc", "/proc", "/sys", "/dev", "/root", "/home", "/run",
	}
	if home != "" {
		homeClean := filepath.Clean(home)
		blocked = append(blocked, homeClean)
		if resolved := evalSymlinksOrEmpty(homeClean); resolved != "" {
			blocked = append(blocked, resolved)
		}
	}
	for _, b := range blocked {
		if p == b {
			return false
		}
	}
	return true
}

func evalSymlinksOrEmpty(p string) string {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return filepath.Clean(resolved)
}

func findInPath(pathEnv, name string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return candidate
		}
	}
	return ""
}

func probeLines(env []string, bin string, args ...string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	// Run outside any project directory so version managers do not see local version files.
	cmd.Dir = "/"
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil
	}
	var lines []string
	for _, raw := range strings.Split(out.String(), "\n") {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}
