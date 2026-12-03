package devtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// leafValidity keeps leaves, with their hour of backdating, a few days
// inside the 398-day limit browsers and macOS apply to server certificates,
// so clock skew cannot push one over; renewBefore re-mints a leaf that is
// close to expiry.
const (
	leafValidity = 395 * 24 * time.Hour
	renewBefore  = 30 * 24 * time.Hour
)

// AppHosts are the names a leaf for app covers: app.localhost and its
// subdomains, app.test and its subdomains, localhost, and the loopback
// addresses.
func AppHosts(app string) []string {
	return []string{app + ".localhost", "*." + app + ".localhost", app + ".test", "*." + app + ".test", "localhost", "127.0.0.1", "::1"}
}

// normalizeHosts lower-cases hosts, drops duplicates and empties, and
// sorts them, so one set of names maps to one cache entry.
func normalizeHosts(hosts []string) ([]string, error) {
	var out []string
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if h == "" || slices.Contains(out, h) {
			continue
		}
		if net.ParseIP(h) == nil && !validHostPattern(h) {
			return nil, fmt.Errorf("devtls: %q is not a host name", h)
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, errors.New("devtls: a certificate needs at least one host")
	}
	slices.Sort(out)
	return out, nil
}

// validHostPattern accepts a DNS name whose labels are letters, digits, and
// '-', with an optional leading "*." wildcard.
func validHostPattern(h string) bool {
	h = strings.TrimPrefix(h, "*.")
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func cacheKey(hosts []string) string {
	sum := sha256.Sum256([]byte(strings.Join(hosts, ",")))
	return hex.EncodeToString(sum[:8])
}

// MintCert returns a leaf certificate for hosts signed by the CA, from the
// in-memory cache, then certs/ on disk, else newly minted and saved. A
// cached leaf is replaced when it is near expiry or was signed by another
// CA.
func (s *Store) MintCert(hosts ...string) (*tls.Certificate, error) {
	hosts, err := normalizeHosts(hosts)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ca, err := s.ensureCALocked()
	if err != nil {
		return nil, err
	}
	key := cacheKey(hosts)
	if c := s.leaves[key]; c != nil && s.fresh(c.Leaf, ca) {
		return c, nil
	}
	file := filepath.Join(s.Dir, "certs", key+".pem")
	if b, err := os.ReadFile(file); err == nil {
		if c, err := tls.X509KeyPair(b, b); err == nil && s.fresh(c.Leaf, ca) {
			s.cache(key, &c)
			return &c, nil
		}
	}
	c, pemBytes, err := s.mintLocked(hosts)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(file, pemBytes, 0o600); err != nil {
		return nil, err
	}
	s.cache(key, c)
	return c, nil
}

func (s *Store) cache(key string, c *tls.Certificate) {
	if s.leaves == nil {
		s.leaves = map[string]*tls.Certificate{}
	}
	s.leaves[key] = c
}

func (s *Store) fresh(leaf, ca *x509.Certificate) bool {
	return leaf != nil && leaf.CheckSignatureFrom(ca) == nil && s.now().Add(renewBefore).Before(leaf.NotAfter)
}

func (s *Store) mintLocked(hosts []string) (*tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{Organization: []string{"Fletch development certificate"}, CommonName: hosts[0]},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(leafValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, s.ca, &key.PublicKey, s.caKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	pemBytes := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})...)
	c, err := tls.X509KeyPair(pemBytes, pemBytes)
	if err != nil {
		return nil, nil, err
	}
	return &c, pemBytes, nil
}

// TLSConfig serves a leaf for each TLS server name: the defaultHosts leaf
// when a client sends none or a name it covers, else a leaf minted for that
// name. It mints only for localhost, *.localhost, *.test, loopback
// addresses, and names that defaultHosts covers, so a stray client cannot
// fill the store.
func (s *Store) TLSConfig(defaultHosts ...string) *tls.Config {
	return s.tlsConfig(mintable, defaultHosts)
}

// tlsConfig is TLSConfig minting for the names allow accepts.
func (s *Store) tlsConfig(allow func(name string) bool, defaultHosts []string) *tls.Config {
	// HTTP/1.1 only: a browser on HTTP/2 may open WebSockets with extended
	// CONNECT, which Live and the proxy's upgrade path do not take.
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
			if name == "" || covers(defaultHosts, name) {
				if len(defaultHosts) == 0 {
					return s.MintCert("localhost", "127.0.0.1", "::1")
				}
				return s.MintCert(defaultHosts...)
			}
			if !allow(name) {
				return nil, fmt.Errorf("devtls: no certificate for %q", name)
			}
			return s.MintCert(name)
		},
	}
}

// covers reports whether name matches one of hosts, a "*." entry matching
// exactly one more label.
func covers(hosts []string, name string) bool {
	for _, h := range hosts {
		h = strings.ToLower(h)
		if h == name {
			return true
		}
		if suffix, ok := strings.CutPrefix(h, "*"); ok {
			if rest, ok := strings.CutSuffix(name, suffix); ok && rest != "" && !strings.Contains(rest, ".") {
				return true
			}
		}
	}
	return false
}

func mintable(name string) bool {
	if ip := net.ParseIP(name); ip != nil {
		return ip.IsLoopback()
	}
	return validHostPattern(name) && !strings.HasPrefix(name, "*.") &&
		(name == "localhost" || strings.HasSuffix(name, ".localhost") || strings.HasSuffix(name, ".test"))
}
