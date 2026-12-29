package archive

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/tests/fakes"
)

func TestBuiltinSkillUpgradePersistsSystemReminderOnceAndPreservesPrefixCache(t *testing.T) {
	ctx := t.Context()
	spaceID, sessionID := storage.NewShortID(), storage.NewShortID()
	run1, run2, run3, run4 := storage.NewShortID(), storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	actorID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	shaV1 := strings.Repeat("1", 64)
	shaV2 := strings.Repeat("2", 64)
	shaV3 := strings.Repeat("3", 64)

	currentBuiltin := run.Skill{
		ID:      "mass-notify",
		Name:    "mass-notify",
		Version: "1.0.0",
		SHA256:  shaV1,
		Resources: []run.SkillResource{
			{Path: "scripts/notify.sh", Size: 5594, MediaType: "application/x-sh"},
		},
	}

	blobs := fakes.NewBlobs()
	logRoot := t.TempDir()
	rt := &Runtime{
		Log:      &sessionlog.Store{Root: logRoot, Blobs: blobs},
		Recorder: &trace.Recorder{},
		LatestBuiltinSkill: func(skillID string) (run.Skill, bool) {
			if skillID != "mass-notify" {
				return run.Skill{}, false
			}
			return currentBuiltin, true
		},
	}

	// Session created with mass-notify@1.0.0 and Run 1 completed.
	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1, SpaceID: spaceID, SessionID: sessionID, ActorID: actorID,
		AgentID: storage.NewShortID(), VersionID: uuid.NewString(), Title: "builtin-upgrade-test",
		EventID: uuid.NewString(), CreatedAt: now,
		Definition: sessionlog.Definition{
			Instructions: "Be helpful.",
			Skills:       []run.Skill{currentBuiltin},
			Tools:        []string{"read_file", "run_command"},
		},
	}
	run1Accepted := sessionlog.Accepted{
		Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: run1},
		AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
		Message: sessionlog.Message{Text: "turn 1"},
	}
	run1Step := sessionlog.Step{
		Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1},
		Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
		StartID: uuid.NewString(), EventID: uuid.NewString(), MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
		Model: trace.Model{Status: "succeeded", FinishReason: "stop", Text: "answer 1"},
	}
	run1Finished := sessionlog.Finished{
		Header: sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, Role: "system", RunID: run1},
		Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now,
	}
	if err := rt.Log.Save(ctx, spaceID, sessionID, nil, created, run1Accepted, run1Step, run1Finished); err != nil {
		t.Fatal(err)
	}

	commitRun := func(runtime *Runtime, s *conversation, runID, text string, finish bool) (int, []sessionlog.Reminder) {
		upgrades := runtime.detectBuiltinSkillUpgrades(s)
		var rem *sessionlog.Reminder
		nextSeq := int64(len(s.records)) + 1
		if len(upgrades) > 0 {
			r := sessionlog.Reminder{
				Header:     sessionlog.Header{Seq: nextSeq, Type: sessionlog.SystemReminder, Role: "user", RunID: runID},
				EventID:    uuid.NewString(),
				OccurredAt: now,
				Kind:       "builtin_skill_upgraded",
				Content:    formatBuiltinSkillUpgradeReminder(upgrades),
				Skills:     upgrades,
			}
			rem = &r
			nextSeq++
		}
		acc := sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: nextSeq, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Message: sessionlog.Message{Text: text},
		}
		var err error
		if rem != nil {
			err = runtime.commit(ctx, s, runID, *rem, acc)
		} else {
			err = runtime.commit(ctx, s, runID, acc)
		}
		if err != nil {
			t.Fatalf("commit run %s: %v", runID, err)
		}
		if rem != nil {
			runtime.restoreSystemReminder(s, *rem)
		}
		runtime.restoreAccepted(s, acc)
		if finish {
			step := sessionlog.Step{
				Header: sessionlog.Header{Seq: int64(len(s.records)) + 1, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
				Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
				StartID: uuid.NewString(), EventID: uuid.NewString(), MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
				Model: trace.Model{Status: "succeeded", FinishReason: "stop", Text: "reply " + text},
			}
			fin := sessionlog.Finished{
				Header: sessionlog.Header{Seq: int64(len(s.records)) + 2, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
				Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now,
			}
			if err := runtime.commit(ctx, s, runID, step, fin); err != nil {
				t.Fatalf("finish run %s: %v", runID, err)
			}
			if err := runtime.rehydrate(s, s.records[len(s.records)-2:]); err != nil {
				t.Fatal(err)
			}
		}
		var reminders []sessionlog.Reminder
		for _, raw := range s.records {
			var h sessionlog.Header
			_ = json.Unmarshal(raw, &h)
			if h.Type == sessionlog.SystemReminder {
				var r sessionlog.Reminder
				_ = json.Unmarshal(raw, &r)
				reminders = append(reminders, r)
			}
		}
		return len(upgrades), reminders
	}

	prepareContext := func(runtime *Runtime, snap run.Snapshot, def run.Definition, runID string) harness.PreparedContext {
		j, content := runtime.RunServices(snap, &resource.ContentStore{Blobs: blobs, MaxBytes: storage.MaxContentObjectBytes})
		store := &mass.Store{Snapshot: snap, Journal: j, Content: content, ToolResultLookup: runtime.ToolResult}
		skills := make([]harness.SkillMeta, 0, len(def.Skills))
		for _, sk := range def.Skills {
			var resources []harness.SkillResourceMeta
			for _, res := range sk.Resources {
				resources = append(resources, harness.SkillResourceMeta{Path: res.Path, Size: res.Size, MediaType: res.MediaType})
			}
			skills = append(skills, harness.SkillMeta{ID: sk.ID, Name: sk.Name, Version: sk.Version, Resources: resources})
		}
		req := harness.RunRequest{
			SessionID:    sessionID,
			RunID:        runID,
			SystemPrompt: def.Instructions,
			Skills:       skills,
			Budget:       harness.BudgetConfig{MaxInputTokens: 8000},
		}
		planner := &hcontext.Planner{Store: store, Request: req}
		prepared, err := planner.Prepare(ctx)
		if err != nil {
			t.Fatalf("Prepare(%s): %v", runID, err)
		}
		return prepared
	}

	// Upgrade builtin skill 1.0.0 -> 1.0.1.
	currentBuiltin.Version = "1.0.1"
	currentBuiltin.SHA256 = shaV2
	currentBuiltin.Resources = []run.SkillResource{{Path: "scripts/notify.sh", Size: 5100, MediaType: "application/x-sh"}}

	conv, err := rt.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}

	// Run 2: detects upgrade 1.0.0 -> 1.0.1 and persists exactly one system_reminder.
	nUpgrades, reminders := commitRun(rt, conv, run2, "turn 2", true)
	if nUpgrades != 1 || len(reminders) != 1 {
		t.Fatalf("run2 upgrades=%d reminders=%d, want 1 and 1", nUpgrades, len(reminders))
	}
	if reminders[0].Role != "user" || reminders[0].Kind != "builtin_skill_upgraded" {
		t.Fatalf("unexpected reminder header/kind: %+v", reminders[0])
	}
	if !strings.Contains(reminders[0].Content, "<system-reminder>") || !strings.Contains(reminders[0].Content, "1.0.0 to 1.0.1") {
		t.Fatalf("unexpected reminder content: %s", reminders[0].Content)
	}
	if strings.Contains(reminders[0].Content, "Updated resources:") || strings.Contains(reminders[0].Content, "scripts/notify.sh") {
		t.Fatalf("upgrade reminder must not expand resource list upfront: %s", reminders[0].Content)
	}
	run2Snap := conv.runs[run2].view.Snapshot
	run2Def := conv.definition
	conv.Unlock()

	prepRun2 := prepareContext(rt, run2Snap, run2Def, run2)
	// Block 0 (system prompt) must remain frozen at 1.0.0 for prefix cache stability.
	if !strings.Contains(prepRun2.Messages[0].Content, `version="1.0.0"`) {
		t.Fatalf("system prompt mutated, breaking prefix cache: %s", prepRun2.Messages[0].Content)
	}
	if prepRun2.Messages[3].Role != "user" || !strings.Contains(prepRun2.Messages[3].Content, "<system-reminder>") {
		t.Fatalf("expected system-reminder at msg[3], got role=%q content=%q", prepRun2.Messages[3].Role, prepRun2.Messages[3].Content)
	}
	if prepRun2.Messages[4].Role != "user" || prepRun2.Messages[4].Content != "turn 2" {
		t.Fatalf("expected turn 2 at msg[4], got role=%q content=%q", prepRun2.Messages[4].Role, prepRun2.Messages[4].Content)
	}

	// Run 3 (still 1.0.1): must NOT emit another reminder, and must replay Run 2's reminder verbatim.
	conv, err = rt.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	nUpgrades, reminders = commitRun(rt, conv, run3, "turn 3", true)
	if nUpgrades != 0 || len(reminders) != 1 {
		t.Fatalf("run3 should not duplicate reminder: upgrades=%d reminders=%d", nUpgrades, len(reminders))
	}
	conv.Unlock()

	// Cold reload into a fresh Runtime (simulating restart / cross-node).
	cold := &Runtime{
		Log:      &sessionlog.Store{Root: t.TempDir(), Blobs: blobs},
		Recorder: &trace.Recorder{},
		LatestBuiltinSkill: func(skillID string) (run.Skill, bool) {
			if skillID != "mass-notify" {
				return run.Skill{}, false
			}
			return currentBuiltin, true
		},
	}
	reopened, err := cold.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}

	// After cold reload at 1.0.1, no new upgrade is detected.
	if ups := cold.detectBuiltinSkillUpgrades(reopened); len(ups) != 0 {
		t.Fatalf("expected 0 upgrades after cold reload at 1.0.1, got %+v", ups)
	}
	run3Snap := reopened.runs[run3].view.Snapshot
	run3Def := reopened.definition
	reopened.Unlock()

	// Prefix bytes of messages[0..4] in Run 3 must match Run 2 identically (100% prefix cache hit).
	prepRun3Cold := prepareContext(cold, run3Snap, run3Def, run3)
	for i := 0; i <= 4; i++ {
		if prepRun3Cold.Messages[i].Role != prepRun2.Messages[i].Role || prepRun3Cold.Messages[i].Content != prepRun2.Messages[i].Content {
			t.Fatalf("prefix mismatch at msg[%d]: cold=(%q,%q) vs run2=(%q,%q)",
				i, prepRun3Cold.Messages[i].Role, prepRun3Cold.Messages[i].Content, prepRun2.Messages[i].Role, prepRun2.Messages[i].Content)
		}
	}

	// Upgrade again 1.0.1 -> 1.0.2: Run 4 emits exactly one new reminder.
	currentBuiltin.Version = "1.0.2"
	currentBuiltin.SHA256 = shaV3
	reopened, err = cold.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Unlock()
	nUpgrades, reminders = commitRun(cold, reopened, run4, "turn 4", false)
	if nUpgrades != 1 || len(reminders) != 2 {
		t.Fatalf("run4 upgrades=%d reminders=%d, want 1 and 2", nUpgrades, len(reminders))
	}
	if !strings.Contains(reminders[1].Content, "1.0.1 to 1.0.2") {
		t.Fatalf("expected 1.0.1 to 1.0.2 reminder, got: %s", reminders[1].Content)
	}

	// Diagnostic sanitization accepts system_reminder records without error.
	if diag, err := sessionlog.Diagnostic(reopened.records, ""); err != nil || len(diag) == 0 {
		t.Fatalf("sessionlog.Diagnostic failed: len=%d err=%v", len(diag), err)
	}
}
