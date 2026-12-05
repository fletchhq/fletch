package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/devtls"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	out   string
	// export is the plist the admin trust export writes when byLine is nil.
	export string
	// byLine, when set, answers each command line with its entry and an
	// unknown one the way security reports that it found nothing.
	byLine map[string]string
}

// exportLine is how fakeRunner records the admin trust export, whose file
// is a fresh temp path.
const exportLine = "security trust-settings-export -d <file>"

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	file := ""
	if strings.HasPrefix(line, "security trust-settings-export -d ") {
		file, line = args[len(args)-1], exportLine
	}
	f.calls = append(f.calls, line)
	out := f.out
	if file != "" {
		out = f.export
	}
	if f.byLine != nil {
		var ok bool
		if out, ok = f.byLine[line]; !ok {
			if file != "" {
				return []byte("SecTrustSettingsCreateExternalRepresentation: No Trust Settings were found."), errors.New("exit status 1")
			}
			return []byte("security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain."), errors.New("exit status 44")
		}
	}
	if file != "" {
		return nil, os.WriteFile(file, []byte(out), 0o600)
	}
	return []byte(out), nil
}

// adminTrustPlist is a trust-settings-export plist that trusts fp
// unconditionally, as add-trusted-cert -d -r trustRoot leaves it.
func adminTrustPlist(fp string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>trustList</key><dict><key>` + fp + `</key><dict><key>issuerName</key><data>qqqqqg==</data><key>serialNumber</key><data>AQ==</data><key>modDate</key><date>2026-01-01T00:00:00Z</date></dict></dict><key>trustVersion</key><integer>1</integer></dict></plist>`
}

type tlsSandbox struct {
	dir         string
	home        string
	resolverDir string
	hosts       string
	runner      *fakeRunner
}

// sandbox points every OS-touching part of the tls, dns, link, and proxy
// commands at temp files and a recording runner, so no test reaches the real
// keychain, /etc, or ~/.fletch.
func sandbox(t *testing.T, goos string) *tlsSandbox {
	t.Helper()
	sb := &tlsSandbox{dir: t.TempDir(), home: t.TempDir(), resolverDir: t.TempDir(), runner: &fakeRunner{}}
	sb.hosts = filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(sb.hosts, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Setenv("FLETCH_TLS_DIR", sb.dir)
	t.Setenv("FLETCH_HOME", filepath.Join(sb.home, ".fletch"))
	t.Setenv("HOME", sb.home)
	t.Setenv("USERPROFILE", sb.home)
	oldTruster, oldDNS := newTruster, newDNSSetup
	newTruster = func(store *devtls.Store, dry bool) *devtls.Truster {
		return &devtls.Truster{Store: store, DryRun: dry, GOOS: goos, Runner: sb.runner, Home: sb.home, Root: func() bool { return false },
			Exists: func(p string) bool { return strings.HasPrefix(p, "/usr/local/share") }}
	}
	newDNSSetup = func(tld string, port int, dry bool) devtls.DNSSetup {
		return devtls.DNSSetup{GOOS: goos, TLD: tld, Port: port, DryRun: dry, ResolverDir: sb.resolverDir, HostsFile: sb.hosts}
	}
	t.Cleanup(func() { newTruster, newDNSSetup = oldTruster, oldDNS })
	return sb
}

func TestTLSStatusJSONBeforeAndAfterTheCA(t *testing.T) {
	sb := sandbox(t, "darwin")
	var st tlsStatus
	out, errOut, code := runCLI(t, "tls", "status", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if st.CA || st.Trusted || st.StoreDir != sb.dir || !strings.Contains(st.Detail, "no CA") {
		t.Errorf("status without a CA = %+v", st)
	}
	if _, err := os.Stat(st.CAFile); err == nil {
		t.Error("tls status created the CA")
	}

	ca, err := devtls.NewStore(sb.dir).EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp := devtls.CAFingerprint(ca)
	sb.runner.out = "SHA-1 hash: " + fp + "\n"
	sb.runner.export = adminTrustPlist(fp)
	out, _, code = runCLI(t, "tls", "status", "--json", "--store-dir", sb.dir)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	st = tlsStatus{}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !st.CA || !st.Trusted || st.Fingerprint != fp || st.NotAfter == "" || st.Expired {
		t.Errorf("status = %+v", st)
	}

	if st.TrustStore != devtls.SystemKeychain || strings.Join(sb.runner.calls[len(sb.runner.calls)-2:], "\n") != "security find-certificate -a -Z -c "+ca.Subject.CommonName+" /Library/Keychains/System.keychain\n"+exportLine {
		t.Errorf("trust store %q, calls %v", st.TrustStore, sb.runner.calls)
	}

	text, _, _ := runCLI(t, "tls", "status")
	for _, want := range []string{"present", "sha1", fp, "yes (/Library/Keychains/System.keychain)"} {
		if !strings.Contains(text, want) {
			t.Errorf("status text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "sha256") {
		t.Errorf("status labels the SHA-1 fingerprint sha256:\n%s", text)
	}
}

func TestTLSStatusFlagsALegacyLoginKeychainCA(t *testing.T) {
	sb := sandbox(t, "darwin")
	ca, err := devtls.NewStore(sb.dir).EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	login := filepath.Join(sb.home, "Library", "Keychains", "login.keychain-db")
	sb.runner.byLine = map[string]string{
		"security find-certificate -a -Z -c " + ca.Subject.CommonName + " " + login: "SHA-1 hash: " + devtls.CAFingerprint(ca) + "\n",
	}
	out, _, code := runCLI(t, "tls", "status", "--json")
	var st tlsStatus
	if err := json.Unmarshal([]byte(out), &st); code != 0 || err != nil {
		t.Fatalf("exit %d, %v: %s", code, err, out)
	}
	if st.Trusted || !strings.Contains(st.Detail, login) || !strings.Contains(st.Detail, "fletch tls trust") {
		t.Errorf("status = %+v", st)
	}
	text, _, _ := runCLI(t, "tls", "status")
	if !strings.Contains(text, "no: run fletch tls trust") || !strings.Contains(text, "login.keychain-db") {
		t.Errorf("status text:\n%s", text)
	}
}

func TestTLSTrustDryRunChangesNothing(t *testing.T) {
	for goos, want := range map[string]string{
		"darwin":  "sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain",
		"linux":   "update-ca-certificates",
		"windows": "certutil -user -addstore Root",
	} {
		t.Run(goos, func(t *testing.T) {
			sb := sandbox(t, goos)
			out, errOut, code := runCLI(t, "tls", "trust", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			var res struct {
				Action   string   `json:"action"`
				DryRun   bool     `json:"dry_run"`
				Commands []string `json:"commands"`
			}
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatal(err, out)
			}
			if res.Action != "trust" || !res.DryRun || !strings.Contains(strings.Join(res.Commands, "\n"), strings.Fields(want)[0]) {
				t.Errorf("result = %+v", res)
			}
			if !strings.Contains(strings.Join(res.Commands, "\n"), strings.TrimPrefix(want, strings.Fields(want)[0]+" ")[:5]) {
				t.Errorf("commands %v lack %q", res.Commands, want)
			}
			if len(sb.runner.calls) != 0 {
				t.Errorf("dry run ran %v", sb.runner.calls)
			}
			text, _, _ := runCLI(t, "tls", "untrust", "--dry-run")
			if !strings.Contains(text, "dry run") {
				t.Errorf("untrust output = %q", text)
			}
			if len(sb.runner.calls) != 0 {
				t.Errorf("dry run untrust ran %v", sb.runner.calls)
			}
		})
	}
}

func TestTLSUntrustDryRunOnlyReads(t *testing.T) {
	sb := sandbox(t, "darwin")
	ca, err := devtls.NewStore(sb.dir).EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp, cn := devtls.CAFingerprint(ca), ca.Subject.CommonName
	login := filepath.Join(sb.home, "Library", "Keychains", "login.keychain-db")
	sb.runner.byLine = map[string]string{
		"security find-certificate -a -Z -c " + cn + " " + devtls.SystemKeychain: "",
		"security find-certificate -a -Z -c " + cn + " " + login:                 "SHA-1 hash: " + fp + "\n",
		exportLine: adminTrustPlist(fp),
	}
	out, errOut, code := runCLI(t, "tls", "untrust", "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "dry run") || !strings.Contains(out, "remove-trusted-cert -d") || !strings.Contains(out, login) || strings.Contains(out, "delete-certificate -Z "+fp+" "+devtls.SystemKeychain) {
		t.Errorf("legacy-only untrust plan = %q", out)
	}
	for _, c := range sb.runner.calls {
		if !strings.HasPrefix(c, "security find-certificate ") && c != exportLine {
			t.Errorf("dry run ran %q", c)
		}
	}
}

// deniedRunner fails every command the way an unreadable keychain does.
type deniedRunner struct{ calls []string }

func (d *deniedRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	d.calls = append(d.calls, name+" "+strings.Join(args, " "))
	return []byte("security: SecKeychainSearchCreateFromAttributes: permission denied"), errors.New("exit status 1")
}

func TestTLSUntrustAndStatusFailWhenTheKeychainCannotBeRead(t *testing.T) {
	sb := sandbox(t, "darwin")
	if _, err := devtls.NewStore(sb.dir).EnsureCA(); err != nil {
		t.Fatal(err)
	}
	denied := &deniedRunner{}
	old := newTruster
	newTruster = func(store *devtls.Store, dry bool) *devtls.Truster {
		tr := old(store, dry)
		tr.Runner = denied
		return tr
	}
	t.Cleanup(func() { newTruster = old })
	for _, args := range [][]string{{"tls", "untrust"}, {"tls", "untrust", "--dry-run"}, {"tls", "status"}, {"tls", "status", "--json"}} {
		out, errOut, code := runCLI(t, args...)
		if code == 0 || !strings.Contains(errOut, "permission denied") || strings.Contains(out, "nothing to remove") || strings.Contains(out, "would run nothing") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want a permission denied failure", args, code, out, errOut)
		}
	}
	for _, c := range denied.calls {
		if !strings.HasPrefix(c, "security find-certificate ") && !strings.HasPrefix(c, "security trust-settings-export ") {
			t.Errorf("ran %q after a failed read", c)
		}
	}
}

func TestTLSTrustRunsTheCommands(t *testing.T) {
	sb := sandbox(t, "darwin")
	if _, errOut, code := runCLI(t, "tls", "trust"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(sb.runner.calls) != 1 || !strings.HasPrefix(sb.runner.calls[0], "sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ") {
		t.Errorf("calls = %v", sb.runner.calls)
	}
	ca, err := devtls.NewStore(sb.dir).EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp, cn := devtls.CAFingerprint(ca), ca.Subject.CommonName
	remove := "sudo security remove-trusted-cert -d " + filepath.Join(sb.dir, "ca", "rootCA.pem")
	del := "sudo security delete-certificate -Z " + fp + " " + devtls.SystemKeychain
	sb.runner.calls = nil
	sb.runner.byLine = map[string]string{
		"security find-certificate -a -Z -c " + cn + " " + devtls.SystemKeychain: "SHA-1 hash: " + fp + "\n",
		exportLine: adminTrustPlist(fp),
		remove:     "",
		del:        "",
	}
	if _, errOut, code := runCLI(t, "tls", "untrust"); code != 0 || len(sb.runner.calls) != 5 || sb.runner.calls[3] != remove || sb.runner.calls[4] != del {
		t.Errorf("untrust code %d calls %v: %s", code, sb.runner.calls, errOut)
	}
}

func TestTLSCertMintsALeafTheCATrusts(t *testing.T) {
	sb := sandbox(t, "darwin")
	out, errOut, code := runCLI(t, "tls", "cert", "shop.localhost", "api.shop.localhost", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var res struct {
		Hosts    []string `json:"hosts"`
		CertFile string   `json:"cert_file"`
		KeyFile  string   `json:"key_file"`
		CAFile   string   `json:"ca_file"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err, out)
	}
	if !strings.HasPrefix(res.CertFile, sb.dir) || !strings.HasPrefix(res.KeyFile, sb.dir) {
		t.Fatalf("files outside the store: %+v", res)
	}
	certPEM, err := tls.LoadX509KeyPair(res.CertFile, res.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(certPEM.Certificate[0])
	caPEM, _ := os.ReadFile(res.CAFile)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "api.shop.localhost"}); err != nil {
		t.Errorf("leaf does not verify against the CA: %v", err)
	}
	text, _, code := runCLI(t, "tls", "cert", "shop.localhost")
	if code != 0 || !strings.Contains(text, "cert:") || !strings.Contains(text, "key:") {
		t.Errorf("text = %q", text)
	}
	if _, _, code := runCLI(t, "tls", "cert"); code != 2 {
		t.Errorf("tls cert without a host exited %d", code)
	}
}

func TestDNSSetupDryRunTeardownAndStatus(t *testing.T) {
	sb := sandbox(t, "darwin")
	resolver := filepath.Join(sb.resolverDir, "test")

	out, errOut, code := runCLI(t, "dns", "setup", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var ch devtls.DNSChange
	if err := json.Unmarshal([]byte(out), &ch); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if ch.Path != resolver || !ch.DryRun || !strings.Contains(ch.Content, "port 53535") {
		t.Errorf("change = %+v", ch)
	}
	if _, err := os.Stat(resolver); err == nil {
		t.Fatal("dry run wrote the resolver file")
	}

	if _, errOut, code := runCLI(t, "dns", "setup", "--port", "5300"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(resolver)
	if !strings.Contains(string(b), "port 5300") {
		t.Errorf("resolver = %q", b)
	}
	var state dnsState
	out, _, _ = runCLI(t, "dns", "status", "--json")
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !state.Installed || state.Method != "resolver" || state.Port != 5300 {
		t.Errorf("status = %+v", state)
	}
	if _, _, code := runCLI(t, "dns", "teardown", "--dry-run"); code != 0 {
		t.Fatal("teardown dry run failed")
	}
	if _, err := os.Stat(resolver); err != nil {
		t.Fatal("dry run teardown removed the file")
	}
	if _, _, code := runCLI(t, "dns", "teardown"); code != 0 {
		t.Fatal("teardown failed")
	}
	if _, err := os.Stat(resolver); err == nil {
		t.Error("teardown left the resolver file")
	}
	out, _, _ = runCLI(t, "dns", "status", "--json")
	state = dnsState{}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if state.Installed {
		t.Errorf("status after teardown = %+v", state)
	}
}

func TestDNSSetupWritesTheHostsBlockOffMac(t *testing.T) {
	sb := sandbox(t, "linux")
	runCLI(t, "link", "shop", "--app-addr", "127.0.0.1:3000")
	if _, errOut, code := runCLI(t, "dns", "setup"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(sb.hosts)
	text := string(b)
	if !strings.Contains(text, "# BEGIN FLETCH") || !strings.Contains(text, "shop.test") || !strings.Contains(text, "127.0.0.1 localhost") {
		t.Errorf("hosts = %q", text)
	}
	var state dnsState
	out, _, _ := runCLI(t, "dns", "status", "--json")
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !state.Installed || state.Method != "hosts" || state.Sites == 0 {
		t.Errorf("status = %+v", state)
	}
	if _, _, code := runCLI(t, "dns", "teardown"); code != 0 {
		t.Fatal("teardown failed")
	}
	b, _ = os.ReadFile(sb.hosts)
	if strings.Contains(string(b), "FLETCH") || !strings.Contains(string(b), "127.0.0.1 localhost") {
		t.Errorf("hosts after teardown = %q", b)
	}
}

func TestLinkSitesUnlink(t *testing.T) {
	sb := sandbox(t, "darwin")
	app := filepath.Join(t.TempDir(), "My_Shop")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	t.Chdir(app)

	out, errOut, code := runCLI(t, "link", "--app-addr", "127.0.0.1:3100", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var site devtls.Site
	if err := json.Unmarshal([]byte(out), &site); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if site.Name != "my-shop" || site.Host != "my-shop.test" || site.AppAddr != "127.0.0.1:3100" || site.DashAddr != "127.0.0.1:4100" {
		t.Errorf("site = %+v", site)
	}
	if _, errOut, code := runCLI(t, "link", "blog", "--app-addr", "127.0.0.1:3200", "--dash-addr", "127.0.0.1:3201"); code != 0 {
		t.Fatal(errOut)
	}
	if _, _, code := runCLI(t, "link", "bad", "--app-addr", "10.0.0.5:80"); code != 1 {
		t.Errorf("a non-loopback link exited %d", code)
	}

	var sites []devtls.Site
	out, _, _ = runCLI(t, "sites", "--json")
	if err := json.Unmarshal([]byte(out), &sites); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(sites) != 2 {
		t.Fatalf("sites = %+v", sites)
	}
	table, _, _ := runCLI(t, "sites")
	for _, want := range []string{"NAME", "https://my-shop.test", "https://blog.test", "127.0.0.1:3201"} {
		if !strings.Contains(table, want) {
			t.Errorf("table lacks %q:\n%s", want, table)
		}
	}
	if _, err := os.Stat(filepath.Join(sb.dir, "sites.json")); err != nil {
		t.Errorf("sites.json not in the store: %v", err)
	}

	if _, _, code := runCLI(t, "unlink"); code != 0 {
		t.Error("unlink of the current app failed")
	}
	if _, _, code := runCLI(t, "unlink", "blog"); code != 0 {
		t.Error("unlink blog failed")
	}
	if _, errOut, code := runCLI(t, "unlink", "blog"); code != 1 || !strings.Contains(errOut, "no linked site") {
		t.Errorf("second unlink = %d %q", code, errOut)
	}
	out, _, _ = runCLI(t, "sites", "--json")
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("sites after unlink = %q", out)
	}
	if out, _, _ := runCLI(t, "sites"); !strings.Contains(out, "No linked sites") {
		t.Errorf("empty table = %q", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func dnsQuery(name string) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b[0:2], 7)
	binary.BigEndian.PutUint16(b[2:4], 0x0100)
	binary.BigEndian.PutUint16(b[4:6], 1)
	for _, l := range strings.Split(name, ".") {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0, 0, 1, 0, 1)
}

func TestProxyEndToEnd(t *testing.T) {
	sb := sandbox(t, "darwin")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "app saw host "+r.Host+" proto "+r.Header.Get("X-Forwarded-Proto"))
	}))
	defer app.Close()
	dash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "dashboard saw host "+r.Host+" fwd "+r.Header.Get("X-Forwarded-Host"))
	}))
	defer dash.Close()
	if _, errOut, code := runCLI(t, "link", "shop", "--app-addr", strings.TrimPrefix(app.URL, "http://"), "--dash-addr", strings.TrimPrefix(dash.URL, "http://")); code != 0 {
		t.Fatal(errOut)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- proxyCmd(ctx, []string{"--http-addr", "127.0.0.1:0", "--https-addr", "127.0.0.1:0", "--dns-addr", "127.0.0.1:0", "--json"}, &out, &errOut)
	}()
	var ready struct {
		HTTPS   string `json:"https"`
		HTTP    string `json:"http"`
		DNS     string `json:"dns"`
		CAFile  string `json:"ca_file"`
		Trusted bool   `json:"trusted"`
		Sites   int    `json:"sites"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for ready.HTTPS == "" {
		if json.Unmarshal([]byte(strings.TrimSpace(out.String())), &ready) != nil && time.Now().After(deadline) {
			t.Fatalf("proxy never listened: %q %q", out.String(), errOut.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ready.CAFile != filepath.Join(sb.dir, "ca", "rootCA.pem") || ready.Sites != 1 || ready.Trusted {
		t.Errorf("ready = %+v", ready)
	}

	caPEM, err := os.ReadFile(ready.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	dial := func(addr string) func(context.Context, string, string) (net.Conn, error) {
		return func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
	}
	httpsClient := &http.Client{Transport: &http.Transport{DialContext: dial(ready.HTTPS), TLSClientConfig: &tls.Config{RootCAs: pool}}}
	get := func(c *http.Client, u string) (int, string) {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(httpsClient, "https://shop.test/"); code != 200 || !strings.Contains(body, "app saw host shop.test") || !strings.Contains(body, "proto https") {
		t.Errorf("app over TLS = %d %q", code, body)
	}
	if code, body := get(httpsClient, "https://dashboard.shop.test/"); code != 200 || !strings.Contains(body, "dashboard saw host 127.0.0.1") || !strings.Contains(body, "fwd dashboard.shop.test") {
		t.Errorf("dashboard over TLS = %d %q", code, body)
	}
	if code, body := get(httpsClient, "https://nope.test/"); code != 404 || !strings.Contains(body, "shop") {
		t.Errorf("unknown site = %d %q", code, body)
	}

	plain := &http.Client{
		Transport:     &http.Transport{DialContext: dial(ready.HTTP)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := plain.Get("http://shop.test/path?q=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || !strings.HasPrefix(resp.Header.Get("Location"), "https://shop.test") || !strings.HasSuffix(resp.Header.Get("Location"), "/path?q=1") {
		t.Errorf("redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	conn, err := net.Dial("udp", ready.DNS)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write(dnsQuery("shop.test"))
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if n < 16 || binary.BigEndian.Uint16(buf[6:8]) != 1 || !bytes.Equal(buf[n-4:n], []byte{127, 0, 0, 1}) {
		t.Errorf("DNS answer = % x", buf[:n])
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("proxy exited %d: %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("proxy did not stop")
	}
}

func TestProxyBannerListsLinkedSites(t *testing.T) {
	sandbox(t, "darwin")
	runCLI(t, "link", "shop", "--app-addr", "127.0.0.1:3000")
	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- proxyCmd(ctx, []string{"--http-addr", "", "--https-addr", "127.0.0.1:0", "--dns-addr", ""}, &out, &errOut)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "shop.test") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	for _, want := range []string{"proxy", "HTTPS:", "https://shop.test:", "https://dashboard.shop.test:", "not trusted"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("banner lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "DNS:") {
		t.Errorf("banner shows a disabled DNS responder:\n%s", out.String())
	}
}

func TestProxyReportsAnAddressInUse(t *testing.T) {
	sandbox(t, "darwin")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var out, errOut bytes.Buffer
	if code := proxyCmd(context.Background(), []string{"--https-addr", ln.Addr().String(), "--http-addr", "", "--dns-addr", ""}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "fletch proxy:") {
		t.Errorf("code %d stderr %q", code, errOut.String())
	}
}

func TestDevHTTPSListenerServesTheLocalhostName(t *testing.T) {
	sb := sandbox(t, "darwin")
	app := filepath.Join(t.TempDir(), "Shop_App")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	t.Chdir(app)

	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := raw
	store, u, err := devHTTPSListener(&ln, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(raw.Addr().String())
	if want := "https://shop-app.localhost:" + port; u != want {
		t.Errorf("URL = %q, want %q", u, want)
	}
	if store.Dir != sb.dir {
		t.Errorf("store = %s, want the FLETCH_TLS_DIR %s", store.Dir, sb.dir)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proto "+r.Header.Get("X-Test")+r.Host)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	caPEM, _ := os.ReadFile(store.CAFile())
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, raw.Addr().String())
		},
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}}
	for _, host := range []string{"shop-app.localhost", "tenant.shop-app.localhost", "localhost"} {
		resp, err := client.Get("https://" + host + ":" + port + "/")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		resp.Body.Close()
		if resp.TLS == nil || resp.TLS.NegotiatedProtocol == "h2" {
			t.Errorf("%s: TLS state %+v", host, resp.TLS)
		}
		if !slices.Contains(resp.TLS.PeerCertificates[0].DNSNames, "*.shop-app.localhost") {
			t.Errorf("%s: SANs %v lack *.shop-app.localhost", host, resp.TLS.PeerCertificates[0].DNSNames)
		}
	}
	if _, err := os.Stat(filepath.Join(sb.home, ".fletch")); err == nil {
		t.Error("dev --https touched the home directory")
	}
}

func TestDevHTTPSStoreDirFlagBeatsTheEnvironment(t *testing.T) {
	sandbox(t, "darwin")
	flagDir := t.TempDir()
	raw, _ := net.Listen("tcp", "127.0.0.1:0")
	defer raw.Close()
	ln := raw
	store, _, err := devHTTPSListener(&ln, flagDir)
	if err != nil || store.Dir != flagDir {
		t.Fatalf("store %v err %v", store, err)
	}
	if _, err := os.Stat(store.CAFile()); err != nil {
		t.Errorf("CA not created in --store-dir: %v", err)
	}
}

func TestSiteLabel(t *testing.T) {
	for in, want := range map[string]string{"Shop_App": "shop-app", "my.app": "my-app", "--": "app", "ok": "ok"} {
		if got := siteLabel(in); got != want {
			t.Errorf("siteLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUsageListsTheLocalDevCommands(t *testing.T) {
	_, errOut, code := runCLI(t)
	if code != 2 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"fletch tls trust", "fletch dns setup", "fletch link", "fletch unlink", "fletch sites", "fletch proxy", "dev [--addr 127.0.0.1:3000] [--dashboard-addr 127.0.0.1:4000] [--no-dashboard] [--https]"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
}
