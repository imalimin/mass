package httptransport

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/transport/agui"
)

type remoteProgressTestRepo struct {
	RuntimeRepository
	remoteActive bool
	checkpoint   agui.Checkpoint
	cancelView   run.View
	cancelErr    error
	gotForce     []bool
}

func (r *remoteProgressTestRepo) RemoteProgressCheckpoint(context.Context, string, string, string) (agui.Checkpoint, bool, error) {
	return r.checkpoint, r.remoteActive, nil
}

func (r *remoteProgressTestRepo) IsRemoteActiveRun(context.Context, string, string, string) (bool, error) {
	return r.remoteActive, nil
}

func (r *remoteProgressTestRepo) CancelRuntimeRunWithOptions(_ context.Context, _, _, _ string, forceStale bool) (run.View, error) {
	r.gotForce = append(r.gotForce, forceStale)
	return r.cancelView, r.cancelErr
}

func TestRemoteProgressSnapshotEventsAndCancel(t *testing.T) {
	idRepo := newOpenAPITestRepo()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()
	user := identity.User{ID: uuid.NewString(), Username: "tester"}
	cookie := idRepo.addCookieSession(user)
	idRepo.owners[spaceID] = map[string]bool{user.ID: true}
	idRepo.members[spaceID] = map[string]bool{user.ID: true}

	key := make([]byte, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := identity.New(idRepo, cipher, 3600, key)
	if err != nil {
		t.Fatal(err)
	}

	streamID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("mass:remote-stream:"+runID)).String()
	rtRepo := &remoteProgressTestRepo{
		remoteActive: true,
		checkpoint: agui.Checkpoint{
			StreamID:  streamID,
			SessionID: sessionID,
			Cursor:    3,
			Profile:   agui.Profile,
			Mapper:    1,
			Parser:    1,
			Closed:    false,
			State: agui.State{
				Status:    "running",
				Messages:  []agui.MessageState{{ID: "m1", Text: "step 1 done", Closed: true}},
				Tools:     []agui.ToolState{{ID: "c1", Name: "run_command", Status: "running"}},
				Artifacts: []run.Artifact{},
			},
		},
		cancelView: run.View{
			Snapshot:        run.Snapshot{ID: runID, SpaceID: spaceID, SessionID: sessionID},
			Status:          "running",
			CancelRequested: true,
			OwnedLocally:    false,
			OwnerStale:      false,
		},
	}

	localCancelCalled := 0
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service: authSvc,
		Origin:  "http://mass.test",
		Runtime: &RuntimeOptions{
			Service: &sessionapp.Service{Repo: rtRepo, Identity: authSvc},
			Repo:    rtRepo,
			Cancel:  func(string) { localCancelCalled++ },
		},
	})

	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://mass.test"+path, nil)
		req.Header.Set("Cookie", cookie)
		if method == "POST" {
			req.Header.Set("Origin", "http://mass.test")
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// 1. GET /ui-snapshot returns step-level checkpoint from remoteProgressReader.
	w := do("GET", "/api/v1/spaces/"+spaceID+"/runs/"+runID+"/ui-snapshot")
	if w.Code != http.StatusOK {
		t.Fatalf("ui-snapshot status=%d body=%s", w.Code, w.Body.String())
	}
	var cp agui.Checkpoint
	if err := json.Unmarshal(w.Body.Bytes(), &cp); err != nil {
		t.Fatalf("decode checkpoint: %v", err)
	}
	if cp.StreamID != streamID || cp.State.Status != "running" || len(cp.State.Tools) != 1 || cp.State.Tools[0].Status != "running" {
		t.Fatalf("unexpected remote checkpoint: %+v", cp)
	}
	if _, err := uuid.Parse(cp.StreamID); err != nil {
		t.Fatalf("expected valid UUID stream_id, got %q: %v", cp.StreamID, err)
	}

	// 2. GET /events rejects remote active runs with 409 Conflict instead of hanging.
	w = do("GET", "/api/v1/spaces/"+spaceID+"/runs/"+runID+"/events")
	if w.Code != http.StatusConflict {
		t.Fatalf("remote events status=%d want 409 body=%s", w.Code, w.Body.String())
	}

	// 3. POST /cancel sends graceful remote cancel without invoking local supervisor Cancel.
	w = do("POST", "/api/v1/spaces/"+spaceID+"/runs/"+runID+"/cancel")
	if w.Code != http.StatusOK {
		t.Fatalf("remote cancel status=%d body=%s", w.Code, w.Body.String())
	}
	if localCancelCalled != 0 {
		t.Fatalf("local Cancel called %d times for remote run, want 0", localCancelCalled)
	}

	// 4. POST /cancel?force_stale=true forwards forceStale=true.
	w = do("POST", "/api/v1/spaces/"+spaceID+"/runs/"+runID+"/cancel?force_stale=true")
	if w.Code != http.StatusOK {
		t.Fatalf("force_stale cancel status=%d body=%s", w.Code, w.Body.String())
	}
	if len(rtRepo.gotForce) != 2 || rtRepo.gotForce[0] != false || rtRepo.gotForce[1] != true {
		t.Fatalf("gotForce=%v, want [false true]", rtRepo.gotForce)
	}

	// 5. Invalid force_stale value returns 400 Bad Request.
	w = do("POST", "/api/v1/spaces/"+spaceID+"/runs/"+runID+"/cancel?force_stale=notabool")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid force_stale status=%d want 400", w.Code)
	}
}
