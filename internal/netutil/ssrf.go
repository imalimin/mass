// Package netutil provides shared SSRF-hardened outbound HTTP utilities
// (public IP validation, DNS rebinding protection, and redirect guards).
package netutil

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultMaxURLLength = 4096
	DefaultMaxRedirects = 3
	DefaultDialTimeout  = 5 * time.Second
)

var (
	// ErrBlockedTarget is returned when an outbound URL or resolved IP
	// targets a loopback, private, link-local, metadata, or non-standard port host.
	ErrBlockedTarget = errors.New("forbidden_target_host")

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

// IPResolver resolves hostnames into IP addresses (matches *net.Resolver).
type IPResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// IsPublicIP reports whether addr is a globally routable public IP address.
func IsPublicIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedIPPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// IsBlockedHostname rejects localhost and private-use DNS suffixes.
func IsBlockedHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	return false
}

// ValidatePublicHTTPURL checks URL syntax, scheme (http/https), port (80/443),
// hostname blocklist, and literal IP restrictions.
func ValidatePublicHTTPURL(rawURL string, maxLen int) (*url.URL, error) {
	if maxLen <= 0 {
		maxLen = DefaultMaxURLLength
	}
	if rawURL == "" || len(rawURL) > maxLen || !utf8.ValidString(rawURL) {
		return nil, ErrBlockedTarget
	}
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c == 0x7f {
			return nil, ErrBlockedTarget
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return nil, ErrBlockedTarget
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, ErrBlockedTarget
	}
	host := u.Hostname()
	if IsBlockedHostname(host) {
		return nil, ErrBlockedTarget
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return nil, ErrBlockedTarget
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !IsPublicIP(addr) {
			return nil, ErrBlockedTarget
		}
	}
	return u, nil
}

// ResolvePublicAddrs resolves host via resolver and rejects the entire lookup
// if ANY returned IP is non-public (defending against mixed-DNS / rebinding).
func ResolvePublicAddrs(ctx context.Context, resolver IPResolver, host string) ([]netip.Addr, error) {
	if IsBlockedHostname(host) {
		return nil, ErrBlockedTarget
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !IsPublicIP(addr) {
			return nil, ErrBlockedTarget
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
		return nil, ErrBlockedTarget
	}
	public := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if !IsPublicIP(addr) {
			return nil, ErrBlockedTarget
		}
		public = append(public, addr.Unmap())
	}
	return public, nil
}

// SafeDialContext returns a DialContext function that validates ports (80/443)
// and resolves + dials only verified public IP addresses.
func SafeDialContext(resolver IPResolver, dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: DefaultDialTimeout, KeepAlive: 15 * time.Second}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || (port != "80" && port != "443") {
			return nil, ErrBlockedTarget
		}
		addrs, err := ResolvePublicAddrs(ctx, resolver, host)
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
		return nil, ErrBlockedTarget
	}
}

// CheckSafeRedirect enforces a redirect cap, validates each redirect target
// against ValidatePublicHTTPURL, and strips Authorization/Cookie headers.
func CheckSafeRedirect(maxRedirects, maxURLLen int) func(req *http.Request, via []*http.Request) error {
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		if _, err := ValidatePublicHTTPURL(req.URL.String(), maxURLLen); err != nil {
			return ErrBlockedTarget
		}
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		return nil
	}
}

// SafeHTTPClientOptions configures NewSafeHTTPClient.
type SafeHTTPClientOptions struct {
	Resolver              IPResolver
	Timeout               time.Duration
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	MaxRedirects          int
	MaxURLLength          int
}

// NewSafeHTTPClient returns an SSRF-hardened *http.Client that disables proxies,
// validates all resolved IPs on dial, and re-checks every redirect.
func NewSafeHTTPClient(opts SafeHTTPClientOptions) *http.Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	headerTimeout := opts.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = timeout
	}
	transport := &http.Transport{
		Proxy:                 nil, // Never inherit HTTP_PROXY; always dial validated public IPs directly.
		DialContext:           SafeDialContext(opts.Resolver, &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}),
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true,
		MaxIdleConns:          0,
		TLSHandshakeTimeout:   min(5*time.Second, timeout),
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: CheckSafeRedirect(opts.MaxRedirects, opts.MaxURLLength),
	}
}
