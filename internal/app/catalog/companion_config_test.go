package catalog

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
)

func TestValidateCompanionEpisodeModelAndBackgroundTaskTool(t *testing.T) {
	mainModel := uuid.NewString()
	epModel := uuid.NewString()

	cfg, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"name":           "companion-agent",
		"model":          mainModel,
		"companion": map[string]any{
			"episode_model":            epModel,
			"max_daily_ambient_tokens": 2000000,
		},
		"skills": []any{},
		"tools":  []string{"read_file", run.BackgroundTaskTool},
		"context": map[string]any{
			"max_input_tokens": 32000,
			"max_tokens":       4096,
			"compression":      "summary",
		},
		"limits": map[string]any{
			"max_steps":       32,
			"timeout_seconds": 300,
		},
	})
	parsed, err := ValidateDocument("agent", "companion-agent", Document{
		Markdown:   "# Companion Agent",
		ConfigYAML: string(cfg),
	}, true)
	if err != nil {
		t.Fatalf("expected valid config with companion.episode_model and background_task, got %v", err)
	}
	if parsed.Companion == nil || parsed.Companion.EpisodeModel != epModel {
		t.Fatalf("expected episode_model %q, got %+v", epModel, parsed.Companion)
	}
	if parsed.Companion.MaxDailyAmbientTokens == nil || *parsed.Companion.MaxDailyAmbientTokens != 2000000 {
		t.Fatalf("expected max_daily_ambient_tokens 2000000, got %+v", parsed.Companion.MaxDailyAmbientTokens)
	}

	// Reject max_daily_ambient_tokens above 1_000_000_000.
	overQuotaCfg, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"name":           "companion-agent",
		"model":          mainModel,
		"companion": map[string]any{
			"max_daily_ambient_tokens": MaxDailyAmbientTokensLimit + 1,
		},
		"skills":  []any{},
		"tools":   []string{"read_file"},
		"context": map[string]any{"max_input_tokens": 32000, "max_tokens": 4096, "compression": "summary"},
		"limits":  map[string]any{"max_steps": 32, "timeout_seconds": 300},
	})
	if _, err := ValidateDocument("agent", "companion-agent", Document{
		Markdown:   "# Companion Agent",
		ConfigYAML: string(overQuotaCfg),
	}, true); err == nil {
		t.Fatal("expected over-limit companion.max_daily_ambient_tokens to be rejected")
	}

	// Reject invalid non-UUID episode_model.
	badCfg, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"name":           "companion-agent",
		"model":          mainModel,
		"companion": map[string]any{
			"episode_model": "not-a-uuid",
		},
		"skills":  []any{},
		"tools":   []string{"read_file"},
		"context": map[string]any{"max_input_tokens": 32000, "max_tokens": 4096, "compression": "summary"},
		"limits":  map[string]any{"max_steps": 32, "timeout_seconds": 300},
	})
	if _, err := ValidateDocument("agent", "companion-agent", Document{
		Markdown:   "# Companion Agent",
		ConfigYAML: string(badCfg),
	}, true); err == nil {
		t.Fatal("expected invalid companion.episode_model to be rejected")
	}
}
