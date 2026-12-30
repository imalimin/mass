package mass

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
)

type stubScheduleService struct {
	listed         bool
	created        []run.CompanionScheduleCreateInput
	updated        []string
	updatedPatches []run.CompanionSchedulePatch
	deleted        []string
}

func (s *stubScheduleService) List(_ context.Context, _ run.Snapshot) ([]run.CompanionSchedule, error) {
	s.listed = true
	return []run.CompanionSchedule{{ID: "sc11111111111111", Name: "早间简报", Kind: run.ScheduleKindCron, Spec: "30 8 * * *", Enabled: true}}, nil
}
func (s *stubScheduleService) Create(_ context.Context, _ run.Snapshot, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error) {
	s.created = append(s.created, in)
	return run.CompanionSchedule{ID: "sc22222222222222", Name: in.Name, Kind: in.Kind, Spec: in.Spec, Enabled: true}, nil
}
func (s *stubScheduleService) Update(_ context.Context, _ run.Snapshot, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error) {
	s.updated = append(s.updated, scheduleID)
	s.updatedPatches = append(s.updatedPatches, patch)
	return run.CompanionSchedule{ID: scheduleID, Name: "Updated"}, nil
}
func (s *stubScheduleService) Delete(_ context.Context, _ run.Snapshot, scheduleID string) error {
	s.deleted = append(s.deleted, scheduleID)
	return nil
}

type stubDeliveryService struct {
	inputs []run.DeliverUpdateInput
}

func (s *stubDeliveryService) Deliver(_ context.Context, _ run.Snapshot, in run.DeliverUpdateInput) (run.DeliverUpdateResult, error) {
	s.inputs = append(s.inputs, in)
	return run.DeliverUpdateResult{Delivered: true, Level: in.Level, Disposition: run.DeliveryDispositionDelivered}, nil
}

func TestBuildRunRequestCompanionPromptAndToolIsolation(t *testing.T) {
	def := run.Definition{
		Platform:     "BASE_PLATFORM",
		Instructions: "USER_AGENTS_MD",
		Tools:        []run.ToolSpec{{Name: "read_file"}},
	}
	cfg := RunnerConfig{
		CompanionSchedules:  &stubScheduleService{},
		CompanionDeliveries: &stubDeliveryService{},
	}

	// 1. Standard session: NO companion prompt, NO schedule, NO deliver_update.
	stdSnap := run.Snapshot{SessionKind: run.SessionKindStandard, Definition: def}
	stdReq := buildRunRequest(stdSnap, def, cfg)
	if strings.Contains(stdReq.SystemPrompt, "Companion Mode Memory") {
		t.Fatal("standard session must NOT receive companion system prompt guidance")
	}
	for _, tool := range stdReq.Tools {
		if tool == run.ScheduleTool || tool == run.DeliverUpdateTool {
			t.Fatalf("standard session must not get %s", tool)
		}
	}

	// 2. Companion primary session: gets companion prompt appended after AGENTS.md + schedule tool (NOT deliver_update).
	compSnap := run.Snapshot{SessionKind: run.SessionKindCompanionPrimary, Definition: def}
	compReq := buildRunRequest(compSnap, def, cfg)
	if !strings.HasPrefix(compReq.SystemPrompt, "USER_AGENTS_MD") || !strings.Contains(compReq.SystemPrompt, "## User Profile") {
		t.Fatalf("companion primary must append static guidance after AGENTS.md, got: %q", compReq.SystemPrompt)
	}
	hasSched, hasDeliver := false, false
	for _, tool := range compReq.Tools {
		if tool == run.ScheduleTool {
			hasSched = true
		}
		if tool == run.DeliverUpdateTool {
			hasDeliver = true
		}
	}
	if !hasSched || hasDeliver {
		t.Fatalf("companion primary expected schedule=true deliver_update=false, got schedule=%v deliver=%v", hasSched, hasDeliver)
	}

	// 3. Companion background_episode: gets companion prompt + deliver_update (NOT schedule).
	epSnap := run.Snapshot{
		SessionKind:       run.SessionKindBackgroundEpisode,
		ParentSessionKind: run.SessionKindCompanionPrimary,
		Definition:        def,
	}
	epReq := buildRunRequest(epSnap, def, cfg)
	if !strings.Contains(epReq.SystemPrompt, "## Agenda") {
		t.Fatal("companion background_episode must inherit companion prompt guidance")
	}
	hasSched, hasDeliver = false, false
	for _, tool := range epReq.Tools {
		if tool == run.ScheduleTool {
			hasSched = true
		}
		if tool == run.DeliverUpdateTool {
			hasDeliver = true
		}
	}
	if hasSched || !hasDeliver {
		t.Fatalf("background_episode expected schedule=false deliver_update=true, got schedule=%v deliver=%v", hasSched, hasDeliver)
	}

	// 4. Standard background_episode: gets deliver_update, NO companion prompt, NO schedule.
	stdEpSnap := run.Snapshot{
		SessionKind:       run.SessionKindBackgroundEpisode,
		ParentSessionKind: run.SessionKindStandard,
		Definition:        def,
	}
	stdEpReq := buildRunRequest(stdEpSnap, def, cfg)
	if strings.Contains(stdEpReq.SystemPrompt, "Companion Mode Memory") {
		t.Fatal("standard background_episode must NOT receive companion system prompt guidance")
	}
}

func TestScheduleToolCRUD(t *testing.T) {
	svc := &stubScheduleService{}
	tool := &scheduleTool{service: svc, snapshot: run.Snapshot{SessionKind: run.SessionKindCompanionPrimary}}

	res, err := tool.Execute(context.Background(), harness.ToolCall{ID: "c1"}, map[string]any{"action": "list"})
	if err != nil || res.Status != "completed" || !svc.listed {
		t.Fatalf("list failed: res=%+v err=%v", res, err)
	}
	res, err = tool.Execute(context.Background(), harness.ToolCall{ID: "c2"}, map[string]any{
		"action": "create", "name": "晚报", "kind": "cron", "spec": "0 20 * * *", "task_prompt": "summarize", "consume_digest": true, "subagent": "brief-worker",
	})
	if err != nil || res.Status != "completed" || len(svc.created) != 1 || !svc.created[0].ConsumeDigest || svc.created[0].Subagent != "brief-worker" {
		t.Fatalf("create failed: res=%+v err=%v", res, err)
	}
	res, err = tool.Execute(context.Background(), harness.ToolCall{ID: "c3"}, map[string]any{
		"action": "update", "schedule_id": "sc11111111111111", "spec": "0 9 * * *", "subagent": "lite-worker",
	})
	if err != nil || res.Status != "completed" || len(svc.updated) != 1 || len(svc.updatedPatches) != 1 || svc.updatedPatches[0].Subagent == nil || *svc.updatedPatches[0].Subagent != "lite-worker" {
		t.Fatalf("update failed: res=%+v err=%v", res, err)
	}
	res, err = tool.Execute(context.Background(), harness.ToolCall{ID: "c4"}, map[string]any{
		"action": "delete", "schedule_id": "sc11111111111111",
	})
	if err != nil || res.Status != "completed" || len(svc.deleted) != 1 {
		t.Fatalf("delete failed: res=%+v err=%v", res, err)
	}
}

func TestDeliverUpdateToolCallCap(t *testing.T) {
	svc := &stubDeliveryService{}
	tool := &deliverUpdateTool{service: svc, snapshot: run.Snapshot{SessionKind: run.SessionKindBackgroundEpisode}}

	for i := 0; i < 2; i++ {
		res, err := tool.Execute(context.Background(), harness.ToolCall{ID: "d1"}, map[string]any{
			"level": "normal", "text": "hello", "topic_key": "t1", "cooldown_seconds": float64(600),
		})
		if err != nil || res.Status != "completed" {
			t.Fatalf("call %d failed: %+v %v", i+1, res, err)
		}
	}
	// 3rd call must be rejected with deliver_update_limit_exceeded.
	res, err := tool.Execute(context.Background(), harness.ToolCall{ID: "d3"}, map[string]any{
		"level": "normal", "text": "third",
	})
	if err != nil || res.Status != "failed" || res.Error != "deliver_update_limit_exceeded" {
		t.Fatalf("expected limit exceeded on 3rd call, got res=%+v err=%v", res, err)
	}
	var payload map[string]any
	_ = json.Unmarshal(res.Data, &payload)
	if payload["error_detail"] == "" {
		t.Fatal("expected error_detail on limit failure")
	}
}
