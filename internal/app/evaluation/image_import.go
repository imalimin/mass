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
	"github.com/imalimin/mass/internal/netutil"
)

const (
	maxImportURLLength     = 4096
	maxImportRedirects     = 3
	imageImportTimeout     = 15 * time.Second
	imageImportDialTimeout = 5 * time.Second
)

var errBlockedImageTarget = netutil.ErrBlockedTarget

type ipResolver = netutil.IPResolver

func isPublicImageIP(addr netip.Addr) bool {
	return netutil.IsPublicIP(addr)
}

func isBlockedImageHostname(host string) bool {
	return netutil.IsBlockedHostname(host)
}

func validateImportImageURL(rawURL string) (*url.URL, error) {
	u, err := netutil.ValidatePublicHTTPURL(rawURL, maxImportURLLength)
	if err != nil {
		return nil, identity.ErrInvalid
	}
	return u, nil
}

func resolvePublicImageAddrs(ctx context.Context, resolver ipResolver, host string) ([]netip.Addr, error) {
	return netutil.ResolvePublicAddrs(ctx, resolver, host)
}

func safeImageDialContext(resolver ipResolver, dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: imageImportDialTimeout, KeepAlive: 15 * time.Second}
	}
	return netutil.SafeDialContext(resolver, dialer)
}

func checkImageImportRedirect(req *http.Request, via []*http.Request) error {
	return netutil.CheckSafeRedirect(maxImportRedirects, maxImportURLLength)(req, via)
}

func newSafeImageHTTPClient(resolver ipResolver) *http.Client {
	return netutil.NewSafeHTTPClient(netutil.SafeHTTPClientOptions{
		Resolver:              resolver,
		Timeout:               imageImportTimeout,
		DialTimeout:           imageImportDialTimeout,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxRedirects:          maxImportRedirects,
		MaxURLLength:          maxImportURLLength,
	})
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
