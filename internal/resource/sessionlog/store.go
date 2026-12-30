package sessionlog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	MediaType        = "application/x-ndjson"
	appendChunkBytes = 4 << 20
)

type appendableBlobStore interface {
	Size(context.Context, string) (int64, error)
	OpenRange(context.Context, string, int64, int64) (io.ReadCloser, error)
	Append(context.Context, string, int64, []byte, string) (int64, error)
}

type Store struct {
	Root    string
	Prefix  string
	Blobs   storage.BlobStore
	offsets sync.Map // remote key -> int64 confirmed TOS byte offset
	pending sync.Map // remote key -> int64 offset prior to an uncertain Append
}

func Key(prefix, space, session string) string {
	key := space + "/sessions/" + session + "/session.jsonl"
	if prefix == "" {
		return key
	}
	return strings.TrimSuffix(prefix, "/") + "/" + key
}

// SessionPrefix returns the validated TOS object prefix covering all objects
// stored for a session: <prefix>/<space>/sessions/<session>/.
func SessionPrefix(prefix, space, session string) (string, error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return "", storage.ErrInvalid
	}
	p := space + "/sessions/" + session + "/"
	clean := strings.Trim(strings.TrimSpace(prefix), "/")
	if clean == "" {
		return p, nil
	}
	return clean + "/" + p, nil
}

// DeleteLocal removes cached append offsets and the local host session directory.
func (s *Store) DeleteLocal(space, session string) error {
	if s == nil {
		return nil
	}
	local, remote, err := s.paths(space, session)
	if err != nil {
		return err
	}
	s.offsets.Delete(remote)
	s.pending.Delete(remote)
	if s.Root == "" {
		return nil
	}
	err = os.RemoveAll(filepath.Dir(local))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) paths(space, session string) (local, remote string, err error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return "", "", storage.ErrInvalid
	}
	key := Key(s.Prefix, space, session)
	return filepath.Join(s.Root, filepath.FromSlash(key)), key, nil
}

func (s *Store) Read(ctx context.Context, space, session string) ([]json.RawMessage, error) {
	local, remote, err := s.paths(space, session)
	if err != nil {
		return nil, err
	}
	var r io.ReadCloser
	r, err = os.Open(local)
	if errors.Is(err, os.ErrNotExist) {
		r, err = s.Blobs.Open(ctx, remote, "")
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return read(ctx, r)
}

func (s *Store) OpenRemote(ctx context.Context, space, session string) (io.ReadCloser, error) {
	_, key, err := s.paths(space, session)
	if err != nil {
		return nil, err
	}
	return s.Blobs.Open(ctx, key, "")
}

func (s *Store) ReadRemote(ctx context.Context, space, session string) ([]json.RawMessage, error) {
	r, err := s.OpenRemote(ctx, space, session)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return read(ctx, r)
}

// Scan streams and validates session.jsonl records one line at a time without
// buffering the full file in memory. The slice passed to fn is reused across
// iterations and must be copied if retained.
func Scan(ctx context.Context, r io.Reader, fn func(Header, json.RawMessage) error) error {
	in := bufio.NewScanner(r)
	in.Buffer(make([]byte, 32<<10), 128<<20)
	in.Split(splitRecord)
	var seq int64
	for in.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw := in.Bytes()
		var h Header
		if json.Unmarshal(raw, &h) != nil || !h.valid() || h.Seq != seq+1 ||
			(h.Type == SessionCreated) != (h.Seq == 1) {
			return storage.ErrIntegrity
		}
		seq++
		if err := fn(h, raw); err != nil {
			return err
		}
	}
	if err := in.Err(); err != nil {
		return err
	}
	if seq == 0 {
		return storage.ErrIntegrity
	}
	return nil
}

func read(ctx context.Context, r io.Reader) ([]json.RawMessage, error) {
	var records []json.RawMessage
	err := Scan(ctx, r, func(_ Header, raw json.RawMessage) error {
		records = append(records, append(json.RawMessage(nil), raw...))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

func splitRecord(data []byte, atEOF bool) (int, []byte, error) {
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		return end + 1, data[:end], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, storage.ErrIntegrity
	}
	return 0, nil, nil
}

// Save durably appends validated entries to the local session.jsonl file.
// When the local file already matches the exact byte prefix of previous, it
// appends only the new delta bytes via O_APPEND; otherwise (fresh session,
// cold start, or multi-node takeover) it materializes the complete file
// atomically via temp+rename.
func (s *Store) Save(ctx context.Context, space, session string, previous []json.RawMessage, entries ...any) error {
	local, _, err := s.paths(space, session)
	if err != nil {
		return err
	}
	var delta bytes.Buffer
	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		var h Header
		if json.Unmarshal(raw, &h) != nil || !h.valid() || h.Seq != int64(len(previous)+i+1) ||
			(h.Type == SessionCreated) != (h.Seq == 1) {
			return fmt.Errorf("%w: session record %d", storage.ErrInvalid, len(previous)+i+1)
		}
		delta.Write(raw)
		delta.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		return err
	}
	var prevBytes int64
	for _, raw := range previous {
		prevBytes += int64(len(raw)) + 1
	}
	if len(previous) > 0 {
		if info, statErr := os.Stat(local); statErr == nil && info.Size() == prevBytes {
			if delta.Len() == 0 {
				return nil
			}
			return appendLocalDelta(local, prevBytes, delta.Bytes())
		}
	}
	return materializeLocal(ctx, local, previous, delta.Bytes())
}

func appendLocalDelta(local string, prevBytes int64, delta []byte) error {
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(delta); err != nil {
		_ = f.Close()
		_ = os.Truncate(local, prevBytes)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Truncate(local, prevBytes)
		return err
	}
	return f.Close()
}

func materializeLocal(ctx context.Context, local string, previous []json.RawMessage, delta []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(local), ".session-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	out := bufio.NewWriter(tmp)
	for _, raw := range previous {
		if err := write(ctx, out, raw); err != nil {
			return err
		}
	}
	if len(delta) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := out.Write(delta); err != nil {
			return err
		}
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), local)
}

func write(ctx context.Context, w *bufio.Writer, raw json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := io.Copy(w, bytes.NewReader(raw)); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

// Upload incrementally appends any unuploaded tail bytes of the local
// session.jsonl to TOS using AppendObjectV2, reconciling remote offset on cold
// start, takeover, or after a lost append response.
func (s *Store) Upload(ctx context.Context, space, session string) error {
	return s.upload(ctx, space, session, false)
}

// UploadNew uploads a freshly created session.jsonl directly at offset 0
// without a speculative HeadObjectV2 probe, falling back to reconcileRemote on
// HTTP 409 conflict.
func (s *Store) UploadNew(ctx context.Context, space, session string) error {
	return s.upload(ctx, space, session, true)
}

func (s *Store) upload(ctx context.Context, space, session string, expectNew bool) error {
	local, remote, err := s.paths(space, session)
	if err != nil {
		return err
	}
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if appender, ok := s.Blobs.(appendableBlobStore); ok {
		return s.uploadAppend(ctx, appender, remote, f, info.Size(), expectNew)
	}
	_, err = s.Blobs.Overwrite(ctx, remote, f, info.Size(), MediaType)
	return err
}

func (s *Store) uploadAppend(ctx context.Context, appender appendableBlobStore, remote string, f *os.File, localSize int64, expectNew bool) error {
	offset, usedCache := s.loadOffset(remote)
	optimistic := false
	if !usedCache && expectNew {
		offset = 0
		optimistic = true
	} else if !usedCache || offset > localSize {
		var err error
		offset, err = s.reconcileRemote(ctx, appender, remote, f, localSize)
		if err != nil {
			return err
		}
		usedCache = false
	}
	for offset < localSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunkLen := min(int64(appendChunkBytes), localSize-offset)
		chunk := make([]byte, chunkLen)
		if _, err := f.ReadAt(chunk, offset); err != nil {
			return err
		}
		s.recordPending(remote, offset)
		next, err := appender.Append(ctx, remote, offset, chunk, MediaType)
		if err != nil {
			s.offsets.Delete(remote)
			if (usedCache || optimistic) && httpStatusOf(err) == 409 {
				var recErr error
				offset, recErr = s.reconcileRemote(ctx, appender, remote, f, localSize)
				if recErr != nil {
					return recErr
				}
				usedCache = false
				optimistic = false
				continue
			}
			return err
		}
		if next != offset+chunkLen {
			s.offsets.Delete(remote)
			return storage.ErrIntegrity
		}
		offset = next
		s.offsets.Store(remote, offset)
		s.pending.Delete(remote)
		usedCache = false
		optimistic = false
	}
	return nil
}

func (s *Store) loadOffset(remote string) (int64, bool) {
	v, ok := s.offsets.Load(remote)
	if !ok {
		return 0, false
	}
	return v.(int64), true
}

func (s *Store) recordPending(remote string, offset int64) {
	if prev, ok := s.pending.Load(remote); ok && prev.(int64) <= offset {
		return
	}
	s.pending.Store(remote, offset)
}

func (s *Store) reconcileRemote(ctx context.Context, appender appendableBlobStore, remote string, f *os.File, localSize int64) (int64, error) {
	remoteSize, err := appender.Size(ctx, remote)
	if errors.Is(err, storage.ErrBlobNotFound) {
		remoteSize = 0
	} else if err != nil {
		return 0, err
	}
	if remoteSize > localSize {
		return 0, storage.ErrConflict
	}
	if pendingVal, ok := s.pending.Load(remote); ok {
		pendingStart := pendingVal.(int64)
		if remoteSize > pendingStart {
			if err := verifyRemoteRange(ctx, appender, remote, f, pendingStart, remoteSize-pendingStart); err != nil {
				return 0, err
			}
		}
		s.pending.Delete(remote)
	}
	s.offsets.Store(remote, remoteSize)
	return remoteSize, nil
}

func verifyRemoteRange(ctx context.Context, appender appendableBlobStore, remote string, f *os.File, start, length int64) error {
	for remaining := length; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(appendChunkBytes), remaining)
		rc, err := appender.OpenRange(ctx, remote, start, n)
		if err != nil {
			return err
		}
		remoteChunk, err := io.ReadAll(io.LimitReader(rc, n+1))
		_ = rc.Close()
		if err != nil {
			return err
		}
		if int64(len(remoteChunk)) != n {
			return storage.ErrConflict
		}
		localChunk := make([]byte, n)
		if _, err := f.ReadAt(localChunk, start); err != nil {
			return err
		}
		if !bytes.Equal(remoteChunk, localChunk) {
			return storage.ErrConflict
		}
		start += n
		remaining -= n
	}
	return nil
}

// WriteRemote writes a complete session.jsonl payload to target using
// AppendObjectV2 (preserving appendability for future writes on restored
// sessions), falling back to Overwrite only for stores without Append.
func WriteRemote(ctx context.Context, blobs storage.BlobStore, key string, data []byte) error {
	appender, ok := blobs.(appendableBlobStore)
	if !ok {
		_, err := blobs.Overwrite(ctx, key, bytes.NewReader(data), int64(len(data)), MediaType)
		return err
	}
	remoteSize, err := appender.Size(ctx, key)
	if errors.Is(err, storage.ErrBlobNotFound) {
		remoteSize = 0
	} else if err != nil {
		return err
	}
	if remoteSize > int64(len(data)) {
		return storage.ErrConflict
	}
	if remoteSize > 0 {
		// Verify existing prefix matches data so retries remain idempotent.
		for start := int64(0); start < remoteSize; {
			n := min(int64(appendChunkBytes), remoteSize-start)
			rc, err := appender.OpenRange(ctx, key, start, n)
			if err != nil {
				return err
			}
			got, err := io.ReadAll(io.LimitReader(rc, n+1))
			_ = rc.Close()
			if err != nil {
				return err
			}
			if int64(len(got)) != n || !bytes.Equal(got, data[start:start+n]) {
				return storage.ErrConflict
			}
			start += n
		}
	}
	for offset := remoteSize; offset < int64(len(data)); {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunkLen := min(int64(appendChunkBytes), int64(len(data))-offset)
		next, err := appender.Append(ctx, key, offset, data[offset:offset+chunkLen], MediaType)
		if err != nil {
			return err
		}
		if next != offset+chunkLen {
			return storage.ErrIntegrity
		}
		offset = next
	}
	return nil
}

func httpStatusOf(err error) int {
	var httpErr interface{ HTTPStatus() int }
	if errors.As(err, &httpErr) {
		return httpErr.HTTPStatus()
	}
	return 0
}

// Diagnostic records omit storage locators and the request deduplication key.
func Diagnostic(records []json.RawMessage, runID string) ([]json.RawMessage, error) {
	return diagnostic(records, func(id string) bool { return runID == "" || id == runID })
}

// DiagnosticForRuns excludes all records outside the supplied Run IDs.
func DiagnosticForRuns(records []json.RawMessage, runIDs []string) ([]json.RawMessage, error) {
	return diagnostic(records, func(id string) bool { return slices.Contains(runIDs, id) })
}

// WriteDiagnosticJSON streams redacted diagnostic records from r into w as
// `{"items":[...]}\n` without loading the entire session.jsonl into memory.
// onStart (when non-nil) is invoked once the first record has been validated
// and before any bytes are written to w; wrote reports whether bytes were sent.
func WriteDiagnosticJSON(ctx context.Context, w io.Writer, r io.Reader, runID string, onStart func()) (wrote bool, err error) {
	include := func(id string) bool { return runID == "" || id == runID }
	bw := bufio.NewWriterSize(w, 32<<10)
	first := true
	err = Scan(ctx, r, func(h Header, raw json.RawMessage) error {
		if !wrote {
			if onStart != nil {
				onStart()
			}
			wrote = true
			if _, werr := bw.WriteString(`{"items":[`); werr != nil {
				return werr
			}
		}
		if !include(h.RunID) {
			return nil
		}
		redacted, rerr := redactDiagnostic(h, raw)
		if rerr != nil {
			return rerr
		}
		if !first {
			if werr := bw.WriteByte(','); werr != nil {
				return werr
			}
		}
		first = false
		_, werr := bw.Write(redacted)
		return werr
	})
	if err != nil {
		return wrote, err
	}
	if _, err := bw.WriteString("]}\n"); err != nil {
		return wrote, err
	}
	return wrote, bw.Flush()
}

func diagnostic(records []json.RawMessage, include func(string) bool) ([]json.RawMessage, error) {
	out := []json.RawMessage{}
	for _, raw := range records {
		var h Header
		if json.Unmarshal(raw, &h) != nil {
			return nil, storage.ErrIntegrity
		}
		if !include(h.RunID) {
			continue
		}
		redacted, err := redactDiagnostic(h, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, redacted)
	}
	return out, nil
}

func redactDiagnostic(h Header, raw json.RawMessage) (json.RawMessage, error) {
	switch h.Type {
	case SessionCreated:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		delete(value, "draft_skill_packages")
		raw, _ = json.Marshal(value)
	case RunAccepted:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		delete(value, "request_key")
		delete(value, "request_digest")
		delete(value, "base_snapshot_id")
		raw, _ = json.Marshal(value)
	case ModelStep:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		if _, ok := value["native_message"]; ok {
			delete(value, "native_message")
			raw, _ = json.Marshal(value)
		}
	case RunWaiting, RunFinished, WorkspaceSnapshotAttached:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		present := len(value["workspace_snapshot"]) > 0 && string(value["workspace_snapshot"]) != "null"
		delete(value, "workspace_snapshot")
		value["workspace_snapshot_committed"], _ = json.Marshal(present)
		raw, _ = json.Marshal(value)
	case InteractionAnswered:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		delete(value, "request_key")
		delete(value, "request_digest")
		raw, _ = json.Marshal(value)
	case WorkspaceRestored:
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		delete(value, "snapshot_id")
		raw, _ = json.Marshal(value)
	}
	return raw, nil
}
