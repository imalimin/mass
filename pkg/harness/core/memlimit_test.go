package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	valid := map[string]int64{
		"1024":    1024,
		"512B":    512,
		"64KiB":   64 << 10,
		"64K":     64 << 10,
		"512MiB":  512 << 20,
		"512M":    512 << 20,
		"4GiB":    4 << 30,
		"4gib":    4 << 30,
		"4G":      4 << 30,
		"4GB":     4 << 30,
		"1TiB":    1 << 40,
		" 2 GiB ": 2 << 30,
	}
	for raw, want := range valid {
		got, err := ParseByteSize(raw)
		if err != nil {
			t.Fatalf("ParseByteSize(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", raw, got, want)
		}
	}

	invalid := []string{"", "   ", "0", "-4GiB", "abc", "4PiB", "1.5GiB"}
	for _, raw := range invalid {
		if got, err := ParseByteSize(raw); err == nil {
			t.Fatalf("ParseByteSize(%q) = %d, expected error", raw, got)
		}
	}
}

func TestResolveMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	v2Path := filepath.Join(dir, "memory.max")
	v1Path := filepath.Join(dir, "memory.limit_in_bytes")

	// Even if GOMEMLIMIT env var is set, resolveMemoryLimit ignores it by design.
	t.Setenv("GOMEMLIMIT", "999MiB")

	// 1. Explicit limit overrides cgroup and fallback.
	if err := os.WriteFile(v2Path, []byte("8589934592\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := resolveMemoryLimit("2GiB", 4<<30, v2Path, v1Path)
	if err != nil {
		t.Fatalf("explicit resolve: %v", err)
	}
	if !res.Applied || res.Source != "explicit" || res.LimitBytes != 2<<30 {
		t.Fatalf("unexpected explicit result: %+v", res)
	}

	// 2. Finite cgroup v2 limit applies 75%.
	res, err = resolveMemoryLimit("", 4<<30, v2Path, v1Path)
	if err != nil {
		t.Fatalf("cgroup v2 resolve: %v", err)
	}
	wantV2 := int64(float64(8<<30) * DefaultCgroupMemoryRatio)
	if !res.Applied || res.Source != "cgroup_v2" || res.LimitBytes != wantV2 || res.CgroupBytes != 8<<30 {
		t.Fatalf("unexpected cgroup v2 result: %+v", res)
	}

	// 3. cgroup v2 "max" falls through to finite cgroup v1 (75%).
	if err := os.WriteFile(v2Path, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v1Path, []byte("4294967296\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = resolveMemoryLimit("", 8<<30, v2Path, v1Path)
	if err != nil {
		t.Fatalf("cgroup v1 resolve: %v", err)
	}
	wantV1 := int64(float64(4<<30) * DefaultCgroupMemoryRatio)
	if !res.Applied || res.Source != "cgroup_v1" || res.LimitBytes != wantV1 || res.CgroupBytes != 4<<30 {
		t.Fatalf("unexpected cgroup v1 result: %+v", res)
	}

	// 4. cgroup v1 unconstrained sentinel falls through to fallbackBytes.
	if err := os.WriteFile(v1Path, []byte("9223372036854771712\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = resolveMemoryLimit("", DefaultBenchMemoryLimitBytes, v2Path, v1Path)
	if err != nil {
		t.Fatalf("fallback resolve: %v", err)
	}
	if !res.Applied || res.Source != "fallback" || res.LimitBytes != DefaultBenchMemoryLimitBytes {
		t.Fatalf("unexpected fallback result: %+v", res)
	}

	// 5. No finite cgroup and fallbackBytes == 0 leaves memory limit unset.
	res, err = resolveMemoryLimit("", 0, v2Path, v1Path)
	if err != nil {
		t.Fatalf("no-op resolve: %v", err)
	}
	if res.Applied || res.Source != "" || res.LimitBytes != 0 {
		t.Fatalf("expected Applied=false, got %+v", res)
	}
}
