package netutil

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

type stubResolver map[string][]netip.Addr

func (s stubResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := s[host]; ok {
		return addrs, nil
	}
	return nil, errors.New("not found")
}

func TestValidatePublicHTTPURL(t *testing.T) {
	blocked := []string{
		"",
		"ftp://example.com/a",
		"http://localhost/api",
		"http://127.0.0.1:8080/api",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/status",
		"http://192.168.1.1/status",
		"http://[::1]/status",
		"http://[::ffff:169.254.169.254]/meta",
		"http://[64:ff9b::169.254.169.254]/meta",
		"https://api.example.com:8443/v1",
		"https://user:pass@api.example.com/v1",
	}
	for _, raw := range blocked {
		if _, err := ValidatePublicHTTPURL(raw, DefaultMaxURLLength); !errors.Is(err, ErrBlockedTarget) {
			t.Fatalf("expected %q to be blocked, got err=%v", raw, err)
		}
	}

	allowed := []string{
		"https://api.binance.com/api/v3/ticker/price?symbol=BTCUSDT",
		"http://api.github.com/repos/foo/bar/releases/latest",
		"https://8.8.8.8:443/dns-query",
	}
	for _, raw := range allowed {
		if _, err := ValidatePublicHTTPURL(raw, DefaultMaxURLLength); err != nil {
			t.Fatalf("expected %q to be allowed, got err=%v", raw, err)
		}
	}
}

func TestResolvePublicAddrsRejectsMixedDNS(t *testing.T) {
	res := stubResolver{
		"mixed.example":  {netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("169.254.169.254")},
		"public.example": {netip.MustParseAddr("1.1.1.1")},
	}
	if _, err := ResolvePublicAddrs(context.Background(), res, "mixed.example"); !errors.Is(err, ErrBlockedTarget) {
		t.Fatalf("expected mixed DNS to be rejected, got %v", err)
	}
	addrs, err := ResolvePublicAddrs(context.Background(), res, "public.example")
	if err != nil || len(addrs) != 1 {
		t.Fatalf("expected public DNS to resolve, got addrs=%v err=%v", addrs, err)
	}
}
