package images

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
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
	return s.o.Open(ctx, key)
}

// ErrForbiddenOrigin is returned by the remote source for a URL, redirect,
// or resolved address it may not fetch.
var ErrForbiddenOrigin = errors.New("images: remote origin not allowed")

const (
	defaultRemoteTimeout = 10 * time.Second
	maxRemoteRedirects   = 3
)

type remoteSource struct {
	origins []string
	client  *http.Client
}

// RemoteSource fetches https originals from an allowlist of origins, such
// as "https://images.example.com". Plain http, other origins, redirects off
// the list, and hosts that resolve to loopback, private, link-local, or
// unspecified addresses are refused.
func RemoteSource(origins ...string) Source {
	return newRemoteSource(origins, publicOnly)
}

func newRemoteSource(origins []string, allow func(net.IP) bool) *remoteSource {
	s := &remoteSource{}
	for _, o := range origins {
		s.origins = append(s.origins, strings.TrimRight(strings.ToLower(o), "/"))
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
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: defaultRemoteTimeout,
	}
	s.client = &http.Client{
		Transport: transport,
		Timeout:   defaultRemoteTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRemoteRedirects {
				return fmt.Errorf("%w: too many redirects", ErrForbiddenOrigin)
			}
			return s.check(req.URL)
		},
	}
	return s
}

func publicOnly(ip net.IP) bool {
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified())
}

func (s *remoteSource) check(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("%w: %s is not https", ErrForbiddenOrigin, u.Redacted())
	}
	if u.User != nil {
		return fmt.Errorf("%w: URL carries credentials", ErrForbiddenOrigin)
	}
	origin := "https://" + strings.ToLower(u.Host)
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
	}
	return resp.Body, nil
}
