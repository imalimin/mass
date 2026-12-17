package storage

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

var (
	ErrConflict     = errors.New("event_conflict")
	ErrSchema       = errors.New("unsupported_event_schema")
	ErrInvalid      = errors.New("invalid_storage_request")
	ErrIntegrity    = errors.New("content_unavailable")
	ErrWorkspace    = errors.New("workspace_unavailable")
	ErrBlobNotFound = errors.New("blob_not_found")
	ErrActive       = errors.New("run_active")
)

func ValidID(id string) bool { u, e := uuid.Parse(id); return e == nil && u.String() == id }

var shortIDPattern = regexp.MustCompile(`^[a-z2-7]{16}$`)

func NewShortID() string          { return strings.ToLower(rand.Text()[:16]) }
func ValidShortID(id string) bool { return shortIDPattern.MatchString(id) }

type Object struct {
	SpaceID   string `json:"space_id"`
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Key       string `json:"-"`
	URI       string `json:"tos_uri"`
	ETag      string `json:"-"`
	VersionID string `json:"-"`
	State     string `json:"state"`
}
type BlobInfo struct{ ETag, VersionID string }

// RestoreResult counts only committed relocation. Uploading intents without
// references remain unchanged in the restored database and are never exposed.
type RestoreResult struct {
	Relocated           int
	UnreferencedUploads int
}

type BlobStore interface {
	PutNew(context.Context, string, io.Reader, int64, string) (BlobInfo, error)
	Overwrite(context.Context, string, io.Reader, int64, string) (BlobInfo, error)
	Open(context.Context, string, string) (io.ReadCloser, error)
	URI(string) string
	Check(context.Context) error
}
type Ref struct {
	Role     string `json:"role"`
	Ordinal  int    `json:"ordinal"`
	ObjectID string `json:"object_id"`
	SHA256   string `json:"sha256"`
}
type Entry struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}
type Manifest struct {
	State         json.RawMessage `json:"runtime_state,omitempty"`
	FormatVersion int             `json:"format_version"`
	Entries       []Entry         `json:"entries"`
	LocalFiles    []string        `json:"local_files,omitempty"`
}
type Snapshot struct {
	ID             string `json:"id"`
	SpaceID        string `json:"space_id"`
	SessionID      string `json:"session_id"`
	SourceRunID    string `json:"source_run_id"`
	BaseSnapshotID string `json:"base_snapshot_id,omitempty"`
	ObjectID       string `json:"object_id"`
	ManifestRef    string `json:"manifest_ref"`
	URI            string `json:"tos_uri"`
	SHA256         string `json:"archive_sha256"`
	FormatVersion  int    `json:"format_version"`
}

// ContextReader ensures bounded copy loops react to cancellation between reads.
type ContextReader struct {
	Context context.Context
	Reader  io.Reader
}

func (r ContextReader) Read(p []byte) (int, error) {
	if err := r.Context.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// ContextReadSeeker wraps a seekable reader with context cancellation checks
// while preserving io.Seeker (and io.ReaderAt when supported by Source) so
// storage adapters can safely retry uploads and slice concurrent parts.
type ContextReadSeeker struct {
	Context context.Context
	Source  io.ReadSeeker
	MD5     string
}

func (r ContextReadSeeker) ContentMD5() string { return r.MD5 }

func (r ContextReadSeeker) Read(p []byte) (int, error) {
	if err := r.Context.Err(); err != nil {
		return 0, err
	}
	return r.Source.Read(p)
}

func (r ContextReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := r.Context.Err(); err != nil {
		return 0, err
	}
	return r.Source.Seek(offset, whence)
}

// ReaderAt returns a context-aware io.ReaderAt if Source implements io.ReaderAt.
func (r ContextReadSeeker) ReaderAt() (io.ReaderAt, bool) {
	ra, ok := r.Source.(io.ReaderAt)
	if !ok {
		return nil, false
	}
	return contextReaderAt{ctx: r.Context, ra: ra}, true
}

type contextReaderAt struct {
	ctx context.Context
	ra  io.ReaderAt
}

func (r contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ra.ReadAt(p, off)
}

const MaxContentObjectBytes = 256 << 20

func UsesContentObjectLimit(kind string) bool {
	return kind != "workspace.archive" && kind != "artifact"
}

type Limits struct {
	MaxArchiveFileBytes int64
	MaxTotalBytes       int64
}

// IsHostLocal applies to the entry itself as returned by Lstat.
func (l Limits) IsHostLocal(info fs.FileInfo) bool {
	mode := info.Mode()
	return mode&fs.ModeSymlink != 0 || mode.IsRegular() && info.Size() > l.MaxArchiveFileBytes
}
