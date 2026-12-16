package command

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/resource"
)

const (
	defaultAndroidVMMemoryMB = 512
	defaultAndroidVMIdle     = 10 * time.Minute
	androidQEMUBinaryName    = "libqemu-system-aarch64.so"
	androidVMInstalledFile   = "installed.json"
	androidVMGuestHost       = "10.0.2.2"
	androidVMDNSEnvKey       = "MASS_ANDROID_VM_DNS"
	androidVMMaxNameservers  = 3
	androidVMSkillMount      = ".vm-skill-mount"
)

var androidVMFallbackDNS = []string{"223.5.5.5", "8.8.8.8", "119.29.29.29"}

type AndroidVMArtifact struct {
	Key    string `json:"key"`
	Format string `json:"format,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type AndroidVMManifest struct {
	SchemaVersion int                `json:"schema_version"`
	Version       string             `json:"version"`
	Arch          string             `json:"arch"`
	MinAppVersion string             `json:"min_app_version"`
	Kernel        AndroidVMArtifact  `json:"kernel"`
	Initrd        *AndroidVMArtifact `json:"initrd,omitempty"`
	Rootfs        AndroidVMArtifact  `json:"rootfs"`
}

type AndroidVMInstalled struct {
	Version     string `json:"version"`
	Arch        string `json:"arch"`
	KernelFile  string `json:"kernel_file"`
	InitrdFile  string `json:"initrd_file,omitempty"`
	RootfsFile  string `json:"rootfs_file"`
	TotalBytes  int64  `json:"total_bytes"`
	InstalledAt string `json:"installed_at"`
}

type guestExecRequest struct {
	WorkspaceRel   string            `json:"workspace_rel"`
	Command        string            `json:"command"`
	Args           []string          `json:"args"`
	Env            []string          `json:"env"`
	SkillMounts    map[string]string `json:"skill_mounts,omitempty"`
	ToolOutputRel  string            `json:"tool_output_rel,omitempty"`
	TimeoutMS      int64             `json:"timeout_ms,omitempty"`
	MaxOutputBytes int               `json:"max_output_bytes,omitempty"`
}

type guestExecResponse struct {
	Started   bool   `json:"started"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Canceled  bool   `json:"canceled,omitempty"`
	Error     string `json:"error,omitempty"`
}

func loadInstalledAndroidVM(vmDir string) (AndroidVMInstalled, error) {
	if strings.TrimSpace(vmDir) == "" {
		return AndroidVMInstalled{}, errors.New("Android Linux VM directory is not configured")
	}
	raw, err := os.ReadFile(filepath.Join(vmDir, androidVMInstalledFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AndroidVMInstalled{}, errors.New("Android Linux VM sandbox image is not installed; download it in Settings")
		}
		return AndroidVMInstalled{}, err
	}
	var inst AndroidVMInstalled
	if err := json.Unmarshal(raw, &inst); err != nil {
		return AndroidVMInstalled{}, fmt.Errorf("corrupted VM installed metadata: %w", err)
	}
	if inst.Arch != "" && inst.Arch != "arm64" {
		return AndroidVMInstalled{}, fmt.Errorf("unsupported Android VM image arch %q (arm64 required)", inst.Arch)
	}
	if inst.KernelFile == "" || inst.RootfsFile == "" {
		return AndroidVMInstalled{}, errors.New("incomplete Android VM image metadata")
	}
	for _, rel := range []string{inst.KernelFile, inst.RootfsFile} {
		if _, err := os.Stat(filepath.Join(vmDir, rel)); err != nil {
			return AndroidVMInstalled{}, fmt.Errorf("Android VM image file %s missing; please re-download in Settings", rel)
		}
	}
	if inst.InitrdFile != "" {
		if _, err := os.Stat(filepath.Join(vmDir, inst.InitrdFile)); err != nil {
			return AndroidVMInstalled{}, fmt.Errorf("Android VM initrd %s missing; please re-download in Settings", inst.InitrdFile)
		}
	}
	return inst, nil
}

// buildAndroidVMResolvConf constructs a musl-compatible /etc/resolv.conf
// (at most 3 IPv4 nameservers queried in parallel). Termux's libslirp hardcodes
// /data/data/com.termux/files/usr/etc/resolv.conf, which does not exist in our
// APK, making 10.0.2.3 DNS forwarding fail. Writing direct IPv4 upstream DNS
// servers (active host DNS + public fallbacks) bypasses 10.0.2.3 cleanly.
func buildAndroidVMResolvConf(rawHostDNS string) string {
	seen := make(map[string]bool, androidVMMaxNameservers)
	servers := make([]string, 0, androidVMMaxNameservers)
	addIPv4 := func(raw string, maxTotal int) {
		if len(servers) >= maxTotal {
			return
		}
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			return
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() || v4.IsMulticast() || v4.IsLinkLocalUnicast() {
			return
		}
		// Skip QEMU SLiRP virtual subnet (10.0.2.0/24), especially broken 10.0.2.3.
		if v4[0] == 10 && v4[1] == 0 && v4[2] == 2 {
			return
		}
		s := v4.String()
		if seen[s] {
			return
		}
		seen[s] = true
		servers = append(servers, s)
	}

	// Include at most one active host IPv4 DNS so local/intranet names resolve
	// while leaving 2 slots for public DNS queried in parallel by musl libc.
	for _, token := range strings.FieldsFunc(rawHostDNS, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		addIPv4(token, 1)
	}
	for _, fallback := range androidVMFallbackDNS {
		addIPv4(fallback, androidVMMaxNameservers)
	}

	var b strings.Builder
	for _, s := range servers {
		b.WriteString("nameserver ")
		b.WriteString(s)
		b.WriteByte('\n')
	}
	return b.String()
}

// rewriteAndroidVMAPIURL rewrites host loopback MASS_API_URL entries to QEMU's
// SLiRP host gateway address (10.0.2.2) so Skill CLIs inside the guest VM can
// call back into the Android host's embedded MASS server.
func rewriteAndroidVMAPIURL(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "MASS_API_URL=") {
			out = append(out, kv)
			continue
		}
		rawURL := strings.TrimPrefix(kv, "MASS_API_URL=")
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" {
			out = append(out, kv)
			continue
		}
		host := u.Hostname()
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			port := u.Port()
			if port != "" {
				u.Host = net.JoinHostPort(androidVMGuestHost, port)
			} else {
				u.Host = androidVMGuestHost
			}
			out = append(out, "MASS_API_URL="+u.String())
			continue
		}
		out = append(out, kv)
	}
	return out
}

func relativeVMPath(workspaceRoot, target string) (string, error) {
	resolvedRoot, err := filepath.EvalSymlinks(workspaceRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(workspaceRoot)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		resolvedTarget = filepath.Clean(target)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("path %q is outside shared workspace root %q", target, workspaceRoot)
	}
	return rel, nil
}

func buildAndroidQEMUArgs(nativeLibDir, vmDir, workspaceRoot, skillRoot string, installed AndroidVMInstalled, hostPort, memoryMB int, guestToken string) (string, []string, error) {
	if strings.TrimSpace(nativeLibDir) == "" {
		return "", nil, errors.New("Android native library directory is not configured")
	}
	qemuBin := filepath.Join(nativeLibDir, androidQEMUBinaryName)
	if info, err := os.Stat(qemuBin); err != nil || info.IsDir() {
		return "", nil, fmt.Errorf("QEMU binary %s not found in APK nativeLibraryDir (arm64-v8a required)", androidQEMUBinaryName)
	}
	if memoryMB <= 0 {
		memoryMB = defaultAndroidVMMemoryMB
	}
	resolvedRoot, err := filepath.EvalSymlinks(workspaceRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(workspaceRoot)
	}

	cmdline := fmt.Sprintf("console=ttyAMA0 quiet mass.token=%s", guestToken)
	if installed.InitrdFile == "" {
		cmdline = fmt.Sprintf("root=/dev/vda ro rootfstype=squashfs init=/sbin/mass-guest-agent console=ttyAMA0 quiet mass.token=%s", guestToken)
	}

	args := []string{
		"-M", "virt",
		"-cpu", "cortex-a53",
		"-accel", "tcg,thread=multi",
		"-smp", "2",
		"-m", strconv.Itoa(memoryMB),
		"-nographic",
		"-nodefaults",
		"-kernel", filepath.Join(vmDir, installed.KernelFile),
	}
	if installed.InitrdFile != "" {
		args = append(args, "-initrd", filepath.Join(vmDir, installed.InitrdFile))
	}
	args = append(args,
		"-append", cmdline,
		"-drive", fmt.Sprintf("file=%s,if=virtio,format=raw,readonly=on", filepath.Join(vmDir, installed.RootfsFile)),
		"-fsdev", fmt.Sprintf("local,id=fs_mass,path=%s,security_model=none", resolvedRoot),
		"-device", "virtio-9p-pci,fsdev=fs_mass,mount_tag=mass_root",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-10.0.2.15:19090", hostPort),
		"-device", "virtio-net-pci,netdev=net0,romfile=",
	)
	if skillRoot != "" {
		resolvedSkills, err := filepath.EvalSymlinks(skillRoot)
		if err != nil {
			return "", nil, err
		}
		if rel, err := filepath.Rel(resolvedRoot, resolvedSkills); err != nil ||
			(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return "", nil, errors.New("Android VM Skill export must be outside its writable workspace export")
		}
		args = append(args,
			"-fsdev", fmt.Sprintf("local,id=fs_skills,path=%s,security_model=none,readonly=on", resolvedSkills),
			"-device", "virtio-9p-pci,fsdev=fs_skills,mount_tag=mass_skills",
		)
	}
	return qemuBin, args, nil
}

type androidVMConfig struct {
	NativeLibDir  string
	VMDir         string
	WorkspaceRoot string
	SkillRoot     string
	MemoryMB      int
	IdleTimeout   time.Duration
	Logger        *slog.Logger

	// Test hooks (nil in production).
	httpClient   *http.Client
	startProcess func(ctx context.Context, cfg androidVMConfig, installed AndroidVMInstalled) (*runningAndroidVM, error)
}

type runningAndroidVM struct {
	baseURL string
	token   string
	cmd     *exec.Cmd
	done    chan struct{}
	stop    func() error
}

func (v *runningAndroidVM) alive() bool {
	if v == nil {
		return false
	}
	select {
	case <-v.done:
		return false
	default:
		return true
	}
}

type androidVMManager struct {
	cfg androidVMConfig

	mu          sync.Mutex
	vm          *runningAndroidVM
	starting    chan struct{}
	startErr    error
	activeCalls int
	idleTimer   *time.Timer
	closed      bool
}

func newAndroidVMManager(cfg androidVMConfig) *androidVMManager {
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = defaultAndroidVMMemoryMB
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultAndroidVMIdle
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.httpClient == nil {
		cfg.httpClient = &http.Client{}
	}
	return &androidVMManager{cfg: cfg}
}

func (m *androidVMManager) Execute(ctx context.Context, workspace, name string, args []string, opts resource.CommandOptions, maxOutput int) (resource.CommandOutput, error) {
	var out resource.CommandOutput
	workspaceRoot := m.cfg.WorkspaceRoot
	if workspaceRoot == "" {
		workspaceRoot = filepath.Dir(workspace)
	}
	wsRel, err := relativeVMPath(workspaceRoot, workspace)
	if err != nil {
		return out, err
	}
	var skillMounts map[string]string
	if len(opts.SkillDirs) > 0 {
		if m.cfg.SkillRoot == "" {
			return out, errors.New("Android VM Skill export is not configured")
		}
		skillMounts = make(map[string]string, len(opts.SkillDirs))
		for skillName, dir := range opts.SkillDirs {
			rel, err := relativeVMPath(m.cfg.SkillRoot, dir)
			if err != nil {
				return out, fmt.Errorf("skill %s: %w", skillName, err)
			}
			skillMounts[skillName] = androidVMSkillMount + "/" + rel
		}
	}

	var toolOutputRel string
	if opts.ToolOutputDir != "" {
		rel, err := relativeVMPath(workspaceRoot, opts.ToolOutputDir)
		if err != nil {
			return out, fmt.Errorf("tool_outputs: %w", err)
		}
		toolOutputRel = rel
	}

	var timeoutMS int64
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline).Milliseconds()
		if rem <= 0 {
			return out, context.DeadlineExceeded
		}
		timeoutMS = rem
	}

	reqPayload := guestExecRequest{
		WorkspaceRel:   wsRel,
		Command:        name,
		Args:           args,
		Env:            rewriteAndroidVMAPIURL(opts.Env),
		SkillMounts:    skillMounts,
		ToolOutputRel:  toolOutputRel,
		TimeoutMS:      timeoutMS,
		MaxOutputBytes: maxOutput,
	}

	vm, err := m.acquireVM(ctx)
	if err != nil {
		return out, err
	}
	resp, transportErr := m.postExec(ctx, vm, reqPayload)
	m.releaseVM()
	if transportErr != nil {
		if !vm.alive() {
			m.dropDeadVM(vm)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// The command may have executed before the response was lost.
		return out, fmt.Errorf("Android VM command outcome unavailable; command may already have executed: %w", transportErr)
	}
	out.Started = resp.Started
	out.ExitCode = resp.ExitCode
	out.Stdout = resp.Stdout
	out.Stderr = resp.Stderr
	out.Truncated = resp.Truncated
	if resp.TimedOut {
		return out, context.DeadlineExceeded
	}
	if resp.Canceled {
		return out, context.Canceled
	}
	if resp.Error != "" {
		return out, errors.New(resp.Error)
	}
	return out, nil
}

func (m *androidVMManager) acquireVM(ctx context.Context) (*runningAndroidVM, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errors.New("Android Linux VM runner is closed")
		}
		if m.idleTimer != nil {
			m.idleTimer.Stop()
			m.idleTimer = nil
		}
		if m.vm != nil && m.vm.alive() {
			vm := m.vm
			m.activeCalls++
			m.mu.Unlock()
			return vm, nil
		}
		if m.starting != nil {
			waitCh := m.starting
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-waitCh:
				continue
			}
		}
		startCh := make(chan struct{})
		m.starting = startCh
		m.startErr = nil
		m.mu.Unlock()

		vm, err := m.bootVM(ctx)

		m.mu.Lock()
		m.starting = nil
		m.startErr = err
		if err == nil && !m.closed {
			m.vm = vm
			m.activeCalls++
			close(startCh)
			m.mu.Unlock()
			return vm, nil
		}
		close(startCh)
		closed := m.closed
		m.mu.Unlock()

		if err == nil && closed {
			m.shutdownVM(vm)
			return nil, errors.New("Android Linux VM runner is closed")
		}
		return nil, err
	}
}

func (m *androidVMManager) releaseVM() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activeCalls > 0 {
		m.activeCalls--
	}
	if m.activeCalls == 0 && m.vm != nil && !m.closed && m.cfg.IdleTimeout > 0 {
		if m.idleTimer != nil {
			m.idleTimer.Stop()
		}
		m.idleTimer = time.AfterFunc(m.cfg.IdleTimeout, m.shutdownIfIdle)
	}
}

func (m *androidVMManager) shutdownIfIdle() {
	m.mu.Lock()
	if m.activeCalls > 0 || m.vm == nil {
		m.mu.Unlock()
		return
	}
	vm := m.vm
	m.vm = nil
	m.idleTimer = nil
	m.mu.Unlock()
	m.cfg.Logger.Info("shutting down idle Android Linux VM")
	m.shutdownVM(vm)
}

func (m *androidVMManager) dropDeadVM(dead *runningAndroidVM) {
	m.mu.Lock()
	if m.vm == dead {
		m.vm = nil
	}
	m.mu.Unlock()
	m.shutdownVM(dead)
}

func (m *androidVMManager) Close() error {
	m.mu.Lock()
	m.closed = true
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	vm := m.vm
	m.vm = nil
	m.mu.Unlock()
	if vm != nil {
		m.shutdownVM(vm)
	}
	return nil
}

func (m *androidVMManager) bootVM(ctx context.Context) (*runningAndroidVM, error) {
	installed, err := loadInstalledAndroidVM(m.cfg.VMDir)
	if err != nil {
		return nil, err
	}
	if m.cfg.startProcess != nil {
		return m.cfg.startProcess(ctx, m.cfg, installed)
	}
	return m.startQEMUProcess(ctx, installed)
}

func (m *androidVMManager) startQEMUProcess(ctx context.Context, installed AndroidVMInstalled) (*runningAndroidVM, error) {
	hostPort, err := reserveLocalPort()
	if err != nil {
		return nil, fmt.Errorf("allocate VM forward port: %w", err)
	}
	token, err := randomHexToken(16)
	if err != nil {
		return nil, err
	}
	workspaceRoot := m.cfg.WorkspaceRoot
	if workspaceRoot == "" {
		return nil, errors.New("workspace root is required to start Android Linux VM")
	}
	if m.cfg.SkillRoot != "" {
		if err := os.MkdirAll(m.cfg.SkillRoot, 0700); err != nil {
			return nil, err
		}
	}
	qemuBin, args, err := buildAndroidQEMUArgs(m.cfg.NativeLibDir, m.cfg.VMDir, workspaceRoot, m.cfg.SkillRoot, installed, hostPort, m.cfg.MemoryMB, token)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(qemuBin, args...)
	cmd.Dir = m.cfg.VMDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LD_LIBRARY_PATH=" + m.cfg.NativeLibDir,
		"HOME=" + m.cfg.VMDir,
		"TMPDIR=" + os.TempDir(),
	}
	var bootStderr bytes.Buffer
	cmd.Stderr = &bootStderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start QEMU VM: %w", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	vm := &runningAndroidVM{
		baseURL: fmt.Sprintf("http://127.0.0.1:%d", hostPort),
		token:   token,
		cmd:     cmd,
		done:    done,
	}

	readyCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := m.waitForGuestHealth(readyCtx, vm); err != nil {
		m.shutdownVM(vm)
		detail := strings.TrimSpace(bootStderr.String())
		if detail != "" {
			if len(detail) > 400 {
				detail = detail[:400]
			}
			return nil, fmt.Errorf("Android Linux VM failed to boot: %w (%s)", err, detail)
		}
		return nil, fmt.Errorf("Android Linux VM failed to boot: %w", err)
	}
	if m.cfg.SkillRoot != "" {
		if err := m.mountGuestSkills(readyCtx, vm, workspaceRoot); err != nil {
			m.shutdownVM(vm)
			return nil, err
		}
	}
	m.configureGuestDNS(readyCtx, vm, workspaceRoot)
	m.cfg.Logger.Info("Android Linux VM ready", "version", installed.Version, "port", hostPort)
	return vm, nil
}

func (m *androidVMManager) mountGuestSkills(ctx context.Context, vm *runningAndroidVM, workspaceRoot string) error {
	mountPoint := filepath.Join(workspaceRoot, androidVMSkillMount)
	if err := os.Mkdir(mountPoint, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create Android VM Skill mount point: %w", err)
	}
	if info, err := os.Lstat(mountPoint); err != nil || !info.IsDir() {
		return errors.New("Android VM Skill mount point is not a directory")
	}
	resp, err := m.postExec(ctx, vm, guestExecRequest{
		WorkspaceRel:   androidVMSkillMount,
		Command:        "mount",
		Args:           []string{"-t", "9p", "-o", "trans=virtio,version=9p2000.L,msize=131072,ro", "mass_skills", "/mnt/mass/" + androidVMSkillMount},
		TimeoutMS:      3000,
		MaxOutputBytes: 1024,
	})
	if err != nil {
		return fmt.Errorf("mount read-only Android VM Skills: %w", err)
	}
	if resp.Error != "" || resp.ExitCode == nil || *resp.ExitCode != 0 {
		return fmt.Errorf("mount read-only Android VM Skills: %s %s", resp.Error, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

func (m *androidVMManager) configureGuestDNS(ctx context.Context, vm *runningAndroidVM, workspaceRoot string) {
	resolvConf := buildAndroidVMResolvConf(os.Getenv(androidVMDNSEnvKey))
	if resolvConf == "" || workspaceRoot == "" {
		return
	}
	initRel := ".vm-init"
	initDir := filepath.Join(workspaceRoot, initRel)
	if err := os.MkdirAll(initDir, 0700); err != nil {
		m.cfg.Logger.Warn("skip Android VM DNS setup: create init dir failed", "error", err)
		return
	}
	defer os.RemoveAll(initDir)

	dnsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := m.postExec(dnsCtx, vm, guestExecRequest{
		WorkspaceRel:   initRel,
		Command:        "sh",
		Args:           []string{"-c", `printf '%s' "$1" > /etc/resolv.conf`, "sh", resolvConf},
		TimeoutMS:      3000,
		MaxOutputBytes: 1024,
	})
	if err != nil {
		m.cfg.Logger.Warn("Android VM DNS setup request failed", "error", err)
		return
	}
	if resp.Error != "" || resp.ExitCode == nil || *resp.ExitCode != 0 {
		m.cfg.Logger.Warn("Android VM DNS setup command failed", "error", resp.Error, "stderr", strings.TrimSpace(resp.Stderr))
		return
	}
	m.cfg.Logger.Info("configured Android Linux VM DNS", "resolv_conf", strings.ReplaceAll(strings.TrimSpace(resolvConf), "\n", ", "))
}

func (m *androidVMManager) waitForGuestHealth(ctx context.Context, vm *runningAndroidVM) error {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !vm.alive() {
			return errors.New("QEMU process exited during boot")
		}
		reqCtx, cancel := context.WithTimeout(ctx, time.Second)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, vm.baseURL+"/healthz", nil)
		req.Header.Set("X-Mass-Guest-Token", vm.token)
		resp, err := m.cfg.httpClient.Do(req)
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-vm.done:
			return errors.New("QEMU process exited during boot")
		case <-ticker.C:
		}
	}
}

func (m *androidVMManager) postExec(ctx context.Context, vm *runningAndroidVM, payload guestExecRequest) (guestExecResponse, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return guestExecResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, vm.baseURL+"/exec", bytes.NewReader(raw))
	if err != nil {
		return guestExecResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Mass-Guest-Token", vm.token)
	resp, err := m.cfg.httpClient.Do(req)
	if err != nil {
		return guestExecResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return guestExecResponse{}, fmt.Errorf("guest agent HTTP %d", resp.StatusCode)
	}
	var out guestExecResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return guestExecResponse{}, err
	}
	return out, nil
}

func (m *androidVMManager) shutdownVM(vm *runningAndroidVM) {
	if vm == nil {
		return
	}
	if vm.stop != nil {
		_ = vm.stop()
		return
	}
	if vm.alive() {
		reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, vm.baseURL+"/shutdown", nil)
		req.Header.Set("X-Mass-Guest-Token", vm.token)
		if resp, err := m.cfg.httpClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
		cancel()
		select {
		case <-vm.done:
			return
		case <-time.After(3 * time.Second):
		}
	}
	if vm.cmd != nil && vm.cmd.Process != nil {
		_ = vm.cmd.Process.Kill()
	}
	if vm.done != nil {
		select {
		case <-vm.done:
		case <-time.After(2 * time.Second):
		}
	}
}

func reserveLocalPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func randomHexToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
