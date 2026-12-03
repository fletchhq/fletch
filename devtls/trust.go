package devtls

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// CommandRunner runs one OS command and returns its combined output.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec. Stdin is the terminal's, and sudo
// writes its password prompt to /dev/tty rather than stderr, so capturing
// the output for error messages does not hide the prompt.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = os.Stdin
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.Bytes(), err
}

// Step is one command of a plan. Sudo marks a command that needs root and
// is prefixed with sudo when the process is not root.
type Step struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
	Sudo bool     `json:"sudo,omitempty"`
}

// String is the step as a shell command line.
func (s Step) String() string {
	parts := append([]string{s.Name}, s.Args...)
	for i, p := range parts {
		if strings.ContainsAny(p, " \t'\"$\\") {
			parts[i] = "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

// TrustStatus says whether the CA is in the OS trust store.
type TrustStatus struct {
	Trusted bool   `json:"trusted"`
	Store   string `json:"store"`
	Detail  string `json:"detail,omitempty"`
}

// Truster installs the store's CA in the OS trust store. Every OS change is
// a command run through Runner, so a test can record the commands of every
// OS without touching the machine it runs on.
type Truster struct {
	Store *Store
	// GOOS picks the OS; empty means runtime.GOOS.
	GOOS string
	// Runner runs the commands; nil means ExecRunner.
	Runner CommandRunner
	// DryRun returns the plan without running it.
	DryRun bool
	// Root reports whether the process may change system files; nil means
	// the effective user is root.
	Root func() bool
	// Home is the user's home directory; empty means os.UserHomeDir.
	Home string
	// Exists reports whether a path exists; nil means os.Stat. Linux uses it
	// to tell Debian's anchor directory from Fedora's.
	Exists func(string) bool
}

func (t *Truster) goos() string {
	if t.GOOS != "" {
		return t.GOOS
	}
	return runtime.GOOS
}

func (t *Truster) runner() CommandRunner {
	if t.Runner != nil {
		return t.Runner
	}
	return ExecRunner{}
}

func (t *Truster) root() bool {
	if t.Root != nil {
		return t.Root()
	}
	return os.Geteuid() == 0
}

func (t *Truster) exists(p string) bool {
	if t.Exists != nil {
		return t.Exists(p)
	}
	_, err := os.Stat(p)
	return err == nil
}

// SystemKeychain is the macOS keychain Fletch installs its CA in. Chromium
// reads local roots only from the admin and user trust-settings domains, so
// the certificate has to sit next to its admin trust settings here.
const SystemKeychain = "/Library/Keychains/System.keychain"

// loginKeychain is where Fletch before this version put the CA on macOS.
func (t *Truster) loginKeychain() (string, error) {
	home := t.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = h
	}
	return filepath.Join(home, "Library", "Keychains", "login.keychain-db"), nil
}

// linuxAnchor is where a Linux distribution takes extra CA certificates,
// and the command that rebuilds its bundle.
type linuxAnchor struct {
	dir    string
	update Step
}

var linuxAnchors = []linuxAnchor{
	{"/usr/local/share/ca-certificates", Step{Name: "update-ca-certificates", Sudo: true}},
	{"/etc/pki/ca-trust/source/anchors", Step{Name: "update-ca-trust", Args: []string{"extract"}, Sudo: true}},
}

// linuxCAName is the file name of the CA in a Linux anchor directory;
// update-ca-certificates takes only *.crt.
const linuxCAName = "fletch-development-ca.crt"

func (t *Truster) linuxAnchor() (linuxAnchor, error) {
	for _, a := range linuxAnchors {
		if t.exists(a.dir) {
			return a, nil
		}
	}
	return linuxAnchor{}, errors.New("devtls: no known CA directory (/usr/local/share/ca-certificates or /etc/pki/ca-trust/source/anchors); install the CA by hand from " + t.Store.CAFile())
}

// TrustPlan is the commands Trust runs on this OS. With DryRun it creates
// no CA: the plan names the file the CA would be written to.
func (t *Truster) TrustPlan() ([]Step, error) {
	if !t.DryRun {
		if _, err := t.Store.EnsureCA(); err != nil {
			return nil, err
		}
	}
	ca := t.Store.CAFile()
	switch t.goos() {
	case "darwin":
		return []Step{{Name: "security", Args: []string{"add-trusted-cert", "-d", "-r", "trustRoot", "-k", SystemKeychain, ca}, Sudo: true}}, nil
	case "linux":
		a, err := t.linuxAnchor()
		if err != nil {
			return nil, err
		}
		return []Step{{Name: "cp", Args: []string{ca, filepath.Join(a.dir, linuxCAName)}, Sudo: true}, a.update}, nil
	case "windows":
		return []Step{{Name: "certutil", Args: []string{"-user", "-addstore", "Root", ca}}}, nil
	}
	return nil, fmt.Errorf("devtls: no trust store support for %s; trust %s by hand", t.goos(), ca)
}

// existingCA loads the CA without creating one; nil means there is none.
func (t *Truster) existingCA() (*x509.Certificate, error) {
	cert, _, err := loadCA(t.Store.CAFile(), t.Store.CAKeyFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return cert, err
}

// UntrustPlan is the commands Untrust runs on this OS. It creates no CA;
// without one there is nothing of Fletch's to remove, except on Linux,
// where the anchor file is found by name. On macOS it first reads, without
// changing anything, which keychains hold the CA, so a CA left only in the
// login keychain by an older Fletch is removed without touching
// System.keychain.
func (t *Truster) UntrustPlan(ctx context.Context) ([]Step, error) {
	if t.goos() == "linux" {
		a, err := t.linuxAnchor()
		if err != nil {
			return nil, err
		}
		return []Step{{Name: "rm", Args: []string{"-f", filepath.Join(a.dir, linuxCAName)}, Sudo: true}, a.update}, nil
	}
	ca, err := t.existingCA()
	if err != nil {
		return nil, err
	}
	switch t.goos() {
	case "darwin":
		if ca == nil {
			return nil, nil
		}
		kc, err := t.loginKeychain()
		if err != nil {
			return nil, err
		}
		fp := CAFingerprint(ca)
		inSystem := len(t.keychainHashes(ctx, ca, SystemKeychain)[fp]) > 0
		inLogin := len(t.keychainHashes(ctx, ca, kc)[fp]) > 0
		var plan []Step
		if out, err := t.runner().Run(ctx, "security", "dump-trust-settings", "-d"); err == nil && len(adminTrustEntries(out, ca.Subject.CommonName)) > 0 {
			plan = append(plan, Step{Name: "security", Args: []string{"remove-trusted-cert", "-d", t.Store.CAFile()}, Sudo: true})
		}
		if inLogin {
			plan = append(plan, Step{Name: "security", Args: []string{"delete-certificate", "-Z", fp, kc}})
		}
		if inSystem {
			plan = append(plan, Step{Name: "security", Args: []string{"delete-certificate", "-Z", fp, SystemKeychain}, Sudo: true})
		}
		return plan, nil
	case "windows":
		if ca == nil {
			return nil, nil
		}
		return []Step{{Name: "certutil", Args: []string{"-user", "-delstore", "Root", ca.SerialNumber.Text(16)}}}, nil
	}
	return nil, fmt.Errorf("devtls: no trust store support for %s", t.goos())
}

// Trust installs the CA, or with DryRun only returns the commands it would
// run. Commands that need root get a sudo prefix when the process is not
// root.
func (t *Truster) Trust(ctx context.Context) ([]Step, error) {
	plan, err := t.TrustPlan()
	if err != nil {
		return nil, err
	}
	return t.run(ctx, plan)
}

// Untrust removes the CA from the trust store, or plans it with DryRun.
func (t *Truster) Untrust(ctx context.Context) ([]Step, error) {
	plan, err := t.UntrustPlan(ctx)
	if err != nil {
		return nil, err
	}
	return t.run(ctx, plan)
}

func (t *Truster) run(ctx context.Context, plan []Step) ([]Step, error) {
	out := make([]Step, len(plan))
	for i, s := range plan {
		if s.Sudo && !t.root() {
			s = Step{Name: "sudo", Args: append([]string{s.Name}, s.Args...), Sudo: true}
		}
		out[i] = s
	}
	if t.DryRun {
		return out, nil
	}
	for _, s := range out {
		if b, err := t.runner().Run(ctx, s.Name, s.Args...); err != nil {
			return out, fmt.Errorf("devtls: %s: %w\n%s", s, err, bytes.TrimSpace(b))
		}
	}
	return out, nil
}

// Status reports whether the CA is in the trust store. It only reads.
func (t *Truster) Status(ctx context.Context) (TrustStatus, error) {
	ca, err := t.Store.EnsureCA()
	if err != nil {
		return TrustStatus{}, err
	}
	switch t.goos() {
	case "darwin":
		return t.darwinStatus(ctx, ca)
	case "linux":
		a, err := t.linuxAnchor()
		if err != nil {
			return TrustStatus{Detail: err.Error()}, nil
		}
		path := filepath.Join(a.dir, linuxCAName)
		installed, _ := os.ReadFile(path)
		mine, _ := os.ReadFile(t.Store.CAFile())
		return TrustStatus{Store: path, Trusted: len(mine) > 0 && bytes.Equal(installed, mine)}, nil
	case "windows":
		_, err := t.runner().Run(ctx, "certutil", "-user", "-verifystore", "Root", ca.SerialNumber.Text(16))
		return TrustStatus{Store: `CurrentUser\Root`, Trusted: err == nil}, nil
	}
	return TrustStatus{Detail: "no trust store support for " + t.goos()}, nil
}

func (t *Truster) darwinStatus(ctx context.Context, ca *x509.Certificate) (TrustStatus, error) {
	st := TrustStatus{Store: SystemKeychain}
	cn := ca.Subject.CommonName
	fp := CAFingerprint(ca)
	system := t.keychainHashes(ctx, ca, SystemKeychain)
	if len(system[fp]) == 0 {
		kc, err := t.loginKeychain()
		if err != nil {
			return TrustStatus{}, err
		}
		if len(t.keychainHashes(ctx, ca, kc)[fp]) > 0 {
			st.Detail = "the CA is only in " + kc + " (from an older Fletch), where Chrome and other Chromium browsers do not trust it; run fletch tls trust to install it in " + SystemKeychain
			return st, nil
		}
		st.Detail = "the CA is not in " + SystemKeychain + "; run fletch tls trust"
		return st, nil
	}
	out, err := t.runner().Run(ctx, "security", "dump-trust-settings", "-d")
	var entries []adminTrust
	if err == nil {
		entries = adminTrustEntries(out, cn)
	}
	granted, denied := 0, false
	for _, e := range entries {
		g, d := e.ssl()
		denied = denied || d
		if g && !d {
			granted++
		}
	}
	switch {
	case len(entries) == 0:
		st.Detail = "the CA is in " + SystemKeychain + " but has no admin trust settings; run fletch tls trust"
	case denied:
		st.Detail = "the admin trust settings for " + cn + " deny SSL; run fletch tls untrust, then fletch tls trust"
	case granted == 0:
		st.Detail = "the admin trust settings for " + cn + " do not trust it for SSL; run fletch tls trust"
	case granted < len(entries) || granted < len(system):
		// security dump-trust-settings names certificates but prints no
		// hash, so with several certificates of this name it cannot tell
		// which of them the trust settings belong to.
		st.Detail = fmt.Sprintf("%d certificates named %s are in %s or have admin trust settings, and not all are trusted for SSL, so this CA's trust is unknown; delete the others with sudo security delete-certificate -Z <SHA-1> %s, then run fletch tls trust", max(len(entries), len(system)), cn, SystemKeychain, SystemKeychain)
	default:
		st.Trusted = true
	}
	return st, nil
}

// keychainHashes is the SHA-1 hashes of the certificates in kc named like
// ca, as security find-certificate -Z prints them. It only reads.
func (t *Truster) keychainHashes(ctx context.Context, ca *x509.Certificate, kc string) map[string][]string {
	out, err := t.runner().Run(ctx, "security", "find-certificate", "-a", "-Z", "-c", ca.Subject.CommonName, kc)
	hashes := map[string][]string{}
	if err != nil {
		return hashes
	}
	for _, line := range strings.Split(string(out), "\n") {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), "SHA-1 hash: "); ok {
			h = strings.ToUpper(strings.TrimSpace(h))
			hashes[h] = append(hashes[h], kc)
		}
	}
	return hashes
}

// adminTrust is one "Cert N: <name>" section of security dump-trust-settings.
type adminTrust struct {
	// count is the "Number of trust settings" line; -1 when it is missing.
	count    int
	settings []map[string]string
}

// sslPolicy is how security prints the SSL policy OID, and the OID itself
// for a tool that prints it dotted.
var sslPolicy = map[string]bool{"SSL": true, "1.2.840.113635.100.1.3": true}

// ssl reports whether the section trusts its certificate as a root for SSL,
// and whether it denies it. An empty trust settings array is an
// unconditional trustRoot, which is what add-trusted-cert -d -r trustRoot
// writes. A setting with no Policy OID applies to every policy, and one
// with no Result Type means kSecTrustSettingsResultTrustRoot. A setting
// scoped to one application or one host name grants nothing in general,
// but its deny still counts.
func (e adminTrust) ssl() (granted, denied bool) {
	if e.count == 0 {
		return true, false
	}
	for _, s := range e.settings {
		if p, ok := s["Policy OID"]; ok && !sslPolicy[p] {
			continue
		}
		result, ok := s["Result Type"]
		if !ok {
			result = "kSecTrustSettingsResultTrustRoot"
		}
		switch result {
		case "kSecTrustSettingsResultDeny":
			denied = true
		case "kSecTrustSettingsResultTrustRoot", "kSecTrustSettingsResultTrustAsRoot":
			_, app := s["Application"]
			_, host := s["Policy String"]
			granted = granted || !app && !host
		}
	}
	return granted, denied
}

// adminTrustEntries parses security dump-trust-settings output and returns
// the sections of the certificates named cn. A section runs from its
// "Cert <digits>: <name>" line to the next one.
func adminTrustEntries(out []byte, cn string) []adminTrust {
	var entries []adminTrust
	var cur *adminTrust
	var setting map[string]string
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(raw)
		if head, name, ok := strings.Cut(line, ": "); ok && isIndexed(head, "Cert ") {
			cur, setting = nil, nil
			if name == cn {
				entries = append(entries, adminTrust{count: -1})
				cur = &entries[len(entries)-1]
			}
			continue
		}
		if cur == nil {
			continue
		}
		if head, ok := strings.CutSuffix(line, ":"); ok && isIndexed(head, "Trust Setting ") {
			setting = map[string]string{}
			cur.settings = append(cur.settings, setting)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "Number of trust settings" && setting == nil {
			if n, err := strconv.Atoi(value); err == nil {
				cur.count = n
			}
			continue
		}
		if setting != nil {
			setting[key] = value
		}
	}
	return entries
}

// isIndexed reports whether s is prefix followed by one or more digits.
func isIndexed(s, prefix string) bool {
	n, ok := strings.CutPrefix(s, prefix)
	if !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
