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
			name:    "darwin",
			tr:      Truster{GOOS: "darwin", Home: "/Users/ada"},
			trust:   []string{"security add-trusted-cert -d -r trustRoot -k /Users/ada/Library/Keychains/login.keychain-db " + s.CAFile()},
			untrust: []string{"security remove-trusted-cert -d " + s.CAFile(), "security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db"},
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
	rec := &recorder{out: map[string]string{"security find-certificate": "SHA-1 hash: " + CAFingerprint(ca) + "\nkeychain: login"}}
	st, err := (&Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Runner: rec}).Status(context.Background())
	if err != nil || !st.Trusted || rec.cmds[0] != "security find-certificate -a -Z -c "+ca.Subject.CommonName+" /Users/ada/Library/Keychains/login.keychain-db" {
		t.Errorf("darwin status = %+v %v %q", st, err, rec.cmds)
	}
	rec = &recorder{out: map[string]string{"security find-certificate": "SHA-1 hash: 0000"}}
	if st, _ := (&Truster{Store: s, GOOS: "darwin", Home: "/x", Runner: rec}).Status(context.Background()); st.Trusted {
		t.Error("another CA counted as trusted")
	}
	rec = &recorder{err: map[string]error{"certutil -user -verifystore Root " + ca.SerialNumber.Text(16): errors.New("not found")}}
	if st, _ := (&Truster{Store: s, GOOS: "windows", Runner: rec}).Status(context.Background()); st.Trusted {
		t.Error("windows status trusted when certutil failed")
	}
}
