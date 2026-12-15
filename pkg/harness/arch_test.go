package harness_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// TestHarnessArchitectureGate enforces strict unidirectional dependency rules:
//  1. No package under pkg/harness/... may depend directly or indirectly on
//     internal/*, MariaDB/SQL drivers, migration tools, TOS SDK, AG-UI, or web frameworks.
//  2. Core pkg/harness packages (everything except the optional leaf pkg/harness/provider/ark)
//     must remain free of cloud vendor SDKs (cloudwego/eino, volcengine).
func TestHarnessArchitectureGate(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}}|{{join .Deps " "}}`, "./...")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list failed: %v\nstderr: %s", err, stderr.String())
	}

	globalForbidden := []string{
		"github.com/imalimin/mass/internal/",
		"github.com/go-sql-driver/mysql",
		"github.com/pressly/goose",
		"github.com/volcengine/ve-tos-golang-sdk",
		"github.com/ag-ui-protocol/",
		"github.com/gin-gonic/",
		"github.com/labstack/echo",
		"github.com/gofiber/fiber",
	}
	cloudSDKForbidden := []string{
		"github.com/cloudwego/",
		"github.com/volcengine/",
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
		t.Fatal("go list returned no packages")
	}

	for _, line := range lines {
		pkg, depsRaw, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		deps := strings.Fields(depsRaw)
		isArkLeaf := pkg == "github.com/imalimin/mass/pkg/harness/provider/ark" ||
			strings.HasPrefix(pkg, "github.com/imalimin/mass/pkg/harness/provider/ark/")

		for _, dep := range deps {
			for _, bad := range globalForbidden {
				if strings.HasPrefix(dep, bad) || dep == strings.TrimSuffix(bad, "/") {
					t.Errorf("architecture violation: %s transitively imports forbidden dependency %s", pkg, dep)
				}
			}
			if !isArkLeaf {
				for _, bad := range cloudSDKForbidden {
					if strings.HasPrefix(dep, bad) {
						t.Errorf("architecture violation: core package %s must not import cloud SDK %s (isolate in pkg/harness/provider/ark)", pkg, dep)
					}
				}
			}
		}
	}
}
