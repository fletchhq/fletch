package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/devtls"
)

// Hooks let tests point the OS-touching parts at fakes and temp files; the
// zero values are the real machine.
var (
	newTruster = func(store *devtls.Store, dry bool) *devtls.Truster {
		return &devtls.Truster{Store: store, DryRun: dry}
	}
	newDNSSetup = func(tld string, port int, dry bool) devtls.DNSSetup {
		return devtls.DNSSetup{TLD: tld, Port: port, DryRun: dry}
	}
)

// localStoreDir is the directory of the CA, leaf certs, and sites.json:
// --store-dir, else $FLETCH_TLS_DIR, else $FLETCH_HOME or ~/.fletch.
func localStoreDir(flagValue string) (string, error) {
	if flagValue != "" {
		return filepath.Abs(flagValue)
	}
	if d := os.Getenv("FLETCH_TLS_DIR"); d != "" {
		return filepath.Abs(d)
	}
	return devtls.DefaultDir()
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func isHelp(args []string) bool {
	return len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help")
}

const tlsUsage = `usage:
  fletch tls trust [--store-dir <dir>] [--dry-run] [--json]
  fletch tls untrust [--store-dir <dir>] [--dry-run] [--json]
  fletch tls status [--store-dir <dir>] [--json]
  fletch tls cert <host> [host...] [--store-dir <dir>] [--json]`

func tlsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelp(args) {
		fmt.Fprintln(stderr, tlsUsage)
		return 2
	}
	switch args[0] {
	case "trust", "untrust":
		return tlsTrustCmd(ctx, args[0], args[1:], stdout, stderr)
	case "status":
		return tlsStatusCmd(ctx, args[1:], stdout, stderr)
	case "cert":
		return tlsCertCmd(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, tlsUsage)
	return 2
}

func tlsTrustCmd(ctx context.Context, verb string, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("tls "+verb, stderr)
	storeFlag := fl.String("store-dir", "", "directory of the local CA (default $FLETCH_TLS_DIR, else ~/.fletch)")
	dry := fl.Bool("dry-run", false, "print the commands without running them")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "dry-run", "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, tlsUsage)
		return 2
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintf(stderr, "fletch tls %s: %v\n", verb, err)
		return 1
	}
	store := devtls.NewStore(dir)
	t := newTruster(store, *dry)
	var steps []devtls.Step
	if verb == "trust" {
		steps, err = t.Trust(ctx)
	} else {
		steps, err = t.Untrust(ctx)
	}
	if err != nil {
		fmt.Fprintf(stderr, "fletch tls %s: %v\n", verb, err)
		return 1
	}
	cmds := make([]string, len(steps))
	for i, s := range steps {
		cmds[i] = s.String()
	}
	if *asJSON {
		writeJSON(stdout, map[string]any{"action": verb, "ca_file": store.CAFile(), "dry_run": *dry, "commands": cmds})
		return 0
	}
	st := cli.StyleFor(stdout)
	if len(steps) == 0 {
		if *dry {
			fmt.Fprintf(stdout, "%s would run nothing: the Fletch development CA is not in the trust store.\n", st.Bold("fletch tls "+verb+" (dry run)"))
		} else {
			fmt.Fprintf(stdout, "%s The Fletch development CA is not in the trust store; nothing to remove.\n", st.Green("ok"))
		}
		return 0
	}
	if *dry {
		fmt.Fprintf(stdout, "%s would run:\n", st.Bold("fletch tls "+verb+" (dry run)"))
		for _, c := range cmds {
			fmt.Fprintf(stdout, "  %s\n", st.Cyan(c))
		}
		return 0
	}
	if verb == "trust" {
		fmt.Fprintf(stdout, "%s Trusted the Fletch development CA (%s).\n", st.Green("ok"), store.CAFile())
		fmt.Fprintln(stdout, "Restart open browsers so they pick it up.")
	} else {
		fmt.Fprintf(stdout, "%s Removed the Fletch development CA from the trust store. The files in %s are kept.\n", st.Green("ok"), filepath.Dir(store.CAFile()))
	}
	return 0
}

// tlsStatus is the JSON of fletch tls status.
type tlsStatus struct {
	CA          bool     `json:"ca"`
	CAFile      string   `json:"ca_file"`
	CAKeyFile   string   `json:"ca_key_file"`
	StoreDir    string   `json:"store_dir"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Subject     string   `json:"subject,omitempty"`
	NotAfter    string   `json:"not_after,omitempty"`
	Expired     bool     `json:"expired,omitempty"`
	Trusted     bool     `json:"trusted"`
	TrustStore  string   `json:"trust_store,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	Certs       []string `json:"certs,omitempty"`
}

// readCA reads the CA certificate without creating one.
func readCA(store *devtls.Store) (*x509.Certificate, error) {
	b, err := os.ReadFile(store.CAFile())
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New(store.CAFile() + " holds no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func gatherTLSStatus(ctx context.Context, store *devtls.Store) (tlsStatus, error) {
	s := tlsStatus{CAFile: store.CAFile(), CAKeyFile: store.CAKeyFile(), StoreDir: store.Dir}
	ca, err := readCA(store)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.Detail = "no CA yet: fletch tls trust creates it"
		return s, nil
	case err != nil:
		return s, err
	}
	s.CA = true
	s.Subject = ca.Subject.CommonName
	s.Fingerprint = devtls.CAFingerprint(ca)
	s.NotAfter = ca.NotAfter.UTC().Format(time.RFC3339)
	s.Expired = time.Now().After(ca.NotAfter)
	ts, err := newTruster(store, false).Status(ctx)
	if err != nil {
		return s, err
	}
	s.Trusted, s.TrustStore, s.Detail = ts.Trusted, ts.Store, ts.Detail
	entries, _ := os.ReadDir(filepath.Join(store.Dir, "certs"))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pem") {
			s.Certs = append(s.Certs, filepath.Join(store.Dir, "certs", e.Name()))
		}
	}
	return s, nil
}

func tlsStatusCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("tls status", stderr)
	storeFlag := fl.String("store-dir", "", "directory of the local CA (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, tlsUsage)
		return 2
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch tls status:", err)
		return 1
	}
	s, err := gatherTLSStatus(ctx, devtls.NewStore(dir))
	if err != nil {
		fmt.Fprintln(stderr, "fletch tls status:", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, s)
		return 0
	}
	st := cli.StyleFor(stdout)
	yesNo := func(ok bool, yes, no string) string {
		if ok {
			return st.Green(yes)
		}
		return st.Yellow(no)
	}
	rows := [][]string{
		{st.Dim("store"), s.StoreDir},
		{st.Dim("ca"), yesNo(s.CA, "present", "missing")},
		{st.Dim("ca file"), s.CAFile},
	}
	if s.CA {
		expiry := s.NotAfter
		if s.Expired {
			expiry += " (expired)"
		}
		rows = append(rows,
			[]string{st.Dim("subject"), s.Subject},
			[]string{st.Dim("sha1"), s.Fingerprint},
			[]string{st.Dim("expires"), expiry},
			[]string{st.Dim("trusted"), yesNo(s.Trusted, "yes ("+s.TrustStore+")", "no: run fletch tls trust")},
		)
	}
	if s.Detail != "" {
		rows = append(rows, []string{st.Dim("note"), s.Detail})
	}
	cli.Table(stdout, st, "", nil, rows)
	return 0
}

func tlsCertCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("tls cert", stderr)
	storeFlag := fl.String("store-dir", "", "directory of the local CA (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() == 0 {
		fmt.Fprintln(stderr, tlsUsage)
		return 2
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch tls cert:", err)
		return 1
	}
	store := devtls.NewStore(dir)
	cert, err := store.MintCert(fl.Args()...)
	if err != nil {
		fmt.Fprintln(stderr, "fletch tls cert:", err)
		return 1
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		fmt.Fprintln(stderr, "fletch tls cert:", err)
		return 1
	}
	certFile, keyFile := leafFiles(store, leaf)
	names := append(append([]string{}, leaf.DNSNames...), ipStrings(leaf)...)
	if *asJSON {
		writeJSON(stdout, map[string]any{"hosts": names, "cert_file": certFile, "key_file": keyFile, "ca_file": store.CAFile(), "not_after": leaf.NotAfter.UTC().Format(time.RFC3339)})
		return 0
	}
	fmt.Fprintf(stdout, "hosts: %s\ncert:  %s\nkey:   %s (same file: certificate and key in one PEM)\nca:    %s\n", strings.Join(names, ", "), certFile, keyFile, store.CAFile())
	return 0
}

func ipStrings(c *x509.Certificate) []string {
	var out []string
	for _, ip := range c.IPAddresses {
		out = append(out, ip.String())
	}
	return out
}

// leafFiles finds the file MintCert wrote for leaf: one PEM under
// <dir>/certs that holds the certificate and its private key, so both
// paths are the same file.
func leafFiles(store *devtls.Store, leaf *x509.Certificate) (certFile, keyFile string) {
	dir := filepath.Join(store.Dir, "certs")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".pem") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		block, _ := pem.Decode(b)
		if block != nil && string(block.Bytes) == string(leaf.Raw) {
			f := filepath.Join(dir, name)
			return f, f
		}
	}
	return "", ""
}

const dnsUsage = `usage:
  fletch dns setup [--tld test] [--port 53535] [--store-dir <dir>] [--dry-run] [--json]
  fletch dns teardown [--tld test] [--dry-run] [--json]
  fletch dns status [--tld test] [--store-dir <dir>] [--json]`

func dnsCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelp(args) {
		fmt.Fprintln(stderr, dnsUsage)
		return 2
	}
	verb := args[0]
	if verb != "setup" && verb != "teardown" && verb != "status" {
		fmt.Fprintln(stderr, dnsUsage)
		return 2
	}
	fl := newFlags("dns "+verb, stderr)
	tld := fl.String("tld", "test", "the development TLD")
	port := fl.Int("port", devtls.DefaultDNSPort, "port of the loopback DNS responder (macOS resolver file)")
	storeFlag := fl.String("store-dir", "", "directory of sites.json (default $FLETCH_TLS_DIR, else ~/.fletch)")
	dry := fl.Bool("dry-run", false, "print the change without writing it")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args[1:], "dry-run", "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, dnsUsage)
		return 2
	}
	d := newDNSSetup(*tld, *port, *dry)
	d.SudoCommand = "fletch dns " + verb
	if *tld != "test" {
		d.SudoCommand += " --tld " + *tld
	}
	if *port != devtls.DefaultDNSPort {
		d.SudoCommand += " --port " + strconv.Itoa(*port)
	}
	if verb == "status" {
		return dnsStatus(d, *storeFlag, *asJSON, stdout, stderr)
	}
	var ch devtls.DNSChange
	var err error
	if verb == "setup" {
		var sites []devtls.Site
		if !d.UsesResolver() {
			dir, derr := localStoreDir(*storeFlag)
			if derr != nil {
				fmt.Fprintln(stderr, "fletch dns setup:", derr)
				return 1
			}
			if sites, err = devtls.NewRegistry(dir, *tld).List(); err != nil {
				fmt.Fprintln(stderr, "fletch dns setup:", err)
				return 1
			}
		}
		ch, err = d.Setup(sites)
	} else {
		ch, err = d.Teardown()
	}
	if err != nil {
		fmt.Fprintf(stderr, "fletch dns %s: %v\n", verb, err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, ch)
		return 0
	}
	st := cli.StyleFor(stdout)
	prefix := ""
	if ch.DryRun {
		prefix = "(dry run) "
	}
	switch {
	case !ch.Changed:
		fmt.Fprintf(stdout, "%s%s already up to date.\n", prefix, ch.Path)
	case ch.Removed:
		fmt.Fprintf(stdout, "%s%s %s\n", prefix, st.Green("removed"), ch.Path)
	default:
		fmt.Fprintf(stdout, "%s%s %s\n", prefix, st.Green("wrote"), ch.Path)
		if ch.Content != "" {
			for line := range strings.Lines(ch.Content) {
				fmt.Fprintf(stdout, "  %s\n", st.Dim(strings.TrimRight(line, "\r\n")))
			}
		}
	}
	if verb == "setup" && ch.Changed && !ch.DryRun {
		if d.UsesResolver() {
			fmt.Fprintf(stdout, "Run fletch proxy --dns-addr 127.0.0.1:%d so the names resolve.\n", *port)
		} else {
			fmt.Fprintln(stdout, "A hosts file lists names one by one: rerun fletch dns setup after fletch link or unlink.")
		}
	}
	return 0
}

// dnsState is the JSON of fletch dns status.
type dnsState struct {
	TLD       string `json:"tld"`
	Method    string `json:"method"`
	Path      string `json:"path"`
	Installed bool   `json:"installed"`
	Port      int    `json:"port,omitempty"`
	Sites     int    `json:"sites,omitempty"`
}

func dnsStatus(d devtls.DNSSetup, storeFlag string, asJSON bool, stdout, stderr io.Writer) int {
	s := dnsState{TLD: strings.Trim(strings.ToLower(d.TLD), ".")}
	if s.TLD == "" {
		s.TLD = "test"
	}
	if d.UsesResolver() {
		s.Method, s.Path = "resolver", d.ResolverFile()
		if b, err := os.ReadFile(s.Path); err == nil {
			s.Installed = strings.Contains(string(b), "nameserver 127.0.0.1")
			for line := range strings.Lines(string(b)) {
				if v, ok := strings.CutPrefix(strings.TrimSpace(line), "port "); ok {
					s.Port, _ = strconv.Atoi(strings.TrimSpace(v))
				}
			}
		}
	} else {
		s.Method, s.Path = "hosts", d.Hosts()
		if b, err := os.ReadFile(s.Path); err == nil {
			text := string(b)
			if i := strings.Index(text, "# BEGIN FLETCH"); i >= 0 && strings.Contains(text[i:], "# END FLETCH") {
				s.Installed = true
				block := text[i : i+strings.Index(text[i:], "# END FLETCH")]
				for line := range strings.Lines(block) {
					if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
						s.Sites++
					}
				}
			}
		}
	}
	if asJSON {
		writeJSON(stdout, s)
		return 0
	}
	st := cli.StyleFor(stdout)
	state := st.Yellow("not set up: run fletch dns setup")
	if s.Installed {
		state = st.Green("set up")
	}
	rows := [][]string{
		{st.Dim("tld"), "." + s.TLD},
		{st.Dim("method"), s.Method},
		{st.Dim("file"), s.Path},
		{st.Dim("state"), state},
	}
	if s.Port > 0 {
		rows = append(rows, []string{st.Dim("dns port"), strconv.Itoa(s.Port)})
	}
	cli.Table(stdout, st, "", nil, rows)
	return 0
}

// siteLabel turns a directory or app name into one DNS label.
func siteLabel(name string) string {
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

func cwdSiteName() string {
	wd, err := os.Getwd()
	if err != nil {
		return "app"
	}
	return siteLabel(filepath.Base(wd))
}

// runningDevPort is the port of the dev proxy recorded by a running
// fletch dev in the working directory, or 0.
func runningDevPort() int {
	b, err := os.ReadFile(devInfoFile)
	if err != nil {
		return 0
	}
	var info devInfo
	if json.Unmarshal(b, &info) != nil || info.Proxy == "" {
		return 0
	}
	u := strings.TrimPrefix(strings.TrimPrefix(info.Proxy, "http://"), "https://")
	_, p, err := net.SplitHostPort(strings.TrimSuffix(u, "/"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

const linkUsage = `usage:
  fletch link [name] [--app-addr 127.0.0.1:3000] [--dash-addr 127.0.0.1:4000] [--tld test] [--store-dir <dir>] [--json]
  fletch unlink [name] [--tld test] [--store-dir <dir>] [--json]
  fletch sites [--tld test] [--store-dir <dir>] [--json]`

func linkCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("link", stderr)
	appAddr := fl.String("app-addr", "", "loopback address of the app or its dev proxy (default: the running fletch dev, else 127.0.0.1:3000)")
	dashAddr := fl.String("dash-addr", "", "loopback address of the dev dashboard (default: the app port + 1000)")
	tld := fl.String("tld", "test", "the development TLD")
	storeFlag := fl.String("store-dir", "", "directory of sites.json (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 1 {
		fmt.Fprintln(stderr, linkUsage)
		return 2
	}
	name := cwdSiteName()
	if fl.NArg() == 1 {
		name = fl.Arg(0)
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch link:", err)
		return 1
	}
	app, dash := *appAddr, *dashAddr
	if app == "" {
		port := runningDevPort()
		if port == 0 {
			port = 3000
		}
		app = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}
	if dash == "" {
		if _, p, err := net.SplitHostPort(app); err == nil {
			if n, _ := strconv.Atoi(p); n > 0 && n+1000 <= 65535 {
				dash = net.JoinHostPort("127.0.0.1", strconv.Itoa(n+1000))
			}
		}
	}
	wd, _ := os.Getwd()
	site, err := devtls.NewRegistry(dir, *tld).Link(devtls.Site{Name: name, Dir: wd, AppAddr: app, DashAddr: dash, TLS: true})
	if err != nil {
		fmt.Fprintln(stderr, "fletch link:", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, site)
		return 0
	}
	st := cli.StyleFor(stdout)
	fmt.Fprintf(stdout, "%s Linked %s\n", st.Green("ok"), st.Bold(site.Name))
	fmt.Fprintf(stdout, "  app        https://%s  ->  %s\n", site.Host, site.AppAddr)
	if site.DashAddr != "" {
		fmt.Fprintf(stdout, "  dashboard  https://dashboard.%s  ->  %s\n", site.Host, site.DashAddr)
	}
	fmt.Fprintln(stdout, "Run fletch proxy to serve it.")
	return 0
}

func unlinkCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("unlink", stderr)
	tld := fl.String("tld", "test", "the development TLD")
	storeFlag := fl.String("store-dir", "", "directory of sites.json (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 1 {
		fmt.Fprintln(stderr, linkUsage)
		return 2
	}
	name := cwdSiteName()
	if fl.NArg() == 1 {
		name = fl.Arg(0)
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch unlink:", err)
		return 1
	}
	found, err := devtls.NewRegistry(dir, *tld).Unlink(name)
	if err != nil {
		fmt.Fprintln(stderr, "fletch unlink:", err)
		return 1
	}
	if *asJSON {
		writeJSON(stdout, map[string]any{"name": strings.ToLower(name), "removed": found})
		return 0
	}
	if !found {
		fmt.Fprintf(stderr, "fletch unlink: no linked site %q (fletch sites lists them)\n", name)
		return 1
	}
	fmt.Fprintf(stdout, "%s Unlinked %s\n", cli.StyleFor(stdout).Green("ok"), name)
	return 0
}

func sitesCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("sites", stderr)
	tld := fl.String("tld", "test", "the development TLD")
	storeFlag := fl.String("store-dir", "", "directory of sites.json (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, linkUsage)
		return 2
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch sites:", err)
		return 1
	}
	sites, err := devtls.NewRegistry(dir, *tld).List()
	if err != nil {
		fmt.Fprintln(stderr, "fletch sites:", err)
		return 1
	}
	if sites == nil {
		sites = []devtls.Site{}
	}
	if *asJSON {
		writeJSON(stdout, sites)
		return 0
	}
	st := cli.StyleFor(stdout)
	if len(sites) == 0 {
		fmt.Fprintln(stdout, "No linked sites. Run fletch link in an app.")
		return 0
	}
	rows := make([][]string, len(sites))
	for i, s := range sites {
		rows[i] = []string{st.Cyan(s.Name), "https://" + s.Host, s.AppAddr, s.DashAddr, s.Dir}
	}
	cli.Table(stdout, st, "", []string{"NAME", "URL", "APP", "DASHBOARD", "DIR"}, rows)
	return 0
}

const proxyUsage = `usage:
  fletch proxy [--http-addr 127.0.0.1:80] [--https-addr 127.0.0.1:443] [--dns-addr 127.0.0.1:53535] [--tld test] [--store-dir <dir>] [--json]`

// proxyCmd runs the local HTTPS reverse proxy and DNS responder for the
// linked sites until ctx is done.
func proxyCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("proxy", stderr)
	httpAddr := fl.String("http-addr", "127.0.0.1:80", "address that redirects HTTP to HTTPS (empty: off)")
	httpsAddr := fl.String("https-addr", "127.0.0.1:443", "address of the HTTPS proxy")
	dnsAddr := fl.String("dns-addr", "127.0.0.1:"+strconv.Itoa(devtls.DefaultDNSPort), "UDP address of the DNS responder (empty: off)")
	tld := fl.String("tld", "test", "the development TLD")
	storeFlag := fl.String("store-dir", "", "directory of the local CA and sites.json (default $FLETCH_TLS_DIR, else ~/.fletch)")
	asJSON := fl.Bool("json", false, "print one JSON line when the proxy is listening")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, proxyUsage)
		return 2
	}
	dir, err := localStoreDir(*storeFlag)
	if err != nil {
		fmt.Fprintln(stderr, "fletch proxy:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	started := time.Now()
	store := devtls.NewStore(dir)
	reg := devtls.NewRegistry(dir, *tld)
	p := &devtls.ProxyServer{Store: store, Sites: reg, TLD: *tld, HTTPAddr: *httpAddr, HTTPSAddr: *httpsAddr, DNSAddr: *dnsAddr}
	addrs, err := p.Start(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "fletch proxy:", err)
		if strings.Contains(err.Error(), "permission denied") {
			fmt.Fprintln(stderr, "hint: binding a loopback port below 1024 needs root; run sudo fletch proxy, or use --http-addr 127.0.0.1:8080 --https-addr 127.0.0.1:8443")
		}
		return 1
	}
	defer p.Close()
	trusted := true
	if ts, err := newTruster(store, false).Status(ctx); err == nil {
		trusted = ts.Trusted
	}
	sites, _ := reg.List()
	if *asJSON {
		b, _ := json.Marshal(map[string]any{
			"event": "listening", "tld": *tld, "https": addrString(addrs.HTTPS), "http": addrString(addrs.HTTP),
			"dns": addrString(addrs.DNS), "ca_file": store.CAFile(), "trusted": trusted, "sites": len(sites),
		})
		fmt.Fprintf(stdout, "%s\n", b)
	} else {
		writeProxyBanner(stdout, p, addrs, *tld, sites, trusted, time.Since(started))
	}
	<-ctx.Done()
	if !*asJSON {
		fmt.Fprintln(stdout, "\nfletch proxy stopped.")
	}
	return 0
}

func addrString(a net.Addr) string {
	if a == nil {
		return ""
	}
	return a.String()
}

func writeProxyBanner(w io.Writer, p *devtls.ProxyServer, addrs devtls.ProxyAddrs, tld string, sites []devtls.Site, trusted bool, ready time.Duration) {
	st := cli.StyleFor(w)
	arrow := "-"
	if st.On {
		arrow = "➜"
	}
	fmt.Fprintf(w, "\n  %s %s  %s  %s\n\n", st.Bold(st.Magenta("fletch")), fletch.Version, st.Cyan("proxy"),
		st.Dim("ready in "+strconv.FormatInt(ready.Milliseconds(), 10)+" ms"))
	line := func(label, v string) {
		fmt.Fprintf(w, "  %s %s %s\n", st.Green(arrow), st.Bold(fmt.Sprintf("%-11s", label)), v)
	}
	line("HTTPS:", st.Cyan(addrString(addrs.HTTPS)))
	if addrs.HTTP != nil {
		line("HTTP:", addrString(addrs.HTTP)+st.Dim(" (redirects to HTTPS)"))
	}
	if addrs.DNS != nil {
		line("DNS:", "udp "+addrString(addrs.DNS)+st.Dim(" (*."+tld+")"))
	}
	fmt.Fprintln(w)
	if len(sites) == 0 {
		fmt.Fprintf(w, "  %s\n", st.Dim("No linked sites yet: run fletch link in an app. Links apply without a restart."))
	}
	for _, s := range sites {
		fmt.Fprintf(w, "  %s\n", st.Cyan(p.URL(s.Host)))
		if s.DashAddr != "" {
			fmt.Fprintf(w, "  %s\n", st.Cyan(p.URL("dashboard."+s.Host)))
		}
	}
	if !trusted {
		fmt.Fprintf(w, "\n  %s\n", st.Yellow("The Fletch CA is not trusted yet: run fletch tls trust so browsers accept these certificates."))
	}
	fmt.Fprintln(w)
}
