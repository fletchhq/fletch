package domains

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	for _, c := range []struct {
		in   string
		host string
		apex bool
	}{
		{"shop.brand.com", "shop.brand.com", false},
		{"  Shop.Brand.COM.  ", "shop.brand.com", false},
		{"brand.com", "brand.com", true},
		{"https://www.brand.com/pricing?x=1#top", "www.brand.com", false},
		{"http://brand.co.uk", "brand.co.uk", true},
		{"shop.brand.co.uk/", "shop.brand.co.uk", false},
		{"bücher.example", "xn--bcher-kva.example", true},
		{"BÜCHER.de", "xn--bcher-kva.de", true},
		{"xn--bcher-kva.example", "xn--bcher-kva.example", true},
		{"tenant.github.io", "tenant.github.io", true},
		{"a.shop.localhost", "a.shop.localhost", false},
	} {
		host, apex, err := Normalize(c.in)
		if err != nil || host != c.host || apex != c.apex {
			t.Errorf("Normalize(%q) = %q, %v, %v; want %q, %v", c.in, host, apex, err, c.host, c.apex)
		}
	}
	for _, in := range []string{
		"", "   ", "https://", "localhost", "com", "co.uk", "github.io",
		"*.brand.com", "shop.*.com",
		"10.0.0.1", "http://10.0.0.1/", "::1", "2001:db8::1", "[2001:db8::1]", "[2001:db8::1]:443",
		"brand.com:8080", "https://brand.com:443/",
		"user@brand.com", "https://user:pw@brand.com/",
		"shop..brand.com", "-shop.brand.com", "shop-.brand.com", "shop_x.brand.com", "shop brand.com",
		"x.123", "0x7f.1",
		strings.Repeat("a", 64) + ".com",
	} {
		if h, _, err := Normalize(in); !errors.Is(err, ErrInvalidHost) {
			t.Errorf("Normalize(%q) = %q, %v; want ErrInvalidHost", in, h, err)
		}
	}
}

var validHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func FuzzNormalize(f *testing.F) {
	for _, s := range []string{"shop.brand.com", "Bücher.de", "https://a.b.co.uk/x", "10.0.0.1", "[::1]:80", "*.x.com", "a..b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		h, apex, err := Normalize(in)
		if err != nil {
			return
		}
		if !validHost.MatchString(h) || len(h) > 253 {
			t.Fatalf("Normalize(%q) = %q, not a strict host", in, h)
		}
		if h2, apex2, err := Normalize(h); err != nil || h2 != h || apex2 != apex {
			t.Fatalf("Normalize is not idempotent on %q: %q, %v, %v", h, h2, apex2, err)
		}
		if got, ok := askHost(h); !ok || got != h {
			t.Fatalf("askHost(%q) = %q, %v", h, got, ok)
		}
	})
}

func TestIsUnderZone(t *testing.T) {
	for _, c := range []struct {
		host, zone string
		want       bool
	}{
		{"platform.com", "platform.com", true},
		{"a.platform.com", "Platform.com.", true},
		{"a.b.platform.com.", "platform.com", true},
		{"evilplatform.com", "platform.com", false},
		{"platform.com.evil.net", "platform.com", false},
		{"platform.com", "", false},
	} {
		if got := IsUnderZone(c.host, c.zone); got != c.want {
			t.Errorf("IsUnderZone(%q, %q) = %v", c.host, c.zone, got)
		}
	}
}

func TestGenerateToken(t *testing.T) {
	re := regexp.MustCompile(`^[a-z2-7]{26}$`)
	seen := map[string]bool{}
	for range 100 {
		tk, err := GenerateToken()
		if err != nil || !re.MatchString(tk) || seen[tk] {
			t.Fatalf("GenerateToken = %q, %v", tk, err)
		}
		seen[tk] = true
	}
}

func TestDevAlwaysVerified(t *testing.T) {
	s := DevAlwaysVerified(memStore{"shop.brand.com": {Host: "shop.brand.com", TenantID: "t1", State: StatePendingDNS}})
	ctx := context.Background()
	if d, err := s.Lookup(ctx, "shop.brand.com"); err != nil || d.State != StateActive || d.TenantID != "t1" {
		t.Errorf("stored row = %+v, %v", d, err)
	}
	if d, err := s.Lookup(ctx, "brand-a.shop.localhost"); err != nil || d.State != StateActive || d.Host != "brand-a.shop.localhost" || d.Apex {
		t.Errorf("unknown row = %+v, %v", d, err)
	}
	if _, err := s.Lookup(ctx, "localhost"); !errors.Is(err, ErrNotFound) {
		t.Errorf("single label = %v", err)
	}
	r := NewResolver(s)
	if d, err := r.Resolve(ctx, "brand.com"); err != nil || !d.Apex || !d.Serving() {
		t.Errorf("through a resolver = %+v, %v", d, err)
	}
}
