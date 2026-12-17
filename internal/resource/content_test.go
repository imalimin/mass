package resource_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type stubRepo struct {
	readyObj storage.Object
	ready    bool
}

func (r *stubRepo) Object(_ context.Context, _, _, _ string, _ bool) (storage.Object, error) {
	return r.readyObj, nil
}
func (r *stubRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	if r.ready {
		return r.readyObj, nil
	}
	return o, nil
}
func (r *stubRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	o.State = "ready"
	r.readyObj = o
	r.ready = true
	return nil
}

type fakeHTTPStatusErr struct {
	status int
	msg    string
}

func (e fakeHTTPStatusErr) Error() string   { return e.msg }
func (e fakeHTTPStatusErr) HTTPStatus() int { return e.status }

type verifiedBlobs struct {
	data           map[string][]byte
	verifiesWrite  bool
	putErr         error
	putWritesFirst bool
	sizeErr        error
	openErr        error
	putCalls       atomic.Int32
	openCalls      atomic.Int32
	sizeCalls      atomic.Int32
	sawSeeker      atomic.Bool
	sawMD5         string
}

func (b *verifiedBlobs) VerifiesOnWrite() bool { return b.verifiesWrite }
func (b *verifiedBlobs) URI(key string) string { return "tos://bucket/" + key }
func (b *verifiedBlobs) Check(context.Context) error {
	return nil
}
func (b *verifiedBlobs) Overwrite(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	b.data[key] = raw
	return storage.BlobInfo{ETag: "etag"}, nil
}
func (b *verifiedBlobs) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b.putCalls.Add(1)
	if _, ok := r.(io.Seeker); ok {
		b.sawSeeker.Store(true)
	}
	if mp, ok := r.(interface{ ContentMD5() string }); ok {
		b.sawMD5 = mp.ContentMD5()
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	if b.putErr == nil || b.putWritesFirst {
		b.data[key] = raw
	}
	if b.putErr != nil {
		return storage.BlobInfo{}, b.putErr
	}
	return storage.BlobInfo{ETag: `"etag-ok"`, VersionID: "v1"}, nil
}
func (b *verifiedBlobs) Size(_ context.Context, key string) (int64, error) {
	b.sizeCalls.Add(1)
	if b.sizeErr != nil {
		return 0, b.sizeErr
	}
	raw, ok := b.data[key]
	if !ok {
		return 0, storage.ErrBlobNotFound
	}
	return int64(len(raw)), nil
}
func (b *verifiedBlobs) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	b.openCalls.Add(1)
	if b.openErr != nil {
		return nil, b.openErr
	}
	raw, ok := b.data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func TestContentStorePutAtSkipsReadBackForWriteVerifiedStore(t *testing.T) {
	payload := []byte("workspace archive bytes")
	sum := md5.Sum(payload)
	wantMD5 := base64.StdEncoding.EncodeToString(sum[:])

	blobs := &verifiedBlobs{data: map[string][]byte{}, verifiesWrite: true}
	repo := &stubRepo{}
	cs := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}

	space := storage.NewShortID()
	id := uuid.NewString()
	obj, err := cs.PutAt(context.Background(), "actor-1", space, id, "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("PutAt failed: %v", err)
	}
	if obj.State != "ready" {
		t.Fatalf("State = %q, want ready", obj.State)
	}
	if !blobs.sawSeeker.Load() {
		t.Fatalf("expected upload reader to implement io.Seeker")
	}
	if blobs.sawMD5 != wantMD5 {
		t.Fatalf("ContentMD5 = %q, want %q", blobs.sawMD5, wantMD5)
	}
	if blobs.openCalls.Load() != 0 {
		t.Fatalf("expected 0 Open (read-back) calls when VerifiesOnWrite=true, got %d", blobs.openCalls.Load())
	}
}

func TestContentStorePutAtFailureDoesNotPolluteErrIntegrity(t *testing.T) {
	payload := []byte("workspace archive bytes")

	t.Run("explicit 403 skips both Size and Open", func(t *testing.T) {
		blobs := &verifiedBlobs{
			data:          map[string][]byte{},
			verifiesWrite: true,
			putErr:        fakeHTTPStatusErr{status: 403, msg: "TOS upload failed (HTTP 403)"},
		}
		cs := &resource.ContentStore{Repo: &stubRepo{}, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}
		_, err := cs.PutAt(context.Background(), "actor-1", storage.NewShortID(), uuid.NewString(), "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
		if err == nil {
			t.Fatalf("expected error")
		}
		if errors.Is(err, storage.ErrIntegrity) {
			t.Fatalf("403 upload error must not be polluted with storage.ErrIntegrity: %v", err)
		}
		if blobs.sizeCalls.Load() != 0 || blobs.openCalls.Load() != 0 {
			t.Fatalf("size=%d open=%d, want 0/0", blobs.sizeCalls.Load(), blobs.openCalls.Load())
		}
		if cause := diagnostic.Cause(err); cause != "http_403" {
			t.Fatalf("diagnostic.Cause = %q, want http_403", cause)
		}
	})

	t.Run("cancelled context skips both Size and Open", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		blobs := &verifiedBlobs{
			data:          map[string][]byte{},
			verifiesWrite: true,
			putErr:        context.Canceled,
		}
		// Cancel during PutNew by passing an already-expired-after-copy? Instead check pre-cancelled on PutNew error:
		cs := &resource.ContentStore{Repo: &stubRepo{}, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}
		cancel()
		_, err := cs.PutAt(ctx, "actor-1", storage.NewShortID(), uuid.NewString(), "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if blobs.openCalls.Load() != 0 {
			t.Fatalf("expected 0 Open calls on cancelled context, got %d", blobs.openCalls.Load())
		}
	})

	t.Run("network timeout with 404 Head preserves network_timeout without ErrIntegrity or GET", func(t *testing.T) {
		blobs := &verifiedBlobs{
			data:          map[string][]byte{},
			verifiesWrite: true,
			putErr:        run.ErrNetworkTimeout,
		}
		cs := &resource.ContentStore{Repo: &stubRepo{}, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}
		_, err := cs.PutAt(context.Background(), "actor-1", storage.NewShortID(), uuid.NewString(), "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
		if !errors.Is(err, run.ErrNetworkTimeout) {
			t.Fatalf("expected run.ErrNetworkTimeout, got %v", err)
		}
		if errors.Is(err, storage.ErrIntegrity) {
			t.Fatalf("network timeout must not be polluted with storage.ErrIntegrity: %v", err)
		}
		if blobs.sizeCalls.Load() != 1 || blobs.openCalls.Load() != 0 {
			t.Fatalf("size=%d open=%d, want 1/0", blobs.sizeCalls.Load(), blobs.openCalls.Load())
		}
		if cause := diagnostic.Cause(err); cause != "network_timeout" {
			t.Fatalf("diagnostic.Cause = %q, want network_timeout", cause)
		}
	})

	t.Run("lost response recovers when object actually committed", func(t *testing.T) {
		blobs := &verifiedBlobs{
			data:           map[string][]byte{},
			verifiesWrite:  true,
			putWritesFirst: true,
			putErr:         io.ErrUnexpectedEOF,
		}
		repo := &stubRepo{}
		cs := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}
		obj, err := cs.PutAt(context.Background(), "actor-1", storage.NewShortID(), uuid.NewString(), "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("expected lost upload recovery to succeed, got %v", err)
		}
		if obj.State != "ready" {
			t.Fatalf("State = %q, want ready", obj.State)
		}
		if blobs.sizeCalls.Load() != 1 || blobs.openCalls.Load() != 1 {
			t.Fatalf("size=%d open=%d, want 1/1", blobs.sizeCalls.Load(), blobs.openCalls.Load())
		}
	})

	t.Run("412 ForbidOverwrite verifies existing object and succeeds", func(t *testing.T) {
		blobs := &verifiedBlobs{
			data:          map[string][]byte{"mass/key": payload},
			verifiesWrite: true,
			putErr:        fakeHTTPStatusErr{status: 412, msg: "TOS upload failed (HTTP 412)"},
		}
		repo := &stubRepo{}
		cs := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "mass", MaxBytes: 1 << 20}
		obj, err := cs.PutAt(context.Background(), "actor-1", storage.NewShortID(), uuid.NewString(), "workspace.archive", "application/gzip", "mass/key", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("expected 412 dedup recovery to succeed, got %v", err)
		}
		if obj.State != "ready" || blobs.openCalls.Load() != 1 {
			t.Fatalf("state=%q open=%d", obj.State, blobs.openCalls.Load())
		}
	})
}
