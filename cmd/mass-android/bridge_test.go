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
	if resp.OK || resp.State != stateError || !strings.Contains(resp.Error, "database.dsn_env") {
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
	getenv := func(key string) string {
		switch key {
		case "MASS_MARIADB_DSN":
			return "user:pass@tcp(127.0.0.1:3306)/mass"
		case "MASS_TOS_ENDPOINT":
			return "https://tos.example.com"
		case "MASS_TOS_REGION":
			return "cn-guangzhou"
		case "MASS_TOS_BUCKET":
			return "mass-bucket"
		case "MASS_TOS_ACCESS_KEY":
			return "ak"
		case "MASS_TOS_SECRET_KEY":
			return "sk"
		case "MASS_MASTER_KEY":
			return "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		default:
			return ""
		}
	}
	if err := cfg.ValidateService(getenv); err != nil {
		t.Fatalf("default Android config failed ValidateService: %v", err)
	}
}
