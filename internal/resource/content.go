package resource

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type writeVerifiedBlobStore interface {
	VerifiesOnWrite() bool
}

type sizeBlobStore interface {
	Size(context.Context, string) (int64, error)
}

type ContentRepository interface {
	Object(context.Context, string, string, string, bool) (storage.Object, error)
	BeginObject(context.Context, string, storage.Object) (storage.Object, error)
	ReadyObject(context.Context, string, storage.Object) error
}

type sessionContentRepository interface {
	SessionObject(context.Context, string, string, string, string) (storage.Object, error)
}
type ContentStore struct {
	Repo     ContentRepository
	Blobs    storage.BlobStore
	Prefix   string
	MaxBytes int64
	Inline   InlineContent
}
type InlineContent interface {
	StoreInline(context.Context, storage.Object, []byte) error
	OpenInline(context.Context, string, string, string) (storage.Object, io.ReadCloser, error)
}
type File struct{ *os.File }

func (f *File) Close() error {
	name := f.Name()
	err := f.File.Close()
	remove := os.Remove(name)
	return errors.Join(err, remove)
}

var kindPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

func (c *ContentStore) Put(ctx context.Context, actor, space, id, kind, media string, source io.Reader) (storage.Object, error) {
	return c.PutAt(ctx, actor, space, id, kind, media, c.objectKey(space, id), source)
}

func (c *ContentStore) objectKey(space, id string) string {
	return strings.TrimSuffix(c.Prefix, "/") + "/" + space + "/objects/" + id
}

func (c *ContentStore) CatalogObjectKey(space, kind, definition, filename string) string {
	return path.Join(c.Prefix, space, kind+"s", definition, filename)
}

func (c *ContentStore) PutAt(ctx context.Context, actor, space, id, kind, media, key string, source io.Reader) (storage.Object, error) {
	bounded := storage.UsesContentObjectLimit(kind)
	if !storage.ValidShortID(space) || !storage.ValidID(id) || !kindPattern.MatchString(kind) || (bounded && c.MaxBytes < 1) {
		return storage.Object{}, storage.ErrInvalid
	}
	if _, _, err := mime.ParseMediaType(media); err != nil || len(media) > 128 {
		return storage.Object{}, storage.ErrInvalid
	}
	if c.Inline != nil && inlineKind(kind) {
		raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: source}, c.MaxBytes+1))
		if err != nil {
			return storage.Object{}, err
		}
		if int64(len(raw)) > c.MaxBytes {
			return storage.Object{}, storage.ErrInvalid
		}
		hash := sha256.Sum256(raw)
		object := storage.Object{SpaceID: space, ID: id, Kind: kind, MediaType: media, Size: int64(len(raw)), SHA256: hex.EncodeToString(hash[:]), State: "ready"}
		return object, c.Inline.StoreInline(ctx, object, raw)
	}
	file, err := os.CreateTemp("", "mass-content-*")
	if err != nil {
		return storage.Object{}, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	hash := sha256.New()
	md5Hash := md5.New()
	var reader io.Reader = storage.ContextReader{Context: ctx, Reader: source}
	if bounded {
		reader = io.LimitReader(reader, c.MaxBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(file, hash, md5Hash), reader)
	if err != nil {
		return storage.Object{}, err
	}
	if bounded && n > c.MaxBytes {
		return storage.Object{}, storage.ErrInvalid
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	contentMD5 := base64.StdEncoding.EncodeToString(md5Hash.Sum(nil))
	object := storage.Object{SpaceID: space, ID: id, Kind: kind, MediaType: media, Size: n, SHA256: digest, Key: key, URI: c.Blobs.URI(key), State: "uploading"}
	object, err = c.Repo.BeginObject(ctx, actor, object)
	if err != nil {
		return object, err
	}
	if object.State != "ready" {
		if _, err = file.Seek(0, 0); err != nil {
			return object, err
		}
		uploadReader := storage.ContextReadSeeker{Context: ctx, Source: file, MD5: contentMD5}
		info, putErr := c.Blobs.PutNew(ctx, key, uploadReader, n, media)
		if putErr != nil {
			if err := c.recoverPutError(ctx, object, putErr); err != nil {
				return object, err
			}
		} else if !verifiesOnWrite(c.Blobs) {
			verified, verifyErr := c.verify(ctx, object)
			if verifyErr != nil {
				return object, verifyErr
			}
			verified.Close()
		}
		object.ETag = info.ETag
		object.VersionID = info.VersionID
		if err = c.Repo.ReadyObject(ctx, actor, object); err != nil {
			return object, err
		}
		object.State = "ready"
	} else {
		file, err := c.verify(ctx, object)
		if err != nil {
			return object, err
		}
		file.Close()
	}
	return object, nil
}

func verifiesOnWrite(b storage.BlobStore) bool {
	v, ok := b.(writeVerifiedBlobStore)
	return ok && v.VerifiesOnWrite()
}

func httpStatusOf(err error) int {
	var httpErr interface{ HTTPStatus() int }
	if errors.As(err, &httpErr) {
		return httpErr.HTTPStatus()
	}
	return 0
}

func (c *ContentStore) recoverPutError(ctx context.Context, object storage.Object, putErr error) error {
	if ctx.Err() != nil {
		return putErr
	}
	status := httpStatusOf(putErr)
	// Explicit 4xx errors other than 412 (ForbidOverwrite), 408, or 429 never
	// represent a committed upload and must not trigger read-back verification.
	if status >= 400 && status < 500 && status != 408 && status != 412 && status != 429 {
		return putErr
	}
	if status == 412 {
		verified, verifyErr := c.verify(ctx, object)
		if verifyErr != nil {
			return verifyErr
		}
		verified.Close()
		return nil
	}
	if errors.Is(putErr, storage.ErrInvalid) || errors.Is(putErr, storage.ErrIntegrity) {
		return putErr
	}
	// For ambiguous 5xx / transport errors (possible lost upload response),
	// prefer a lightweight HeadObject probe when supported so missing objects
	// fail fast with the original upload error instead of wasting a full GET.
	if sizer, ok := c.Blobs.(sizeBlobStore); ok {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		remoteSize, sizeErr := sizer.Size(probeCtx, object.Key)
		cancel()
		if sizeErr != nil {
			return putErr
		}
		if remoteSize != object.Size {
			return errors.Join(storage.ErrIntegrity, putErr)
		}
	}
	verified, mismatch, verifyErr := c.verifyForRecovery(ctx, object)
	if verifyErr == nil {
		verified.Close()
		return nil
	}
	if mismatch {
		return errors.Join(storage.ErrIntegrity, putErr)
	}
	return putErr
}

func (c *ContentStore) inlineBytes(ctx context.Context, actor, space, id string, limit int64) ([]byte, error) {
	if c.Inline == nil {
		return nil, storage.ErrBlobNotFound
	}
	o, r, err := c.Inline.OpenInline(ctx, actor, space, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if o.Size > limit {
		return nil, run.ErrOverflow
	}
	return io.ReadAll(storage.ContextReader{Context: ctx, Reader: r})
}

func inlineKind(kind string) bool {
	switch kind {
	case "session.definition", "user.message", "model.response", "context.projection", "context.summary", "workspace.manifest":
		return true
	}
	return false
}

func (c *ContentStore) verify(ctx context.Context, o storage.Object) (*File, error) {
	if o.Size < 0 || (storage.UsesContentObjectLimit(o.Kind) && o.Size > c.MaxBytes) {
		return nil, storage.ErrIntegrity
	}
	reader, err := c.Blobs.Open(ctx, o.Key, o.VersionID)
	if err != nil {
		return nil, errors.Join(storage.ErrIntegrity, err)
	}
	defer reader.Close()
	return c.verifiedFile(ctx, o, reader)
}

// verifyForRecovery reads back a remote object after an ambiguous upload error.
// It distinguishes a genuine remote content mismatch (mismatch=true) from a
// missing object or transport error (mismatch=false) so callers do not mask an
// upload failure as storage.ErrIntegrity.
func (c *ContentStore) verifyForRecovery(ctx context.Context, o storage.Object) (*File, bool, error) {
	if o.Size < 0 || (storage.UsesContentObjectLimit(o.Kind) && o.Size > c.MaxBytes) {
		return nil, true, storage.ErrIntegrity
	}
	reader, err := c.Blobs.Open(ctx, o.Key, o.VersionID)
	if err != nil {
		return nil, false, err
	}
	defer reader.Close()
	f, err := os.CreateTemp("", "mass-verified-*")
	if err != nil {
		return nil, false, err
	}
	result := &File{f}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(storage.ContextReader{Context: ctx, Reader: reader}, o.Size+1))
	if err != nil {
		result.Close()
		return nil, false, err
	}
	if n != o.Size || hex.EncodeToString(hash.Sum(nil)) != o.SHA256 {
		result.Close()
		return nil, true, storage.ErrIntegrity
	}
	if _, err = f.Seek(0, 0); err != nil {
		result.Close()
		return nil, false, err
	}
	return result, false, nil
}

func (c *ContentStore) verifiedFile(ctx context.Context, o storage.Object, reader io.Reader) (*File, error) {
	f, err := os.CreateTemp("", "mass-verified-*")
	if err != nil {
		return nil, err
	}
	result := &File{f}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(storage.ContextReader{Context: ctx, Reader: reader}, o.Size+1))
	if err != nil || n != o.Size || hex.EncodeToString(hash.Sum(nil)) != o.SHA256 {
		result.Close()
		return nil, errors.Join(storage.ErrIntegrity, err)
	}
	if _, err = f.Seek(0, 0); err != nil {
		result.Close()
		return nil, err
	}
	return result, nil
}

// Read exposes only ready objects already referenced by committed facts. An
// upload that succeeded before a failed journal transaction stays invisible.
func (c *ContentStore) Read(ctx context.Context, actor, space, id string) (storage.Object, *File, error) {
	if c.Inline != nil {
		o, reader, err := c.Inline.OpenInline(ctx, actor, space, id)
		if err != nil && !errors.Is(err, storage.ErrBlobNotFound) {
			return o, nil, err
		}
		if reader != nil {
			defer reader.Close()
			f, err := c.verifiedFile(ctx, o, reader)
			return o, f, err
		}
	}
	o, err := c.Repo.Object(ctx, actor, space, id, true)
	if err != nil {
		return o, nil, err
	}
	f, err := c.verify(ctx, o)
	return o, f, err
}

type sessionInlineContent interface {
	OpenInlineInSession(context.Context, string, string, string, string) (storage.Object, io.ReadCloser, error)
}

// ReadInSession reads a committed session-scoped object using the known session ID,
// bypassing catalog and global lookups when the repository supports direct lookup.
func (c *ContentStore) ReadInSession(ctx context.Context, actor, space, sessionID, id string) (storage.Object, *File, error) {
	if c.Inline != nil {
		var (
			o      storage.Object
			reader io.ReadCloser
			err    error
		)
		if sessionID != "" {
			if inline, ok := c.Inline.(sessionInlineContent); ok {
				o, reader, err = inline.OpenInlineInSession(ctx, actor, space, sessionID, id)
			} else {
				o, reader, err = c.Inline.OpenInline(ctx, actor, space, id)
			}
		} else {
			o, reader, err = c.Inline.OpenInline(ctx, actor, space, id)
		}
		if err != nil && !errors.Is(err, storage.ErrBlobNotFound) {
			return o, nil, err
		}
		if reader != nil {
			defer reader.Close()
			f, err := c.verifiedFile(ctx, o, reader)
			return o, f, err
		}
	}
	if sessionID != "" {
		if repo, ok := c.Repo.(sessionContentRepository); ok {
			o, err := repo.SessionObject(ctx, actor, space, sessionID, id)
			if err != nil {
				return o, nil, err
			}
			f, err := c.verify(ctx, o)
			return o, f, err
		}
	}
	return c.Read(ctx, actor, space, id)
}

// ReadObjectBytes reads an object's bytes directly from memory when served by
// InlineContent (avoiding temporary file creation/hashing/deletion), falling
// back to Read for external blob objects.
func (c *ContentStore) ReadObjectBytes(ctx context.Context, actor, space, id string, maxBytes int64) (storage.Object, []byte, error) {
	if c.Inline != nil {
		o, reader, err := c.Inline.OpenInline(ctx, actor, space, id)
		if err != nil && !errors.Is(err, storage.ErrBlobNotFound) {
			return o, nil, err
		}
		if reader != nil {
			defer reader.Close()
			if o.Size < 0 || (maxBytes > 0 && o.Size > maxBytes) {
				return o, nil, storage.ErrIntegrity
			}
			raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: reader}, o.Size+1))
			if err != nil {
				return o, nil, err
			}
			if int64(len(raw)) != o.Size {
				return o, nil, storage.ErrIntegrity
			}
			return o, raw, nil
		}
	}
	o, file, err := c.Read(ctx, actor, space, id)
	if err != nil {
		return o, nil, err
	}
	defer file.Close()
	if o.Size < 0 || (maxBytes > 0 && o.Size > maxBytes) {
		return o, nil, storage.ErrIntegrity
	}
	raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: file}, o.Size+1))
	if err != nil {
		return o, nil, err
	}
	if int64(len(raw)) != o.Size {
		return o, nil, storage.ErrIntegrity
	}
	return o, raw, nil
}

func (c *ContentStore) ReadVerified(ctx context.Context, object storage.Object) (*File, error) {
	return c.verify(ctx, object)
}

// ReadVerifiedBytes reads a remote blob directly into memory while verifying
// its declared size and SHA-256 digest without creating a temporary file.
func (c *ContentStore) ReadVerifiedBytes(ctx context.Context, o storage.Object, maxBytes int64) ([]byte, error) {
	if o.Size < 0 || (storage.UsesContentObjectLimit(o.Kind) && o.Size > c.MaxBytes) {
		return nil, storage.ErrIntegrity
	}
	if maxBytes > 0 && o.Size > maxBytes {
		return nil, storage.ErrIntegrity
	}
	reader, err := c.Blobs.Open(ctx, o.Key, o.VersionID)
	if err != nil {
		return nil, errors.Join(storage.ErrIntegrity, err)
	}
	defer reader.Close()
	hash := sha256.New()
	limit := o.Size + 1
	if maxBytes > 0 && maxBytes+1 < limit {
		limit = maxBytes + 1
	}
	raw, err := io.ReadAll(io.TeeReader(io.LimitReader(storage.ContextReader{Context: ctx, Reader: reader}, limit), hash))
	if err != nil || int64(len(raw)) != o.Size || hex.EncodeToString(hash.Sum(nil)) != o.SHA256 {
		return nil, errors.Join(storage.ErrIntegrity, err)
	}
	return raw, nil
}

func (c *ContentStore) Object(ctx context.Context, actor, space, id string) (storage.Object, error) {
	if c.Inline != nil {
		object, reader, err := c.Inline.OpenInline(ctx, actor, space, id)
		if reader != nil {
			reader.Close()
		}
		if !errors.Is(err, storage.ErrBlobNotFound) {
			return object, err
		}
	}
	return c.Repo.Object(ctx, actor, space, id, true)
}
