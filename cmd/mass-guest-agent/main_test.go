package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestAgentExecAndAuth(t *testing.T) {
	root := t.TempDir()
	wsRel := "space1_sess1"
	wsDir := filepath.Join(root, wsRel)
	skillRel := filepath.Join(".skill-cache", "sha123")
	skillDir := filepath.Join(root, skillRel)
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Guest Skill\n"), 0600); err != nil {
		t.Fatal(err)
	}

	agent := &agentServer{mountRoot: root, token: "secret-tok"}
	h := agent.handler()

	// Unauthorized health check rejected.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Authorized health check succeeds.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Mass-Guest-Token", "secret-tok")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on healthz, got %d", rec.Code)
	}

	// Execute shell command with skill mount & custom env.
	body, _ := json.Marshal(execRequest{
		WorkspaceRel: wsRel,
		Command:      "sh",
		Args:         []string{"-c", `printf '%s|' "$CUSTOM_VAR" && cat "$MASS_SKILLS_DIR/demo/SKILL.md" && printf ok > out.txt`},
		Env:          []string{"CUSTOM_VAR=hello"},
		SkillMounts:  map[string]string{"demo": skillRel},
		TimeoutMS:    5000,
	})
	rec = httptest.NewRecorder()
	execReq := httptest.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	execReq.Header.Set("X-Mass-Guest-Token", "secret-tok")
	h.ServeHTTP(rec, execReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /exec, got %d: %s", rec.Code, rec.Body.String())
	}
	var out execResponse
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Started || out.ExitCode == nil || *out.ExitCode != 0 || out.Stdout != "hello|# Guest Skill\n" {
		t.Fatalf("unexpected exec response: %+v", out)
	}
	gotFile, err := os.ReadFile(filepath.Join(wsDir, "out.txt"))
	if err != nil || string(gotFile) != "ok" {
		t.Fatalf("expected workspace file out.txt='ok', got %q (%v)", string(gotFile), err)
	}

	// Timeout returns timed_out=true.
	body, _ = json.Marshal(execRequest{
		WorkspaceRel: wsRel,
		Command:      "sh",
		Args:         []string{"-c", "sleep 30"},
		TimeoutMS:    200,
	})
	rec = httptest.NewRecorder()
	execReq = httptest.NewRequest(http.MethodPost, "/exec", bytes.NewReader(body))
	execReq.Header.Set("X-Mass-Guest-Token", "secret-tok")
	h.ServeHTTP(rec, execReq)
	var out2 execResponse
	if err := json.NewDecoder(rec.Body).Decode(&out2); err != nil {
		t.Fatal(err)
	}
	if !out2.TimedOut {
		t.Fatalf("expected timed_out=true, got %+v", out2)
	}

	// Path traversal rejected.
	out3 := agent.execute(t.Context(), execRequest{WorkspaceRel: "../escape", Command: "sh", Args: []string{"-c", "pwd"}})
	if out3.Started || !strings.Contains(out3.Error, "escapes root") {
		t.Fatalf("expected path escape error, got %+v", out3)
	}
}
