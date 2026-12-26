package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/transport/agui"
)

type inlineMapContent struct {
	data      map[string][]byte
	openCalls int
}

func (m *inlineMapContent) StoreInline(_ context.Context, obj storage.Object, raw []byte) error {
	m.data[obj.ID] = slices.Clone(raw)
	return nil
}

func (m *inlineMapContent) OpenInline(_ context.Context, _, _, id string) (storage.Object, io.ReadCloser, error) {
	m.openCalls++
	raw, ok := m.data[id]
	if !ok {
		return storage.Object{}, nil, storage.ErrBlobNotFound
	}
	return storage.Object{ID: id, Size: int64(len(raw))}, io.NopCloser(bytes.NewReader(raw)), nil
}

type turnMessagesStubRepo struct {
	stubRuntimeRepo
	messages []run.MessageView
}

func (r *turnMessagesStubRepo) RuntimeMessagesBefore(_ context.Context, _, _, _ string, before int64, limit int) ([]run.MessageView, error) {
	var out []run.MessageView
	for _, m := range r.messages {
		if before == 0 || m.Sequence < before {
			out = append(out, m)
		}
	}
	slices.Reverse(out)
	if len(out) > limit+1 {
		out = out[:limit+1]
	}
	return out, nil
}

type turnMessagesDirectStubRepo struct {
	turnMessagesStubRepo
	blobs map[string][]byte
}

func (r *turnMessagesDirectStubRepo) RuntimeMessagesBeforeTurns(_ context.Context, _, _, _ string, before int64, turnLimit int) ([]run.MessageView, bool, error) {
	items, hasMore := run.SelectTurnsBefore(r.messages, before, turnLimit)
	return items, hasMore, nil
}

func (r *turnMessagesDirectStubRepo) ReadInlineRaw(_, id string) ([]byte, bool) {
	raw, ok := r.blobs[id]
	return raw, ok
}

func TestGetMessagesTurnLimit(t *testing.T) {
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()

	buildFixture := func() ([]run.MessageView, *inlineMapContent) {
		var msgs []run.MessageView
		blobs := &inlineMapContent{data: map[string][]byte{}}
		var seq int64
		add := func(runID, role, text string) {
			seq++
			cid := fmt.Sprintf("c-%d", seq)
			if role == "assistant" {
				raw, _ := json.Marshal(run.Reply{
					MessageID: fmt.Sprintf("m-%d", seq),
					Message:   run.Message{Role: "assistant", Content: text},
				})
				blobs.data[cid] = raw
			} else {
				blobs.data[cid] = []byte(text)
			}
			msgs = append(msgs, run.MessageView{
				ID:            fmt.Sprintf("m-%d", seq),
				RunID:         runID,
				Role:          role,
				ContentID:     cid,
				SourceEventID: fmt.Sprintf("e-%d", seq),
				Sequence:      seq,
				Complete:      true,
			})
		}
		// 7 turns total: turns 1..5 have 1 user + 1 assistant, turn 6 has 1 user + 12 steps, turn 7 has 1 user + 25 steps.
		for i := 1; i <= 5; i++ {
			rid := fmt.Sprintf("run-%d", i)
			add(rid, "user", fmt.Sprintf("prompt %d", i))
			add(rid, "assistant", fmt.Sprintf("answer %d", i))
		}
		add("run-6", "user", "prompt 6")
		for step := 1; step <= 12; step++ {
			add("run-6", "assistant", fmt.Sprintf("run-6 step %d", step))
		}
		add("run-7", "user", "prompt 7")
		for step := 1; step <= 25; step++ {
			add("run-7", "assistant", fmt.Sprintf("run-7 step %d", step))
		}
		return msgs, blobs
	}

	runCase := func(t *testing.T, direct bool) {
		t.Helper()
		msgs, blobs := buildFixture()

		repo := newOpenAPITestRepo()
		owner := identity.User{ID: uuid.NewString(), Username: "owner"}
		repo.users[owner.ID] = owner
		repo.owners[spaceID] = map[string]bool{owner.ID: true}
		repo.members[spaceID] = map[string]bool{owner.ID: true}
		cipher, err := secrets.New(bytes.Repeat([]byte{4}, 32))
		if err != nil {
			t.Fatal(err)
		}
		svc, err := identity.New(repo, cipher, time.Hour, []byte("http-test-cursor"))
		if err != nil {
			t.Fatal(err)
		}
		tok, err := svc.CreateOpenAPIToken(context.Background(), owner.ID, spaceID, "cli", nil)
		if err != nil {
			t.Fatalf("CreateOpenAPIToken: %v", err)
		}

		var rtRepo RuntimeRepository
		if direct {
			rtRepo = &turnMessagesDirectStubRepo{turnMessagesStubRepo: turnMessagesStubRepo{messages: msgs}, blobs: blobs.data}
		} else {
			rtRepo = &turnMessagesStubRepo{messages: msgs}
		}

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		h := NewHandler(fstest.MapFS{"index.html": {Data: []byte("MASS")}}, "test", logger, IdentityOptions{
			Service: svc,
			Origin:  "http://mass.test",
			Runtime: &RuntimeOptions{
				Repo: rtRepo,
				Service: &sessionapp.Service{
					Repo:     rtRepo,
					Identity: svc,
					Content:  &resource.ContentStore{Inline: blobs},
				},
				UI: &agui.Projector{Repo: &stubAGUIRepo{}, Live: &agui.Live{}},
			},
		})

		get := func(query string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "http://mass.test/api/v1/spaces/"+spaceID+"/sessions/"+sessionID+"/messages"+query, nil)
			req.Header.Set("Authorization", "Bearer "+tok.Token)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			return w
		}

		type respBody struct {
			Items []struct {
				ID       string `json:"id"`
				RunID    string `json:"run_id"`
				Role     string `json:"role"`
				Sequence string `json:"sequence"`
				Content  string `json:"content"`
			} `json:"items"`
			HasMore bool `json:"has_more"`
		}

		// Page 1: latest 5 turns (run-3..run-7 => 2+2+2+13+26 = 45 messages)
		w := get("?before_sequence=0&turn_limit=5")
		if w.Code != 200 {
			t.Fatalf("page 1 status=%d body=%s", w.Code, w.Body.String())
		}
		var page1 respBody
		if err := json.Unmarshal(w.Body.Bytes(), &page1); err != nil {
			t.Fatalf("decode page 1: %v", err)
		}
		if !page1.HasMore {
			t.Fatal("page 1 expected has_more=true")
		}
		if len(page1.Items) != 45 {
			t.Fatalf("page 1 expected 45 messages across 5 turns, got %d", len(page1.Items))
		}
		if page1.Items[0].RunID != "run-3" || page1.Items[0].Role != "user" {
			t.Fatalf("page 1 should start at run-3 user, got %+v", page1.Items[0])
		}
		if page1.Items[len(page1.Items)-1].RunID != "run-7" || page1.Items[len(page1.Items)-1].Content != "run-7 step 25" {
			t.Fatalf("page 1 should end at run-7 step 25, got %+v", page1.Items[len(page1.Items)-1])
		}
		if direct && blobs.openCalls != 0 {
			t.Fatalf("expected direct inline reader to avoid per-message OpenInline calls, got %d", blobs.openCalls)
		}

		// Page 2: older turns before page1.Items[0].Sequence (run-1..run-2 => 4 messages)
		w = get("?before_sequence=" + page1.Items[0].Sequence + "&turn_limit=5&limit=100")
		if w.Code != 200 {
			t.Fatalf("page 2 status=%d body=%s", w.Code, w.Body.String())
		}
		var page2 respBody
		if err := json.Unmarshal(w.Body.Bytes(), &page2); err != nil {
			t.Fatalf("decode page 2: %v", err)
		}
		if page2.HasMore {
			t.Fatal("page 2 expected has_more=false")
		}
		if len(page2.Items) != 4 || page2.Items[0].RunID != "run-1" || page2.Items[3].RunID != "run-2" {
			t.Fatalf("page 2 expected run-1 + run-2 (4 messages), got %+v", page2.Items)
		}

		// Invalid turn_limit combinations return 400.
		for _, bad := range []string{
			"?turn_limit=5",
			"?after_sequence=0&before_sequence=0&turn_limit=5",
			"?before_sequence=0&turn_limit=0",
			"?before_sequence=0&turn_limit=51",
			"?before_sequence=0&turn_limit=abc",
		} {
			if resp := get(bad); resp.Code != 400 {
				t.Fatalf("query %q expected 400, got %d (%s)", bad, resp.Code, resp.Body.String())
			}
		}
	}

	t.Run("direct_turn_reader", func(t *testing.T) { runCase(t, true) })
	t.Run("fallback_batch_reader", func(t *testing.T) { runCase(t, false) })
}
