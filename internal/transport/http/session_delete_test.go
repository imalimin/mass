package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/transport/agui"
)

type deleteSessionStubRepo struct {
	stubRuntimeRepo
	deletedIDs []string
	err        error
	calls      []string
	deadline   time.Duration
}

func (r *deleteSessionStubRepo) DeleteRuntimeSession(ctx context.Context, actor, space, sessionID string) ([]string, error) {
	r.calls = append(r.calls, actor+":"+space+":"+sessionID)
	if dl, ok := ctx.Deadline(); ok {
		r.deadline = time.Until(dl)
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.deletedIDs, nil
}

type recordingWorkspaceRemover struct {
	removed []string
}

func (w *recordingWorkspaceRemover) With(context.Context, string, string, func(resource.WorkspaceDir) error) error {
	return nil
}

func (w *recordingWorkspaceRemover) Remove(space, session string) error {
	w.removed = append(w.removed, space+":"+session)
	return nil
}

func TestDeleteSessionEndpoint(t *testing.T) {
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	episodeID := storage.NewShortID()

	repo := newOpenAPITestRepo()
	u := identity.User{ID: uuid.NewString(), Username: "alice"}
	repo.users[u.ID] = u
	repo.owners[spaceID] = map[string]bool{u.ID: true}
	repo.members[spaceID] = map[string]bool{u.ID: true}
	cipher, err := secrets.New(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := identity.New(repo, cipher, time.Hour, []byte("http-test-cursor"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := svc.CreateOpenAPIToken(context.Background(), u.ID, spaceID, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}

	rtRepo := &deleteSessionStubRepo{deletedIDs: []string{sessionID, episodeID}}
	ws := &recordingWorkspaceRemover{}
	var logBuf bytes.Buffer
	h := NewHandler(fstest.MapFS{"index.html": {Data: []byte("MASS")}}, "test", slog.New(slog.NewTextHandler(&logBuf, nil)), IdentityOptions{
		Service: svc,
		Origin:  "http://mass.test",
		Runtime: &RuntimeOptions{
			Repo: rtRepo,
			Service: &sessionapp.Service{
				Repo:       rtRepo,
				Identity:   svc,
				Workspaces: &resource.RunWorkspaces{Workspaces: ws},
			},
			UI: &agui.Projector{Repo: &stubAGUIRepo{}, Live: &agui.Live{}},
		},
	})

	doDelete := func(sid string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "http://mass.test/api/v1/spaces/"+spaceID+"/sessions/"+sid, nil)
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	t.Run("204 deletes session and removes local workspaces for target and episodes", func(t *testing.T) {
		w := doDelete(sessionID)
		if w.Code != http.StatusNoContent {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if len(rtRepo.calls) != 1 || rtRepo.calls[0] != u.ID+":"+spaceID+":"+sessionID {
			t.Fatalf("calls = %v", rtRepo.calls)
		}
		if rtRepo.deadline < 2*time.Minute {
			t.Fatalf("HTTP handler timeout too short: %v", rtRepo.deadline)
		}
		wantWS := []string{spaceID + ":" + sessionID, spaceID + ":" + episodeID}
		if !slices.Equal(ws.removed, wantWS) {
			t.Fatalf("removed workspaces = %v, want %v", ws.removed, wantWS)
		}
	})

	t.Run("409 maps ErrActive to run_active", func(t *testing.T) {
		rtRepo.err = storage.ErrActive
		w := doDelete(sessionID)
		if w.Code != http.StatusConflict {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var body ErrorBody
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		if body.Code != storage.ErrActive.Error() {
			t.Fatalf("code = %q, want %q", body.Code, storage.ErrActive.Error())
		}
	})

	t.Run("403 and 404 map cleanly", func(t *testing.T) {
		rtRepo.err = identity.ErrForbidden
		if w := doDelete(sessionID); w.Code != http.StatusForbidden {
			t.Fatalf("forbidden status=%d", w.Code)
		}
		rtRepo.err = identity.ErrNotFound
		if w := doDelete(sessionID); w.Code != http.StatusNotFound {
			t.Fatalf("not found status=%d", w.Code)
		}
	})
}
