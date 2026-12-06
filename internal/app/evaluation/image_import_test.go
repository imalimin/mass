package evaluation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type staticIPResolver map[string][]netip.Addr

func (r staticIPResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r[host]; ok {
		return addrs, nil
	}
	return nil, errors.New("nxdomain")
}

func TestIsPublicImageIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.0.0.1",
		"10.0.0.1",
		"100.64.0.1",
		"100.100.100.200", // Aliyun metadata
		"127.0.0.1",
		"127.255.255.254",
		"169.254.169.254", // AWS/GCP/Azure metadata
		"172.16.0.1",
		"192.0.0.1",
		"192.0.2.1",
		"192.168.1.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:100.100.100.200",
		"::ffff:10.0.0.1",
		"64:ff9b::169.254.169.254",
		"2001:db8::1",
		"2002:a00:1::1",
		"fc00::1",
		"fd12::1",
		"fe80::1",
		"ff02::1",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if isPublicImageIP(addr) {
			t.Fatalf("expected IP %s to be blocked", raw)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"47.95.164.112",
		"2606:4700:4700::1111",
		"::ffff:8.8.8.8",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if !isPublicImageIP(addr) {
			t.Fatalf("expected public IP %s to be allowed", raw)
		}
	}
}

func TestValidateImportImageURL(t *testing.T) {
	bad := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/a.png",
		"data:image/png;base64,abc",
		"https://user:pass@example.com/a.png",
		"http://localhost/a.png",
		"http://sub.localhost/a.png",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://printer.local/a.png",
		"http://127.0.0.1/a.png",
		"http://[::1]/a.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://10.0.0.5/internal.png",
		"https://example.com:8080/a.png",
		"http://example.com:6379/",
		"https://example.com/a.png\n",
	}
	for _, raw := range bad {
		if _, err := validateImportImageURL(raw); !errors.Is(err, identity.ErrInvalid) {
			t.Fatalf("expected %q to be rejected with ErrInvalid, got %v", raw, err)
		}
	}

	good := []string{
		"https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png",
		"https://example.com:443/a.png?v=1",
		"http://example.com:80/a.jpg",
	}
	for _, raw := range good {
		if _, err := validateImportImageURL(raw); err != nil {
			t.Fatalf("expected %q to be accepted, got %v", raw, err)
		}
	}
}

func TestResolvePublicImageAddrsBlocksPrivateAndMixedDNS(t *testing.T) {
	resolver := staticIPResolver{
		"public.example": {netip.MustParseAddr("47.95.164.112")},
		"mixed.example":  {netip.MustParseAddr("47.95.164.112"), netip.MustParseAddr("169.254.169.254")},
		"aliyun.meta":    {netip.MustParseAddr("100.100.100.200")},
		"v6loop.example": {netip.MustParseAddr("::1")},
		"fakeip.example": {netip.MustParseAddr("198.18.0.52")},
	}
	addrs, err := resolvePublicImageAddrs(context.Background(), resolver, "public.example")
	if err != nil || len(addrs) != 1 || addrs[0].String() != "47.95.164.112" {
		t.Fatalf("expected public.example to resolve cleanly, got %v %v", addrs, err)
	}
	for _, host := range []string{"mixed.example", "aliyun.meta", "v6loop.example", "fakeip.example", "localhost", "169.254.169.254"} {
		if _, err := resolvePublicImageAddrs(context.Background(), resolver, host); !errors.Is(err, errBlockedImageTarget) {
			t.Fatalf("expected %s to be blocked, got %v", host, err)
		}
	}
}

func TestImportImageFromURL(t *testing.T) {
	blobs := newMemoryBlobStore()
	space := storage.NewShortID()
	pngBytes := makeTestPNG(t, 48, 36)
	var httpCalls atomic.Int32

	svc := &Service{
		Blobs:  blobs,
		Prefix: "mass",
		CheckAccess: func(_ context.Context, actor, targetSpace string, _ bool) error {
			if actor == "actor-1" && targetSpace == space {
				return nil
			}
			return identity.ErrForbidden
		},
		importClient: &http.Client{
			CheckRedirect: checkImageImportRedirect,
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				switch req.URL.String() {
				case "https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"image/png"}},
						Body:       io.NopCloser(bytes.NewReader(pngBytes)),
						Request:    req,
					}, nil
				case "https://evil.example/redirect-to-metadata":
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"http://169.254.169.254/latest/meta-data/"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				case "https://evil.example/loop":
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"https://evil.example/loop"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				case "https://example.com/not-an-image":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/html"}},
						Body:       io.NopCloser(strings.NewReader("<html>hello</html>")),
						Request:    req,
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("not found")),
						Request:    req,
					}, nil
				}
			}),
		},
	}

	// Unauthorized actor must fail before making any outbound request.
	if _, err := svc.ImportImageFromURL(context.Background(), "stranger", space, "https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png"); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for stranger, got %v", err)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected 0 outbound calls for unauthorized actor, got %d", httpCalls.Load())
	}

	// Blocked SSRF target must fail before making any outbound request.
	if _, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "http://169.254.169.254/latest/meta-data/"); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for metadata IP, got %v", err)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected 0 outbound calls for blocked metadata URL, got %d", httpCalls.Load())
	}

	// Valid public PNG image is persisted into space TOS.
	img, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "https://dashscope.oss-cn-beijing.aliyuncs.com/images/tiger.png")
	if err != nil {
		t.Fatalf("ImportImageFromURL failed: %v", err)
	}
	if img.Name != "tiger.png" || img.MediaType != "image/png" || img.Width != 48 || img.Height != 36 {
		t.Fatalf("unexpected imported image metadata: %+v", img)
	}
	imgSpace, filename, mediaType, ok := ParseSpaceImageURL(img.URL)
	if !ok || imgSpace != space || mediaType != "image/png" {
		t.Fatalf("unexpected imported image URL: %s", img.URL)
	}
	if !bytes.Equal(blobs.blobs[ImageObjectKey("mass", space, filename)], pngBytes) {
		t.Fatalf("imported image bytes not stored in TOS as expected")
	}

	// Redirect to cloud metadata must be rejected without following the redirect.
	callsBefore := httpCalls.Load()
	if _, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "https://evil.example/redirect-to-metadata"); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for redirect to metadata, got %v", err)
	}
	if httpCalls.Load()-callsBefore != 1 {
		t.Fatalf("expected redirect to metadata not to be followed, got %d calls", httpCalls.Load()-callsBefore)
	}

	// Redirect loop exceeds maxImportRedirects and fails with ErrImageFetch.
	if _, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "https://evil.example/loop"); !errors.Is(err, ErrImageFetch) {
		t.Fatalf("expected ErrImageFetch for redirect loop, got %v", err)
	}

	// Non-image HTML response fails with ErrImageFetch.
	if _, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "https://example.com/not-an-image"); !errors.Is(err, ErrImageFetch) {
		t.Fatalf("expected ErrImageFetch for non-image HTML, got %v", err)
	}

	// 404 fails with ErrImageFetch.
	if _, err := svc.ImportImageFromURL(context.Background(), "actor-1", space, "https://example.com/missing.png"); !errors.Is(err, ErrImageFetch) {
		t.Fatalf("expected ErrImageFetch for 404, got %v", err)
	}
}
