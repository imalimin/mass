package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	httptransport "github.com/imalimin/mass/internal/transport/http"
	"github.com/imalimin/mass/internal/transport/http/ui"
)

func TestServerManagerUIOnlyLifecycle(t *testing.T) {
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	mgr := newServerManager(nil)
	tmp := t.TempDir()
	req, err := json.Marshal(startRequest{
		Mode:              modeUIOnly,
		Listen:            "127.0.0.1:0",
		WorkspaceTempRoot: filepath.Join(tmp, "workspaces"),
		TmpDir:            filepath.Join(tmp, "tmp"),
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := mgr.Start(string(req))
	var resp statusResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK {
		t.Fatalf("expected OK start, got error: %s", resp.Error)
	}
	defer mgr.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := json.Unmarshal([]byte(mgr.Status()), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.State == stateRunning && resp.URL != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if resp.State != stateRunning {
		t.Fatalf("expected running state, got %+v", resp)
	}

	handler := httptransport.NewHandler(ui.Assets(), version, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	liveRec := httptest.NewRecorder()
	handler.ServeHTTP(liveRec, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	if liveRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /health/live, got %d", liveRec.Code)
	}

	rootRec := httptest.NewRecorder()
	handler.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rootRec.Code != http.StatusOK || !strings.Contains(rootRec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("expected 200 HTML on /, got status=%d content-type=%q", rootRec.Code, rootRec.Header().Get("Content-Type"))
	}

	stopRaw := mgr.Stop()
	if err := json.Unmarshal([]byte(stopRaw), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.State != stateStopped {
		t.Fatalf("expected stopped state after Stop, got %+v", resp)
	}
}

func TestServerManagerFullModeValidation(t *testing.T) {
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	t.Setenv("MASS_MARIADB_DSN", "")
	mgr := newServerManager(nil)
	tmp := t.TempDir()
	req, err := json.Marshal(startRequest{
		Mode:              modeFull,
		Listen:            "127.0.0.1:0",
		WorkspaceTempRoot: filepath.Join(tmp, "workspaces"),
		TmpDir:            filepath.Join(tmp, "tmp"),
		Env: map[string]string{
			"MASS_MARIADB_DSN": "",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := mgr.Start(string(req))
	var resp statusResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.OK || resp.State != stateError || !strings.Contains(resp.Error, "database.dsn") {
		t.Fatalf("expected validation error for missing DSN, got %+v", resp)
	}
}

func TestServerManagerVMImageStatusAndConfigPropagation(t *testing.T) {
	mgr := newServerManager(nil)
	vmDir := filepath.Join(t.TempDir(), "mass-vm")
	raw := mgr.VMImageStatus(vmDir)
	if !strings.Contains(raw, `"state":"not_installed"`) {
		t.Fatalf("unexpected vm status: %s", raw)
	}
	cfg, err := buildConfig(startRequest{
		Mode:              modeFull,
		Listen:            "127.0.0.1:15336",
		PublicURL:         "http://127.0.0.1:15336",
		WorkspaceTempRoot: filepath.Join(t.TempDir(), "ws"),
		NativeLibDir:      "/data/app/lib/arm64",
		VMDir:             vmDir,
		VMMemoryMB:        512,
		VMIdleTimeoutSec:  600,
		Env: map[string]string{
			"MASS_MARIADB_DSN":    "user:pass@tcp(127.0.0.1:3306)/mass",
			"MASS_TOS_ENDPOINT":   "https://tos.example.com",
			"MASS_TOS_REGION":     "cn-guangzhou",
			"MASS_TOS_BUCKET":     "mass-bucket",
			"MASS_TOS_ACCESS_KEY": "ak",
			"MASS_TOS_SECRET_KEY": "sk",
			"MASS_MASTER_KEY":     "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tools.Command.AndroidVM.NativeLibDir != "/data/app/lib/arm64" ||
		cfg.Tools.Command.AndroidVM.VMDir != vmDir ||
		cfg.Tools.Command.AndroidVM.MemoryMB != 512 ||
		cfg.Tools.Command.AndroidVM.IdleTimeout != 10*time.Minute {
		t.Fatalf("unexpected AndroidVM config: %+v", cfg.Tools.Command.AndroidVM)
	}
	if cfg.Runtime.Subagent.MaxDepth != 1 || cfg.Runtime.Subagent.MaxSummaryTokens != 4000 {
		t.Fatalf("unexpected Subagent defaults: %+v", cfg.Runtime.Subagent)
	}
	if cfg.Tools.Output.ContextExcerptBytes <= 0 || cfg.Tools.Output.InlineBytes <= 0 || cfg.Tools.Output.MaxSpillBytes <= 0 || cfg.Tools.Output.CacheTTL <= 0 {
		t.Fatalf("unexpected Tools.Output defaults: %+v", cfg.Tools.Output)
	}
	if err := cfg.ValidateService(); err != nil {
		t.Fatalf("default Android config failed ValidateService: %v", err)
	}
}

func TestBuildConfigFromMassYAMLWithAndroidSection(t *testing.T) {
	yamlText := `
http:
  listen: "127.0.0.1:8080"
  public_url: "https://mass.example.com"
  shutdown_timeout: "10s"
database:
  dsn: "user:pass@tcp(127.0.0.1:3306)/mass"
skills:
  builtin_manifest: "./nonexistent-builtin-skills.json"
tos:
  endpoint: "https://tos.example.com"
  region: "cn-guangzhou"
  bucket: "mass-bucket"
  prefix: "custom-prefix/"
  access_key: "ak"
  secret_key: "sk"
storage:
  max_object_bytes: 2097152
  max_workspace_bytes: 134217728
auth:
  session_ttl: "24h"
  cookie_secure: true
llm:
  max_attempts: 2
  timeout: "30m"
  framework: "eino"
  provider: "ark"
secrets:
  master_key: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
runtime:
  workspace_temp_root: "/tmp/mass-workspaces"
  snapshot_timeout: "60s"
tools:
  code:
    timeout: "10m"
    max_concurrent: 1
    max_source_bytes: 65536
    max_input_bytes: 2097152
    max_output_bytes: 2097152
    max_log_bytes: 65536
    max_file_operations: 100
    max_network_requests: 10
    max_network_body_bytes: 2097152
android:
  openapi_token: "tok-123"
  space_id: "4lca4gankkuxip2p"
  agent_id: "szqcoir3iaxi6ay4"
`
	wsDir := filepath.Join(t.TempDir(), "ws")
	vmDir := filepath.Join(t.TempDir(), "vm")
	cfg, err := buildConfig(startRequest{
		Mode:              modeFull,
		Listen:            "127.0.0.1:15336",
		PublicURL:         "http://127.0.0.1:15336",
		WorkspaceTempRoot: wsDir,
		NativeLibDir:      "/data/app/lib/arm64",
		VMDir:             vmDir,
		VMMemoryMB:        512,
		VMIdleTimeoutSec:  600,
		ConfigYAML:        yamlText,
	})
	if err != nil {
		t.Fatalf("buildConfig from mass.yaml failed: %v", err)
	}
	if cfg.Android.OpenAPIToken != "tok-123" || cfg.Android.SpaceID != "4lca4gankkuxip2p" || cfg.Android.AgentID != "szqcoir3iaxi6ay4" {
		t.Fatalf("unexpected android config: %+v", cfg.Android)
	}
	if cfg.TOS.Prefix != "custom-prefix/" {
		t.Fatalf("expected tos.prefix preserved from mass.yaml, got %q", cfg.TOS.Prefix)
	}
	if cfg.Skills.BuiltinManifest != "" {
		t.Fatalf("expected missing builtin_manifest cleared on Android, got %q", cfg.Skills.BuiltinManifest)
	}
	if cfg.Auth.CookieSecure {
		t.Fatal("expected cookie_secure cleared for local loopback HTTP on Android")
	}
	if err := cfg.ValidateService(); err != nil {
		t.Fatalf("mass.yaml Android config failed ValidateService: %v", err)
	}

	manifestPath := filepath.Join(t.TempDir(), "builtin-skills.json")
	if err := os.WriteFile(manifestPath, []byte(`{"schema_version":1,"skills":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgWithManifest, err := buildConfig(startRequest{
		Mode:                modeFull,
		Listen:              "127.0.0.1:15336",
		PublicURL:           "http://127.0.0.1:15336",
		WorkspaceTempRoot:   wsDir,
		NativeLibDir:        "/data/app/lib/arm64",
		VMDir:               vmDir,
		VMMemoryMB:          512,
		VMIdleTimeoutSec:    600,
		BuiltinManifestPath: manifestPath,
		ConfigYAML:          yamlText,
	})
	if err != nil {
		t.Fatalf("buildConfig with builtin_manifest_path failed: %v", err)
	}
	if cfgWithManifest.Skills.BuiltinManifest != manifestPath {
		t.Fatalf("expected builtin_manifest=%q, got %q", manifestPath, cfgWithManifest.Skills.BuiltinManifest)
	}
}
