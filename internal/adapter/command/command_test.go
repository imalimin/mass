package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/resource"
)

func TestResolveLinuxSandboxMode(t *testing.T) {
	t.Setenv(LinuxSandboxEnv, "")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxAuto {
		t.Fatalf("default mode = %q, %v; want %q", got, err, LinuxSandboxAuto)
	}
	t.Setenv(LinuxSandboxEnv, "none")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxNone {
		t.Fatalf("env mode = %q, %v; want %q", got, err, LinuxSandboxNone)
	}
	t.Setenv(LinuxSandboxEnv, "bwrap")
	if got, err := ResolveLinuxSandboxMode(""); err != nil || got != LinuxSandboxBwrap {
		t.Fatalf("env mode = %q, %v; want %q", got, err, LinuxSandboxBwrap)
	}
	if got, err := ResolveLinuxSandboxMode("auto"); err != nil || got != LinuxSandboxAuto {
		t.Fatalf("explicit config should override env: got %q, %v", got, err)
	}
	if got, err := ResolveLinuxSandboxMode("bwrap"); err != nil || got != LinuxSandboxBwrap {
		t.Fatalf("explicit config should override env: got %q, %v", got, err)
	}
	if _, err := ResolveLinuxSandboxMode("invalid"); err == nil {
		t.Fatal("expected error for invalid linux sandbox mode")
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
