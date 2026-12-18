// Package fakes contains test-only adapters, never production storage fallbacks.
package fakes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"

	"github.com/imalimin/mass/internal/domain/storage"
)

type Blobs struct {
	mu   sync.Mutex
	Data map[string][]byte
	Fail bool
}

func NewBlobs() *Blobs                           { return &Blobs{Data: map[string][]byte{}} }
func (b *Blobs) URI(key string) string           { return "tos://test-bucket/" + key }
func (b *Blobs) Check(ctx context.Context) error { return ctx.Err() }
func (b *Blobs) PutNew(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return b.put(ctx, key, r, true)
}
func (b *Blobs) Overwrite(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return b.put(ctx, key, r, false)
}
func (b *Blobs) put(ctx context.Context, key string, r io.Reader, immutable bool) (storage.BlobInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail {
		return storage.BlobInfo{}, errors.New("injected TOS outage")
	}
	if _, ok := b.Data[key]; ok && immutable {
		return storage.BlobInfo{}, errors.New("overwrite forbidden")
	}
	data, err := io.ReadAll(storage.ContextReader{Context: ctx, Reader: r})
	if err != nil {
		return storage.BlobInfo{}, err
	}
	b.Data[key] = data
	return storage.BlobInfo{ETag: "opaque-not-sha256"}, nil
}
func (b *Blobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail {
		return nil, errors.New("injected TOS outage")
	}
	data, ok := b.Data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

type fakeConflictError struct{}

func (fakeConflictError) Error() string   { return "TOS append failed (HTTP 409)" }
func (fakeConflictError) HTTPStatus() int { return 409 }

func (b *Blobs) Size(_ context.Context, key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail {
		return 0, errors.New("injected TOS outage")
	}
	data, ok := b.Data[key]
	if !ok {
		return 0, storage.ErrBlobNotFound
	}
	return int64(len(data)), nil
}

func (b *Blobs) OpenRange(_ context.Context, key string, start, size int64) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail {
		return nil, errors.New("injected TOS outage")
	}
	data, ok := b.Data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	if start < 0 || size < 0 || start+size > int64(len(data)) {
		return nil, storage.ErrIntegrity
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data[start:start+size]...))), nil
}

func (b *Blobs) Append(_ context.Context, key string, offset int64, data []byte, _ string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail {
		return 0, errors.New("injected TOS outage")
	}
	existing := b.Data[key]
	if int64(len(existing)) != offset {
		return 0, fakeConflictError{}
	}
	b.Data[key] = append(existing, data...)
	return int64(len(b.Data[key])), nil
}

func (b *Blobs) SetFailure(fail bool) { b.mu.Lock(); defer b.mu.Unlock(); b.Fail = fail }
func (b *Blobs) Corrupt(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Data[key] = []byte("corrupt")
}
