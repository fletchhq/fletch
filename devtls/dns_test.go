package devtls

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func query(id uint16, name string, qtype uint16) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b[0:2], id)
	binary.BigEndian.PutUint16(b[2:4], 0x0100)
	binary.BigEndian.PutUint16(b[4:6], 1)
	for _, l := range strings.Split(name, ".") {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	b = append(b, 0, byte(qtype>>8), byte(qtype), 0, 1)
	return b
}

func TestAnswer(t *testing.T) {
	type rrOut struct {
		typ  uint16
		data string
	}
	parse := func(t *testing.T, q, resp []byte) (rcode int, answers []rrOut) {
		t.Helper()
		if binary.BigEndian.Uint16(resp[0:2]) != binary.BigEndian.Uint16(q[0:2]) {
			t.Fatal("ID not echoed")
		}
		flags := binary.BigEndian.Uint16(resp[2:4])
		if flags&0x8000 == 0 || flags&0x0400 == 0 || flags&0x0100 == 0 {
			t.Errorf("flags %016b: want QR, AA, and RD echoed", flags)
		}
		off := len(q)
		if string(resp[12:off]) != string(q[12:]) {
			t.Error("question not echoed")
		}
		for range binary.BigEndian.Uint16(resp[6:8]) {
			if binary.BigEndian.Uint16(resp[off:]) != 0xC00C {
				t.Fatal("answer name is not a pointer to the question")
			}
			typ := binary.BigEndian.Uint16(resp[off+2:])
			n := int(binary.BigEndian.Uint16(resp[off+10:]))
			answers = append(answers, rrOut{typ, net.IP(resp[off+12 : off+12+n]).String()})
			off += 12 + n
		}
		if off != len(resp) {
			t.Errorf("%d trailing bytes", len(resp)-off)
		}
		return int(flags & 0xF), answers
	}
	for _, tc := range []struct {
		name  string
		qtype uint16
		rcode int
		want  []rrOut
	}{
		{"shop.test", dnsTypeA, rcodeOK, []rrOut{{dnsTypeA, "127.0.0.1"}}},
		{"Dashboard.Shop.TEST", dnsTypeAAAA, rcodeOK, []rrOut{{dnsTypeAAAA, "::1"}}},
		{"test", dnsTypeANY, rcodeOK, []rrOut{{dnsTypeA, "127.0.0.1"}, {dnsTypeAAAA, "::1"}}},
		{"shop.test", 15, rcodeOK, nil},
		{"example.com", dnsTypeA, rcodeRefused, nil},
		{"nottest", dnsTypeA, rcodeRefused, nil},
	} {
		q := query(0xBEEF, tc.name, tc.qtype)
		rcode, got := parse(t, q, Answer(q, "test", 5))
		if rcode != tc.rcode || !slices.Equal(got, tc.want) {
			t.Errorf("%s type %d = rcode %d %v, want %d %v", tc.name, tc.qtype, rcode, got, tc.rcode, tc.want)
		}
	}
	if Answer([]byte{1, 2, 3}, "test", 5) != nil {
		t.Error("answered a runt")
	}
	bad := query(1, "shop.test", dnsTypeA)
	bad[12] = 0xC0
	if r := Answer(bad, "test", 5); r == nil || r[3]&0xF != rcodeFormErr {
		t.Error("a compressed question name is not FORMERR")
	}
	notimp := query(1, "shop.test", dnsTypeA)
	notimp[2] |= 2 << 3
	if r := Answer(notimp, "test", 5); r[3]&0xF != rcodeNotImp {
		t.Error("a non-query opcode is not NOTIMP")
	}
}

func TestDNSServerResolves(t *testing.T) {
	s := &DNSServer{Addr: "127.0.0.1:0", TLD: "test"}
	addr, err := s.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", addr.String())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := r.LookupHost(ctx, "blog.test")
	slices.Sort(ips)
	if err != nil || !slices.Equal(ips, []string{"127.0.0.1", "::1"}) {
		t.Errorf("LookupHost = %v, %v", ips, err)
	}
	if _, err := r.LookupHost(ctx, "example.com"); err == nil {
		t.Error("resolved a name outside the TLD")
	}
}

func TestDNSSetupResolver(t *testing.T) {
	dir := t.TempDir()
	d := DNSSetup{GOOS: "darwin", ResolverDir: filepath.Join(dir, "resolver"), Port: 5300}
	dry := d
	dry.DryRun = true
	ch, err := dry.Setup(nil)
	if err != nil || !ch.Changed || !ch.DryRun {
		t.Fatalf("dry run = %+v, %v", ch, err)
	}
	if _, err := os.Stat(d.ResolverFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the dry run wrote the resolver file")
	}
	if ch, err = d.Setup(nil); err != nil || !ch.Changed {
		t.Fatal(ch, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "resolver", "test"))
	if !strings.Contains(string(b), "nameserver 127.0.0.1\nport 5300\n") {
		t.Errorf("resolver file:\n%s", b)
	}
	if ch, _ = d.Setup(nil); ch.Changed {
		t.Error("a second setup changed the file")
	}
	if ch, err = d.Teardown(); err != nil || !ch.Changed {
		t.Fatal(ch, err)
	}
	if _, err := os.Stat(d.ResolverFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Error("teardown left the resolver file")
	}
}

func TestDNSSetupHostsFile(t *testing.T) {
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\r\n10.0.0.2 nas\r\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	d := DNSSetup{GOOS: "windows", HostsFile: hosts}
	sites := []Site{{Name: "shop", Host: "shop.test"}, {Name: "blog", Host: "blog.test"}}
	if _, err := d.Setup(sites); err != nil {
		t.Fatal(err)
	}
	want := "127.0.0.1 localhost\r\n10.0.0.2 nas\r\n# BEGIN FLETCH\r\n127.0.0.1 shop.test dashboard.shop.test\r\n::1 shop.test dashboard.shop.test\r\n127.0.0.1 blog.test dashboard.blog.test\r\n::1 blog.test dashboard.blog.test\r\n# END FLETCH\r\n"
	if b, _ := os.ReadFile(hosts); string(b) != want {
		t.Errorf("hosts:\n%q\nwant\n%q", b, want)
	}
	if _, err := d.Setup(sites[:1]); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hosts); strings.Contains(string(b), "blog") || strings.Count(string(b), "BEGIN FLETCH") != 1 || !strings.HasPrefix(string(b), "127.0.0.1 localhost\r\n10.0.0.2 nas\r\n") {
		t.Errorf("updated hosts:\n%q", b)
	}
	if _, err := d.Teardown(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hosts); string(b) != "127.0.0.1 localhost\r\n10.0.0.2 nas\r\n" {
		t.Errorf("after teardown:\n%q", b)
	}
	if err := os.WriteFile(hosts, []byte("# BEGIN FLETCH\n1.2.3.4 x\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if _, err := d.Setup(sites); err == nil {
		t.Error("an unclosed block was overwritten")
	}
}

func TestDNSSetupNeedsRoot(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root Unix user")
	}
	dir := filepath.Join(t.TempDir(), "resolver")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatalf("os.Mkdir: %v", err)
	}
	_, err := DNSSetup{GOOS: "darwin", ResolverDir: dir}.Setup(nil)
	if !errors.Is(err, ErrNeedsRoot) || !strings.Contains(err.Error(), "sudo fletch dns setup") {
		t.Errorf("err = %v", err)
	}
}
