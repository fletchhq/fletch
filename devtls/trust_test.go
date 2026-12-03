package devtls

import (
	"context"
	"errors"
	"os"
	"strconv"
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
	cn := ca.Subject.CommonName
	probes := []string{
		"security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain",
		"security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db",
		"security dump-trust-settings -d",
	}
	installed := map[string]string{
		probes[0]: "SHA-1 hash: " + fp + "\n",
		probes[1]: "SHA-1 hash: " + fp + "\n",
		probes[2]: "Number of trusted certs = 1\nCert 0: " + cn + "\n   Number of trust settings : 0\n",
	}
	debian := func(p string) bool { return p == "/usr/local/share/ca-certificates" }
	fedora := func(p string) bool { return p == "/etc/pki/ca-trust/source/anchors" }
	for _, tc := range []struct {
		name    string
		tr      Truster
		out     map[string]string
		trust   []string
		untrust []string
	}{
		{
			name:  "darwin as a user",
			tr:    Truster{GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return false }},
			out:   installed,
			trust: []string{"sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " + s.CAFile()},
			untrust: []string{
				probes[0], probes[1], probes[2],
				"sudo security remove-trusted-cert -d " + s.CAFile(),
				"security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db",
				"sudo security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain",
			},
		},
		{
			name:  "darwin as root",
			tr:    Truster{GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return true }},
			out:   installed,
			trust: []string{"security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " + s.CAFile()},
			untrust: []string{
				probes[0], probes[1], probes[2],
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
			rec := &recorder{out: tc.out}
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

			dry := &recorder{out: tc.out}
			tr.Runner, tr.DryRun = dry, true
			plan, err := tr.Trust(context.Background())
			if err != nil || len(dry.cmds) != 0 || len(plan) != len(tc.trust) || plan[0].String() != tc.trust[0] {
				t.Errorf("dry run ran %q, planned %v, %v", dry.cmds, plan, err)
			}
		})
	}
}

func TestTrustDryRunCreatesNoCA(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			s := NewStore(t.TempDir())
			tr := Truster{Store: s, GOOS: goos, Home: "/Users/ada", Exists: func(p string) bool { return p == "/usr/local/share/ca-certificates" }, Runner: &recorder{}, DryRun: true}
			plan, err := tr.Trust(context.Background())
			if err != nil || len(plan) == 0 || !strings.Contains(strings.Join(plan[0].Args, " "), s.CAFile()) {
				t.Errorf("plan = %v, %v; want one that names %s", plan, err, s.CAFile())
			}
			if _, err := tr.Untrust(context.Background()); err != nil {
				t.Errorf("untrust dry run: %v", err)
			}
			if _, err := os.Stat(s.CAFile()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("dry run created the CA: %v", err)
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

// section and setting build security dump-trust-settings output in the
// layout of Apple's trusted_cert_dump.c.
func section(cn string, settings ...string) string {
	out := "Cert 0: " + cn + "\n   Number of trust settings : " + strconv.Itoa(len(settings)) + "\n"
	for i, s := range settings {
		out += "   Trust Setting " + strconv.Itoa(i) + ":\n" + s
	}
	return out
}

func setting(policy, result string) string {
	var out string
	if policy != "" {
		out += "      Policy OID            : " + policy + "\n"
	}
	if result != "" {
		out += "      Result Type           : " + result + "\n"
	}
	return out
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
	trusted := "Number of trusted certs = 2\nCert 0: portless Local CA\n   Number of trust settings : 0\nCert 1: " + cn + "\n   Number of trust settings : 0\n"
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
			name:    "trustRoot for SSL and unconstrained",
			out:     map[string]string{findSystem: mine, dump: section(cn, setting("SSL", "kSecTrustSettingsResultTrustRoot"), setting("", "kSecTrustSettingsResultTrustRoot"))},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:    "unconstrained trustRoot",
			out:     map[string]string{findSystem: mine, dump: section(cn, setting("", "kSecTrustSettingsResultTrustRoot"))},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:    "SSL with the default result",
			out:     map[string]string{findSystem: mine, dump: section(cn, setting("SSL", ""))},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:    "trustAsRoot for SSL",
			out:     map[string]string{findSystem: mine, dump: section(cn, setting("SSL", "kSecTrustSettingsResultTrustAsRoot"))},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:   "deny",
			out:    map[string]string{findSystem: mine, dump: section(cn, setting("", "kSecTrustSettingsResultDeny"))},
			detail: "deny SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "SSL deny wins over an unconstrained trustRoot",
			out:    map[string]string{findSystem: mine, dump: section(cn, setting("", "kSecTrustSettingsResultTrustRoot"), setting("SSL", "kSecTrustSettingsResultDeny"))},
			detail: "deny SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "a deny in a second section for the same name wins",
			out:    map[string]string{findSystem: mine, dump: section(cn) + section(cn, setting("SSL", "kSecTrustSettingsResultDeny"))},
			detail: "deny SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:    "an S/MIME deny does not touch SSL",
			out:     map[string]string{findSystem: mine, dump: section(cn, setting("SMIME", "kSecTrustSettingsResultDeny"), setting("SSL", "kSecTrustSettingsResultTrustRoot"))},
			trusted: true,
			cmds:    []string{findSystem, dump},
		},
		{
			name:   "S/MIME only",
			out:    map[string]string{findSystem: mine, dump: section(cn, setting("SMIME", "kSecTrustSettingsResultTrustRoot"))},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "unspecified only",
			out:    map[string]string{findSystem: mine, dump: section(cn, setting("SSL", "kSecTrustSettingsResultUnspecified"))},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "trustRoot for one application only",
			out:    map[string]string{findSystem: mine, dump: section(cn, setting("SSL", "kSecTrustSettingsResultTrustRoot")+"      Application           : /Applications/Foo.app\n")},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "a count with no settings listed",
			out:    map[string]string{findSystem: mine, dump: "Cert 0: " + cn + "\n   Number of trust settings : 2\n"},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "a header with no count",
			out:    map[string]string{findSystem: mine, dump: "Cert 0: " + cn + "\n"},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "malformed header",
			out:    map[string]string{findSystem: mine, dump: "Cert not-an-index: " + cn + "\n   Number of trust settings : 0\n"},
			detail: "no admin trust settings",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "an empty index",
			out:    map[string]string{findSystem: mine, dump: "Cert : " + cn + "\n   Number of trust settings : 0\n"},
			detail: "no admin trust settings",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "another section's settings do not leak into this one",
			out:    map[string]string{findSystem: mine, dump: "Cert 0: other\n   Number of trust settings : 0\nCert 1: " + cn + "\n   Number of trust settings : 1\n   Trust Setting 0:\n      Policy OID            : SMIME\n"},
			detail: "do not trust it for SSL",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "an older CA of the same name in System.keychain",
			out:    map[string]string{findSystem: "SHA-1 hash: 0000\n" + mine, dump: trusted},
			detail: "2 certificates named",
			cmds:   []string{findSystem, dump},
		},
		{
			name:   "two trust sections for the name, one without SSL trust",
			out:    map[string]string{findSystem: mine, dump: section(cn) + section(cn, setting("SMIME", ""))},
			detail: "2 certificates named",
			cmds:   []string{findSystem, dump},
		},
		{
			name:    "two CAs of the name, both trusted",
			out:     map[string]string{findSystem: "SHA-1 hash: 0000\n" + mine, dump: section(cn) + section(cn, setting("SSL", ""))},
			trusted: true,
			cmds:    []string{findSystem, dump},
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

func TestDarwinUntrustPlansWhatIsInstalled(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp, cn := CAFingerprint(ca), ca.Subject.CommonName
	findSystem := "security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain"
	findLogin := "security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db"
	dump := "security dump-trust-settings -d"
	removeTrust := "sudo security remove-trusted-cert -d " + s.CAFile()
	deleteLogin := "security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db"
	deleteSystem := "sudo security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain"
	mine := "SHA-1 hash: " + fp + "\n"
	for _, tc := range []struct {
		name string
		out  map[string]string
		err  map[string]error
		plan []string
		fail string
	}{
		{
			name: "legacy login keychain only",
			out:  map[string]string{findSystem: "", findLogin: mine, dump: section(cn)},
			plan: []string{removeTrust, deleteLogin},
		},
		{
			name: "legacy login keychain only, without admin trust",
			out:  map[string]string{findSystem: "", findLogin: mine, dump: "Number of trusted certs = 0\n"},
			plan: []string{deleteLogin},
		},
		{
			name: "System.keychain only",
			out:  map[string]string{findSystem: mine, findLogin: "", dump: section(cn)},
			plan: []string{removeTrust, deleteSystem},
		},
		{
			name: "another CA of the name in System.keychain is left alone",
			out:  map[string]string{findSystem: "SHA-1 hash: 0000\n", findLogin: mine, dump: section(cn)},
			plan: []string{removeTrust, deleteLogin},
		},
		{
			name: "nowhere",
			err:  map[string]error{findSystem: errors.New("exit status 44"), findLogin: errors.New("exit status 44"), dump: errors.New("exit status 1")},
		},
		{
			name: "a failed sudo is reported",
			out:  map[string]string{findSystem: "", findLogin: mine, dump: section(cn), removeTrust: "sudo: a password is required"},
			err:  map[string]error{removeTrust: errors.New("exit status 1")},
			plan: []string{removeTrust, deleteLogin},
			fail: "a password is required",
		},
		{
			name: "a failed login keychain delete is reported",
			out:  map[string]string{findSystem: "", findLogin: mine, dump: "", deleteLogin: "SecKeychainItemDelete: The user name or passphrase you entered is not correct."},
			err:  map[string]error{deleteLogin: errors.New("exit status 1")},
			plan: []string{deleteLogin},
			fail: "login.keychain-db",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Root: func() bool { return false }}
			tr.Runner, tr.DryRun = &recorder{out: tc.out, err: tc.err}, true
			plan, err := tr.Untrust(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range plan {
				got = append(got, p.String())
			}
			if strings.Join(got, "\n") != strings.Join(tc.plan, "\n") {
				t.Errorf("plan:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.plan, "\n"))
			}

			rec := &recorder{out: tc.out, err: tc.err}
			tr.Runner, tr.DryRun = rec, false
			_, err = tr.Untrust(context.Background())
			if tc.fail == "" && err != nil || tc.fail != "" && (err == nil || !strings.Contains(err.Error(), tc.fail)) {
				t.Errorf("untrust error = %v, want %q", err, tc.fail)
			}
			want := append([]string{findSystem, findLogin, dump}, tc.plan...)
			if tc.fail != "" {
				want = want[:4]
			}
			if strings.Join(rec.cmds, "\n") != strings.Join(want, "\n") {
				t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(rec.cmds, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestUntrustWithoutACA(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		s := NewStore(t.TempDir())
		rec := &recorder{}
		plan, err := (&Truster{Store: s, GOOS: goos, Home: "/Users/ada", Runner: rec}).Untrust(context.Background())
		if err != nil || len(plan) != 0 || len(rec.cmds) != 0 {
			t.Errorf("%s: plan %v, ran %v, err %v; want nothing", goos, plan, rec.cmds, err)
		}
		if _, err := os.Stat(s.CAFile()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: untrust created the CA", goos)
		}
	}
}
