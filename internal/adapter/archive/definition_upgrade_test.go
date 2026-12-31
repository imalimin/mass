package archive

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/tests/fakes"
)

func TestDefinitionUpdatedPersistsAppendOnlyAndColdReloads(t *testing.T) {
	ctx := t.Context()
	spaceID, sessionID := storage.NewShortID(), storage.NewShortID()
	agentID := storage.NewShortID()
	run1 := storage.NewShortID()
	actorID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	ver1ID := uuid.NewString()
	ver2ID := uuid.NewString()
	skillID := storage.NewShortID()
	skillObj1 := uuid.NewString()
	skillObj2 := uuid.NewString()
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)

	def1 := run.Definition{
		AgentID:         agentID,
		VersionID:       ver1ID,
		Model:           run.ModelConfig{ID: "model-1"},
		Instructions:    "Old instructions v1",
		Platform:        "platform",
		PlatformVersion: run.PlatformVersion,
		Tools:           []run.ToolSpec{{Name: "read_file", Version: "1"}},
		Skills: []run.Skill{{
			ID:        skillID,
			Name:      "quant-mandate-guard",
			ObjectID:  skillObj1,
			VersionID: uuid.NewString(),
			Version:   "v1",
			SHA256:    sha1,
		}},
		MaxSteps:       10,
		TimeoutSeconds: 60,
		Compression:    "off",
		MaxInputTokens: 64000,
		OutputTokens:   4096,
	}
	def2 := def1
	def2.VersionID = ver2ID
	def2.Instructions = "New instructions v2"
	def2.EpisodeModel = &run.ModelConfig{ID: "model-fast"}
	def2.Skills = []run.Skill{{
		ID:        skillID,
		Name:      "quant-mandate-guard",
		ObjectID:  skillObj2,
		VersionID: uuid.NewString(),
		Version:   "v2",
		SHA256:    sha2,
	}}

	// Verify space skill upgrade detection & formatting.
	upgrades := detectSpaceSkillUpgrades(def1.Skills, def2.Skills)
	if len(upgrades) != 1 || upgrades[0].ID != skillID || upgrades[0].FromVersion != "v1" || upgrades[0].Version != "v2" {
		t.Fatalf("unexpected space skill upgrades: %+v", upgrades)
	}
	remText := formatSpaceSkillUpgradeReminder(upgrades)
	if !strings.Contains(remText, "quant-mandate-guard") || !strings.Contains(remText, "v1 to v2") || !strings.Contains(remText, "SKILL.md") {
		t.Fatalf("unexpected reminder text: %q", remText)
	}
	// Identical skills produce zero upgrades.
	if none := detectSpaceSkillUpgrades(def2.Skills, def2.Skills); len(none) != 0 {
		t.Fatalf("expected 0 upgrades for identical skills, got %+v", none)
	}

	// Persist append-only session.jsonl containing session_created -> run1 -> definition_updated -> system_reminder.
	blobs := fakes.NewBlobs()
	logStore := &sessionlog.Store{Root: t.TempDir(), Blobs: blobs}
	created := sessionlog.Created{
		Header:       sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:    sessionID,
		SpaceID:      spaceID,
		AgentID:      agentID,
		VersionID:    ver1ID,
		VersionLabel: "v1",
		Kind:         run.SessionKindCompanionPrimary,
		ActorID:      actorID,
		Title:        "个人助理",
		EventID:      uuid.NewString(),
		CreatedAt:    now,
		Definition:   sessionlog.FixedDefinition(def1),
	}
	accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: run1},
		AcceptedAt:  now,
		RequestKey:  "req-1",
		RequestDigest: strings.Repeat("c", 64),
		ActorID:     actorID,
		MessageID:   uuid.NewString(),
		UserEventID: uuid.NewString(),
		EventID:     uuid.NewString(),
		Message:     sessionlog.Message{Text: "hello", Attachments: []run.Attachment{}},
		Execution:   sessionlog.Execution{Build: "test", Model: def1.Model, Tools: def1.Tools},
	}
	step := sessionlog.Step{
		Header:    sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1},
		Step:      1,
		AttemptID: uuid.NewString(),
		Purpose:   "task",
		StartedAt: now,
		StartID:   uuid.NewString(),
		EventID:   uuid.NewString(),
		MessageID: uuid.NewString(),
		Model:     trace.Model{Status: "succeeded", FinishReason: "stop", Text: "hi"},
		Tools:     []sessionlog.Tool{},
	}
	finished := sessionlog.Finished{
		Header:        sessionlog.Header{Seq: 4, Type: sessionlog.RunFinished, Role: "system", RunID: run1},
		Status:        "succeeded",
		EventID:       uuid.NewString(),
		StartedAt:     &now,
		FinishedAt:    now.Add(time.Second),
		FinalModelSeq: ptr(int64(3)),
	}
	defUpdate := sessionlog.DefinitionUpdate{
		Header:       sessionlog.Header{Seq: 5, Type: sessionlog.DefinitionUpdated, Role: "system"},
		EventID:      uuid.NewString(),
		OccurredAt:   now.Add(2 * time.Second),
		AgentID:      agentID,
		VersionID:    ver2ID,
		VersionLabel: "v2",
		AgentName:    "quant-advisor",
		Definition:   sessionlog.FixedDefinition(def2),
	}
	reminder := sessionlog.Reminder{
		Header:     sessionlog.Header{Seq: 6, Type: sessionlog.SystemReminder, Role: "user"},
		EventID:    uuid.NewString(),
		OccurredAt: now.Add(2 * time.Second),
		Kind:       "skill_upgraded",
		Content:    remText,
		Skills:     upgrades,
	}

	if err := logStore.Save(ctx, spaceID, sessionID, nil, created, accepted, step, finished); err != nil {
		t.Fatalf("Save initial records: %v", err)
	}
	if err := logStore.UploadNew(ctx, spaceID, sessionID); err != nil {
		t.Fatalf("UploadNew: %v", err)
	}
	prevRecords, err := logStore.Read(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("Read initial: %v", err)
	}
	if err := logStore.Save(ctx, spaceID, sessionID, prevRecords, defUpdate, reminder); err != nil {
		t.Fatalf("Save definition_updated: %v", err)
	}
	if err := logStore.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatalf("Upload append: %v", err)
	}

	// Verify Diagnostic API passes definition_updated through cleanly.
	remoteReader, err := logStore.OpenRemote(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("OpenRemote: %v", err)
	}
	var diagBuf bytes.Buffer
	wrote, err := sessionlog.WriteDiagnosticJSON(ctx, &diagBuf, remoteReader, "", nil)
	remoteReader.Close()
	if err != nil || !wrote {
		t.Fatalf("WriteDiagnosticJSON: wrote=%v err=%v", wrote, err)
	}
	var diagResp struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(diagBuf.Bytes(), &diagResp); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	if len(diagResp.Items) != 6 {
		t.Fatalf("expected 6 diagnostic records, got %d", len(diagResp.Items))
	}
	var diagDef map[string]any
	if err := json.Unmarshal(diagResp.Items[4], &diagDef); err != nil || diagDef["type"] != sessionlog.DefinitionUpdated {
		t.Fatalf("unexpected diagnostic record #5: %s err=%v", string(diagResp.Items[4]), err)
	}

	// Cold reload on a fresh Runtime restores v2 definition without mutating seq=1.
	cold := &Runtime{Log: &sessionlog.Store{Root: t.TempDir(), Blobs: blobs}}
	s, err := cold.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("cold lock: %v", err)
	}
	defer s.Unlock()

	if s.session.VersionID != ver2ID || s.session.VersionLabel != "v2" || s.session.AgentName != "quant-advisor" {
		t.Fatalf("expected session upgraded to v2, got version=%s label=%s name=%s", s.session.VersionID, s.session.VersionLabel, s.session.AgentName)
	}
	if s.definition.Instructions != "New instructions v2" || s.definition.EpisodeModel == nil || s.definition.EpisodeModel.ID != "model-fast" {
		t.Fatalf("expected v2 definition restored, got %+v", s.definition)
	}
	if len(s.definition.Skills) != 1 || s.definition.Skills[0].ObjectID != skillObj2 || s.definition.Skills[0].SHA256 != sha2 {
		t.Fatalf("expected v2 space skill restored, got %+v", s.definition.Skills)
	}
	// Verify inline definition ref resolves to v2 definition.
	rawDef, err := cold.inlineBytes(spaceID, s.session.DefinitionRef.ObjectID)
	if err != nil {
		t.Fatalf("inlineBytes(DefinitionRef): %v", err)
	}
	var loadedDef run.Definition
	if err := json.Unmarshal(rawDef, &loadedDef); err != nil || loadedDef.VersionID != ver2ID || loadedDef.Instructions != "New instructions v2" {
		t.Fatalf("unexpected DefinitionRef payload: %+v err=%v", loadedDef, err)
	}
	// Seq 1 in session.jsonl remains untouched (strictly append-only).
	var firstLine sessionlog.Created
	if err := json.Unmarshal(s.records[0], &firstLine); err != nil || firstLine.VersionID != ver1ID {
		t.Fatalf("seq=1 was mutated: %+v err=%v", firstLine, err)
	}
}
