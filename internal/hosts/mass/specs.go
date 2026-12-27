// Package mass implements the MASS SaaS business host adapter on top of pkg/harness.
// Both cmd/mass and cmd/mass-android (full mode) share this host through bootstrap.Serve.
package mass

import (
	"bytes"
	"encoding/json"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/stdtools"
	"github.com/imalimin/mass/pkg/harness/subagent"
)

// Specs returns the canonical list of platform ToolSpecs exposed by MASS
// (6 stdtools + compact_context + run_subagent + 4 MASS host tools: ask_user, update_plan, web, background_task).
func Specs() []run.ToolSpec {
	var harnessSpecs []harness.ToolSpec
	for _, h := range stdtools.All(nil, nil, stdtools.Options{}) {
		harnessSpecs = append(harnessSpecs, h.Spec())
	}
	harnessSpecs = append(harnessSpecs,
		hcontext.NewCompactTool(nil).Spec(),
		(&subagent.Runner{}).Spec(),
		(&askUserTool{}).Spec(),
		(&updatePlanTool{}).Spec(),
		(&webTool{}).Spec(),
		(&backgroundTaskTool{}).Spec(),
	)
	out := make([]run.ToolSpec, 0, len(harnessSpecs))
	for _, s := range harnessSpecs {
		ver := s.Version
		if ver == "" {
			ver = "1"
		}
		desc := s.Description
		switch s.Name {
		case "read_file":
			desc += " Also reads persistent session knowledge files ($MASS_KNOWLEDGE_DIR/MEMORY.md, $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md)."
		case "write_file":
			desc += " Also creates or replaces persistent session knowledge files ($MASS_KNOWLEDGE_DIR/MEMORY.md max 8 KiB, $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md max 1 MiB; call read_file first when overwriting an existing file)."
		case "edit_file":
			desc += " Also edits persistent session knowledge files ($MASS_KNOWLEDGE_DIR/MEMORY.md, $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md) with concurrency-safe exact matching."
		case "glob":
			desc += " Also lists existing persistent session knowledge files under $MASS_KNOWLEDGE_DIR."
		case "grep":
			desc += " Also searches persistent session knowledge files ($MASS_KNOWLEDGE_DIR, $MASS_KNOWLEDGE_DIR/MEMORY.md, $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md)."
		}
		out = append(out, run.ToolSpec{
			Name:         s.Name,
			Version:      ver,
			Description:  desc,
			Schema:       s.Schema,
			ResultSchema: s.ResultSchema,
		})
	}
	return out
}

// DescribeTools validates and resolves selected ToolSpecs against the active platform catalog.
// Legacy removed tools are no longer accepted.
func DescribeTools(selected []run.ToolSpec) ([]run.ToolSpec, error) {
	specs := Specs()
	byName := make(map[string]run.ToolSpec, len(specs))
	for _, sp := range specs {
		byName[sp.Name] = sp
	}
	seen := make(map[string]bool, len(selected))
	result := make([]run.ToolSpec, 0, len(selected))
	for _, wanted := range selected {
		if seen[wanted.Name] {
			return nil, run.ErrTool
		}
		seen[wanted.Name] = true
		spec, ok := byName[wanted.Name]
		if !ok || (wanted.Version != "" && spec.Version != wanted.Version) {
			return nil, run.ErrTool
		}
		if len(wanted.Schema) > 0 && !bytes.Equal(bytes.TrimSpace(wanted.Schema), []byte("null")) {
			spec = wanted
		}
		result = append(result, spec)
	}
	return result, nil
}

func objSchema(props map[string]any, required ...string) json.RawMessage {
	if required == nil {
		required = []string{}
	}
	raw, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           props,
		"required":             required,
	})
	return raw
}
