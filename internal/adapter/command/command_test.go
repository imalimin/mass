package command

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/resource"
)

func TestResolveLinuxSandboxMode(t *testing.T) {
	t.Setenv(LinuxSandboxEnv, "")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxBwrap {
		t.Fatalf("default mode = %q, %v; want %q", got, err, LinuxSandboxBwrap)
	}
	t.Setenv(LinuxSandboxEnv, "none")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxNone {
		t.Fatalf("env mode = %q, %v; want %q", got, err, LinuxSandboxNone)
	}
	t.Setenv(LinuxSandboxEnv, "auto")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxAuto {
		t.Fatalf("env mode = %q, %v; want %q", got, err, LinuxSandboxAuto)
	}
	if got, err := ResolveLinuxSandboxMode("bwrap"); err != nil || got != LinuxSandboxBwrap {
		t.Fatalf("explicit config should override env: got %q, %v", got, err)
	}
	if got, err := ResolveLinuxSandboxMode("auto"); err != nil || got != LinuxSandboxAuto {
		t.Fatalf("explicit config should override env: got %q, %v", got, err)
	}
	if _, err := ResolveLinuxSandboxMode("invalid"); err == nil {
		t.Fatal("expected error for invalid linux sandbox mode")
	}
}

func TestDetectLinuxRuntimeEnvAndErrorGuidance(t *testing.T) {
	noEnv := func(string) string { return "" }
	noStat := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	noRead := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	presentStat := func(target string) func(string) (os.FileInfo, error) {
		return func(p string) (os.FileInfo, error) {
			if p == target {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}
	}

	if got := detectLinuxEnvFrom(noEnv, noStat, noRead); got != LinuxEnvHost || got.IsContainer() {
		t.Fatalf("bare host = %q, want %q", got, LinuxEnvHost)
	}
	if got := detectLinuxEnvFrom(func(k string) string {
		if k == "KUBERNETES_SERVICE_HOST" {
			return "10.96.0.1"
		}
		return ""
	}, noStat, noRead); got != LinuxEnvKubernetes || !got.IsContainer() {
		t.Fatalf("k8s env = %q, want %q", got, LinuxEnvKubernetes)
	}
	if got := detectLinuxEnvFrom(noEnv, presentStat("/var/run/secrets/kubernetes.io/serviceaccount"), noRead); got != LinuxEnvKubernetes {
		t.Fatalf("k8s sa mount = %q, want %q", got, LinuxEnvKubernetes)
	}
	if got := detectLinuxEnvFrom(noEnv, presentStat("/.dockerenv"), noRead); got != LinuxEnvContainer || !got.IsContainer() {
		t.Fatalf("dockerenv = %q, want %q", got, LinuxEnvContainer)
	}
	if got := detectLinuxEnvFrom(noEnv, noStat, func(string) ([]byte, error) {
		return []byte("0::/kubepods.slice/kubepods-burstable.slice/pod123\n"), nil
	}); got != LinuxEnvKubernetes {
		t.Fatalf("kubepods cgroup = %q, want %q", got, LinuxEnvKubernetes)
	}
	if got := detectLinuxEnvFrom(noEnv, noStat, func(string) ([]byte, error) {
		return []byte("0::/system.slice/containerd.service\n"), nil
	}); got != LinuxEnvContainer {
		t.Fatalf("containerd cgroup = %q, want %q", got, LinuxEnvContainer)
	}
	if got := detectLinuxEnvFrom(noEnv, noStat, func(string) ([]byte, error) {
		return nil, errors.New("permission denied")
	}); got != LinuxEnvHost {
		t.Fatalf("unreadable cgroup = %q, want %q", got, LinuxEnvHost)
	}

	if msg := formatBwrapUnavailableError(LinuxEnvKubernetes, "EPERM").Error(); !strings.Contains(msg, "Kubernetes Pod") || !strings.Contains(msg, "procMount=Unmasked") {
		t.Fatalf("unexpected k8s guidance: %s", msg)
	}
	if msg := formatBwrapUnavailableError(LinuxEnvHost, "EPERM").Error(); !strings.Contains(msg, "Linux host") || !strings.Contains(msg, "AppArmor") {
		t.Fatalf("unexpected host guidance: %s", msg)
	}
	if msg := formatBwrapMissingError(LinuxEnvKubernetes).Error(); !strings.Contains(msg, "Kubernetes Pod") {
		t.Fatalf("unexpected k8s missing error: %s", msg)
	}
}

func TestPrepareRunEnvAndOutputBuffer(t *testing.T) {
	skillDir := t.TempDir()
	prep, err := prepareRunEnv(resource.CommandOptions{
		Env:       []string{"MASS_SPACE_ID=space1"},
		SkillDirs: map[string]string{"demo": skillDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prep.cleanup()

	if prep.skillsDir == "" {
		t.Fatal("expected skillsDir to be created")
	}
	linkTarget, err := os.Readlink(filepath.Join(prep.skillsDir, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	resolvedSkill, err := filepath.EvalSymlinks(skillDir)
	if err != nil {
		t.Fatal(err)
	}
	if linkTarget != resolvedSkill {
		t.Fatalf("skill symlink target = %q, want %q", linkTarget, resolvedSkill)
	}
	joined := strings.Join(prep.env, "\n")
	for _, want := range []string{"HOME=" + prep.tmp, "TMPDIR=" + prep.tmp, "MASS_SPACE_ID=space1", resource.SkillsDirEnv + "=" + prep.skillsDir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in env:\n%s", want, joined)
		}
	}

	buf := &outputBuffer{limit: 4}
	_, _ = buf.Write([]byte("123456"))
	if buf.buffer.String() != "1234" || !buf.truncated {
		t.Fatalf("unexpected buffer state: %q truncated=%v", buf.buffer.String(), buf.truncated)
	}
}
