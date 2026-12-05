package modelgateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

type countingBlobs struct {
	*fakes.Blobs
	opens int
}

func (c *countingBlobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	c.opens++
	return c.Blobs.Open(ctx, key, version)
}

type memContentRepo map[string]storage.Object

func (m memContentRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	m[o.ID] = o
	return o, nil
}
func (m memContentRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	o.State = "ready"
	m[o.ID] = o
	return nil
}
func (m memContentRepo) Object(_ context.Context, _, space, id string, _ bool) (storage.Object, error) {
	o, ok := m[id]
	if !ok || o.SpaceID != space {
		return o, storage.ErrBlobNotFound
	}
	return o, nil
}

func TestGatewayLoadImageCachesWithinRunAndVerifiesDigest(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	blobs := &countingBlobs{Blobs: fakes.NewBlobs()}
	repo := memContentRepo{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "prod", MaxBytes: storage.MaxContentObjectBytes}

	raw := []byte("image-payload-bytes")
	objID := uuid.NewString()
	key := "prod/" + spaceID + "/sessions/" + sessionID + "/images/" + objID + ".png"
	obj, err := content.PutAt(ctx, actorID, spaceID, objID, "attachment", "image/png", key, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	opensAfterPut := blobs.opens

	gw := &Gateway{Content: content}
	snap := run.Snapshot{ActorID: actorID, SpaceID: spaceID, SessionID: sessionID}
	part := run.ImagePart{
		MediaType: "image/png",
		Path:      "images/" + objID + ".png",
		Ref:       storage.Ref{Role: "attachment", ObjectID: objID, SHA256: obj.SHA256},
	}

	got1, err := gw.loadImage(ctx, snap, part)
	if err != nil || !bytes.Equal(got1, raw) {
		t.Fatalf("first loadImage failed: %v", err)
	}
	if blobs.opens != opensAfterPut+1 {
		t.Fatalf("expected 1 blob open on cold load, got %d", blobs.opens-opensAfterPut)
	}

	// Second step in same Run hits memory cache with zero additional TOS reads.
	got2, err := gw.loadImage(ctx, snap, part)
	if err != nil || !bytes.Equal(got2, raw) {
		t.Fatalf("second loadImage failed: %v", err)
	}
	if blobs.opens != opensAfterPut+1 {
		t.Fatalf("expected cache hit with no extra blob opens, got %d", blobs.opens-opensAfterPut)
	}

	// Digest mismatch fails closed.
	bad := part
	bad.Ref.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := gw.loadImage(ctx, snap, bad); !errors.Is(err, storage.ErrIntegrity) {
		t.Fatalf("expected ErrIntegrity on mismatched digest, got %v", err)
	}
}
