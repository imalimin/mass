package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/tool/registry"
	"github.com/imalimin/mass/internal/schemacache"
)

type spyWeb struct {
	got resource.WebInput
}

func (s *spyWeb) Execute(_ context.Context, _ run.Snapshot, in resource.WebInput) (run.ToolResult, error) {
	s.got = in
	return run.ToolResult{
		Status:     "completed",
		SideEffect: "none",
		Complete:   true,
		SourceRefs: []storage.Ref{},
		Data:       json.RawMessage(`{"ok":true}`),
	}, nil
}

func TestWebToolRegistryAndDispatch(t *testing.T) {
	reg := &registry.Registry{}
	specs, err := reg.Describe([]run.ToolSpec{{Name: run.WebTool, Version: "1"}})
	if err != nil || len(specs) != 1 {
		t.Fatalf("expected web tool spec, got specs=%+v err=%v", specs, err)
	}
	compiled, err := schemacache.Compile(specs[0].Schema)
	if err != nil {
		t.Fatalf("compile web schema: %v", err)
	}
	var validArgs any
	_ = json.Unmarshal([]byte(`{"action":"search","query":"golang","count":5,"need_content":true}`), &validArgs)
	if err := compiled.Validate(validArgs); err != nil {
		t.Fatalf("expected valid search args, got %v", err)
	}
	var badArgs any
	_ = json.Unmarshal([]byte(`{"action":"invalid"}`), &badArgs)
	if err := compiled.Validate(badArgs); err == nil {
		t.Fatal("expected schema validation failure for invalid action")
	}

	spy := &spyWeb{}
	h := &Handler{Web: spy}
	res, err := h.Execute(context.Background(), run.Snapshot{}, run.Call{ID: "call-1", Name: run.WebTool}, validArgs.(map[string]any))
	if err != nil || res.Status != "completed" {
		t.Fatalf("dispatch web tool: res=%+v err=%v", res, err)
	}
	if spy.got.CallID != "call-1" || spy.got.Action != "search" || spy.got.Query != "golang" || spy.got.Count != 5 || !spy.got.HasCount || !spy.got.NeedContent || !spy.got.HasNeedContent {
		t.Fatalf("unexpected decoded WebInput: %+v", spy.got)
	}
}
