package images

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

type staticSource struct{ fsys fs.FS }

// StaticSource opens repo images by their path inside fsys, which is the
// assets/img directory (os.DirFS in dev, an embed.FS in production).
func StaticSource(fsys fs.FS) Source { return staticSource{fsys} }

func (s staticSource) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(key) || key == "." {
		return nil, fmt.Errorf("%w: invalid static path %q", ErrNotFound, key)
	}
	f, err := s.fsys.Open(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return f, err
}

// Opener is the one method of storage.Store the image pipeline needs. It is
// declared here so images imports nothing from the storage module.
type Opener interface {
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

type storageSource struct{ o Opener }

// StorageSource reads uploads from the storage subsystem.
func StorageSource(o Opener) Source { return storageSource{o} }

func (s storageSource) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == "" {
		return nil, fmt.Errorf("%w: empty storage key", ErrNotFound)
	}
	rc, err := s.o.Open(ctx, key)
	if err != nil && isNotFound(err) {
		return nil, fmt.Errorf("%w: %s: %w", ErrNotFound, key, err)
	}
	return rc, err
}

// isNotFound reports whether a store error means the object does not exist.
// images cannot import storage, so storage.ErrNotFound is matched by its
// message, next to fs.ErrNotExist.
func isNotFound(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e.Error() == "storage: not found" {
			return true
		}
	}
	return false
}

// ErrForbiddenOrigin is returned by the remote source for a URL, redirect,
// or resolved address it may not fetch.
var ErrForbiddenOrigin = errors.New("images: remote origin not allowed")

const (
	defaultRemoteTimeout = 10 * time.Second
	maxRemoteRedirects   = 3
	maxRemoteHeaderBytes = 64 << 10
)

type remoteSource struct {
	origins  []string
	maxBytes int64
	client   *http.Client
}

// RemoteSource fetches https originals from an allowlist of origins, such
// as "https://images.example.com". Plain http, other origins, URLs with
// credentials, more than three redirects, a redirect hop off the list, and
// hosts that resolve to a non-public address (loopback, private, link-local,
// CGNAT, ULA, documentation, reserved, and IPv6 transition ranges that embed
// one) are refused. Addresses are checked when the connection is dialed, so a
// DNS answer that changes after the URL check cannot reach an internal host.
// A fetch is bounded to 10 seconds and 50 MiB.
func RemoteSource(origins ...string) Source {
	return newRemoteSource(origins, publicOnly)
}

func newRemoteSource(origins []string, allow func(net.IP) bool) *remoteSource {
	s := &remoteSource{maxBytes: defaultMaxBytes}
	for _, o := range origins {
		if u, err := url.Parse(strings.TrimSpace(o)); err == nil && u.Scheme == "https" && u.Host != "" {
			s.origins = append(s.origins, originOf(u))
		}
	}
	dialer := &net.Dialer{
		Timeout: defaultRemoteTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || !allow(ip) {
				return fmt.Errorf("%w: %s is not a public address", ErrForbiddenOrigin, host)
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    defaultRemoteTimeout,
		ResponseHeaderTimeout:  defaultRemoteTimeout,
		MaxResponseHeaderBytes: maxRemoteHeaderBytes,
		IdleConnTimeout:        90 * time.Second,
	}
	s.client = &http.Client{
		Transport: transport,
		Timeout:   defaultRemoteTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRemoteRedirects {
				return fmt.Errorf("%w: more than %d redirects", ErrForbiddenOrigin, maxRemoteRedirects)
			}
			return s.check(req.URL)
		},
	}
	return s
}

// originOf is "https://host[:port]" in lower case, without the default port.
func originOf(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if p := u.Port(); p == "443" {
		host = strings.TrimSuffix(host, ":443")
	}
	return u.Scheme + "://" + host
}

var nonPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "100::/64", "2001::/32", "2001:2::/48", "2001:db8::/32", "3fff::/20",
		"5f00::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

var (
	nat64          = netip.MustParsePrefix("64:ff9b::/96")
	localNAT64     = netip.MustParsePrefix("64:ff9b:1::/48")
	ipv4Compatible = netip.MustParsePrefix("::/96")
	sixToFour      = netip.MustParsePrefix("2002::/16")
)

// publicOnly reports whether ip is a globally routable unicast address. An
// IPv6 address that embeds an IPv4 one (mapped, NAT64, 6to4) is judged by the
// embedded address.
func publicOnly(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if addr.Is6() {
		b := addr.As16()
		switch {
		case nat64.Contains(addr), ipv4Compatible.Contains(addr):
			return publicOnly(net.IP(b[12:16]))
		case localNAT64.Contains(addr):
			return false
		case sixToFour.Contains(addr):
			return publicOnly(net.IP(b[2:6]))
		}
	}
	for _, p := range nonPublic {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

func (s *remoteSource) check(u *url.URL) error {
	if u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%w: %s is not an https URL", ErrForbiddenOrigin, u.Redacted())
	}
	if u.User != nil {
		return fmt.Errorf("%w: URL carries credentials", ErrForbiddenOrigin)
	}
	origin := originOf(u)
	if !slices.Contains(s.origins, origin) {
		return fmt.Errorf("%w: %s", ErrForbiddenOrigin, origin)
	}
	return nil
}

func (s *remoteSource) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	u, err := url.Parse(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbiddenOrigin, err)
	}
	if err := s.check(u); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrNotFound, u.Redacted())
	case resp.StatusCode != http.StatusOK:
		resp.Body.Close()
		return nil, fmt.Errorf("images: fetching %s: %s", u.Redacted(), resp.Status)
	case resp.ContentLength > s.maxBytes:
		resp.Body.Close()
		return nil, fmt.Errorf("%w: %s is %d bytes, over the %d byte limit", ErrTooLarge, u.Redacted(), resp.ContentLength, s.maxBytes)
	}
	return cappedBody{&limitedReader{r: resp.Body, n: s.maxBytes}, resp.Body}, nil
}

type cappedBody struct {
	io.Reader
	io.Closer
}
