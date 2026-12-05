package fletch

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/fletchhq/fletch/devtls"
)

// devHostLabel turns a program name into one DNS label: lower-case letters,
// digits, and '-', so "Shop_App.test" serves at shop-app-test.localhost.
func devHostLabel(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	label := strings.Trim(b.String(), "-")
	if label == "" {
		return "app"
	}
	return label[:min(len(label), 63)]
}

// devHTTPS wraps ln in TLS with a leaf for <app>.localhost, its
// *.<app>.localhost subdomains, localhost, and the loopback addresses from
// the local CA store, minting it on first use. It returns the
// listener, the app's HTTPS URL, and what the dashboard shows about it.
func devHTTPS(ln net.Listener) (net.Listener, string, *devTLSInfo, error) {
	dir, err := devtls.DefaultDir()
	if err != nil {
		return nil, "", nil, err
	}
	store := devtls.NewStore(dir)
	host := devHostLabel(programName()) + ".localhost"
	hosts := []string{host, "*." + host, "localhost", "127.0.0.1", "::1"}
	if _, err := store.MintCert(hosts...); err != nil {
		return nil, "", nil, fmt.Errorf("serve --https: %w", err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return nil, "", nil, err
	}
	url := "https://" + host
	if port != "443" {
		url += ":" + port
	}
	info := &devTLSInfo{Enabled: true, Hosts: hosts, CAFile: store.CAFile()}
	return tls.NewListener(ln, store.TLSConfig(hosts...)), url, info, nil
}

var errHTTPSNeedsDev = errors.New("serve: --https is for local development; add --dev")
