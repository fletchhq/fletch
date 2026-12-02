// Package devtls is Fletch's local HTTPS for development: a local root CA
// and leaf certificates minted on demand, OS trust-store setup, a loopback
// DNS responder for a development TLD, a registry of linked sites, and an
// HTTPS reverse proxy in front of them. It uses only the standard library.
//
// Nothing here is for production: the CA key lives unencrypted in the
// store's directory, readable only by its owner.
package devtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// caValidity is how long the root CA is valid.
const caValidity = 10 * 365 * 24 * time.Hour

// CAOrganization names the CA's subject organization; trust-store tools
// find the CA by it.
const CAOrganization = "Fletch development CA"

// Store keeps the local CA and the leaf certificates minted from it under
// Dir: ca/rootCA.pem, ca/rootCA-key.pem, and certs/.
type Store struct {
	Dir string
	// Now is the clock for validity windows; nil means time.Now.
	Now func() time.Time

	mu     sync.Mutex
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	leaves map[string]*tls.Certificate
}

// DefaultDir is $FLETCH_HOME, else ~/.fletch.
func DefaultDir() (string, error) {
	if d := os.Getenv("FLETCH_HOME"); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("devtls: find the home directory: %w", err)
	}
	return filepath.Join(home, ".fletch"), nil
}

// NewStore returns a store rooted at dir. It does no I/O.
func NewStore(dir string) *Store { return &Store{Dir: dir} }

// CAFile is the path of the CA certificate in PEM.
func (s *Store) CAFile() string { return filepath.Join(s.Dir, "ca", "rootCA.pem") }

// CAKeyFile is the path of the CA's private key in PEM.
func (s *Store) CAKeyFile() string { return filepath.Join(s.Dir, "ca", "rootCA-key.pem") }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// EnsureCA loads the CA, creating it on first use. It is safe to call
// often.
func (s *Store) EnsureCA() (*x509.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureCALocked()
}

func (s *Store) ensureCALocked() (*x509.Certificate, error) {
	if s.ca != nil {
		return s.ca, nil
	}
	cert, key, err := loadCA(s.CAFile(), s.CAKeyFile())
	if errors.Is(err, os.ErrNotExist) {
		cert, key, err = s.createCA()
	}
	if err != nil {
		return nil, err
	}
	s.ca, s.caKey = cert, key
	return cert, nil
}

func loadCA(certFile, keyFile string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("devtls: read the CA in %s: %w", filepath.Dir(certFile), err)
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("devtls: the CA key in %s is not ECDSA", keyFile)
	}
	return pair.Leaf, key, nil
}

func (s *Store) createCA() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{Organization: []string{CAOrganization}, OrganizationalUnit: []string{caOwner()}, CommonName: "Fletch local CA " + caOwner()},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(s.CAFile()), 0o700); err != nil {
		return nil, nil, err
	}
	if err := writeFileAtomic(s.CAKeyFile(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, nil, err
	}
	if err := writeFileAtomic(s.CAFile(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// caOwner is user@host, so a CA in a trust store says whose it is.
func caOwner() string {
	name := "unknown"
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	host, _ := os.Hostname()
	return strings.TrimSpace(name + "@" + host)
}

// CAFingerprint is the CA certificate's SHA-1 in upper-case hex, as the
// macOS security tool prints it.
func CAFingerprint(c *x509.Certificate) string {
	sum := sha1.Sum(c.Raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func randomSerial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n.Add(n, big.NewInt(1))
}

// writeFileAtomic writes through a temporary file in the same directory so
// a reader never sees half a file.
func writeFileAtomic(name string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), name)
}
