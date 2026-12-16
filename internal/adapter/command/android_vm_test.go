package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRewriteAndroidVMAPIURL(t *testing.T) {
	in := []string{
		"MASS_SPACE_ID=abc",
		"MASS_API_URL=http://127.0.0.1:15336",
		"OTHER=127.0.0.1:8080",
	}
	got := rewriteAndroidVMAPIURL(in)
	want := []string{
		"MASS_SPACE_ID=abc",
		"MASS_API_URL=http://10.0.2.2:15336",
		"OTHER=127.0.0.1:8080",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBuildAndroidVMResolvConf(t *testing.T) {
	if got, want := buildAndroidVMResolvConf(""), "nameserver 223.5.5.5\nnameserver 8.8.8.8\nnameserver 119.29.29.29\n"; got != want {
		t.Fatalf("empty host dns: got %q want %q", got, want)
	}
	if got, want := buildAndroidVMResolvConf("127.0.0.1,10.0.2.3,2001:4860:4860::8888,192.168.31.1,8.8.8.8;rm -rf /"), "nameserver 192.168.31.1\nnameserver 223.5.5.5\nnameserver 8.8.8.8\n"; got != want {
		t.Fatalf("filtered host dns: got %q want %q", got, want)
	}
	if got, want := buildAndroidVMResolvConf("223.5.5.5"), "nameserver 223.5.5.5\nnameserver 8.8.8.8\nnameserver 119.29.29.29\n"; got != want {
		t.Fatalf("dedup host dns: got %q want %q", got, want)
	}
}

func TestConfigureGuestDNS(t *testing.T) {
	t.Setenv(androidVMDNSEnvKey, "192.168.1.1")
	wsRoot := t.TempDir()
	var gotReq guestExecRequest
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/exec" {
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
			code := 0
			raw, _ := json.Marshal(guestExecResponse{Started: true, ExitCode: &code})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}),
	}
	mgr := newAndroidVMManager(androidVMConfig{
		WorkspaceRoot: wsRoot,
		httpClient:    client,
	})
	vm := &runningAndroidVM{baseURL: "http://guest.test", token: "tok"}
	mgr.configureGuestDNS(context.Background(), vm, wsRoot)

	if gotReq.WorkspaceRel != ".vm-init" || gotReq.Command != "sh" {
		t.Fatalf("unexpected dns exec req: %+v", gotReq)
	}
	wantConf := "nameserver 192.168.1.1\nnameserver 223.5.5.5\nnameserver 8.8.8.8\n"
	if len(gotReq.Args) != 4 || gotReq.Args[3] != wantConf {
		t.Fatalf("unexpected dns exec args: %#v", gotReq.Args)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, ".vm-init")); !os.IsNotExist(err) {
		t.Fatalf("expected .vm-init temp dir to be cleaned up, stat err=%v", err)
	}
}

func TestBuildAndroidQEMUArgs(t *testing.T) {
	libDir := t.TempDir()
	vmDir := t.TempDir()
	wsRoot := t.TempDir()
	skillRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(libDir, androidQEMUBinaryName), []byte("elf"), 0755); err != nil {
		t.Fatal(err)
	}
	inst := AndroidVMInstalled{
		Version:    "v1",
		Arch:       "arm64",
		KernelFile: "vmlinuz",
		InitrdFile: "initrd.img",
		RootfsFile: "rootfs.sqsh",
	}
	bin, args, err := buildAndroidQEMUArgs(libDir, vmDir, wsRoot, skillRoot, inst, 19999, 512, "tok123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(bin, androidQEMUBinaryName) {
		t.Fatalf("unexpected qemu binary path: %q", bin)
	}
	resolvedSkills, err := filepath.EvalSymlinks(skillRoot)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-M virt",
		"-accel tcg,thread=multi",
		"-m 512",
		"-initrd " + filepath.Join(vmDir, "initrd.img"),
		"mass.token=tok123",
		"format=raw,readonly=on",
		"mount_tag=mass_root",
		"id=fs_skills,path=" + resolvedSkills + ",security_model=none,readonly=on",
		"mount_tag=mass_skills",
		"hostfwd=tcp:127.0.0.1:19999-10.0.2.15:19090",
		"romfile=",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in qemu args: %s", want, joined)
		}
	}
}

func TestAndroidVMManagerLifecycleAndIdleShutdown(t *testing.T) {
	vmDir := t.TempDir()
	wsRoot := t.TempDir()
	wsDir := filepath.Join(wsRoot, "space1_sess1")
	skillRoot := t.TempDir()
	skillDir := filepath.Join(skillRoot, "sha999")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vmlinuz", "initrd.img", "rootfs.sqsh"} {
		if err := os.WriteFile(filepath.Join(vmDir, f), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	meta, _ := json.Marshal(AndroidVMInstalled{
		Version:    "v1",
		Arch:       "arm64",
		KernelFile: "vmlinuz",
		InitrdFile: "initrd.img",
		RootfsFile: "rootfs.sqsh",
	})
	if err := os.WriteFile(filepath.Join(vmDir, androidVMInstalledFile), meta, 0600); err != nil {
		t.Fatal(err)
	}

	var boots atomic.Int32
	var stops atomic.Int32
	var lastReq guestExecRequest

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("X-Mass-Guest-Token") != "test-tok" {
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("unauthorized"))}, nil
			}
			if r.URL.Path == "/exec" {
				_ = json.NewDecoder(r.Body).Decode(&lastReq)
				code := 0
				raw, _ := json.Marshal(guestExecResponse{
					Started:  true,
					ExitCode: &code,
					Stdout:   "guest-ok",
				})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		}),
	}

	mgr := newAndroidVMManager(androidVMConfig{
		VMDir:         vmDir,
		WorkspaceRoot: wsRoot,
		SkillRoot:     skillRoot,
		IdleTimeout:   80 * time.Millisecond,
		httpClient:    client,
		startProcess: func(context.Context, androidVMConfig, AndroidVMInstalled) (*runningAndroidVM, error) {
			boots.Add(1)
			done := make(chan struct{})
			return &runningAndroidVM{
				baseURL: "http://guest.test",
				token:   "test-tok",
				done:    done,
				stop: func() error {
					stops.Add(1)
					select {
					case <-done:
					default:
						close(done)
					}
					return nil
				},
			}, nil
		},
	})
	defer mgr.Close()

	out, err := mgr.Execute(context.Background(), wsDir, "sh", []string{"-c", "echo hi"}, resource.CommandOptions{
		Env:       []string{"MASS_API_URL=http://127.0.0.1:15336"},
		SkillDirs: map[string]string{"demo": skillDir},
	}, 4096)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !out.Started || out.Stdout != "guest-ok" || out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if lastReq.WorkspaceRel != "space1_sess1" || lastReq.SkillMounts["demo"] != androidVMSkillMount+"/sha999" {
		t.Fatalf("unexpected guest paths: %+v", lastReq)
	}
	if !slices.Contains(lastReq.Env, "MASS_API_URL=http://10.0.2.2:15336") {
		t.Fatalf("expected MASS_API_URL rewritten to 10.0.2.2, got %v", lastReq.Env)
	}
	// Second immediate call should reuse the warm VM without rebooting.
	if _, err := mgr.Execute(context.Background(), wsDir, "sh", []string{"-c", "pwd"}, resource.CommandOptions{}, 4096); err != nil {
		t.Fatal(err)
	}
	if boots.Load() != 1 {
		t.Fatalf("expected 1 VM boot for warm reuse, got %d", boots.Load())
	}

	// Wait for idle auto-shutdown.
	deadline := time.Now().Add(time.Second)
	for stops.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if stops.Load() != 1 {
		t.Fatalf("expected idle shutdown to stop VM, stops=%d", stops.Load())
	}
}

type fakeVMBlobStore struct {
	objects map[string][]byte
}

func (f *fakeVMBlobStore) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (f *fakeVMBlobStore) OpenRange(_ context.Context, key string, start, size int64) (io.ReadCloser, error) {
	data, ok := f.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	end := min(start+size, int64(len(data)))
	return io.NopCloser(bytes.NewReader(data[start:end])), nil
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestAndroidVMImageManagerDownloadResumeAndDelete(t *testing.T) {
	kernelBytes := []byte("fake-arm64-kernel-payload")
	initrdBytes := []byte("fake-initrd-payload")
	rootfsBytes := bytes.Repeat([]byte("squashfs-block-"), 1024)

	manifest := AndroidVMManifest{
		SchemaVersion: 1,
		Version:       "v1",
		Arch:          "arm64",
		MinAppVersion: "0.1.0",
		Kernel:        AndroidVMArtifact{Key: "mass/android-vm/v1/vmlinuz", Size: int64(len(kernelBytes)), SHA256: shaHex(kernelBytes)},
		Initrd:        &AndroidVMArtifact{Key: "mass/android-vm/v1/initrd.img", Size: int64(len(initrdBytes)), SHA256: shaHex(initrdBytes)},
		Rootfs:        AndroidVMArtifact{Key: "mass/android-vm/v1/rootfs.sqsh", Format: "squashfs", Size: int64(len(rootfsBytes)), SHA256: shaHex(rootfsBytes)},
	}
	manifestRaw, _ := json.Marshal(manifest)
	store := &fakeVMBlobStore{objects: map[string][]byte{
		"mass/android-vm/manifest.json": manifestRaw,
		manifest.Kernel.Key:             kernelBytes,
		manifest.Initrd.Key:             initrdBytes,
		manifest.Rootfs.Key:             rootfsBytes,
	}}

	vmDir := t.TempDir()
	// Pre-seed a partial rootfs download to exercise breakpoint resume.
	partPath := filepath.Join(vmDir, "rootfs.sqsh.v1.part")
	if err := os.WriteFile(partPath, rootfsBytes[:128], 0600); err != nil {
		t.Fatal(err)
	}

	mgr := NewAndroidVMImageManager()
	if st := mgr.Status(vmDir); st.State != "not_installed" {
		t.Fatalf("initial status = %+v, want not_installed", st)
	}
	mgr.StartDownload(vmDir, "mass/", store)

	deadline := time.Now().Add(5 * time.Second)
	var st VMImageStatus
	for time.Now().Before(deadline) {
		st = mgr.Status(vmDir)
		if st.State == "ready" || st.State == "error" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st.State != "ready" || st.Installed == nil || st.Installed.Version != "v1" {
		t.Fatalf("download failed or incomplete: %+v", st)
	}
	if _, err := loadInstalledAndroidVM(vmDir); err != nil {
		t.Fatalf("loadInstalledAndroidVM after download: %v", err)
	}

	deleted := mgr.Delete(vmDir)
	if deleted.State != "not_installed" {
		t.Fatalf("expected not_installed after delete, got %+v", deleted)
	}
	if _, err := loadInstalledAndroidVM(vmDir); err == nil {
		t.Fatal("expected loadInstalledAndroidVM error after delete")
	}
}
