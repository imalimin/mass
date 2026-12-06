package evaluation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	maxImportURLLength     = 4096
	maxImportRedirects     = 3
	imageImportTimeout     = 15 * time.Second
	imageImportDialTimeout = 5 * time.Second
)

var (
	errBlockedImageTarget = errors.New("blocked_image_target")

	blockedIPPrefixes = mustParsePrefixes(
		"0.0.0.0/8",       // RFC 1122 "this network"
		"10.0.0.0/8",      // RFC 1918 private
		"100.64.0.0/10",   // RFC 6598 CGNAT (includes Aliyun metadata 100.100.100.200)
		"127.0.0.0/8",     // RFC 1122 loopback
		"169.254.0.0/16",  // RFC 3927 link-local / cloud metadata 169.254.169.254
		"172.16.0.0/12",   // RFC 1918 private
		"192.0.0.0/24",    // RFC 6890 IETF protocol assignments
		"192.0.2.0/24",    // RFC 5737 TEST-NET-1
		"192.168.0.0/16",  // RFC 1918 private
		"198.18.0.0/15",   // RFC 2544 benchmarking
		"198.51.100.0/24", // RFC 5737 TEST-NET-2
		"203.0.113.0/24",  // RFC 5737 TEST-NET-3
		"224.0.0.0/4",     // RFC 5771 multicast
		"240.0.0.0/4",     // RFC 1112 reserved / broadcast
		"::/128",          // RFC 4291 unspecified
		"::1/128",         // RFC 4291 loopback
		"64:ff9b::/96",    // RFC 6052 NAT64 well-known prefix
		"64:ff9b:1::/48",  // RFC 8215 NAT64 local-use prefix
		"100::/64",        // RFC 6666 discard-only
		"2001:2::/48",     // RFC 5180 benchmarking
		"2001:db8::/32",   // RFC 3849 documentation
		"2002::/16",       // RFC 3056 6to4
		"fc00::/7",        // RFC 4193 unique local
		"fe80::/10",       // RFC 4291 link-local
		"fec0::/10",       // RFC 3879 deprecated site-local
		"ff00::/8",        // RFC 4291 multicast
	)
)

func mustParsePrefixes(raw ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, item := range raw {
		out = append(out, netip.MustParsePrefix(item))
	}
	return out
}

type ipResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func isPublicImageIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedIPPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func isBlockedImageHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	return false
}

func validateImportImageURL(rawURL string) (*url.URL, error) {
	if rawURL == "" || len(rawURL) > maxImportURLLength || !utf8.ValidString(rawURL) {
		return nil, identity.ErrInvalid
	}
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c == 0x7f {
			return nil, identity.ErrInvalid
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return nil, identity.ErrInvalid
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, identity.ErrInvalid
	}
	host := u.Hostname()
	if isBlockedImageHostname(host) {
		return nil, identity.ErrInvalid
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return nil, identity.ErrInvalid
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !isPublicImageIP(addr) {
			return nil, identity.ErrInvalid
		}
	}
	return u, nil
}

func resolvePublicImageAddrs(ctx context.Context, resolver ipResolver, host string) ([]netip.Addr, error) {
	if isBlockedImageHostname(host) {
		return nil, errBlockedImageTarget
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !isPublicImageIP(addr) {
			return nil, errBlockedImageTarget
		}
		return []netip.Addr{addr.Unmap()}, nil
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrs, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, errBlockedImageTarget
	}
	public := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if !isPublicImageIP(addr) {
			return nil, errBlockedImageTarget
		}
		public = append(public, addr.Unmap())
	}
	return public, nil
}

func safeImageDialContext(resolver ipResolver, dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: imageImportDialTimeout, KeepAlive: 15 * time.Second}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || (port != "80" && port != "443") {
			return nil, errBlockedImageTarget
		}
		addrs, err := resolvePublicImageAddrs(ctx, resolver, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, addr := range addrs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errBlockedImageTarget
	}
}

func checkImageImportRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxImportRedirects {
		return errors.New("too many redirects")
	}
	if _, err := validateImportImageURL(req.URL.String()); err != nil {
		return errBlockedImageTarget
	}
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	return nil
}

func newSafeImageHTTPClient(resolver ipResolver) *http.Client {
	transport := &http.Transport{
		Proxy:                 nil, // Never inherit HTTP_PROXY; always dial validated public IPs directly.
		DialContext:           safeImageDialContext(resolver, nil),
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true,
		MaxIdleConns:          0,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       imageImportTimeout,
		CheckRedirect: checkImageImportRedirect,
	}
}

func importImageFilename(u *url.URL, ext string) string {
	if u != nil {
		base := path.Base(u.Path)
		if base != "" && base != "." && base != "/" && len(base) <= 160 && utf8.ValidString(base) && !strings.ContainsAny(base, "/\\\r\n\x00") {
			return base
		}
	}
	return "imported-image" + ext
}

// ImportImageFromURL fetches a public HTTP(S) image using an SSRF-hardened client,
// validates/prepares it, and persists it into the space's evaluation TOS directory.
func (s *Service) ImportImageFromURL(ctx context.Context, actor, space, rawURL string) (Image, error) {
	if !storage.ValidShortID(space) {
		return Image{}, identity.ErrInvalid
	}
	if s.Blobs == nil || s.CheckAccess == nil {
		return Image{}, run.ErrUnavailable
	}
	if err := s.CheckAccess(ctx, actor, space, false); err != nil {
		return Image{}, err
	}
	parsedURL, err := validateImportImageURL(rawURL)
	if err != nil {
		return Image{}, identity.ErrInvalid
	}

	reqCtx, cancel := context.WithTimeout(ctx, imageImportTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return Image{}, identity.ErrInvalid
	}
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/gif,image/*;q=0.8")
	req.Header.Set("User-Agent", "MASS-Evaluation-ImageImporter/1.0")

	client := s.importClient
	if client == nil {
		client = newSafeImageHTTPClient(nil)
	}
	resp, err := client.Do(req)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("evaluation image import failed", "space_id", space, "host", parsedURL.Hostname(), "error", err)
		}
		if errors.Is(err, errBlockedImageTarget) {
			return Image{}, identity.ErrInvalid
		}
		return Image{}, ErrImageFetch
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if s.Logger != nil {
			s.Logger.Warn("evaluation image import rejected status", "space_id", space, "host", parsedURL.Hostname(), "status", resp.StatusCode)
		}
		return Image{}, ErrImageFetch
	}
	if resp.ContentLength > run.MaxImageUploadBytes {
		return Image{}, ErrImageFetch
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, run.MaxImageUploadBytes+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > run.MaxImageUploadBytes {
		return Image{}, ErrImageFetch
	}
	detected, ext, _, _, err := run.InspectImageWithLimit(raw, run.MaxImageUploadBytes)
	if err != nil {
		return Image{}, ErrImageFetch
	}
	finalURL := parsedURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	filename := importImageFilename(finalURL, ext)
	return s.UploadImage(ctx, actor, space, filename, detected, bytes.NewReader(raw))
}
