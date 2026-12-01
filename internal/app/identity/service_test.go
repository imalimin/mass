package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/storage"
)

type loginTestRepo struct {
	Repository
	users    map[string]User
	hashes   map[string][]byte
	spaces   map[string][]Space
	sessions int
}

func newLoginTestRepo() *loginTestRepo {
	return &loginTestRepo{
		users:  map[string]User{},
		hashes: map[string][]byte{},
		spaces: map[string][]Space{},
	}
}

func (r *loginTestRepo) CreateUser(_ context.Context, u User, hash []byte) error {
	r.users[u.Username] = u
	r.hashes[u.Username] = append([]byte(nil), hash...)
	return nil
}

func (r *loginTestRepo) Password(_ context.Context, name string) (User, []byte, error) {
	u, ok := r.users[name]
	if !ok {
		return User{}, nil, ErrNotFound
	}
	return u, r.hashes[name], nil
}

func (r *loginTestRepo) SaveSession(_ context.Context, _ []byte, _ string, _ time.Time) error {
	r.sessions++
	return nil
}

func (r *loginTestRepo) Spaces(_ context.Context, actor string, q Query) ([]Space, error) {
	items := r.spaces[actor]
	if q.Limit > 0 && len(items) > q.Limit {
		items = items[:q.Limit]
	}
	return append([]Space(nil), items...), nil
}

func (r *loginTestRepo) CreateSpace(_ context.Context, actor string, space Space) error {
	r.spaces[actor] = append(r.spaces[actor], space)
	return nil
}

func TestCursorScopes(t *testing.T) {
	svc, err := New(nil, nil, time.Hour, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{uuid.NewString(), storage.NewShortID()} {
		cursor := svc.Cursor("actor:space:models", id)
		q, err := svc.Query("actor:space:models", cursor, 20)
		if err != nil || q.After != id || q.Limit != 21 {
			t.Fatal(q, err)
		}
		for _, scope := range []string{"other:space:models", "actor:other:models", "actor:space:credentials"} {
			if _, err = svc.Query(scope, cursor, 20); err == nil {
				t.Fatal("cursor scope bypass")
			}
		}
		for _, c := range []string{cursor + "x", "invalid"} {
			if _, err = svc.Query("actor:space:models", c, 20); err == nil {
				t.Fatal("invalid cursor")
			}
		}
	}
}

func TestLoginAutoCreatesDefaultSpaceWhenEmpty(t *testing.T) {
	ctx := context.Background()
	repo := newLoginTestRepo()
	svc, err := New(repo, nil, time.Hour, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}

	alice, err := svc.CreateUser(ctx, "alice", "correct-password-alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.Login(ctx, "alice", "correct-password-alice"); err != nil {
		t.Fatalf("first login failed: %v", err)
	}
	spaces := repo.spaces[alice.ID]
	if len(spaces) != 1 || spaces[0].Name != "default-alice" || !spaces[0].IsOwner {
		t.Fatalf("expected default-alice space after first login, got %+v", spaces)
	}

	// Second login must not create another default space.
	if _, _, _, err := svc.Login(ctx, "alice", "correct-password-alice"); err != nil {
		t.Fatalf("second login failed: %v", err)
	}
	if len(repo.spaces[alice.ID]) != 1 {
		t.Fatalf("expected 1 space after second login, got %d", len(repo.spaces[alice.ID]))
	}

	// User who already has a workspace must not get an extra default space.
	bob, err := svc.CreateUser(ctx, "bob", "correct-password-bob")
	if err != nil {
		t.Fatal(err)
	}
	repo.spaces[bob.ID] = []Space{{ID: storage.NewShortID(), Name: "shared-team", IsOwner: false}}
	if _, _, _, err := svc.Login(ctx, "bob", "correct-password-bob"); err != nil {
		t.Fatalf("bob login failed: %v", err)
	}
	if len(repo.spaces[bob.ID]) != 1 || repo.spaces[bob.ID][0].Name != "shared-team" {
		t.Fatalf("unexpected spaces for bob: %+v", repo.spaces[bob.ID])
	}
}
