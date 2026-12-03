package devtls

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// recorder is a CommandRunner that records commands and runs none.
type recorder struct {
	cmds []string
	out  map[string]string
	err  map[string]error
}

func (r *recorder) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	r.cmds = append(r.cmds, line)
	for prefix, out := range r.out {
		if strings.HasPrefix(line, prefix) {
			return []byte(out), r.err[prefix]
		}
	}
	return nil, r.err[line]
}

func TestTrustCommands(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp := CAFingerprint(ca)
	serial := ca.SerialNumber.Text(16)
	debian := func(p string) bool { return p == "/usr/local/share/ca-certificates" }
	fedora := func(p string) bool { return p == "/etc/pki/ca-trust/source/anchors" }
	for _, tc := range []struct {
		name    string
		tr      Truster
		trust   []string
		untrust []string
	}{
		{
			name:  "darwin as a user",
			tr:    Truster{GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return false }},
			trust: []string{"sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " + s.CAFile()},
			untrust: []string{
				"sudo security remove-trusted-cert -d " + s.CAFile(),
				"security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db",
				"sudo security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain",
			},
		},
		{
			name:  "darwin as root",
			tr:    Truster{GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return true }},
			trust: []string{"security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " + s.CAFile()},
			untrust: []string{
				"security remove-trusted-cert -d " + s.CAFile(),
				"security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db",
				"security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain",
			},
		},
		{
			name:    "debian as a user",
			tr:      Truster{GOOS: "linux", Exists: debian, Root: func() bool { return false }},
			trust:   []string{"sudo cp " + s.CAFile() + " /usr/local/share/ca-certificates/fletch-development-ca.crt", "sudo update-ca-certificates"},
			untrust: []string{"sudo rm -f /usr/local/share/ca-certificates/fletch-development-ca.crt", "sudo update-ca-certificates"},
		},
		{
			name:    "fedora as root",
			tr:      Truster{GOOS: "linux", Exists: fedora, Root: func() bool { return true }},
			trust:   []string{"cp " + s.CAFile() + " /etc/pki/ca-trust/source/anchors/fletch-development-ca.crt", "update-ca-trust extract"},
			untrust: []string{"rm -f /etc/pki/ca-trust/source/anchors/fletch-development-ca.crt", "update-ca-trust extract"},
		},
		{
			name:    "windows",
			tr:      Truster{GOOS: "windows"},
			trust:   []string{"certutil -user -addstore Root " + s.CAFile()},
			untrust: []string{"certutil -user -delstore Root " + serial},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			tr := tc.tr
			tr.Store, tr.Runner = s, rec
			if _, err := tr.Trust(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := tr.Untrust(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := append(append([]string{}, tc.trust...), tc.untrust...)
			if strings.Join(rec.cmds, "\n") != strings.Join(want, "\n") {
				t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(rec.cmds, "\n"), strings.Join(want, "\n"))
			}

			dry := &recorder{}
			tr.Runner, tr.DryRun = dry, true
			plan, err := tr.Trust(context.Background())
			if err != nil || len(dry.cmds) != 0 || len(plan) != len(tc.trust) || plan[0].String() != tc.trust[0] {
				t.Errorf("dry run ran %q, planned %v, %v", dry.cmds, plan, err)
			}
		})
	}
}

func TestTrustErrors(t *testing.T) {
	s := NewStore(t.TempDir())
	rec := &recorder{err: map[string]error{"certutil -user -addstore Root " + s.CAFile(): errors.New("exit status 5")}}
	if _, err := (&Truster{Store: s, GOOS: "windows", Runner: rec}).Trust(context.Background()); err == nil || !strings.Contains(err.Error(), "exit status 5") {
		t.Errorf("failed command error = %v", err)
	}
	if _, err := (&Truster{Store: s, GOOS: "linux", Exists: func(string) bool { return false }, Runner: rec}).Trust(context.Background()); err == nil {
		t.Error("linux without an anchor directory succeeded")
	}
	if _, err := (&Truster{Store: s, GOOS: "plan9", Runner: rec}).Trust(context.Background()); err == nil {
		t.Error("plan9 succeeded")
	}
}

func TestTrustStatus(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, _ := s.EnsureCA()
	rec := &recorder{err: map[string]error{"certutil -user -verifystore Root " + ca.SerialNumber.Text(16): errors.New("not found")}}
	if st, _ := (&Truster{Store: s, GOOS: "windows", Runner: rec}).Status(context.Background()); st.Trusted {
		t.Error("windows status trusted when certutil failed")
	}
}

func TestDarwinTrustStatus(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	cn := ca.Subject.CommonName
	findSystem := "security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain"
	findLogin := "security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db"
	dump := "security dump-trust-settings -d"
	mine := "SHA-256 hash: 00\nSHA-1 hash: " + CAFingerprint(ca) + "\n"
	trusted := "Number of trusted certs = 2\nCert 0: portless Local CA\n   Number of trust settings : 0\nCert 1: " + cn + "\n   Number of trust settings : 1\n"
	for _, tc := range []struct {
		name    string
		out     map[string]string
		err     map[string]error
		trusted bool
		detail  string
		cmds    []string
	}{
		{
			name:    "in System.keychain with admin trust",
			out:     map[string]string{findSystem: mine, dump: trusted},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:   "in System.keychain without admin trust",
			out:    map[string]string{findSystem: mine, dump: "Number of trusted certs = 1\nCert 0: portless Local CA\n"},
			detail: "no admin trust settings",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "admin trust for a longer name only",
			out:    map[string]string{findSystem: mine, dump: "Cert 0: " + cn + " (old)\n"},
			detail: "no admin trust settings",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "no admin trust settings at all",
			out:    map[string]string{findSystem: mine, dump: "SecTrustSettingsCopyCertificates: No Trust Settings were found."},
			err:    map[string]error{dump: errors.New("exit status 1")},
			detail: "no admin trust settings",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "only in the legacy login keychain",
			out:    map[string]string{findSystem: "", findLogin: mine, dump: trusted},
			detail: "login.keychain-db",
			cmds:   []string{findSystem, findLogin},
		},
		{
			name:   "another CA with the same name in System.keychain",
			out:    map[string]string{findSystem: "SHA-1 hash: 0000\n", findLogin: "", dump: trusted},
			detail: "not in /Library/Keychains/System.keychain",
			cmds:   []string{findSystem, findLogin},
		},
		{
			name:   "nowhere",
			err:    map[string]error{findSystem: errors.New("exit status 44"), findLogin: errors.New("exit status 44")},
			detail: "not in /Library/Keychains/System.keychain",
			cmds:   []string{findSystem, findLogin},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{out: tc.out, err: tc.err}
			st, err := (&Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Runner: rec}).Status(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if st.Trusted != tc.trusted || st.Store != SystemKeychain {
				t.Errorf("status = %+v, want trusted %v", st, tc.trusted)
			}
			if tc.trusted && st.Detail != "" || !tc.trusted && (!strings.Contains(st.Detail, tc.detail) || !strings.Contains(st.Detail, "fletch tls trust")) {
				t.Errorf("detail = %q, want it to name %q and fletch tls trust", st.Detail, tc.detail)
			}
			if strings.Join(rec.cmds, "\n") != strings.Join(tc.cmds, "\n") {
				t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(rec.cmds, "\n"), strings.Join(tc.cmds, "\n"))
			}
		})
	}
}

func TestDarwinUntrustLegacyCopy(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp := CAFingerprint(ca)
	legacy := "security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db"
	system := "sudo security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain"
	tr := Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return false }}

	tr.Runner = &recorder{err: map[string]error{legacy: errors.New("exit status 44")}}
	plan, err := tr.Untrust(context.Background())
	if err != nil {
		t.Fatalf("untrust failed without a legacy copy: %v", err)
	}
	if len(plan) != 3 || !plan[1].Optional || plan[0].Optional || plan[2].Optional || !plan[2].Sudo {
		t.Errorf("plan = %+v", plan)
	}

	tr.Runner = &recorder{err: map[string]error{system: errors.New("exit status 1")}}
	if _, err := tr.Untrust(context.Background()); err == nil || !strings.Contains(err.Error(), "System.keychain") {
		t.Errorf("a failed System.keychain delete = %v, want an error", err)
	}
}
