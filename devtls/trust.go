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
	"time"
)

// CommandRunner runs one OS command and returns its combined output.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec. Stdin is the terminal's, and sudo
// writes its password prompt to /dev/tty rather than stderr, so capturing
// the output for error messages does not hide the prompt.
type ExecRunner struct{}

// Run runs name with args and returns its combined output.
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
		system, err := t.keychainHashes(ctx, ca, SystemKeychain)
		if err != nil {
			return nil, err
		}
		login, err := t.keychainHashes(ctx, ca, kc)
		if err != nil {
			return nil, err
		}
		inSystem, inLogin := system[fp], login[fp]
		admin, err := t.adminTrustSettings(ctx)
		if err != nil {
			return nil, err
		}
		var plan []Step
		if _, ok := admin[fp]; ok {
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
	fp := CAFingerprint(ca)
	system, err := t.keychainHashes(ctx, ca, SystemKeychain)
	if err != nil {
		return TrustStatus{}, err
	}
	if !system[fp] {
		kc, err := t.loginKeychain()
		if err != nil {
			return TrustStatus{}, err
		}
		login, err := t.keychainHashes(ctx, ca, kc)
		if err != nil {
			return TrustStatus{}, err
		}
		if login[fp] {
			st.Detail = "the CA is only in " + kc + " (from an older Fletch), where Chrome and other Chromium browsers do not trust it; run fletch tls trust to install it in " + SystemKeychain
			return st, nil
		}
		st.Detail = "the CA is not in " + SystemKeychain + "; run fletch tls trust"
		return st, nil
	}
	admin, err := t.adminTrustSettings(ctx)
	if err != nil {
		return TrustStatus{}, err
	}
	entry, ok := admin[fp]
	if !ok {
		st.Detail = "the CA is in " + SystemKeychain + " but has no admin trust settings for SHA-1 " + fp + "; run fletch tls trust"
		return st, nil
	}
	granted, denied, err := entry.ssl()
	switch {
	case err != nil:
		st.Detail = "the admin trust settings for SHA-1 " + fp + " are malformed (" + err.Error() + "); run fletch tls untrust, then fletch tls trust"
	case denied:
		st.Detail = "the admin trust settings for SHA-1 " + fp + " deny SSL; run fletch tls untrust, then fletch tls trust"
	case !granted:
		st.Detail = "the admin trust settings for SHA-1 " + fp + " do not trust it as a root for SSL; run fletch tls trust"
	default:
		st.Trusted = true
	}
	return st, nil
}

// keychainHashes is the set of SHA-1 hashes of the certificates in kc named
// like ca, as security find-certificate -Z prints them. It only reads. A
// search that finds nothing is an empty set; any other failure is an error,
// so a keychain that cannot be read is not taken for one without the CA.
func (t *Truster) keychainHashes(ctx context.Context, ca *x509.Certificate, kc string) (map[string]bool, error) {
	out, err := t.runner().Run(ctx, "security", "find-certificate", "-a", "-Z", "-c", ca.Subject.CommonName, kc)
	hashes := map[string]bool{}
	if err != nil {
		if bytes.Contains(out, []byte("could not be found")) {
			return hashes, nil
		}
		return nil, fmt.Errorf("devtls: security find-certificate in %s: %w\n%s", kc, err, bytes.TrimSpace(out))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), "SHA-1 hash: "); ok {
			hashes[strings.ToUpper(strings.TrimSpace(h))] = true
		}
	}
	return hashes, nil
}

// adminTrustSettings reads the admin trust-settings domain, keyed by each
// certificate's SHA-1 in upper-case hex. It only reads: security
// trust-settings-export -d needs no root, but writes only to a file
// (/dev/stdout fails with EACCES), so it goes to a private temp directory
// that is removed afterwards.
func (t *Truster) adminTrustSettings(ctx context.Context) (map[string]adminTrust, error) {
	dir, err := os.MkdirTemp("", "fletch-trust-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "admin.plist")
	out, err := t.runner().Run(ctx, "security", "trust-settings-export", "-d", file)
	if err != nil {
		if bytes.Contains(out, []byte("No Trust Settings were found")) {
			return map[string]adminTrust{}, nil
		}
		return nil, fmt.Errorf("devtls: security trust-settings-export -d: %w\n%s", err, bytes.TrimSpace(out))
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("devtls: security trust-settings-export -d wrote no file: %w", err)
	}
	return parseAdminTrust(b)
}

// adminTrust is one certificate's record in an exported trust-settings
// plist. settings is nil when the record has no trustSettings array; err
// is set when the record is not shaped as Apple writes it.
type adminTrust struct {
	settings []map[string]any
	err      error
}

// parseAdminTrust parses the plist of security trust-settings-export. A
// document that is not a plist with a trustList dict is an error; a single
// malformed record is kept with its err set, so it reads as untrusted
// without hiding the records around it.
func parseAdminTrust(b []byte) (map[string]adminTrust, error) {
	v, err := parsePlist(b)
	if err != nil {
		return nil, fmt.Errorf("devtls: admin trust settings: %w", err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("devtls: admin trust settings: the plist is not a dict")
	}
	list, ok := root["trustList"].(map[string]any)
	if !ok {
		return nil, errors.New("devtls: admin trust settings: no trustList dict")
	}
	entries := make(map[string]adminTrust, len(list))
	for key, rec := range list {
		fp := strings.ToUpper(key)
		d, ok := rec.(map[string]any)
		if !ok {
			entries[fp] = adminTrust{err: errors.New("the record is not a dict")}
			continue
		}
		if err := checkRecordIdentity(d); err != nil {
			entries[fp] = adminTrust{err: err}
			continue
		}
		raw, present := d["trustSettings"]
		if !present {
			entries[fp] = adminTrust{}
			continue
		}
		arr, ok := raw.([]any)
		if !ok {
			entries[fp] = adminTrust{err: errors.New("trustSettings is not an array")}
			continue
		}
		e := adminTrust{settings: []map[string]any{}}
		for _, s := range arr {
			m, ok := s.(map[string]any)
			if !ok {
				e.err = errors.New("a trust setting is not a dict")
				break
			}
			e.settings = append(e.settings, m)
		}
		entries[fp] = e
	}
	return entries, nil
}

// checkRecordIdentity requires the issuerName, serialNumber, and modDate
// that Apple writes on every trust record, so a bare <dict/> under the
// right hash does not read as an unconditional trustRoot.
func checkRecordIdentity(d map[string]any) error {
	for _, k := range []string{"issuerName", "serialNumber"} {
		v, present := d[k]
		if !present {
			return fmt.Errorf("%s is missing", k)
		}
		if b, ok := v.([]byte); !ok || len(b) == 0 {
			return fmt.Errorf("%s is not non-empty data", k)
		}
	}
	v, present := d["modDate"]
	if !present {
		return errors.New("modDate is missing")
	}
	if t, ok := v.(time.Time); !ok || t.IsZero() {
		return errors.New("modDate is not a date")
	}
	return nil
}

// The kSecTrustSettingsResult values of Apple's SecTrustSettings.h.
const (
	resultTrustRoot   = 1
	resultTrustAsRoot = 2
	resultDeny        = 3
)

// keyUseSignCert is kSecTrustSettingsKeyUseSignCert; kSecTrustSettingsKeyUseAny
// (-1, or 0xffffffff unsigned) has it set too.
const keyUseSignCert = 0x04

// sslPolicy is the Apple SSL policy OID (kSecPolicyAppleSSL) and the names
// a trust setting may carry for it.
var sslPolicy = map[string]bool{"1.2.840.113635.100.1.3": true, "SSL": true, "apple-ssl": true}

// ssl reports whether the record trusts its certificate as a root for SSL
// in general, and whether it denies it for SSL. No trustSettings, or an
// empty array, is an unconditional trustRoot, which is what
// add-trusted-cert -d -r trustRoot writes. A setting applies to SSL when it
// has no kSecTrustSettingsPolicy or names the SSL policy. It grants only
// with a trustRoot or trustAsRoot result (none means trustRoot), a key
// usage that allows signing certificates (none means any), and no
// application or policy-string scope. A deny that applies to SSL counts
// whatever its scope.
func (e adminTrust) ssl() (granted, denied bool, err error) {
	if e.err != nil {
		return false, false, e.err
	}
	if len(e.settings) == 0 {
		return true, false, nil
	}
	for i, s := range e.settings {
		applies := true
		if p, ok := s["kSecTrustSettingsPolicy"]; ok {
			name, err := policyName(p)
			if err != nil {
				return false, false, fmt.Errorf("trust setting %d: %w", i, err)
			}
			applies = sslPolicy[name]
		}
		result := int64(resultTrustRoot)
		if r, ok := s["kSecTrustSettingsResult"]; ok {
			n, isInt := r.(int64)
			if !isInt {
				return false, false, fmt.Errorf("trust setting %d: kSecTrustSettingsResult is not an integer", i)
			}
			result = n
		}
		keyUsageOK := true
		if k, ok := s["kSecTrustSettingsKeyUsage"]; ok {
			n, isInt := k.(int64)
			if !isInt {
				return false, false, fmt.Errorf("trust setting %d: kSecTrustSettingsKeyUsage is not an integer", i)
			}
			keyUsageOK = n&keyUseSignCert != 0
		}
		if !applies {
			continue
		}
		_, app := s["kSecTrustSettingsApplication"]
		_, host := s["kSecTrustSettingsPolicyString"]
		switch result {
		case resultDeny:
			denied = true
		case resultTrustRoot, resultTrustAsRoot:
			granted = granted || keyUsageOK && !app && !host
		}
	}
	return granted, denied, nil
}

// policyName is a kSecTrustSettingsPolicy value as a dotted OID, or the
// string it holds. Apple stores the policy as the OID's DER content bytes;
// a full DER encoding, tag and length included, is accepted too.
func policyName(v any) (string, error) {
	switch p := v.(type) {
	case string:
		return p, nil
	case []byte:
		if len(p) >= 2 && p[0] == 0x06 && int(p[1]) == len(p)-2 {
			p = p[2:]
		}
		if len(p) == 0 {
			return "", errors.New("kSecTrustSettingsPolicy is empty")
		}
		var arcs []string
		var n uint64
		for i, b := range p {
			if n > 1<<56 {
				return "", errors.New("kSecTrustSettingsPolicy has an arc that is too large")
			}
			n = n<<7 | uint64(b&0x7f)
			if b&0x80 != 0 {
				if i == len(p)-1 {
					return "", errors.New("kSecTrustSettingsPolicy is a truncated OID")
				}
				continue
			}
			if arcs == nil {
				first := min(n/40, 2)
				arcs = append(arcs, strconv.FormatUint(first, 10), strconv.FormatUint(n-first*40, 10))
			} else {
				arcs = append(arcs, strconv.FormatUint(n, 10))
			}
			n = 0
		}
		return strings.Join(arcs, "."), nil
	}
	return "", errors.New("kSecTrustSettingsPolicy is neither data nor a string")
}
