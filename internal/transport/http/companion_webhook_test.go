package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type webhookRuntimeRepo struct {
	stubRuntimeRepo
	webhooks map[string]struct {
		space, actor string
		enabled      bool
	}
	enqueued int
}

func (w *webhookRuntimeRepo) ListCompanionWatchersSnapshot(_ context.Context, _, _, _, _ string) (run.CompanionWatchersSnapshot, error) {
	return run.CompanionWatchersSnapshot{Watchers: []run.CompanionWatcher{}, Webhooks: []run.CompanionWebhook{}}, nil
}
func (w *webhookRuntimeRepo) ListCompanionWatchers(_ context.Context, _, _, _ string) ([]run.CompanionWatcher, error) {
	return []run.CompanionWatcher{}, nil
}
func (w *webhookRuntimeRepo) GetCompanionWatcherRawTarget(_ context.Context, _, _, _, _ string) (string, map[string]string, error) {
	return "", nil, nil
}
func (w *webhookRuntimeRepo) UpsertCompanionWatcher(_ context.Context, _, _, _ string, _ run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error) {
	return run.CompanionWatcher{}, nil
}
func (w *webhookRuntimeRepo) DeleteCompanionWatcher(_ context.Context, _, _, _, _ string) error {
	return nil
}
func (w *webhookRuntimeRepo) ListCompanionWebhooks(_ context.Context, _, _, _, _ string) ([]run.CompanionWebhook, error) {
	return []run.CompanionWebhook{}, nil
}
func (w *webhookRuntimeRepo) CreateCompanionWebhook(_ context.Context, _, _, _, _ string, _ run.CompanionWebhookCreateInput) (run.CompanionWebhook, error) {
	return run.CompanionWebhook{}, nil
}
func (w *webhookRuntimeRepo) DeleteCompanionWebhook(_ context.Context, _, _, _, _ string) error {
	return nil
}
func (w *webhookRuntimeRepo) EnqueueCompanionWebhookEvent(_ context.Context, space, actor, webhookID string, rawPayload []byte, _ time.Time) (bool, int, error) {
	var doc any
	if err := json.Unmarshal(rawPayload, &doc); err != nil {
		return false, 0, identity.ErrInvalid
	}
	meta, ok := w.webhooks[webhookID]
	if !ok || meta.space != space || meta.actor != actor {
		return false, 0, identity.ErrNotFound
	}
	if !meta.enabled {
		return false, 0, identity.ErrConflict
	}
	w.enqueued++
	return true, w.enqueued, nil
}

type stubWebhookCipher struct{}

func (stubWebhookCipher) Seal(_, _ string, plaintext []byte) (string, []byte, error) {
	return "k1", append([]byte(nil), plaintext...), nil
}
func (stubWebhookCipher) Open(_, _, _ string, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

func TestOpenAPIPermissionsAndCompanionWebhookURL(t *testing.T) {
	repo := newOpenAPITestRepo()
	owner := identity.User{ID: "u-owner", Username: "owner"}
	spaceA := storage.NewShortID()
	repo.users[owner.ID] = owner
	repo.owners[spaceA] = map[string]bool{owner.ID: true}
	repo.members[spaceA] = map[string]bool{owner.ID: true}

	svc := &identity.Service{Repo: repo, Cipher: stubWebhookCipher{}}
	webhookID := storage.NewShortID()
	rtRepo := &webhookRuntimeRepo{
		webhooks: map[string]struct {
			space, actor string
			enabled      bool
		}{
			webhookID: {space: spaceA, actor: owner.ID, enabled: true},
		},
	}
	sessSvc := &sessionapp.Service{Repo: rtRepo, Identity: svc}

	handler := NewHandler(
		fstest.MapFS{"index.html": {Data: []byte("MASS")}},
		"test",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityOptions{
			Service: svc,
			Origin:  "http://mass.test",
			Runtime: &RuntimeOptions{Service: sessSvc, Repo: rtRepo},
		},
	)

	// Mint 3 tokens: webhook-only, catalog-only, and wildcard (*).
	whOnly, err := svc.CreateOpenAPIToken(context.Background(), owner.ID, spaceA, "wh-only", nil, identity.OpenAPIPermissionCompanionWebhooks)
	if err != nil {
		t.Fatalf("CreateOpenAPIToken(wh-only): %v", err)
	}
	catOnly, err := svc.CreateOpenAPIToken(context.Background(), owner.ID, spaceA, "cat-only", nil, identity.OpenAPIPermissionCatalog)
	if err != nil {
		t.Fatalf("CreateOpenAPIToken(cat-only): %v", err)
	}
	wildTok, err := svc.CreateOpenAPIToken(context.Background(), owner.ID, spaceA, "wild", nil)
	if err != nil {
		t.Fatalf("CreateOpenAPIToken(wild): %v", err)
	}

	doReq := func(method, target, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://mass.test"+target, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// 1. Webhook-only token succeeds via pure URL ?token= on companion webhook endpoint (202 Accepted).
	w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID+"?token="+whOnly.Token, "", `{"symbol":"BTCUSDT","price":79800}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for webhook-only token via ?token=, got %d body=%s", w.Code, w.Body.String())
	}

	// 2. Webhook-only token is FORBIDDEN (403) on regular session & catalog OpenAPI routes!
	if w := doReq("GET", "/api/v1/spaces/"+spaceA+"/sessions/"+storage.NewShortID(), whOnly.Token, ""); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for webhook-only token on sessions route, got %d", w.Code)
	}
	if w := doReq("GET", "/api/v1/spaces/"+spaceA+"/tools", whOnly.Token, ""); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for webhook-only token on tools route, got %d", w.Code)
	}

	// 3. Catalog-only token is FORBIDDEN (403) on webhook endpoint!
	if w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID+"?token="+catOnly.Token, "", `{"ok":true}`); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for catalog-only token on webhook route, got %d", w.Code)
	}

	// 4. Wildcard token works on webhook endpoint (backward compatibility).
	if w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID+"?token="+wildTok.Token, "", `{"ok":true}`); w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for wildcard token on webhook route, got %d", w.Code)
	}

	// 5. Missing token -> 401; unknown webhook_id -> 404 (anti-enumeration); invalid JSON -> 400; oversized >128KiB -> 413.
	if w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID, "", `{"ok":true}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", w.Code)
	}
	if w := doReq("POST", "/api/v1/webhooks/companion/"+storage.NewShortID()+"?token="+whOnly.Token, "", `{"ok":true}`); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown webhook_id, got %d", w.Code)
	}
	if w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID+"?token="+whOnly.Token, "", `{not-json`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", w.Code)
	}
	oversized := `{"pad":"` + string(bytes.Repeat([]byte("a"), run.MaxWebhookPayloadBytes+100)) + `"}`
	if w := doReq("POST", "/api/v1/webhooks/companion/"+webhookID+"?token="+whOnly.Token, "", oversized); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized webhook payload, got %d", w.Code)
	}
}
