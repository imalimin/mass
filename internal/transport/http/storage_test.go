package httptransport

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

type cancelAfterFirstWrite struct {
	buf    bytes.Buffer
	cancel func()
}

func (w *cancelAfterFirstWrite) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	return n, err
}

func TestDownloadStopsOnRevocation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	denied := errors.New("forbidden")
	output := &cancelAfterFirstWrite{cancel: func() { cancel(denied) }}
	err := copyAuthorized(ctx, output, bytes.NewReader(make([]byte, 100000)))
	if !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(ctx), denied) || output.buf.Len() != 32<<10 {
		t.Fatalf("stream continued after revocation: len=%d err=%v cause=%v", output.buf.Len(), err, context.Cause(ctx))
	}
}
func TestReadinessCache(t *testing.T) {
	checks := 0
	check := CachedReadiness(func(context.Context) error { checks++; return errors.New("unavailable") })
	for range 3 {
		if check(context.Background()) == nil {
			t.Fatal("failed dependency reported healthy")
		}
	}
	if checks != 1 {
		t.Fatal("readiness not cached")
	}
}
