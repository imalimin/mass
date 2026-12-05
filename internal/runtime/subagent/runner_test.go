package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/runtime/context/planner"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/internal/runtime/control"
	"github.com/imalimin/mass/internal/runtime/executor"
	"github.com/imalimin/mass/internal/runtime/modelgateway"
	"github.com/imalimin/mass/internal/runtime/subagent"
	"github.com/imalimin/mass/internal/runtime/tool/builtin"
	"github.com/imalimin/mass/internal/runtime/tool/dispatcher"
	"github.com/imalimin/mass/internal/runtime/tool/registry"
)

type fakeCreds struct{}

func (fakeCreds) ResolveRunSecret(context.Context, string, string, run.ModelConfig) ([]byte, string, int64, error) {
	return []byte("secret"), "https://model.local", 1, nil
}

type fakeFiles struct {
	mu      sync.Mutex
	written map[string]string
}

func (f *fakeFiles) Read(_ context.Context, _ run.Snapshot, in resource.ReadFileInput) (run.ToolResult, error) {
	raw, _ := json.Marshal(map[string]any{"path": in.Path, "content": "hello world", "complete": true})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "none", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *fakeFiles) Write(_ context.Context, _ run.Snapshot, in resource.WriteFileInput) (run.ToolResult, error) {
	f.mu.Lock()
	if f.written == nil {
		f.written = map[string]string{}
	}
	f.written[in.Path] = in.Content
	f.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{"path": in.Path, "size": len(in.Content)})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "committed", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *fakeFiles) Edit(_ context.Context, _ run.Snapshot, in resource.EditInput) (run.ToolResult, error) {
	raw, _ := json.Marshal(map[string]any{"path": in.Path})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "committed", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *fakeFiles) Glob(_ context.Context, _ run.Snapshot, _ resource.GlobInput) (run.ToolResult, error) {
	raw, _ := json.Marshal(map[string]any{"files": []string{"a.go"}})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "none", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *fakeFiles) Grep(_ context.Context, _ run.Snapshot, _ resource.GrepInput) (run.ToolResult, error) {
	raw, _ := json.Marshal(map[string]any{"matches": []any{}})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "none", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

type scriptedTransport struct {
	mu      sync.Mutex
	handler func(step int, s run.Snapshot, p run.Prepared) (run.Reply, error)
	calls   int
	tools   [][]string
}

func (t *scriptedTransport) Source() string { return "fake" }

func (t *scriptedTransport) Stream(_ context.Context, s run.Snapshot, p run.Prepared, _ string, _ func(string) error) (run.Reply, error) {
	t.mu.Lock()
	step := t.calls
	t.calls++
	names := make([]string, 0, len(p.Tools))
	for _, tool := range p.Tools {
		names = append(names, tool.Name)
	}
	t.tools = append(t.tools, names)
	t.mu.Unlock()
	return t.handler(step, s, p)
}

type obsModel struct {
	inner   executor.ModelCaller
	onModel func(string, run.Reply)
}

func (m *obsModel) Call(ctx context.Context, s run.Snapshot, p run.Prepared) (run.Reply, error) {
	reply, err := m.inner.Call(ctx, s, p)
	if err == nil && m.onModel != nil {
		m.onModel(p.Spec.Purpose, reply)
	}
	return reply, err
}

type obsTools struct {
	inner   executor.ToolDispatcher
	onStart func(string)
	onDone  func(run.Call)
}

func (t *obsTools) DispatchAndRecord(ctx context.Context, s run.Snapshot, call run.Call) error {
	if t.onStart != nil {
		t.onStart(call.Name)
	}
	err := t.inner.DispatchAndRecord(ctx, s, call)
	if t.onDone != nil {
		t.onDone(call)
	}
	return err
}

func newTestRunner(parent run.Snapshot, maxDepth int, transport modelgateway.Transport, files builtin.Files, budget *control.Control, recorder *trace.Recorder, onProgress func(run.SubagentProgress)) *subagent.Runner {
	reg := &registry.Registry{}
	var buildFactory func(*control.Control) func(subagent.ChildSpec) (subagent.ChildRunner, error)
	buildFactory = func(parentBudget *control.Control) func(subagent.ChildSpec) (subagent.ChildRunner, error) {
		return func(spec subagent.ChildSpec) (subagent.ChildRunner, error) {
			childBudget := parentBudget.SpawnChild(spec.SubagentID, spec.Snapshot.Definition.MaxSteps)
			childBudget.DiagnosticContext = spec.Context
			childPlanner := &planner.Planner{
				Journal: spec.Journal,
				Content: spec.Content,
				Projector: &projector.Projector{
					Content:    spec.Content,
					ToolResult: spec.Recorder.ToolResult,
				},
				Tools: reg,
			}
			childGateway := &modelgateway.Gateway{
				Journal:     spec.Journal,
				Content:     spec.Content,
				Transport:   transport,
				Credentials: fakeCreds{},
				Control:     childBudget,
				Trace:       spec.Recorder,
			}
			om := &obsModel{inner: childGateway, onModel: spec.OnModel}
			childPlanner.Model = om
			var nested builtin.Subagent
			if spec.NewNested != nil {
				nested = spec.NewNested(childBudget, buildFactory(childBudget))
			}
			childDispatcher := &dispatcher.Dispatcher{
				Registry: reg,
				Handler:  &builtin.Handler{Files: files, Journal: spec.Journal, Subagent: nested},
				Control:  childBudget,
				Journal:  spec.Journal,
				Trace:    spec.Recorder,
			}
			return &executor.Executor{
				Planner: childPlanner,
				Model:   om,
				Tools:   &obsTools{inner: childDispatcher, onStart: spec.OnToolStart, onDone: spec.OnToolDone},
				Control: childBudget,
			}, nil
		}
	}
	return &subagent.Runner{
		RootRunID:      parent.ID,
		Depth:          0,
		MaxDepth:       maxDepth,
		Tools:          reg,
		Budget:         budget,
		ParentRecorder: recorder,
		OnProgress:     onProgress,
		NewChild:       buildFactory(budget),
	}
}

func baseParentSnapshot(maxSteps int, tools []string) run.Snapshot {
	specs := make([]run.ToolSpec, 0, len(tools))
	for _, name := range tools {
		specs = append(specs, run.ToolSpec{Name: name, Version: "1"})
	}
	return run.Snapshot{
		ID:            storage.NewShortID(),
		SpaceID:       storage.NewShortID(),
		SessionID:     storage.NewShortID(),
		ActorID:       uuid.NewString(),
		Profile:       "mass-agui-v1",
		MapperVersion: 1,
		ParserVersion: 1,
		Definition: run.Definition{
			AgentID:        storage.NewShortID(),
			VersionID:      uuid.NewString(),
			Platform:       run.PlatformInstructions,
			Instructions:   "Parent instructions",
			Model:          run.ModelConfig{ID: uuid.NewString(), Provider: "ark", ModelID: "test-model", ContextWindow: 32000, MaxOutputTokens: 4096},
			Tools:          specs,
			Compression:    "summary",
			MaxInputTokens: 16000,
			OutputTokens:   2000,
			MaxSteps:       maxSteps,
			TimeoutSeconds: 60,
			ModelAttempts:  1,
		},
	}
}

func usagePtr(in, out int64) run.Usage {
	return run.Usage{Input: &in, Output: &out}
}

func TestSubagentReadOnlyToolFilteringAndTrace(t *testing.T) {
	parent := baseParentSnapshot(5, []string{"read_file", "write_file", "edit_file", "glob", "grep", run.CommandTool, "update_plan", run.AskUserTool, run.SubagentTool})
	budget := control.New(parent, time.Now())
	recorder := &trace.Recorder{}
	var progressEvents []run.SubagentProgress

	transport := &scriptedTransport{
		handler: func(step int, _ run.Snapshot, _ run.Prepared) (run.Reply, error) {
			if step == 0 {
				return run.Reply{
					FinishReason: "tool_calls",
					Usage:        usagePtr(500, 40),
					Message: run.Message{
						Role: "assistant",
						ToolCalls: []run.Call{{
							ID:        "tc-read-1",
							Name:      "read_file",
							Arguments: `{"path":"README.md"}`,
						}},
					},
				}, nil
			}
			return run.Reply{
				FinishReason: "stop",
				Usage:        usagePtr(700, 80),
				Message:      run.Message{Role: "assistant", Content: "Found README with hello world."},
			}, nil
		},
	}

	runner := newTestRunner(parent, 1, transport, &fakeFiles{}, budget, recorder, func(p run.SubagentProgress) {
		progressEvents = append(progressEvents, p)
	})

	call := run.Call{ID: uuid.NewString(), Name: run.SubagentTool, ResponseEventID: uuid.NewString()}
	res, err := runner.Execute(context.Background(), parent, call, map[string]any{
		"task": "Read README.md and summarize it.",
		"role": "Docs Explorer",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "completed" || res.SideEffect != "none" {
		t.Fatalf("unexpected result: status=%s sideEffect=%s", res.Status, res.SideEffect)
	}

	if len(transport.tools) == 0 {
		t.Fatal("expected model call")
	}
	gotTools := map[string]bool{}
	for _, name := range transport.tools[0] {
		gotTools[name] = true
	}
	for _, want := range []string{"read_file", "glob", "grep"} {
		if !gotTools[want] {
			t.Fatalf("missing read-only tool %s in %v", want, transport.tools[0])
		}
	}
	for _, forbidden := range []string{"write_file", "edit_file", run.CommandTool, "update_plan", run.AskUserTool, run.SubagentTool} {
		if gotTools[forbidden] {
			t.Fatalf("forbidden tool %s leaked into read_only subagent", forbidden)
		}
	}

	var out run.SubagentOutput
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != "succeeded" || out.Summary != "Found README with hello world." || out.StepsUsed != 2 || out.Role != "Docs Explorer" || out.Mode != "read_only" {
		t.Fatalf("unexpected output: %+v", out)
	}
	if out.Usage.Input == nil || *out.Usage.Input != 1200 || out.Usage.Output == nil || *out.Usage.Output != 120 {
		t.Fatalf("unexpected usage: %+v", out.Usage)
	}

	subs := recorder.Subagents(parent.ID)
	if len(subs) != 1 || subs[0].SubagentID != out.SubagentID || subs[0].ParentCallID != call.ID || len(subs[0].Steps) != 2 {
		t.Fatalf("unexpected recorded subagents: %+v", subs)
	}
	if len(progressEvents) == 0 || progressEvents[len(progressEvents)-1].Status != "succeeded" {
		t.Fatalf("unexpected progress events: %+v", progressEvents)
	}
}

func TestSubagentWorkspaceModeTracksTouchedFilesAndSideEffect(t *testing.T) {
	parent := baseParentSnapshot(4, []string{"read_file", "write_file", "edit_file", run.AskUserTool, "update_plan", run.SubagentTool})
	budget := control.New(parent, time.Now())
	recorder := &trace.Recorder{}
	files := &fakeFiles{}

	transport := &scriptedTransport{
		handler: func(step int, _ run.Snapshot, _ run.Prepared) (run.Reply, error) {
			if step == 0 {
				return run.Reply{
					FinishReason: "tool_calls",
					Usage:        usagePtr(300, 30),
					Message: run.Message{
						Role: "assistant",
						ToolCalls: []run.Call{{
							ID:        "tc-write-1",
							Name:      "write_file",
							Arguments: `{"path":"out/report.md","content":"# Report"}`,
						}},
					},
				}, nil
			}
			return run.Reply{
				FinishReason: "stop",
				Usage:        usagePtr(400, 50),
				Message:      run.Message{Role: "assistant", Content: "Wrote out/report.md"},
			}, nil
		},
	}

	runner := newTestRunner(parent, 1, transport, files, budget, recorder, nil)

	res, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"task": "Write report",
		"mode": "workspace",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.SideEffect != "committed" {
		t.Fatalf("expected side_effect=committed, got %s", res.SideEffect)
	}
	var out run.SubagentOutput
	_ = json.Unmarshal(res.Data, &out)
	if len(out.TouchedFiles) != 1 || out.TouchedFiles[0] != "out/report.md" {
		t.Fatalf("unexpected touched_files: %v", out.TouchedFiles)
	}
}

func TestSubagentChildStepLimitDoesNotAbortParent(t *testing.T) {
	parent := baseParentSnapshot(1, []string{"read_file", run.SubagentTool})
	budget := control.New(parent, time.Now())
	transport := &scriptedTransport{
		handler: func(_ int, _ run.Snapshot, _ run.Prepared) (run.Reply, error) {
			return run.Reply{
				FinishReason: "tool_calls",
				Usage:        usagePtr(100, 20),
				Message: run.Message{
					Role:      "assistant",
					ToolCalls: []run.Call{{ID: "tc-loop", Name: "read_file", Arguments: `{"path":"a.txt"}`}},
				},
			}, nil
		},
	}

	runner := newTestRunner(parent, 1, transport, &fakeFiles{}, budget, &trace.Recorder{}, nil)

	res, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"task": "Loop forever",
	})
	if err != nil {
		t.Fatalf("child step limit must not return fatal parent error, got %v", err)
	}
	if res.Status != "failed" || res.Error != "subagent_max_steps" || res.SideEffect != "none" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestSubagentNestedDepthAndParentCancel(t *testing.T) {
	t.Run("nested depth=2 allows grandchild and strips at depth=2", func(t *testing.T) {
		parent := baseParentSnapshot(4, []string{"read_file", run.SubagentTool})
		budget := control.New(parent, time.Now())
		recorder := &trace.Recorder{}

		transport := &scriptedTransport{
			handler: func(step int, _ run.Snapshot, p run.Prepared) (run.Reply, error) {
				hasSub := false
				for _, tool := range p.Tools {
					if tool.Name == run.SubagentTool {
						hasSub = true
					}
				}
				if step == 0 && hasSub {
					return run.Reply{
						FinishReason: "tool_calls",
						Usage:        usagePtr(200, 20),
						Message: run.Message{
							Role: "assistant",
							ToolCalls: []run.Call{{
								ID:        "tc-nested",
								Name:      run.SubagentTool,
								Arguments: `{"task":"grandchild task","role":"Leaf"}`,
							}},
						},
					}, nil
				}
				if step == 1 && hasSub {
					t.Error("depth 2 grandchild should not have run_subagent tool")
				}
				return run.Reply{
					FinishReason: "stop",
					Usage:        usagePtr(200, 20),
					Message:      run.Message{Role: "assistant", Content: "Done"},
				}, nil
			},
		}

		runner := newTestRunner(parent, 2, transport, &fakeFiles{}, budget, recorder, nil)

		res, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
			"task": "delegate deeper",
			"role": "Middle",
		})
		if err != nil || res.Status != "completed" {
			t.Fatalf("nested subagent failed: res=%+v err=%v", res, err)
		}
		subs := recorder.Subagents(parent.ID)
		if len(subs) != 2 {
			t.Fatalf("expected 2 recorded subagent runs (child + grandchild), got %d", len(subs))
		}
	})

	t.Run("parent cancel propagates immediately", func(t *testing.T) {
		parent := baseParentSnapshot(3, []string{"read_file", run.SubagentTool})
		budget := control.New(parent, time.Now())
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(run.ErrCancelled)

		runner := newTestRunner(parent, 1, &scriptedTransport{handler: func(int, run.Snapshot, run.Prepared) (run.Reply, error) { return run.Reply{}, nil }}, &fakeFiles{}, budget, &trace.Recorder{}, nil)
		_, err := runner.Execute(ctx, parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{"task": "cancelled"})
		if !errors.Is(err, run.ErrCancelled) {
			t.Fatalf("expected ErrCancelled, got %v", err)
		}
	})
}
