package identity

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type sessionWatchRepo struct {
	Repository
	members     map[string]map[string]bool
	deleted     map[string]bool
	checkAccess int
}

func (r *sessionWatchRepo) CheckAccess(_ context.Context, actor, space string, _ bool) error {
	r.checkAccess++
	if !r.members[space][actor] {
		return ErrForbidden
	}
	return nil
}

func (r *sessionWatchRepo) DeleteSession(_ context.Context, hash []byte) error {
	r.deleted[hex.EncodeToString(hash)] = true
	return nil
}

func (r *sessionWatchRepo) RemoveMember(_ context.Context, _, space, user string) error {
	delete(r.members[space], user)
	return nil
}

func TestWatchSessionAccessCancelsOnLogoutAndRemoveMember(t *testing.T) {
	actor := uuid.NewString()
	space := "4lca4gankkuxip2p"
	rawToken := hex.EncodeToString(make([]byte, 32))
	repo := &sessionWatchRepo{
		members: map[string]map[string]bool{space: {actor: true}},
		deleted: map[string]bool{},
	}
	svc := &Service{Repo: repo}

	ctxLogout, releaseLogout, err := svc.WatchSessionAccess(context.Background(), rawToken, actor, space)
	if err != nil {
		t.Fatalf("WatchSessionAccess failed: %v", err)
	}
	defer releaseLogout()
	if repo.checkAccess != 1 {
		t.Fatalf("expected 1 CheckAccess call, got %d", repo.checkAccess)
	}
	if err := svc.Logout(context.Background(), rawToken); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	select {
	case <-ctxLogout.Done():
		if !errors.Is(context.Cause(ctxLogout), ErrUnauthenticated) {
			t.Fatalf("unexpected logout cancel cause: %v", context.Cause(ctxLogout))
		}
	default:
		t.Fatal("WatchSessionAccess did not cancel on Logout")
	}

	ctxRemove, releaseRemove, err := svc.WatchSessionAccess(context.Background(), rawToken, actor, space)
	if err != nil {
		t.Fatalf("WatchSessionAccess failed: %v", err)
	}
	defer releaseRemove()
	if err := svc.RemoveMember(context.Background(), actor, space, actor); err != nil {
		t.Fatalf("RemoveMember failed: %v", err)
	}
	select {
	case <-ctxRemove.Done():
		if !errors.Is(context.Cause(ctxRemove), ErrForbidden) {
			t.Fatalf("unexpected remove cancel cause: %v", context.Cause(ctxRemove))
		}
	default:
		t.Fatal("WatchSessionAccess did not cancel on RemoveMember")
	}
}
