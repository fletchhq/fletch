package devtls

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func caPool(t *testing.T, s *Store) *x509.CertPool {
	t.Helper()
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool
}

func TestEnsureCA(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 || ca.Subject.Organization[0] != CAOrganization {
		t.Errorf("CA = %+v", ca)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(s.CAKeyFile())
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("CA key mode = %v, %v", st.Mode(), err)
		}
		if st, _ := os.Stat(filepath.Dir(s.CAFile())); st.Mode().Perm() != 0o700 {
			t.Errorf("CA dir mode = %v", st.Mode())
		}
	}
	again, err := NewStore(dir).EnsureCA()
	if err != nil || again.SerialNumber.Cmp(ca.SerialNumber) != 0 {
		t.Errorf("a second store made a new CA: %v", err)
	}
}

func TestMintCert(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	c, err := s.MintCert(AppHosts("shop")...)
	if err != nil {
		t.Fatal(err)
	}
	leaf := c.Leaf
	if !slices.Equal(leaf.DNSNames, []string{"*.shop.localhost", "*.shop.test", "localhost", "shop.localhost", "shop.test"}) || len(leaf.IPAddresses) != 2 {
		t.Errorf("SANs = %v %v", leaf.DNSNames, leaf.IPAddresses)
	}
	if leaf.IsCA || leaf.KeyUsage != x509.KeyUsageDigitalSignature || !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("usage = %v %v", leaf.KeyUsage, leaf.ExtKeyUsage)
	}
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d > 398*24*time.Hour {
		t.Errorf("validity %v exceeds 398 days", d)
	}
	for _, name := range []string{"shop.localhost", "api.shop.test", "localhost", "127.0.0.1"} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPool(t, s), DNSName: name}); err != nil {
			t.Errorf("verify %s: %v", name, err)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPool(t, s), DNSName: "other.test"}); err == nil {
		t.Error("leaf verifies for a host it does not name")
	}

	same, _ := s.MintCert("127.0.0.1", "SHOP.test.", "shop.test")
	other, _ := s.MintCert("shop.test", "127.0.0.1")
	if same != other {
		t.Error("the same host set minted twice in memory")
	}
	fromDisk, err := NewStore(dir).MintCert("shop.test", "127.0.0.1")
	if err != nil || fromDisk.Leaf.SerialNumber.Cmp(same.Leaf.SerialNumber) != 0 {
		t.Errorf("a new store did not reuse the leaf on disk: %v", err)
	}
	later := NewStore(dir)
	later.Now = func() time.Time { return time.Now().Add(370 * 24 * time.Hour) }
	renewed, err := later.MintCert("shop.test", "127.0.0.1")
	if err != nil || renewed.Leaf.SerialNumber.Cmp(same.Leaf.SerialNumber) == 0 {
		t.Errorf("a leaf near expiry was not renewed: %v", err)
	}
	for _, bad := range [][]string{nil, {"bad host"}, {"-x.test"}, {"a..test"}} {
		if _, err := s.MintCert(bad...); err == nil {
			t.Errorf("MintCert(%q) succeeded", bad)
		}
	}
}

func TestTLSConfigServesPerName(t *testing.T) {
	s := NewStore(t.TempDir())
	ln, err := tls.Listen("tcp", "127.0.0.1:0", s.TLSConfig("shop.localhost", "localhost", "127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); c.Close() }()
		}
	}()
	dial := func(name string) (*x509.Certificate, error) {
		c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: caPool(t, s), ServerName: name})
		if err != nil {
			return nil, err
		}
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0], nil
	}
	if leaf, err := dial("shop.localhost"); err != nil || !slices.Contains(leaf.DNSNames, "localhost") {
		t.Errorf("default host: %v", err)
	}
	if leaf, err := dial("blog.test"); err != nil || !slices.Equal(leaf.DNSNames, []string{"blog.test"}) {
		t.Errorf("minted host: %v", err)
	}
	if _, err := dial("127.0.0.1"); err != nil {
		t.Errorf("IP: %v", err)
	}
	if _, err := dial("example.com"); err == nil {
		t.Error("served a certificate for example.com")
	}
	if _, err := net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
}

func TestCertExtensionsForBrowsers(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if len(ca.SubjectKeyId) == 0 || !ca.MaxPathLenZero || ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign {
		t.Errorf("CA SKI %x, path len zero %v, key usage %v", ca.SubjectKeyId, ca.MaxPathLenZero, ca.KeyUsage)
	}
	c, err := s.MintCert(AppHosts("shop")...)
	if err != nil {
		t.Fatal(err)
	}
	leaf := c.Leaf
	if !leaf.BasicConstraintsValid || leaf.IsCA {
		t.Errorf("leaf basic constraints valid %v, CA %v", leaf.BasicConstraintsValid, leaf.IsCA)
	}
	if !bytes.Equal(leaf.AuthorityKeyId, ca.SubjectKeyId) {
		t.Errorf("leaf AKI %x, CA SKI %x", leaf.AuthorityKeyId, ca.SubjectKeyId)
	}
	if d := leaf.NotAfter.Sub(leaf.NotBefore); d > 396*24*time.Hour {
		t.Errorf("validity %v leaves under two days of margin to 398 days", d)
	}
}
