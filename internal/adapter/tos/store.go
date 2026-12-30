// Package tos implements immutable content access with the pinned official SDK.
package tos

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	sdk "github.com/volcengine/ve-tos-golang-sdk/v2/tos"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos/enum"
)

const (
	DefaultMaxRetries           = 2
	DefaultSocketTimeout        = 30 * time.Second
	DefaultUploadTimeout        = 2 * time.Minute
	DefaultControlTimeout       = 15 * time.Second
	DefaultMultipartThreshold   = 16 << 20
	DefaultMultipartPartSize    = 8 << 20
	DefaultMultipartConcurrency = 3
	MinMultipartPartSize        = 5 << 20
	MaxMultipartPartSize        = 128 << 20
)

// Options tunes TOS client timeouts, retries, and automatic multipart uploads.
type Options struct {
	MaxRetries           int
	SocketTimeout        time.Duration
	UploadTimeout        time.Duration
	ControlTimeout       time.Duration
	MultipartThreshold   int64
	MultipartPartSize    int64
	MultipartConcurrency int
}

// DefaultOptions returns the production default TOS client options.
func DefaultOptions() Options {
	return Options{
		MaxRetries:           DefaultMaxRetries,
		SocketTimeout:        DefaultSocketTimeout,
		UploadTimeout:        DefaultUploadTimeout,
		ControlTimeout:       DefaultControlTimeout,
		MultipartThreshold:   DefaultMultipartThreshold,
		MultipartPartSize:    DefaultMultipartPartSize,
		MultipartConcurrency: DefaultMultipartConcurrency,
	}
}

func (o Options) normalized() Options {
	if o.MaxRetries < 0 {
		o.MaxRetries = 0
	}
	if o.SocketTimeout <= 0 {
		o.SocketTimeout = DefaultSocketTimeout
	}
	if o.UploadTimeout <= 0 {
		o.UploadTimeout = DefaultUploadTimeout
	}
	if o.ControlTimeout <= 0 {
		o.ControlTimeout = DefaultControlTimeout
	}
	if o.MultipartPartSize <= 0 {
		o.MultipartPartSize = DefaultMultipartPartSize
	}
	if o.MultipartPartSize < MinMultipartPartSize {
		o.MultipartPartSize = MinMultipartPartSize
	}
	if o.MultipartThreshold <= 0 {
		o.MultipartThreshold = DefaultMultipartThreshold
	}
	if o.MultipartThreshold < o.MultipartPartSize {
		o.MultipartThreshold = o.MultipartPartSize
	}
	if o.MultipartConcurrency <= 0 {
		o.MultipartConcurrency = DefaultMultipartConcurrency
	}
	return o
}

type Store struct {
	Client               *sdk.ClientV2
	Bucket               string
	uploadTimeout        time.Duration
	controlTimeout       time.Duration
	multipartThreshold   int64
	multipartPartSize    int64
	multipartConcurrency int
	appendPoints         sync.Map
}

type appendPoint struct {
	offset int64
	crc    uint64
}

func New(endpoint, region, bucket, accessKey, secretKey string) (*Store, error) {
	return NewWithOptions(endpoint, region, bucket, accessKey, secretKey, DefaultOptions())
}

func NewWithOptions(endpoint, region, bucket, accessKey, secretKey string, opts Options) (*Store, error) {
	opts = opts.normalized()
	client, err := sdk.NewClientV2(
		endpoint,
		sdk.WithRegion(region),
		sdk.WithCredentials(sdk.NewStaticCredentials(accessKey, secretKey)),
		sdk.WithMaxRetryCount(opts.MaxRetries),
		sdk.WithConnectionTimeout(10*time.Second),
		sdk.WithSocketTimeout(opts.SocketTimeout, opts.SocketTimeout),
		sdk.WithEnableCRC(true),
	)
	if err != nil {
		return nil, errors.New("invalid TOS client configuration")
	}
	return &Store{
		Client:               client,
		Bucket:               bucket,
		uploadTimeout:        opts.UploadTimeout,
		controlTimeout:       opts.ControlTimeout,
		multipartThreshold:   opts.MultipartThreshold,
		multipartPartSize:    opts.MultipartPartSize,
		multipartConcurrency: opts.MultipartConcurrency,
	}, nil
}

func (s *Store) URI(key string) string {
	return "tos://" + s.Bucket + "/" + strings.TrimPrefix(key, "/")
}

func (s *Store) PutNew(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return s.put(ctx, key, r, size, media, "", true)
}

// PutNewWithMD5 uploads an immutable object while enforcing Content-MD5 on
// single-part uploads and per-part Content-MD5 + combined CRC64-ECMA on
// multipart uploads.
func (s *Store) PutNewWithMD5(ctx context.Context, key string, r io.Reader, size int64, media, contentMD5 string) (storage.BlobInfo, error) {
	return s.put(ctx, key, r, size, media, contentMD5, true)
}

func (s *Store) Overwrite(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return s.put(ctx, key, r, size, media, "", false)
}

// VerifiesOnWrite reports that TOS uploads enforce write-time integrity checks
// (Content-MD5 + CRC64-ECMA on single-part PUT, per-part Content-MD5 +
// CRC64-ECMA + combined CRC64-ECMA on multipart upload).
func (*Store) VerifiesOnWrite() bool { return true }

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func (s *Store) put(ctx context.Context, key string, r io.Reader, size int64, media, contentMD5 string, immutable bool) (storage.BlobInfo, error) {
	opCtx, cancel := withDefaultTimeout(ctx, s.uploadTimeout)
	defer cancel()

	if contentMD5 == "" {
		if md5Provider, ok := r.(interface{ ContentMD5() string }); ok {
			contentMD5 = md5Provider.ContentMD5()
		}
	}

	threshold := s.multipartThreshold
	partSize := s.multipartPartSize
	if threshold > 0 && partSize >= MinMultipartPartSize && size >= threshold {
		if ra, baseOff, ok := resolveReaderAt(r); ok {
			return s.putMultipartReaderAt(opCtx, key, ra, baseOff, size, media, immutable)
		}
		if rs, ok := r.(io.ReadSeeker); ok {
			return s.putMultipartSequential(opCtx, key, rs, size, media, immutable)
		}
	}
	return s.putSingle(opCtx, key, r, size, media, contentMD5, immutable)
}

func (s *Store) putSingle(ctx context.Context, key string, r io.Reader, size int64, media, contentMD5 string, immutable bool) (storage.BlobInfo, error) {
	out, err := s.Client.PutObjectV2(ctx, &sdk.PutObjectV2Input{
		PutObjectBasicInput: sdk.PutObjectBasicInput{
			Bucket:          s.Bucket,
			Key:             key,
			ContentLength:   size,
			ContentType:     media,
			ContentMD5:      contentMD5,
			ForbidOverwrite: immutable,
		},
		Content: r,
	})
	if err != nil {
		return storage.BlobInfo{}, safeError(ctx, "upload", err)
	}
	return storage.BlobInfo{ETag: out.ETag, VersionID: out.VersionID}, nil
}

type readerAtProvider interface {
	ReaderAt() (io.ReaderAt, bool)
}

func resolveReaderAt(r io.Reader) (io.ReaderAt, int64, bool) {
	var ra io.ReaderAt
	if direct, ok := r.(io.ReaderAt); ok {
		ra = direct
	} else if prov, ok := r.(readerAtProvider); ok {
		if provided, ok := prov.ReaderAt(); ok {
			ra = provided
		}
	}
	if ra == nil {
		return nil, 0, false
	}
	var baseOff int64
	if seeker, ok := r.(io.Seeker); ok {
		off, err := seeker.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, 0, false
		}
		baseOff = off
	}
	return ra, baseOff, true
}

type uploadedPartResult struct {
	part  sdk.UploadedPartV2
	crc64 uint64
	size  int64
}

func (s *Store) putMultipartReaderAt(ctx context.Context, key string, ra io.ReaderAt, baseOff, size int64, media string, immutable bool) (storage.BlobInfo, error) {
	createOut, err := s.Client.CreateMultipartUploadV2(ctx, &sdk.CreateMultipartUploadV2Input{
		Bucket:          s.Bucket,
		Key:             key,
		ContentType:     media,
		ForbidOverwrite: immutable,
	})
	if err != nil {
		return storage.BlobInfo{}, safeError(ctx, "upload", err)
	}
	completed := false
	defer func() {
		if !completed {
			s.abortMultipart(key, createOut.UploadID)
		}
	}()

	partSize := s.multipartPartSize
	partCount := int((size + partSize - 1) / partSize)
	results := make([]uploadedPartResult, partCount)

	concurrency := s.multipartConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > partCount {
		concurrency = partCount
	}

	partCtx, cancelParts := context.WithCancel(ctx)
	defer cancelParts()

	jobs := make(chan int, partCount)
	for i := 0; i < partCount; i++ {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			cancelParts()
		}
		errMu.Unlock()
	}

	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if partCtx.Err() != nil {
					return
				}
				offset := baseOff + int64(idx)*partSize
				length := min(partSize, size-int64(idx)*partSize)
				partMD5, err := computeSectionMD5(ra, offset, length)
				if err != nil {
					recordErr(err)
					return
				}
				section := io.NewSectionReader(ra, offset, length)
				out, err := s.Client.UploadPartV2(partCtx, &sdk.UploadPartV2Input{
					UploadPartBasicInput: sdk.UploadPartBasicInput{
						Bucket:     s.Bucket,
						Key:        key,
						UploadID:   createOut.UploadID,
						PartNumber: idx + 1,
						ContentMD5: partMD5,
					},
					Content:       section,
					ContentLength: length,
				})
				if err != nil {
					recordErr(safeError(partCtx, "upload", err))
					return
				}
				results[idx] = uploadedPartResult{
					part:  sdk.UploadedPartV2{PartNumber: idx + 1, ETag: out.ETag},
					crc64: out.HashCrc64ecma,
					size:  length,
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return storage.BlobInfo{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return storage.BlobInfo{}, err
	}
	return s.completeMultipart(ctx, key, createOut.UploadID, results, immutable, &completed)
}

func (s *Store) putMultipartSequential(ctx context.Context, key string, rs io.ReadSeeker, size int64, media string, immutable bool) (storage.BlobInfo, error) {
	createOut, err := s.Client.CreateMultipartUploadV2(ctx, &sdk.CreateMultipartUploadV2Input{
		Bucket:          s.Bucket,
		Key:             key,
		ContentType:     media,
		ForbidOverwrite: immutable,
	})
	if err != nil {
		return storage.BlobInfo{}, safeError(ctx, "upload", err)
	}
	completed := false
	defer func() {
		if !completed {
			s.abortMultipart(key, createOut.UploadID)
		}
	}()

	partSize := s.multipartPartSize
	partCount := int((size + partSize - 1) / partSize)
	results := make([]uploadedPartResult, partCount)
	buf := make([]byte, min(partSize, size))

	for i := 0; i < partCount; i++ {
		if err := ctx.Err(); err != nil {
			return storage.BlobInfo{}, err
		}
		length := min(partSize, size-int64(i)*partSize)
		chunk := buf[:length]
		if _, err := io.ReadFull(rs, chunk); err != nil {
			return storage.BlobInfo{}, err
		}
		sum := md5.Sum(chunk)
		partMD5 := base64.StdEncoding.EncodeToString(sum[:])
		out, err := s.Client.UploadPartV2(ctx, &sdk.UploadPartV2Input{
			UploadPartBasicInput: sdk.UploadPartBasicInput{
				Bucket:     s.Bucket,
				Key:        key,
				UploadID:   createOut.UploadID,
				PartNumber: i + 1,
				ContentMD5: partMD5,
			},
			Content:       bytes.NewReader(chunk),
			ContentLength: length,
		})
		if err != nil {
			return storage.BlobInfo{}, safeError(ctx, "upload", err)
		}
		results[i] = uploadedPartResult{
			part:  sdk.UploadedPartV2{PartNumber: i + 1, ETag: out.ETag},
			crc64: out.HashCrc64ecma,
			size:  length,
		}
	}
	return s.completeMultipart(ctx, key, createOut.UploadID, results, immutable, &completed)
}

func (s *Store) completeMultipart(ctx context.Context, key, uploadID string, results []uploadedPartResult, immutable bool, completed *bool) (storage.BlobInfo, error) {
	parts := make([]sdk.UploadedPartV2, len(results))
	allPartCRCs := true
	for i, r := range results {
		parts[i] = r.part
		if r.crc64 == 0 && r.size > 0 {
			allPartCRCs = false
		}
	}
	completeOut, err := s.Client.CompleteMultipartUploadV2(ctx, &sdk.CompleteMultipartUploadV2Input{
		Bucket:          s.Bucket,
		Key:             key,
		UploadID:        uploadID,
		ForbidOverwrite: immutable,
		Parts:           parts,
	})
	if err != nil {
		return storage.BlobInfo{}, safeError(ctx, "upload", err)
	}
	*completed = true

	if completeOut.HashCrc64ecma != 0 && allPartCRCs {
		var combined uint64
		for _, r := range results {
			combined = sdk.CRC64Combine(combined, r.crc64, uint64(r.size))
		}
		if combined != completeOut.HashCrc64ecma {
			return storage.BlobInfo{}, storage.ErrIntegrity
		}
	}
	return storage.BlobInfo{ETag: completeOut.ETag, VersionID: completeOut.VersionID}, nil
}

func (s *Store) abortMultipart(key, uploadID string) {
	abortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.Client.AbortMultipartUpload(abortCtx, &sdk.AbortMultipartUploadInput{
		Bucket:   s.Bucket,
		Key:      key,
		UploadID: uploadID,
	})
}

func computeSectionMD5(ra io.ReaderAt, offset, length int64) (string, error) {
	h := md5.New()
	if _, err := io.Copy(h, io.NewSectionReader(ra, offset, length)); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	out, err := s.Client.GetObjectV2(ctx, &sdk.GetObjectV2Input{Bucket: s.Bucket, Key: key, VersionID: version})
	if err != nil {
		if sdk.StatusCode(err) == 404 {
			return nil, storage.ErrBlobNotFound
		}
		return nil, safeError(ctx, "read", err)
	}
	return out.Content, nil
}

func (s *Store) Check(ctx context.Context) error {
	opCtx, cancel := withDefaultTimeout(ctx, s.controlTimeout)
	defer cancel()
	_, err := s.Client.HeadBucket(opCtx, &sdk.HeadBucketInput{Bucket: s.Bucket})
	return safeError(opCtx, "head_bucket", err)
}

func (s *Store) Size(ctx context.Context, key string) (int64, error) {
	out, err := s.headObject(ctx, key)
	if err != nil {
		return 0, err
	}
	if crc, ok := headChecksum(out); ok {
		s.appendPoints.Store(key, appendPoint{offset: out.ContentLength, crc: crc})
	} else {
		s.appendPoints.Delete(key)
	}
	return out.ContentLength, nil
}

// ObjectChecksum reports the size and CRC64 from the same HEAD response.
func (s *Store) ObjectChecksum(ctx context.Context, key string) (size int64, crc uint64, available bool, err error) {
	out, err := s.headObject(ctx, key)
	if err != nil {
		return 0, 0, false, err
	}
	crc, available = headChecksum(out)
	return out.ContentLength, crc, available, nil
}

func headChecksum(out *sdk.HeadObjectV2Output) (uint64, bool) {
	crc, err := strconv.ParseUint(out.Header.Get(sdk.HeaderHashCrc64ecma), 10, 64)
	return crc, err == nil
}

func (s *Store) headObject(ctx context.Context, key string) (*sdk.HeadObjectV2Output, error) {
	opCtx, cancel := withDefaultTimeout(ctx, s.controlTimeout)
	defer cancel()
	out, err := s.Client.HeadObjectV2(opCtx, &sdk.HeadObjectV2Input{Bucket: s.Bucket, Key: key})
	if err != nil {
		if sdk.StatusCode(err) == 404 {
			return nil, storage.ErrBlobNotFound
		}
		return nil, safeError(opCtx, "head_object", err)
	}
	return out, nil
}

func (s *Store) OpenRange(ctx context.Context, key string, start, size int64) (io.ReadCloser, error) {
	end := start + size - 1
	out, err := s.Client.GetObjectV2(ctx, &sdk.GetObjectV2Input{Bucket: s.Bucket, Key: key, Range: fmt.Sprintf("bytes=%d-%d", start, end)})
	if err != nil {
		if sdk.StatusCode(err) == 404 {
			return nil, storage.ErrBlobNotFound
		}
		return nil, safeError(ctx, "read_range", err)
	}
	if out.StatusCode != 206 || !strings.HasPrefix(out.ContentRange, fmt.Sprintf("bytes %d-%d/", start, end)) {
		out.Content.Close()
		return nil, storage.ErrIntegrity
	}
	return out.Content, nil
}

func (s *Store) Append(ctx context.Context, key string, offset int64, data []byte, media string) (int64, error) {
	opCtx, cancel := withDefaultTimeout(ctx, s.uploadTimeout)
	defer cancel()
	preCRC, err := s.appendPrefixCRC(opCtx, key, offset)
	if err != nil {
		return 0, err
	}
	out, err := s.Client.AppendObjectV2(opCtx, &sdk.AppendObjectV2Input{
		Bucket: s.Bucket, Key: key, Offset: offset, Content: bytes.NewReader(data),
		ContentLength: int64(len(data)), ContentType: media, StorageClass: enum.StorageClassStandard,
		PreHashCrc64ecma: preCRC,
	})
	if err != nil {
		s.appendPoints.Delete(key)
		return 0, safeError(opCtx, "append", err)
	}
	crc := out.HashCrc64ecma
	if out.Header.Get(sdk.HeaderHashCrc64ecma) == "" {
		crc = crc64.Update(preCRC, sdk.DefaultCrcTable(), data)
	}
	s.appendPoints.Store(key, appendPoint{offset: out.NextAppendOffset, crc: crc})
	return out.NextAppendOffset, nil
}

// DeletePrefix deletes all objects whose keys begin with prefix using paginated
// ListObjectsType2 + DeleteMultiObjects calls. The prefix must be non-empty,
// end with "/", and contain no relative path segments.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) error {
	cleaned := strings.TrimPrefix(prefix, "/")
	if cleaned == "" || !strings.HasSuffix(cleaned, "/") || strings.Contains(cleaned, "..") {
		return storage.ErrInvalid
	}
	for _, seg := range strings.Split(strings.TrimSuffix(cleaned, "/"), "/") {
		if seg == "" {
			return storage.ErrInvalid
		}
	}
	timeout := s.uploadTimeout
	if timeout < 2*time.Minute {
		timeout = 2 * time.Minute
	}
	opCtx, cancel := withDefaultTimeout(ctx, timeout)
	defer cancel()

	var token string
	for {
		if err := opCtx.Err(); err != nil {
			return err
		}
		listOut, err := s.Client.ListObjectsType2(opCtx, &sdk.ListObjectsType2Input{
			Bucket:            s.Bucket,
			Prefix:            cleaned,
			ContinuationToken: token,
			MaxKeys:           1000,
		})
		if err != nil {
			if sdk.StatusCode(err) == 404 {
				break
			}
			return safeError(opCtx, "list_objects", err)
		}
		if len(listOut.Contents) > 0 {
			objs := make([]sdk.ObjectTobeDeleted, 0, len(listOut.Contents))
			for _, obj := range listOut.Contents {
				if !strings.HasPrefix(obj.Key, cleaned) {
					continue
				}
				objs = append(objs, sdk.ObjectTobeDeleted{Key: obj.Key})
			}
			if len(objs) > 0 {
				delOut, err := s.Client.DeleteMultiObjects(opCtx, &sdk.DeleteMultiObjectsInput{
					Bucket:  s.Bucket,
					Objects: objs,
					Quiet:   true,
				})
				if err != nil {
					return safeError(opCtx, "delete_multi_objects", err)
				}
				for _, obj := range objs {
					s.appendPoints.Delete(obj.Key)
				}
				for _, itemErr := range delOut.Error {
					if strings.EqualFold(itemErr.Code, "NoSuchKey") {
						continue
					}
					return &Error{Operation: "delete_multi_objects", Cause: itemErr.Code}
				}
			}
		}
		if !listOut.IsTruncated || listOut.NextContinuationToken == "" {
			break
		}
		token = listOut.NextContinuationToken
	}
	s.appendPoints.Range(func(k, _ any) bool {
		if key, ok := k.(string); ok && strings.HasPrefix(key, cleaned) {
			s.appendPoints.Delete(key)
		}
		return true
	})
	return nil
}

// TOS returns a checksum of the entire object, including the prefix already uploaded.
func (s *Store) appendPrefixCRC(ctx context.Context, key string, offset int64) (uint64, error) {
	if offset == 0 {
		return 0, nil
	}
	if value, ok := s.appendPoints.Load(key); ok {
		if point := value.(appendPoint); point.offset == offset {
			return point.crc, nil
		}
	}
	out, err := s.headObject(ctx, key)
	if errors.Is(err, storage.ErrBlobNotFound) || err == nil && out.ContentLength != offset {
		return 0, &Error{Operation: "append", Status: 409}
	}
	if err != nil {
		return 0, err
	}
	crc, ok := headChecksum(out)
	if !ok {
		return 0, storage.ErrIntegrity
	}
	return crc, nil
}

// Error deliberately omits signed requests, headers, provider messages and secrets.
type Error struct {
	Operation string
	Status    int
	Cause     string
	Err       error
}

func (e *Error) Error() string {
	if e.Status == 0 && e.Cause != "" {
		return fmt.Sprintf("TOS %s failed (transport: %s)", e.Operation, e.Cause)
	}
	return fmt.Sprintf("TOS %s failed (HTTP %d)", e.Operation, e.Status)
}

func (e *Error) HTTPStatus() int { return e.Status }

func (e *Error) Unwrap() error { return e.Err }

// TransportCause exposes the sanitized operational cause code for non-HTTP
// transport failures so diagnostic.Cause can classify them without raw strings.
func (e *Error) TransportCause() string {
	if e.Status != 0 {
		return ""
	}
	return e.Cause
}

func unwrapSDKError(err error) error {
	var clientErr *sdk.TosClientError
	if errors.As(err, &clientErr) && clientErr.Cause != nil {
		return clientErr.Cause
	}
	return err
}

func isIntegritySDKError(err error, status int) bool {
	if errors.Is(err, sdk.CrcCheckFail) {
		return true
	}
	var checksumErr *sdk.ChecksumError
	if errors.As(err, &checksumErr) {
		return true
	}
	if status == 200 && strings.Contains(err.Error(), "crc") {
		return true
	}
	return false
}

func safeError(ctx context.Context, operation string, err error) error {
	if err == nil {
		return nil
	}
	underlying := unwrapSDKError(err)
	if ctx != nil && ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(underlying, ctx.Err())) {
		return ctx.Err()
	}
	status := sdk.StatusCode(err)
	if isIntegritySDKError(err, status) {
		return storage.ErrIntegrity
	}
	if status != 0 {
		return &Error{Operation: operation, Status: status}
	}
	cause, sentinel := classifyTransportError(underlying)
	return &Error{Operation: operation, Cause: cause, Err: sentinel}
}

func classifyTransportError(err error) (string, error) {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused", syscall.ECONNREFUSED
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset", syscall.ECONNRESET
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe", syscall.EPIPE
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "unexpected_eof", io.ErrUnexpectedEOF
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return "network_timeout", run.ErrNetworkTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "network_timeout", run.ErrNetworkTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns_error", nil
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled", context.Canceled
	}
	return "tos_transport_failed", nil
}
