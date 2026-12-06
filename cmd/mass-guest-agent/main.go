// Command mass-guest-agent runs inside the Android Alpine Linux QEMU guest VM
// and executes run_command requests over localhost-forwarded HTTP.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

const defaultGuestPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

type execRequest struct {
	WorkspaceRel   string            `json:"workspace_rel"`
	Command        string            `json:"command"`
	Args           []string          `json:"args"`
	Env            []string          `json:"env"`
	SkillMounts    map[string]string `json:"skill_mounts,omitempty"`
	ToolOutputRel  string            `json:"tool_output_rel,omitempty"`
	TimeoutMS      int64             `json:"timeout_ms,omitempty"`
	MaxOutputBytes int               `json:"max_output_bytes,omitempty"`
}

type execResponse struct {
	Started   bool   `json:"started"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Canceled  bool   `json:"canceled,omitempty"`
	Error     string `json:"error,omitempty"`
}

type agentServer struct {
	mountRoot string
	token     string
	shutdown  func()
}

func main() {
	listenAddr := flag.String("listen", "0.0.0.0:19090", "HTTP listen address inside guest VM")
	mountRoot := flag.String("mount-root", "/mnt/mass", "virtio-9p mount point for MASS workspaces")
	tokenFlag := flag.String("token", "", "optional shared token (also read from MASS_GUEST_TOKEN or /proc/cmdline mass.token=...)")
	flag.Parse()

	token := strings.TrimSpace(*tokenFlag)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("MASS_GUEST_TOKEN"))
	}
	if token == "" {
		token = readCmdlineParam("mass.token")
	}

	if os.Getpid() == 1 {
		go reapZombies()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *listenAddr,
		ReadHeaderTimeout: 10 * time.Second,
	}
	agent := &agentServer{
		mountRoot: filepath.Clean(*mountRoot),
		token:     token,
		shutdown: func() {
			go func() {
				time.Sleep(100 * time.Millisecond)
				_ = srv.Shutdown(context.Background())
				if os.Getpid() == 1 {
					powerOffGuest()
				}
			}()
		},
	}
	srv.Handler = agent.handler()

	ln, err := net.Listen("tcp4", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *listenAddr, err)
	}
	defer ln.Close()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("mass-guest-agent listening on %s (mount_root=%s pid=%d)", ln.Addr().String(), agent.mountRoot, os.Getpid())
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}
}

func (a *agentServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", a.handleHealthz)
	mux.HandleFunc("/exec", a.handleExec)
	mux.HandleFunc("/shutdown", a.handleShutdown)
	return mux
}

func (a *agentServer) authorized(r *http.Request) bool {
	if a.token == "" {
		return true
	}
	got := r.Header.Get("X-Mass-Guest-Token")
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) == 1
}

func (a *agentServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"arch":       runtime.GOARCH,
		"mount_root": a.mountRoot,
	})
}

func (a *agentServer) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
	if a.shutdown != nil {
		a.shutdown()
	}
}

func (a *agentServer) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req execRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}
	resp := a.execute(r.Context(), req)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *agentServer) execute(ctx context.Context, req execRequest) execResponse {
	if strings.TrimSpace(req.Command) == "" {
		return execResponse{Error: "command is required"}
	}
	workspace, err := safeSubpath(a.mountRoot, req.WorkspaceRel)
	if err != nil {
		return execResponse{Error: fmt.Sprintf("invalid workspace_rel: %v", err)}
	}
	if info, err := os.Stat(workspace); err != nil || !info.IsDir() {
		return execResponse{Error: fmt.Sprintf("workspace directory unavailable: %s", workspace)}
	}

	pathEnv := defaultGuestPath
	if envPath := strings.TrimSpace(os.Getenv("PATH")); envPath != "" && strings.Contains(envPath, "/usr/bin") {
		pathEnv = envPath
	}
	binPath, err := lookPathIn(req.Command, pathEnv)
	if err != nil {
		return execResponse{Error: err.Error()}
	}

	tmp, err := os.MkdirTemp("", "mass-command-")
	if err != nil {
		return execResponse{Error: err.Error()}
	}
	defer os.RemoveAll(tmp)

	goCache := "/tmp/go-build-cache"
	_ = os.MkdirAll(goCache, 0700)
	env := []string{
		"PATH=" + pathEnv,
		"HOME=" + tmp,
		"TMPDIR=" + tmp,
		"LANG=en_US.UTF-8",
		"GOCACHE=" + goCache,
		"GOTOOLCHAIN=local",
		"CGO_ENABLED=0",
	}
	if len(req.SkillMounts) > 0 {
		skillsDir := filepath.Join(tmp, "skills")
		if err := os.Mkdir(skillsDir, 0700); err != nil {
			return execResponse{Error: err.Error()}
		}
		names := make([]string, 0, len(req.SkillMounts))
		for k := range req.SkillMounts {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, skillName := range names {
			if skillName == "" || strings.ContainsAny(skillName, `/\`) || skillName == "." || skillName == ".." {
				return execResponse{Error: fmt.Sprintf("invalid skill name %q", skillName)}
			}
			target, err := safeSubpath(a.mountRoot, req.SkillMounts[skillName])
			if err != nil {
				return execResponse{Error: fmt.Sprintf("invalid skill path for %s: %v", skillName, err)}
			}
			if err := os.Symlink(target, filepath.Join(skillsDir, skillName)); err != nil {
				return execResponse{Error: err.Error()}
			}
		}
		env = append(env, "MASS_SKILLS_DIR="+skillsDir)
	}
	if req.ToolOutputRel != "" {
		target, err := safeSubpath(a.mountRoot, req.ToolOutputRel)
		if err != nil {
			return execResponse{Error: fmt.Sprintf("invalid tool output path: %v", err)}
		}
		sessionDir := filepath.Join(tmp, "session")
		if err := os.Mkdir(sessionDir, 0700); err != nil {
			return execResponse{Error: err.Error()}
		}
		if err := os.Symlink(target, filepath.Join(sessionDir, "tool-outputs")); err != nil {
			return execResponse{Error: err.Error()}
		}
		env = append(env, "MASS_SESSION_DIR="+sessionDir)
	}
	env = append(env, req.Env...)

	execCtx := ctx
	var cancel context.CancelFunc
	if req.TimeoutMS > 0 {
		execCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	maxOutput := req.MaxOutputBytes
	if maxOutput <= 0 {
		maxOutput = 64 << 10
	}

	cmd := exec.CommandContext(execCtx, binPath, req.Args...)
	cmd.Dir = workspace
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	cmd.WaitDelay = time.Second

	stdout, stderr := &outputBuffer{limit: maxOutput}, &outputBuffer{limit: maxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	var resp execResponse
	if err := cmd.Start(); err != nil {
		resp.Error = err.Error()
		return resp
	}
	resp.Started = true
	err = cmd.Wait()
	_ = killGroup(cmd.Process.Pid)

	resp.Stdout = stdout.buffer.String()
	resp.Stderr = stderr.buffer.String()
	resp.Truncated = stdout.truncated || stderr.truncated || errors.Is(err, exec.ErrWaitDelay)

	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		resp.TimedOut = true
		resp.Error = context.DeadlineExceeded.Error()
		return resp
	}
	if errors.Is(execCtx.Err(), context.Canceled) {
		resp.Canceled = true
		resp.Error = context.Canceled.Error()
		return resp
	}
	if cmd.ProcessState != nil {
		if code := cmd.ProcessState.ExitCode(); code >= 0 {
			resp.ExitCode = &code
		}
	}
	if err != nil {
		resp.Error = err.Error()
	}
	return resp
}

func safeSubpath(base, rel string) (string, error) {
	rel = filepath.Clean(strings.TrimSpace(rel))
	if rel == "" || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes root", rel)
	}
	full := filepath.Join(base, rel)
	check, err := filepath.Rel(base, full)
	if err != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes root", rel)
	}
	return full, nil
}

func lookPathIn(name, pathEnv string) (string, error) {
	if strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return candidate, nil
		}
	}
	return exec.LookPath(name)
}

func killGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != syscall.ESRCH {
		return err
	}
	return os.ErrProcessDone
}

func reapZombies() {
	ch := make(chan os.Signal, 32)
	signal.Notify(ch, syscall.SIGCHLD)
	for range ch {
		for {
			var status syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
			if pid <= 0 || err != nil {
				break
			}
		}
	}
}

func readCmdlineParam(key string) string {
	raw, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, field := range strings.Fields(string(raw)) {
		if strings.HasPrefix(field, prefix) {
			return strings.TrimPrefix(field, prefix)
		}
	}
	return ""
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
