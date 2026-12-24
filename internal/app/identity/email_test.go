package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/domain/storage"
)

func TestNormalizeEmail(t *testing.T) {
	if got, err := NormalizeEmail("   "); err != nil || got != nil {
		t.Fatalf("empty email should return (nil, nil), got (%v, %v)", got, err)
	}
	got, err := NormalizeEmail("  Alice.Test+1@Example.COM ")
	if err != nil || got == nil || *got != "alice.test+1@example.com" {
		t.Fatalf("NormalizeEmail canonical = (%v, %v)", got, err)
	}
	for _, invalid := range []string{
		"Alice <alice@example.com>",
		"a@b.com,c@d.com",
		"alice@localhost",
		"alice\r\n@example.com",
		"用户@example.com",
		"@example.com",
		"alice@",
		"alice@-example.com",
	} {
		if _, err := NormalizeEmail(invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for %q, got %v", invalid, err)
		}
	}
}

func TestAuthenticateRunTokenRejectsOpenAPIAndCarriesRunMetadata(t *testing.T) {
	ctx := context.Background()
	cipher, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repo := newOpenAPITokenMemory()
	owner := User{ID: uuid.NewString(), Username: "owner"}
	space := storage.NewShortID()
	repo.users[owner.ID] = owner
	repo.owners[space] = map[string]bool{owner.ID: true}
	repo.members[space] = map[string]bool{owner.ID: true}

	svc, err := New(repo, cipher, time.Hour, []byte("test-key"))
	if err != nil {
		t.Fatal(err)
	}

	openapiTok, err := svc.CreateOpenAPIToken(ctx, owner.ID, space, "cli", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AuthenticateRunToken(ctx, openapiTok.Token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("AuthenticateRunToken must reject persistent OpenAPI tokens, got %v", err)
	}

	runID := uuid.NewString()
	sessionID := storage.NewShortID()
	runTok, revoke, err := svc.IssueRunToken(RunTokenOptions{
		SpaceID:   space,
		ActorID:   owner.ID,
		RunID:     runID,
		SessionID: sessionID,
		Eval:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.AuthenticateRunToken(ctx, runTok)
	if err != nil {
		t.Fatalf("AuthenticateRunToken: %v", err)
	}
	if p.User.ID != owner.ID || p.SpaceID != space || p.RunID != runID || p.SessionID != sessionID || !p.Eval {
		t.Fatalf("unexpected principal: %+v", p)
	}
	revoke()
	if _, err := svc.AuthenticateRunToken(ctx, runTok); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked run token must fail, got %v", err)
	}
}
