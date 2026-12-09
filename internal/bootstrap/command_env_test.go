package bootstrap

import (
	"slices"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
)

func TestBuildCommandEnvInjectsSessionID(t *testing.T) {
	env, cleanup, err := buildCommandEnv(Config{}, nil, run.Snapshot{
		SpaceID:   "space12345678901",
		SessionID: "sess123456789012",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cleanup != nil {
		t.Fatalf("expected nil cleanup without auth service")
	}
	if want := []string{"MASS_SESSION_ID=sess123456789012"}; !slices.Equal(env, want) {
		t.Fatalf("env = %v, want %v", env, want)
	}

	emptyEnv, _, err := buildCommandEnv(Config{}, nil, run.Snapshot{})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(emptyEnv) != 0 {
		t.Fatalf("expected empty env, got %v", emptyEnv)
	}
}
