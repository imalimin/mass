package tos

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	sdk "github.com/volcengine/ve-tos-golang-sdk/v2/tos"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestStore(t *testing.T, opts Options, rt http.RoundTripper) *Store {
	t.Helper()
	store, err := NewWithOptions("https://tos-cn-beijing.volces.com", "cn-beijing", "test-bucket", "ak", "sk", opts)
	if err != nil {
		t.Fatalf("NewWithOptions failed: %v", err)
	}
	store.Client.SetHTTPTransport(rt)
	return store
}

func makeResponse(status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestObjectChecksumReadsHEADMetadata(t *testing.T) {
	for _, tc := range []struct {
		header string
		crc    uint64
		known  bool
	}{
		{header: "18446744073709551615", crc: ^uint64(0), known: true},
		{header: "0", known: true},
		{},
	} {
		store := newTestStore(t, DefaultOptions(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodHead {
				t.Fatalf("request method = %s", req.Method)
			}
			return makeResponse(http.StatusOK, "", map[string]string{
				"Content-Length": "219", sdk.HeaderHashCrc64ecma: tc.header,
			}), nil
		}))
		size, crc, known, err := store.ObjectChecksum(t.Context(), "session.jsonl")
		if err != nil || size != 219 || crc != tc.crc || known != tc.known {
			t.Fatalf("HEAD %q: size=%d crc=%d known=%v err=%v", tc.header, size, crc, known, err)
		}
	}
}

func TestAppendVerifiesChecksumOfEntireObject(t *testing.T) {
	var object []byte
	var heads int
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodHead:
			if strings.HasSuffix(req.URL.Path, "/session.jsonl") {
				heads++
			}
		case http.MethodPost:
			if offset := req.URL.Query().Get("offset"); offset != strconv.Itoa(len(object)) {
				t.Fatalf("append offset = %q, want %d", offset, len(object))
			}
			delta, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			object = append(object, delta...)
		default:
			t.Fatalf("unexpected request method %s", req.Method)
		}
		return makeResponse(http.StatusOK, "", map[string]string{
			"Content-Length":           strconv.Itoa(len(object)),
			sdk.HeaderNextAppendOffset: strconv.Itoa(len(object)),
			sdk.HeaderHashCrc64ecma:    strconv.FormatUint(crc64.Checksum(object, sdk.DefaultCrcTable()), 10),
		}), nil
	})
	const key = "session.jsonl"
	ctx := t.Context()
	writer := newTestStore(t, DefaultOptions(), transport)
	var offset int64
	appendRecord := func(store *Store, text string) {
		t.Helper()
		next, err := store.Append(ctx, key, offset, []byte(text), "application/x-ndjson")
		if err != nil || next != offset+int64(len(text)) {
			t.Fatalf("append at %d: next=%d err=%v", offset, next, err)
		}
		offset = next
	}
	appendRecord(writer, "{\"seq\":1}\n")
	appendRecord(writer, "{\"seq\":2}\n")
	if heads != 0 {
		t.Fatalf("consecutive append made %d HEAD requests", heads)
	}
	restarted := newTestStore(t, DefaultOptions(), transport)
	if size, err := restarted.Size(ctx, key); err != nil || size != offset {
		t.Fatalf("restart at %d: size=%d err=%v", offset, size, err)
	}
	appendRecord(restarted, "{\"seq\":3}\n")
	if heads != 1 {
		t.Fatalf("append after offset reconciliation made %d HEAD requests, want one", heads)
	}
	appendRecord(newTestStore(t, DefaultOptions(), transport), "{\"seq\":4}\n")
	if heads != 2 || string(object) != "{\"seq\":1}\n{\"seq\":2}\n{\"seq\":3}\n{\"seq\":4}\n" {
		t.Fatalf("cold append: HEADs=%d, object=%q", heads, object)
	}
}

func TestSafeErrorClassificationAndSanitization(t *testing.T) {
	urlWrapped := func(inner error) error {
		return &sdk.TosClientError{
			TosError: sdk.TosError{
				Message:    "Put https://secret-bucket.tos-internal.local/obj?X-Tos-Signature=secret: " + inner.Error(),
				RequestUrl: "https://secret-bucket.tos-internal.local/obj?X-Tos-Signature=secret",
			},
			Cause: &url.Error{Op: "Put", URL: "https://secret-bucket.tos-internal.local/obj?X-Tos-Signature=secret", Err: inner},
		}
	}

	cases := []struct {
		name         string
		ctx          context.Context
		err          error
		wantSentinel error
		wantCause    string
		wantStatus   int
	}{
		{
			name:         "socket read/write deadline exceeded",
			ctx:          context.Background(),
			err:          urlWrapped(&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}),
			wantSentinel: run.ErrNetworkTimeout,
			wantCause:    "network_timeout",
		},
		{
			name:         "connection reset",
			ctx:          context.Background(),
			err:          urlWrapped(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}),
			wantSentinel: syscall.ECONNRESET,
			wantCause:    "connection_reset",
		},
		{
			name:         "connection refused",
			ctx:          context.Background(),
			err:          urlWrapped(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}),
			wantSentinel: syscall.ECONNREFUSED,
			wantCause:    "connection_refused",
		},
		{
			name:         "broken pipe",
			ctx:          context.Background(),
			err:          urlWrapped(&net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}),
			wantSentinel: syscall.EPIPE,
			wantCause:    "broken_pipe",
		},
		{
			name:         "unexpected eof",
			ctx:          context.Background(),
			err:          urlWrapped(io.ErrUnexpectedEOF),
			wantSentinel: io.ErrUnexpectedEOF,
			wantCause:    "unexpected_eof",
		},
		{
			name:         "plain eof mapped to unexpected eof",
			ctx:          context.Background(),
			err:          urlWrapped(io.EOF),
			wantSentinel: io.ErrUnexpectedEOF,
			wantCause:    "unexpected_eof",
		},
		{
			name:      "dns lookup error",
			ctx:       context.Background(),
			err:       urlWrapped(&net.DNSError{Err: "no such host", Name: "secret-bucket.tos-internal.local"}),
			wantCause: "dns_error",
		},
		{
			name:         "dns timeout mapped to network timeout",
			ctx:          context.Background(),
			err:          urlWrapped(&net.DNSError{Err: "i/o timeout", Name: "secret-bucket.tos-internal.local", IsTimeout: true}),
			wantSentinel: run.ErrNetworkTimeout,
			wantCause:    "network_timeout",
		},
		{
			name:       "http 412 status",
			ctx:        context.Background(),
			err:        &sdk.TosServerError{RequestInfo: sdk.RequestInfo{StatusCode: 412}},
			wantCause:  "http_412",
			wantStatus: 412,
		},
		{
			name:         "crc64 mismatch mapped to integrity",
			ctx:          context.Background(),
			err:          &sdk.TosServerError{TosError: sdk.TosError{Message: "tos: crc64 check failed"}, RequestInfo: sdk.RequestInfo{StatusCode: 200}},
			wantSentinel: storage.ErrIntegrity,
			wantCause:    "content_unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := safeError(tc.ctx, "upload", tc.err)
			if got == nil {
				t.Fatalf("expected error, got nil")
			}
			if strings.Contains(got.Error(), "secret-bucket") || strings.Contains(got.Error(), "X-Tos-Signature") {
				t.Fatalf("error leaked sensitive info: %q", got.Error())
			}
			if tc.wantSentinel != nil && !errors.Is(got, tc.wantSentinel) {
				t.Fatalf("errors.Is(%v, %v) = false", got, tc.wantSentinel)
			}
			if cause := diagnostic.Cause(got); cause != tc.wantCause {
				t.Fatalf("diagnostic.Cause = %q, want %q (err=%v)", cause, tc.wantCause, got)
			}
			if tc.wantStatus != 0 {
				var httpErr interface{ HTTPStatus() int }
				if !errors.As(got, &httpErr) || httpErr.HTTPStatus() != tc.wantStatus {
					t.Fatalf("HTTPStatus = %v, want %d", got, tc.wantStatus)
				}
			}
		})
	}

	t.Run("caller context deadline sanitized", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		got := safeError(ctx, "upload", urlWrapped(context.DeadlineExceeded))
		if !errors.Is(got, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", got)
		}
		if strings.Contains(got.Error(), "secret-bucket") {
			t.Fatalf("leaked URL in context error: %q", got.Error())
		}
	})
}

func TestPutNewWithMD5RetriesSeekableContextReader(t *testing.T) {
	payload := []byte("hello world repeatable upload body")
	sum := md5.Sum(payload)
	wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
	wantCRC := crc64.Checksum(payload, sdk.DefaultCrcTable())

	f, err := os.CreateTemp(t.TempDir(), "put-*")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.Write(payload); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek temp file: %v", err)
	}
	defer f.Close()

	var attempts atomic.Int32
	store := newTestStore(t, DefaultOptions(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			return nil, readErr
		}
		if !bytes.Equal(body, payload) {
			t.Errorf("attempt %d: body len=%d, want %d", n, len(body), len(payload))
		}
		if got := r.Header.Get("Content-MD5"); got != wantMD5 {
			t.Errorf("attempt %d: Content-MD5=%q, want %q", n, got, wantMD5)
		}
		if got := r.Header.Get("X-Tos-Forbid-Overwrite"); got != "true" {
			t.Errorf("attempt %d: X-Tos-Forbid-Overwrite=%q, want true", n, got)
		}
		if n == 1 {
			return makeResponse(503, `{"Code":"ServiceUnavailable","Message":"retry"}`, nil), nil
		}
		return makeResponse(200, "", map[string]string{
			"ETag":                 `"etag-1"`,
			"X-Tos-Hash-Crc64ecma": strconv.FormatUint(wantCRC, 10),
		}), nil
	}))

	ctx := context.Background()
	info, err := store.PutNewWithMD5(ctx, "k/obj", storage.ContextReadSeeker{Context: ctx, Source: f}, int64(len(payload)), "application/octet-stream", wantMD5)
	if err != nil {
		t.Fatalf("PutNewWithMD5 failed: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if info.ETag != `"etag-1"` {
		t.Fatalf("ETag = %q, want %q", info.ETag, `"etag-1"`)
	}
}

func TestPutMultipartUploadSuccessAndCRCValidation(t *testing.T) {
	partSize := int64(MinMultipartPartSize)
	totalSize := partSize*2 + 1024 // 3 parts: 5 MiB, 5 MiB, 1 KiB
	data := make([]byte, totalSize)
	for i := range data {
		data[i] = byte((i*31 + 7) % 251)
	}
	fullCRC := crc64.Checksum(data, sdk.DefaultCrcTable())

	f, err := os.CreateTemp(t.TempDir(), "mp-*")
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek temp file: %v", err)
	}
	defer f.Close()

	var (
		mu             sync.Mutex
		created        bool
		completed      bool
		aborted        bool
		receivedParts  = map[int][]byte{}
		receivedMD5s   = map[int]string{}
		tamperFinalCRC bool
	)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			if got := r.Header.Get("X-Tos-Forbid-Overwrite"); got != "true" {
				t.Errorf("CreateMultipart ForbidOverwrite=%q, want true", got)
			}
			mu.Lock()
			created = true
			mu.Unlock()
			return makeResponse(200, `{"Bucket":"test-bucket","Key":"k/large","UploadId":"uid-1"}`, nil), nil

		case r.Method == http.MethodPut && q.Get("uploadId") == "uid-1":
			partNum, _ := strconv.Atoi(q.Get("partNumber"))
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			partSum := md5.Sum(body)
			wantMD5 := base64.StdEncoding.EncodeToString(partSum[:])
			partCRC := crc64.Checksum(body, sdk.DefaultCrcTable())
			mu.Lock()
			receivedParts[partNum] = body
			receivedMD5s[partNum] = r.Header.Get("Content-MD5")
			mu.Unlock()
			if r.Header.Get("Content-MD5") != wantMD5 {
				return makeResponse(400, `{"Code":"InvalidDigest","Message":"bad md5"}`, nil), nil
			}
			return makeResponse(200, "", map[string]string{
				"ETag":                 fmt.Sprintf(`"part-%d"`, partNum),
				"X-Tos-Hash-Crc64ecma": strconv.FormatUint(partCRC, 10),
			}), nil

		case r.Method == http.MethodPost && q.Get("uploadId") == "uid-1":
			if got := r.Header.Get("X-Tos-Forbid-Overwrite"); got != "true" {
				t.Errorf("CompleteMultipart ForbidOverwrite=%q, want true", got)
			}
			var reqBody struct {
				Parts []struct {
					PartNumber int    `json:"PartNumber"`
					ETag       string `json:"ETag"`
				} `json:"Parts"`
			}
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &reqBody); err != nil {
				t.Errorf("unmarshal complete body: %v", err)
			}
			if len(reqBody.Parts) != 3 {
				t.Errorf("complete parts=%d, want 3", len(reqBody.Parts))
			}
			mu.Lock()
			completed = true
			respCRC := fullCRC
			if tamperFinalCRC {
				respCRC ^= 1
			}
			mu.Unlock()
			return makeResponse(200, `{"Bucket":"test-bucket","Key":"k/large","ETag":"\"mp-etag\""}`, map[string]string{
				"X-Tos-Hash-Crc64ecma": strconv.FormatUint(respCRC, 10),
			}), nil

		case r.Method == http.MethodDelete && q.Get("uploadId") == "uid-1":
			mu.Lock()
			aborted = true
			mu.Unlock()
			return makeResponse(204, "", nil), nil

		default:
			return makeResponse(500, fmt.Sprintf("unexpected %s %s", r.Method, r.URL.String()), nil), nil
		}
	})

	opts := DefaultOptions()
	opts.MultipartThreshold = partSize * 2
	opts.MultipartPartSize = partSize
	opts.MultipartConcurrency = 3
	store := newTestStore(t, opts, rt)

	ctx := context.Background()
	info, err := store.PutNewWithMD5(ctx, "k/large", storage.ContextReadSeeker{Context: ctx, Source: f}, totalSize, "application/gzip", "")
	if err != nil {
		t.Fatalf("multipart PutNewWithMD5 failed: %v", err)
	}
	if !created || !completed || aborted {
		t.Fatalf("created=%v completed=%v aborted=%v", created, completed, aborted)
	}
	if info.ETag != `"mp-etag"` {
		t.Fatalf("ETag=%q, want %q", info.ETag, `"mp-etag"`)
	}
	rebuilt := append(append([]byte{}, receivedParts[1]...), receivedParts[2]...)
	rebuilt = append(rebuilt, receivedParts[3]...)
	if !bytes.Equal(rebuilt, data) {
		t.Fatalf("rebuilt multipart bytes mismatch")
	}

	// Verify combined CRC64 mismatch is caught as storage.ErrIntegrity.
	tamperFinalCRC = true
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek: %v", err)
	}
	_, err = store.PutNewWithMD5(ctx, "k/large", storage.ContextReadSeeker{Context: ctx, Source: f}, totalSize, "application/gzip", "")
	if !errors.Is(err, storage.ErrIntegrity) {
		t.Fatalf("expected storage.ErrIntegrity on combined CRC mismatch, got %v", err)
	}
}

func TestPutMultipartAbortsOnPartFailureAndFailsFastOn412(t *testing.T) {
	partSize := int64(MinMultipartPartSize)
	totalSize := partSize * 2
	data := bytes.Repeat([]byte("a"), int(totalSize))

	t.Run("aborts upload on part failure", func(t *testing.T) {
		var aborted atomic.Bool
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			switch {
			case r.Method == http.MethodPost && q.Has("uploads"):
				return makeResponse(200, `{"Bucket":"test-bucket","Key":"k/fail","UploadId":"uid-abort"}`, nil), nil
			case r.Method == http.MethodPut && q.Get("uploadId") == "uid-abort":
				return makeResponse(403, `{"Code":"AccessDenied","Message":"denied"}`, nil), nil
			case r.Method == http.MethodDelete && q.Get("uploadId") == "uid-abort":
				aborted.Store(true)
				return makeResponse(204, "", nil), nil
			default:
				return makeResponse(500, "unexpected", nil), nil
			}
		})
		opts := DefaultOptions()
		opts.MaxRetries = 0
		opts.MultipartThreshold = partSize * 2
		opts.MultipartPartSize = partSize
		store := newTestStore(t, opts, rt)

		_, err := store.PutNew(context.Background(), "k/fail", bytes.NewReader(data), totalSize, "application/gzip")
		if err == nil {
			t.Fatalf("expected error")
		}
		if !aborted.Load() {
			t.Fatalf("expected AbortMultipartUpload to be called on part failure")
		}
		if cause := diagnostic.Cause(err); cause != "http_403" {
			t.Fatalf("cause = %q, want http_403", cause)
		}
	})

	t.Run("412 on create fails fast with zero part uploads", func(t *testing.T) {
		var partUploads atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			if r.Method == http.MethodPost && q.Has("uploads") {
				return makeResponse(412, `{"Code":"PreconditionFailed","Message":"exists"}`, nil), nil
			}
			if r.Method == http.MethodPut {
				partUploads.Add(1)
			}
			return makeResponse(500, "unexpected", nil), nil
		})
		opts := DefaultOptions()
		opts.MultipartThreshold = partSize * 2
		opts.MultipartPartSize = partSize
		store := newTestStore(t, opts, rt)

		_, err := store.PutNew(context.Background(), "k/exists", bytes.NewReader(data), totalSize, "application/gzip")
		if err == nil {
			t.Fatalf("expected 412 error")
		}
		if partUploads.Load() != 0 {
			t.Fatalf("partUploads = %d, want 0", partUploads.Load())
		}
		if cause := diagnostic.Cause(err); cause != "http_412" {
			t.Fatalf("cause = %q, want http_412", cause)
		}
	})
}

func TestDeletePrefixPaginatedAndValidation(t *testing.T) {
	t.Run("rejects unsafe prefixes", func(t *testing.T) {
		store := newTestStore(t, DefaultOptions(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Fatalf("unexpected network call for invalid prefix: %s %s", r.Method, r.URL.String())
			return nil, nil
		}))
		for _, bad := range []string{"", "/", "mass/sp/sessions/sid", "mass/../sessions/sid/", "mass//sessions/sid/"} {
			if err := store.DeletePrefix(context.Background(), bad); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("DeletePrefix(%q) = %v, want storage.ErrInvalid", bad, err)
			}
		}
	})

	t.Run("paginates ListObjectsType2 and batch-deletes all matching keys", func(t *testing.T) {
		var listCalls int
		var deletedKeys []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			switch {
			case r.Method == http.MethodGet && q.Get("list-type") == "2":
				listCalls++
				if got := q.Get("prefix"); got != "mass/sp1/sessions/sess1/" {
					t.Fatalf("prefix = %q", got)
				}
				if listCalls == 1 {
					return makeResponse(200, `{
						"Name":"test-bucket",
						"Prefix":"mass/sp1/sessions/sess1/",
						"IsTruncated":true,
						"NextContinuationToken":"tok-2",
						"Contents":[
							{"Key":"mass/sp1/sessions/sess1/session.jsonl"},
							{"Key":"mass/sp1/sessions/sess1/knowledge/MEMORY.md"}
						]
					}`, nil), nil
				}
				if got := q.Get("continuation-token"); got != "tok-2" {
					t.Fatalf("continuation-token = %q, want tok-2", got)
				}
				return makeResponse(200, `{
					"Name":"test-bucket",
					"Prefix":"mass/sp1/sessions/sess1/",
					"IsTruncated":false,
					"Contents":[
						{"Key":"mass/sp1/sessions/sess1/workspace/snap1.tar.gz"}
					]
				}`, nil), nil
			case r.Method == http.MethodPost && q.Has("delete"):
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				var req struct {
					Objects []struct {
						Key string `json:"Key"`
					} `json:"Objects"`
					Quiet bool `json:"Quiet"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Fatalf("decode delete body: %v", err)
				}
				if !req.Quiet {
					t.Fatalf("expected Quiet=true on DeleteMultiObjects")
				}
				for _, o := range req.Objects {
					deletedKeys = append(deletedKeys, o.Key)
				}
				return makeResponse(200, `{}`, nil), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		})
		opts := DefaultOptions()
		opts.MaxRetries = 0
		store := newTestStore(t, opts, rt)
		store.appendPoints.Store("mass/sp1/sessions/sess1/session.jsonl", appendPoint{offset: 128, crc: 42})
		store.appendPoints.Store("mass/sp1/sessions/other/session.jsonl", appendPoint{offset: 64, crc: 9})

		if err := store.DeletePrefix(context.Background(), "mass/sp1/sessions/sess1/"); err != nil {
			t.Fatalf("DeletePrefix failed: %v", err)
		}
		if listCalls != 2 {
			t.Fatalf("listCalls = %d, want 2", listCalls)
		}
		want := []string{
			"mass/sp1/sessions/sess1/session.jsonl",
			"mass/sp1/sessions/sess1/knowledge/MEMORY.md",
			"mass/sp1/sessions/sess1/workspace/snap1.tar.gz",
		}
		if fmt.Sprint(deletedKeys) != fmt.Sprint(want) {
			t.Fatalf("deletedKeys = %v, want %v", deletedKeys, want)
		}
		if _, ok := store.appendPoints.Load("mass/sp1/sessions/sess1/session.jsonl"); ok {
			t.Fatalf("expected deleted session appendPoint to be evicted")
		}
		if _, ok := store.appendPoints.Load("mass/sp1/sessions/other/session.jsonl"); !ok {
			t.Fatalf("unrelated session appendPoint should remain cached")
		}
	})

	t.Run("surfaces DeleteMultiObjects item errors", func(t *testing.T) {
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query()
			if r.Method == http.MethodGet && q.Get("list-type") == "2" {
				return makeResponse(200, `{"IsTruncated":false,"Contents":[{"Key":"mass/sp1/sessions/sess1/session.jsonl"}]}`, nil), nil
			}
			if r.Method == http.MethodPost && q.Has("delete") {
				return makeResponse(200, `{"Error":[{"Key":"mass/sp1/sessions/sess1/session.jsonl","Code":"AccessDenied","Message":"denied"}]}`, nil), nil
			}
			return makeResponse(500, "unexpected", nil), nil
		})
		opts := DefaultOptions()
		opts.MaxRetries = 0
		store := newTestStore(t, opts, rt)

		err := store.DeletePrefix(context.Background(), "mass/sp1/sessions/sess1/")
		if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
			t.Fatalf("DeletePrefix err = %v, want AccessDenied", err)
		}
	})
}
