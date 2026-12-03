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
// is prefixed with sudo when the process is not root. A failed Optional
// step does not stop the plan.
type Step struct {
	Name     string   `json:"name"`
	Args     []string `json:"args"`
	Sudo     bool     `json:"sudo,omitempty"`
	Optional bool     `json:"optional,omitempty"`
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

// TrustPlan is the commands Trust runs on this OS.
func (t *Truster) TrustPlan() ([]Step, error) {
	if _, err := t.Store.EnsureCA(); err != nil {
		return nil, err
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

// UntrustPlan is the commands Untrust runs on this OS.
func (t *Truster) UntrustPlan() ([]Step, error) {
	ca, err := t.Store.EnsureCA()
	if err != nil {
		return nil, err
	}
	switch t.goos() {
	case "darwin":
		kc, err := t.loginKeychain()
		if err != nil {
			return nil, err
		}
		fp := CAFingerprint(ca)
		return []Step{
			{Name: "security", Args: []string{"remove-trusted-cert", "-d", t.Store.CAFile()}, Sudo: true},
			{Name: "security", Args: []string{"delete-certificate", "-Z", fp, kc}, Optional: true},
			{Name: "security", Args: []string{"delete-certificate", "-Z", fp, SystemKeychain}, Sudo: true},
		}, nil
	case "linux":
		a, err := t.linuxAnchor()
		if err != nil {
			return nil, err
		}
		return []Step{{Name: "rm", Args: []string{"-f", filepath.Join(a.dir, linuxCAName)}, Sudo: true}, a.update}, nil
	case "windows":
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
	plan, err := t.UntrustPlan()
	if err != nil {
		return nil, err
	}
	return t.run(ctx, plan)
}

func (t *Truster) run(ctx context.Context, plan []Step) ([]Step, error) {
	out := make([]Step, len(plan))
	for i, s := range plan {
		if s.Sudo && !t.root() {
			s = Step{Name: "sudo", Args: append([]string{s.Name}, s.Args...), Sudo: true, Optional: s.Optional}
		}
		out[i] = s
	}
	if t.DryRun {
		return out, nil
	}
	for _, s := range out {
		if b, err := t.runner().Run(ctx, s.Name, s.Args...); err != nil && !s.Optional {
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
	inKeychain := func(kc string) bool {
		out, err := t.runner().Run(ctx, "security", "find-certificate", "-a", "-Z", "-c", cn, kc)
		return err == nil && bytes.Contains(out, []byte(CAFingerprint(ca)))
	}
	if inKeychain(SystemKeychain) {
		out, err := t.runner().Run(ctx, "security", "dump-trust-settings", "-d")
		if err == nil && hasTrustSettings(out, cn) {
			st.Trusted = true
			return st, nil
		}
		st.Detail = "the CA is in " + SystemKeychain + " but has no admin trust settings; run fletch tls trust"
		return st, nil
	}
	kc, err := t.loginKeychain()
	if err != nil {
		return TrustStatus{}, err
	}
	if inKeychain(kc) {
		st.Detail = "the CA is only in " + kc + " (from an older Fletch), where Chrome and other Chromium browsers do not trust it; run fletch tls trust to install it in " + SystemKeychain
		return st, nil
	}
	st.Detail = "the CA is not in " + SystemKeychain + "; run fletch tls trust"
	return st, nil
}

// hasTrustSettings reports whether security dump-trust-settings output lists
// a certificate named cn, as a "Cert N: <cn>" line.
func hasTrustSettings(out []byte, cn string) bool {
	for _, line := range strings.Split(string(out), "\n") {
		head, name, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if ok && strings.HasPrefix(head, "Cert ") && name == cn {
			return true
		}
	}
	return false
}
