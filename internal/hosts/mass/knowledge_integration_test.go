package mass

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
)

type simpleBlobStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *simpleBlobStore) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b, _ := io.ReadAll(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = map[string][]byte{}
	}
	s.data[key] = b
	return storage.BlobInfo{}, nil
}

func (s *simpleBlobStore) Overwrite(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	return s.PutNew(context.Background(), key, r, 0, "")
}

func (s *simpleBlobStore) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *simpleBlobStore) URI(key string) string       { return "mem://" + key }
func (s *simpleBlobStore) Check(context.Context) error { return nil }

func TestKnowledgeWritesSkipWorkspaceDirtyFlagAndGuideModel(t *testing.T) {
	ctx := context.Background()
	spaceID := "sp22222222222222"
	sessionID := "ss22222222222222"
	ks := &resource.KnowledgeStore{Blobs: &simpleBlobStore{}}
	fs := &resource.FileService{Knowledge: ks, Check: func(context.Context, run.Snapshot) error { return nil }}

	dirtyCount := 0
	env := &Env{
		Snapshot: run.Snapshot{ID: "rn22222222222222", SpaceID: spaceID, SessionID: sessionID},
		Files:    fs,
		OnWorkspaceMutate: func(context.Context) error {
			dirtyCount++
			return nil
		},
	}

	if _, err := env.WriteFile(ctx, harness.WriteFileReq{
		Path:    "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Content: "## Rules\n- max drawdown 8%\n",
	}); err != nil {
		t.Fatalf("WriteFile MEMORY.md: %v", err)
	}
	editResp, err := env.EditFile(ctx, harness.EditFileReq{
		Path:  "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Edits: []harness.EditSpec{{OldText: "8%", NewText: "6%"}},
	})
	if err != nil {
		t.Fatalf("EditFile MEMORY.md: %v", err)
	}
	if editResp.Replacements != 1 {
		t.Fatalf("expected Replacements=1, got %+v", editResp)
	}
	if dirtyCount != 0 {
		t.Fatalf("writing $MASS_KNOWLEDGE_DIR must NOT mark workspace dirty, got dirtyCount=%d", dirtyCount)
	}

	// Verify Layer 1 static guidance injected in PlatformPrompt when file tools exist.
	req := buildRunRequest(run.Snapshot{
		ID:          "rn22222222222222",
		SessionID:   sessionID,
		SessionKind: run.SessionKindStandard,
		Definition:  run.Definition{Tools: []run.ToolSpec{{Name: "read_file"}, {Name: "edit_file"}}},
	}, run.Definition{Platform: "base platform"}, RunnerConfig{Knowledge: ks})
	if !strings.Contains(req.PlatformPrompt, "$MASS_KNOWLEDGE_DIR/MEMORY.md") ||
		!strings.Contains(req.PlatformPrompt, "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md") {
		t.Fatalf("expected knowledge guidance in PlatformPrompt, got: %s", req.PlatformPrompt)
	}
	if !strings.Contains(req.PlatformPrompt, "Never record transient environment, tool, network") ||
		!strings.Contains(req.PlatformPrompt, "re-test the actual tool instead of skipping based on past errors") {
		t.Fatalf("expected memory hygiene and retry guidance in PlatformPrompt, got: %s", req.PlatformPrompt)
	}

	// Verify Layer 2 descriptions in Specs() mention $MASS_KNOWLEDGE_DIR.
	for _, sp := range Specs() {
		switch sp.Name {
		case "read_file", "write_file", "edit_file", "glob", "grep":
			if !strings.Contains(sp.Description, "$MASS_KNOWLEDGE_DIR") {
				t.Fatalf("expected $MASS_KNOWLEDGE_DIR hint in %s description: %s", sp.Name, sp.Description)
			}
		}
	}
}

func TestCoreMemorySyncPreservesPrefixCacheEpoch(t *testing.T) {
	req := harness.RunRequest{
		SessionID:      "ss22222222222222",
		RunID:          "rn22222222222223",
		PlatformPrompt: "platform" + knowledgePlatformGuidance,
		SystemPrompt:   "system",
		Model: harness.ModelConfig{
			Provider:        "openai",
			ModelID:         "test-model",
			ContextWindow:   128000,
			MaxOutputTokens: 4096,
		},
		Budget: harness.BudgetConfig{MaxInputTokens: 64000, Compression: "summary"},
	}
	proj := &hcontext.Projector{}
	baseRecords := []harness.Record{
		{Sequence: 1, EventID: uuid.NewString(), RunID: "rn22222222222222", Kind: harness.RecordUserTurn, UserTurn: &harness.UserTurnRecord{Text: "Remember my risk limit"}},
	}
	p1, err := proj.Project(context.Background(), req, baseRecords, nil)
	if err != nil {
		t.Fatalf("p1 project: %v", err)
	}
	p1Meta := p1.Meta

	syncText := formatCoreMemorySyncForModel(journal.CoreMemorySyncData{
		Mode:    "delta",
		Path:    run.KnowledgeMemoryFile,
		SHA256:  "abcdef1234567890",
		Content: "## Mandate\n- max_drawdown_pct: 8.0",
	})
	if !strings.Contains(syncText, "<core_memory_updated") || !strings.Contains(syncText, "$MASS_KNOWLEDGE_DIR/MEMORY.md") {
		t.Fatalf("unexpected sync text: %s", syncText)
	}

	nextRecords := append(baseRecords,
		harness.Record{
			Sequence: 2,
			EventID:  uuid.NewString(),
			RunID:    "rn22222222222222",
			Kind:     harness.RecordAssistantStep,
			AssistantStep: &harness.AssistantStepRecord{
				MessageID:  uuid.NewString(),
				Status:     "succeeded",
				Message:    harness.Message{Role: "assistant", Content: "Saved to MEMORY.md."},
				Projection: &p1Meta,
			},
		},
		harness.Record{
			Sequence:  3,
			EventID:   uuid.NewString(),
			RunID:     "",
			Kind:      harness.RecordSystemNotice,
			Transient: false,
			SystemNotice: &harness.SystemNoticeRecord{
				Kind: "core_memory_sync",
				Text: syncText,
			},
		},
		harness.Record{
			Sequence: 4,
			EventID:  uuid.NewString(),
			RunID:    "rn22222222222223",
			Kind:     harness.RecordUserTurn,
			UserTurn: &harness.UserTurnRecord{Text: "What is my max drawdown?"},
		},
	)
	p2, err := proj.Project(context.Background(), req, nextRecords, nil)
	if err != nil {
		t.Fatalf("p2 project: %v", err)
	}
	if p2.Meta.Epoch != p1.Meta.Epoch {
		t.Fatalf("expected Epoch unchanged (%d), got %d (reason=%s)", p1.Meta.Epoch, p2.Meta.Epoch, p2.Meta.PrefixChangeReason)
	}
	if p2.Meta.PrefixChangeReason != "append" {
		t.Fatalf("expected PrefixChangeReason=append, got %s", p2.Meta.PrefixChangeReason)
	}
	// Blocks[0] (system prompt) and user1 must stay byte-identical!
	b1, _ := json.Marshal(p1.Messages[:2])
	b2, _ := json.Marshal(p2.Messages[:2])
	if string(b1) != string(b2) {
		t.Fatalf("prefix mutated after core_memory_sync:\n  before=%s\n  after=%s", b1, b2)
	}
}
