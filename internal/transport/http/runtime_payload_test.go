package httptransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

func TestPayloadDownloadWithSessionIDUsesDirectSessionLookup(t *testing.T) {
	idRepo := newOpenAPITestRepo()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	owner := identity.User{ID: uuid.NewString(), Username: "owner"}
	idRepo.owners[spaceID] = map[string]bool{owner.ID: true}
	idRepo.members[spaceID] = map[string]bool{owner.ID: true}
	cookie := idRepo.addCookieSession(owner)

	key := bytes.Repeat([]byte{9}, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.New(idRepo, cipher, 0, key)
	if err != nil {
		t.Fatal(err)
	}

	blobs := fakes.NewBlobs()
	body := []byte("session-scoped-image-bytes")
	sum := sha256.Sum256(body)
	objID := uuid.NewString()
	objKey := archive.Key("test", spaceID, "sessions", sessionID, "attachments", objID+".png")
	blobs.Data[objKey] = body
	expectedObj := storage.Object{
		SpaceID: spaceID, ID: objID, Kind: "attachment", MediaType: "image/png",
		Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Key: objKey, State: "ready",
	}

	var globalCalls, sessionCalls int
	objects := &archive.Objects{
		Authorize: idRepo.CheckAccess,
		Lookups: []archive.ObjectLookup{
			func(context.Context, string, string) (archive.Ref, error) {
				globalCalls++
				return archive.Ref{}, identity.ErrNotFound
			},
		},
		SessionLookup: func(_ context.Context, sp, sid, id string) (archive.Ref, error) {
			sessionCalls++
			if sp == spaceID && sid == sessionID && id == objID {
				return archive.Reference(expectedObj), nil
			}
			return archive.Ref{}, identity.ErrNotFound
		},
	}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: storage.MaxContentObjectBytes}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, "test", slog.New(slog.NewJSONHandler(io.Discard, nil)), IdentityOptions{
		Service: idSvc,
		Storage: &StorageOptions{Content: content},
	})

	doGet := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// Valid session_id hits SessionLookup directly without touching global Lookups.
	w := doGet("/api/v1/spaces/" + spaceID + "/payloads/" + objID + "?inline=1&session_id=" + sessionID)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), body) {
		t.Fatalf("expected 200 with payload bytes, got %d %q", w.Code, w.Body.String())
	}
	if sessionCalls != 1 || globalCalls != 0 {
		t.Fatalf("expected sessionCalls=1 globalCalls=0, got session=%d global=%d", sessionCalls, globalCalls)
	}

	// Invalid session_id format returns 400.
	if w := doGet("/api/v1/spaces/" + spaceID + "/payloads/" + objID + "?session_id=bad-id!"); w.Code != 400 {
		t.Fatalf("expected 400 for invalid session_id, got %d", w.Code)
	}
}
