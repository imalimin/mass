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
					ToolResult: spec.ToolResult,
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

			var nested builtin.Subagent
			if spec.NewNested != nil {
				nested = spec.NewNested(childBudget, buildFactory(childBudget))
			}
			childDispatcher := &dispatcher.Dispatcher{
				Registry: reg,
				Handler:  &builtin.Handler{Files: files, Journal: spec.Journal, Compactor: childPlanner, Subagent: nested},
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

func TestNamedSubagentExecutionAndToolIntersection(t *testing.T) {
	parent := baseParentSnapshot(4, []string{"read_file", "grep", "write_file", run.SubagentTool})
	reviewerID := storage.NewShortID()
	reviewerVer := uuid.NewString()
	parent.Definition.Subagents = []run.SubagentDefinition{
		{
			Alias:        "reviewer",
			AgentID:      reviewerID,
			AgentName:    "code-reviewer",
			VersionID:    reviewerVer,
			Version:      "v1",
			Instructions: "You are a strict Go security reviewer.",
			Tools: []run.ToolSpec{
				{Name: "read_file", Version: "1"},
				{Name: "glob", Version: "1"}, // NOT in parent -> must be intersected out
			},
		},
		{
			Alias:        "editor",
			AgentID:      storage.NewShortID(),
			AgentName:    "code-editor",
			VersionID:    uuid.NewString(),
			Version:      "v1",
			Instructions: "You edit files carefully.",
			Tools: []run.ToolSpec{
				{Name: "read_file", Version: "1"},
				{Name: "write_file", Version: "1"},
			},
		},
	}

	budget := control.New(parent, time.Now())
	recorder := &trace.Recorder{}
	var seenSystem string
	transport := &scriptedTransport{
		handler: func(_ int, _ run.Snapshot, p run.Prepared) (run.Reply, error) {
			if len(p.Messages) > 0 {
				seenSystem = p.Messages[0].Content
			}
			return run.Reply{
				FinishReason: "stop",
				Usage:        usagePtr(300, 40),
				Message:      run.Message{Role: "assistant", Content: "Looks clean."},
			}, nil
		},
	}

	runner := newTestRunner(parent, 1, transport, &fakeFiles{}, budget, recorder, nil)

	// 1. Unknown alias fails non-fatally with unknown_subagent.
	res, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"subagent": "missing",
		"task":     "review",
	})
	if err != nil || res.Status != "failed" || res.Error != "unknown_subagent" {
		t.Fatalf("expected unknown_subagent failure, got res=%+v err=%v", res, err)
	}

	// 2. Named read-only subagent gets its own instructions, intersected tools, and defaults mode=read_only.
	res, err = runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"subagent": "reviewer",
		"task":     "Audit auth.go",
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("named subagent failed: res=%+v err=%v", res, err)
	}
	var out run.SubagentOutput
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if out.AgentAlias != "reviewer" || out.AgentID != reviewerID || out.VersionID != reviewerVer || out.Mode != "read_only" {
		t.Fatalf("unexpected named subagent output: %+v", out)
	}
	if len(transport.tools) != 1 || len(transport.tools[0]) != 2 || transport.tools[0][0] != "read_file" || transport.tools[0][1] != run.CompactContextTool {
		t.Fatalf("expected intersected read_file and automatic compact_context, got %v", transport.tools)
	}
	if seenSystem == "" || !containsSubstring(seenSystem, "strict Go security reviewer") {
		t.Fatalf("expected named subagent instructions in system prompt, got:\n%s", seenSystem)
	}

	// 3. Named subagent with write_file defaults mode=workspace when mode is omitted.
	res, err = runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"subagent": "editor",
		"task":     "Fix typo",
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("editor subagent failed: res=%+v err=%v", res, err)
	}
	var editorOut run.SubagentOutput
	_ = json.Unmarshal(res.Data, &editorOut)
	if editorOut.Mode != "workspace" {
		t.Fatalf("expected editor default mode=workspace, got %q", editorOut.Mode)
	}
}

type fakeHistoryLoader struct {
	mu       sync.Mutex
	recorder *trace.Recorder
}

func (f *fakeHistoryLoader) LoadSubagentHistory(_ context.Context, _, _, runID, subagentID string) (trace.SubagentHistory, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var h trace.SubagentHistory
	for _, rec := range f.recorder.Subagents(runID) {
		if rec.SubagentID != subagentID {
			continue
		}
		if h.SubagentID == "" {
			h.SubagentID = rec.SubagentID
			h.AgentAlias = rec.AgentAlias
			h.AgentID = rec.AgentID
			h.VersionID = rec.VersionID
			h.Role = rec.Role
			h.Mode = rec.Mode
			h.Instructions = rec.Instructions
			h.Tools = append([]string(nil), rec.Tools...)
		}
		h.Turns = append(h.Turns, trace.SubagentHistoryTurn{
			Task:  rec.Task,
			Steps: rec.Steps,
		})
	}
	return h, h.SubagentID != "", nil
}

func TestSubagentResumeReplaysHistoryAcrossTurns(t *testing.T) {
	parent := baseParentSnapshot(4, []string{"read_file", "grep", run.SubagentTool})
	budget := control.New(parent, time.Now())
	recorder := &trace.Recorder{}
	var capturedTurn2Messages []run.Message

	transport := &scriptedTransport{
		handler: func(step int, _ run.Snapshot, p run.Prepared) (run.Reply, error) {
			switch step {
			case 0:
				return run.Reply{
					FinishReason: "tool_calls",
					Usage:        usagePtr(300, 30),
					Message: run.Message{
						Role: "assistant",
						ToolCalls: []run.Call{{
							ID:        "tc-turn1-read",
							Name:      "read_file",
							Arguments: `{"path":"main.go"}`,
						}},
					},
				}, nil
			case 1:
				return run.Reply{
					FinishReason: "stop",
					Usage:        usagePtr(400, 40),
					Message:      run.Message{Role: "assistant", Content: "Turn 1 summary: main.go says hello world."},
				}, nil
			default:
				capturedTurn2Messages = append([]run.Message(nil), p.Messages...)
				return run.Reply{
					FinishReason: "stop",
					Usage:        usagePtr(600, 50),
					Message:      run.Message{Role: "assistant", Content: "Turn 2 follow-up complete."},
				}, nil
			}
		},
	}

	runner := newTestRunner(parent, 1, transport, &fakeFiles{}, budget, recorder, nil)
	runner.History = &fakeHistoryLoader{recorder: recorder}

	// Unknown resume_id fails non-fatally with subagent_not_found.
	missingRes, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
		"resume_id": "zzzzzzzzzzzzzzzz",
		"task":      "follow up",
	})
	if err != nil || missingRes.Status != "failed" || missingRes.Error != "subagent_not_found" {
		t.Fatalf("expected subagent_not_found, got res=%+v err=%v", missingRes, err)
	}

	// Turn 1
	res1, err := runner.Execute(context.Background(), parent, run.Call{ID: "call-turn-1", Name: run.SubagentTool}, map[string]any{
		"task": "Read main.go",
		"role": "Inspector",
	})
	if err != nil || res1.Status != "completed" {
		t.Fatalf("turn 1 failed: res=%+v err=%v", res1, err)
	}
	var out1 run.SubagentOutput
	_ = json.Unmarshal(res1.Data, &out1)

	// Turn 2: resume same subagent_id
	res2, err := runner.Execute(context.Background(), parent, run.Call{ID: "call-turn-2", Name: run.SubagentTool}, map[string]any{
		"resume_id": out1.SubagentID,
		"task":      "Now check error handling in that file",
	})
	if err != nil || res2.Status != "completed" {
		t.Fatalf("turn 2 failed: res=%+v err=%v", res2, err)
	}
	var out2 run.SubagentOutput
	_ = json.Unmarshal(res2.Data, &out2)

	if out2.SubagentID != out1.SubagentID || out2.ResumedFrom != out1.SubagentID || out2.Summary != "Turn 2 follow-up complete." {
		t.Fatalf("unexpected turn 2 output: %+v (turn 1 id=%s)", out2, out1.SubagentID)
	}

	// Verify Turn 2 received the full replayed history: system + turn1 user + turn1 assistant(tool_call) + turn1 tool result + turn1 assistant(stop) + turn2 user.
	if len(capturedTurn2Messages) != 6 {
		t.Fatalf("expected 6 messages in resumed turn 2 prompt, got %d: %+v", len(capturedTurn2Messages), capturedTurn2Messages)
	}
	if capturedTurn2Messages[1].Role != "user" || !containsSubstring(capturedTurn2Messages[1].Content, "Read main.go") {
		t.Fatalf("missing turn 1 user message: %+v", capturedTurn2Messages[1])
	}
	if capturedTurn2Messages[2].Role != "assistant" || len(capturedTurn2Messages[2].ToolCalls) != 1 {
		t.Fatalf("missing turn 1 tool call message: %+v", capturedTurn2Messages[2])
	}
	if capturedTurn2Messages[3].Role != "tool" || !containsSubstring(capturedTurn2Messages[3].Content, "hello world") {
		t.Fatalf("missing replayed turn 1 tool result: %+v", capturedTurn2Messages[3])
	}
	if capturedTurn2Messages[4].Role != "assistant" || capturedTurn2Messages[4].Content != "Turn 1 summary: main.go says hello world." {
		t.Fatalf("missing turn 1 assistant summary: %+v", capturedTurn2Messages[4])
	}
	if capturedTurn2Messages[5].Role != "user" || !containsSubstring(capturedTurn2Messages[5].Content, "Now check error handling") {
		t.Fatalf("missing turn 2 user message: %+v", capturedTurn2Messages[5])
	}
	// Recorder has 2 separate turn records sharing SubagentID with distinct ParentCallIDs, and Turn 2 only records its own step (no duplicated Turn 1 steps).
	subs := recorder.Subagents(parent.ID)
	if len(subs) != 2 || subs[0].ParentCallID != "call-turn-1" || subs[1].ParentCallID != "call-turn-2" || len(subs[1].Steps) != 1 {
		t.Fatalf("unexpected recorder subagents: %+v", subs)
	}
}

func containsSubstring(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestSubagentMaxSummaryTokensTruncation(t *testing.T) {
	runWithReply := func(maxTokens int, replyText string) (run.ToolResult, run.SubagentOutput) {
		t.Helper()
		parent := baseParentSnapshot(3, []string{"read_file", run.SubagentTool})
		budget := control.New(parent, time.Now())
		transport := &scriptedTransport{
			handler: func(_ int, _ run.Snapshot, _ run.Prepared) (run.Reply, error) {
				return run.Reply{
					FinishReason: "stop",
					Usage:        usagePtr(100, 50),
					Message:      run.Message{Role: "assistant", Content: replyText},
				}, nil
			},
		}
		runner := newTestRunner(parent, 1, transport, &fakeFiles{}, budget, &trace.Recorder{}, nil)
		runner.MaxSummaryTokens = maxTokens
		res, err := runner.Execute(context.Background(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, map[string]any{
			"task": "Summarize",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var out run.SubagentOutput
		if err := json.Unmarshal(res.Data, &out); err != nil {
			t.Fatal(err)
		}
		return res, out
	}

	// 10 CJK runes = 10 estimated tokens -> fits within maxTokens=10 without truncation.
	cjk10 := "一二三四五六七八九十"
	res, out := runWithReply(10, cjk10)
	if res.Truncated || !res.Complete || out.Truncated || out.Summary != cjk10 {
		t.Fatalf("expected 10 CJK chars to fit in 10 tokens: res=%+v out=%+v", res, out)
	}

	// 12 CJK runes with maxTokens=10 -> truncated cleanly at rune boundary to 10 runes.
	res, out = runWithReply(10, cjk10+"甲乙")
	if !res.Truncated || res.Complete || !out.Truncated || out.Summary != cjk10 {
		t.Fatalf("expected truncation to 10 CJK runes: res=%+v out=%+v", res, out)
	}

	// 40 ASCII bytes = 10 estimated tokens; 45 ASCII bytes truncated to 40 bytes.
	ascii40 := "0123456789012345678901234567890123456789"
	res, out = runWithReply(10, ascii40+"ABCDE")
	if !res.Truncated || !out.Truncated || out.Summary != ascii40 {
		t.Fatalf("expected truncation to 40 ASCII bytes: res=%+v out=%+v", res, out)
	}
}

func TestSubagentCompactOnceAndResume(t *testing.T) {
	parent := baseParentSnapshot(5, []string{run.SubagentTool, "read_file"})
	recorder := &trace.Recorder{}
	transport := &scriptedTransport{handler: func(step int, s run.Snapshot, p run.Prepared) (run.Reply, error) {
		if p.Spec.Purpose != "task" || !containsSubstring(p.Messages[0].Content, "Context budget: ~16000") {
			t.Fatal("missing compact guidance", p.Spec)
		}
		switch step {
		case 0:
			return run.Reply{FinishReason: "tool_calls", Message: run.Message{Role: "assistant", ToolCalls: []run.Call{{ID: "read", Name: "read_file", Arguments: `{"path":"foo"}`}}}}, nil
		case 1:
			return run.Reply{FinishReason: "tool_calls", Message: run.Message{Role: "assistant", ToolCalls: []run.Call{
				{ID: "one", Name: run.CompactContextTool, Arguments: `{"scope":"up_to_recent_steps","keep_recent_steps":1,"summary":"  saved fact  "}`},
				{ID: "two", Name: run.CompactContextTool, Arguments: `{"scope":"all_prior","summary":"wrong"}`},
			}}}, nil
		case 2, 3:
			if p.Spec.SummaryRef == nil || p.Spec.Epoch != 2 || p.Messages[1].Content != projector.SummaryMessage("saved fact").Content ||
				p.Messages[2].Role != "assistant" || p.Messages[3].Role != "tool" || !containsSubstring(p.Messages[3].Content, "hello world") ||
				!containsSubstring(p.Messages[5].Content, `"compacted":true`) || !containsSubstring(p.Messages[6].Content, "invalid_tool_input") {
				t.Fatalf("step %d failed to preserve summary and complete interactions: %+v", step, p.Messages)
			}
		default:
			t.Fatal("unexpected model request")
		}
		return run.Reply{FinishReason: "stop", Message: run.Message{Role: "assistant", Content: "done"}}, nil
	}}
	runner := newTestRunner(parent, 1, transport, &fakeFiles{}, control.New(parent, time.Now()), recorder, nil)
	args := map[string]any{"task": "inspect foo"}
	for range 2 {
		result, err := runner.Execute(t.Context(), parent, run.Call{ID: uuid.NewString(), Name: run.SubagentTool}, args)
		if err != nil || result.Status != "completed" {
			t.Fatalf("subagent failed: %+v %v", result, err)
		}
		var out run.SubagentOutput
		if err := json.Unmarshal(result.Data, &out); err != nil {
			t.Fatal(err)
		}
		args = map[string]any{"task": "continue", "resume_id": out.SubagentID}
	}
	turns := recorder.Subagents(parent.ID)
	if transport.calls != 4 || len(turns) != 2 || len(turns[0].Summaries) != 1 || len(turns[1].Summaries) != 0 {
		t.Fatal("incorrect number of calls or duplicated resumed summaries")
	}
}
