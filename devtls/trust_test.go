package devtls

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

// recorder is a CommandRunner that records commands and runs none. The
// admin trust export is recorded as exportCmd, since its file name is a
// fresh temp path; when it succeeds, its out entry is written to that file.
type recorder struct {
	cmds []string
	out  map[string]string
	err  map[string]error
}

const exportCmd = "security trust-settings-export -d <file>"

func (r *recorder) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	file := ""
	if strings.HasPrefix(line, "security trust-settings-export -d ") {
		file, line = args[len(args)-1], exportCmd
	}
	r.cmds = append(r.cmds, line)
	for prefix, out := range r.out {
		if strings.HasPrefix(line, prefix) {
			if file != "" && r.err[prefix] == nil {
				if err := os.WriteFile(file, []byte(out), 0o600); err != nil {
					return nil, err
				}
				return []byte("...Trust Settings exported successfully.\n"), nil
			}
			return []byte(out), r.err[prefix]
		}
	}
	return nil, r.err[line]
}

// notFound is what security find-certificate prints, with exit status 44,
// when the search matches nothing.
const notFound = "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain.\n"

// trustList builds the plist security trust-settings-export writes, around
// the given records.
func trustList(records ...string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>trustList</key>
	<dict>
` + strings.Join(records, "") + `	</dict>
	<key>trustVersion</key>
	<integer>1</integer>
</dict>
</plist>
`
}

// record is one certificate's record. With no settings it has no
// trustSettings key, as add-trusted-cert -r trustRoot leaves it.
func record(fp string, settings ...string) string {
	body := identity
	if settings != nil {
		body += "<key>trustSettings</key><array>" + strings.Join(settings, "") + "</array>"
	}
	return rawRecord(fp, "<dict>"+body+"</dict>")
}

// identity is a synthetic issuerName, serialNumber, and modDate, which
// every admin trust record must carry.
const identity = "<key>issuerName</key><data>qqqqqg==</data><key>serialNumber</key><data>AQ==</data><key>modDate</key><date>2026-01-01T00:00:00Z</date>"

func rawRecord(fp, value string) string {
	return "\t\t<key>" + fp + "</key>\n\t\t" + value + "\n"
}

// ts is one trust setting dict from key and raw plist value pairs.
func ts(kv ...string) string {
	out := "<dict>"
	for i := 0; i+1 < len(kv); i += 2 {
		out += "<key>" + kv[i] + "</key>" + kv[i+1]
	}
	return out + "</dict>"
}

func integer(n int64) string { return "<integer>" + strconv.FormatInt(n, 10) + "</integer>" }

func data(b ...byte) string { return "<data>" + base64.StdEncoding.EncodeToString(b) + "</data>" }

// The DER content bytes of the Apple SSL (1.2.840.113635.100.1.3) and
// S/MIME (1.2.840.113635.100.1.8) policy OIDs.
var (
	sslOID   = data(0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x03)
	smimeOID = data(0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x08)
)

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
		exportCmd,
	}
	installed := map[string]string{
		probes[0]: "SHA-1 hash: " + fp + "\n",
		probes[1]: "SHA-1 hash: " + fp + "\n",
		probes[2]: trustList(record(fp)),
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

func TestDarwinTrustStatus(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	cn, fp := ca.Subject.CommonName, CAFingerprint(ca)
	const older = "0123456789ABCDEF0123456789ABCDEF01234567"
	findSystem := "security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain"
	findLogin := "security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db"
	mine := "SHA-256 hash: 00\nSHA-1 hash: " + fp + "\n"
	exitOne := map[string]error{exportCmd: errors.New("exit status 1")}
	inSystem := func(settings ...string) map[string]string {
		return map[string]string{findSystem: mine, exportCmd: trustList(record(older), record(fp, settings...))}
	}
	ssl := func(kv ...string) string { return ts(append([]string{"kSecTrustSettingsPolicy", sslOID}, kv...)...) }
	for _, tc := range []struct {
		name    string
		out     map[string]string
		err     map[string]error
		trusted bool
		detail  string
		cmds    []string
	}{
		{name: "unconditional trustRoot, no trustSettings key", out: inSystem(), trusted: true},
		{name: "unconditional trustRoot, empty trustSettings", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict>"+identity+"<key>trustSettings</key><array/></dict>"))}, trusted: true},
		{name: "a lower-case hash key matches", out: map[string]string{findSystem: mine, exportCmd: trustList(record(strings.ToLower(fp)))}, trusted: true},
		{
			name:   "admin trust only for an older CA of the same name in the login keychain",
			out:    map[string]string{findSystem: mine, findLogin: "SHA-1 hash: " + older + "\n", exportCmd: trustList(record(older))},
			detail: "no admin trust settings for SHA-1 " + fp,
		},
		{name: "no trust settings at all", out: map[string]string{findSystem: mine, exportCmd: "SecTrustSettingsCreateExternalRepresentation: No Trust Settings were found."}, err: exitOne, detail: "no admin trust settings"},
		{name: "an empty trustList", out: map[string]string{findSystem: mine, exportCmd: trustList()}, detail: "no admin trust settings"},
		{name: "SSL trustRoot", out: inSystem(ssl("kSecTrustSettingsResult", integer(1))), trusted: true},
		{name: "SSL by name", out: inSystem(ts("kSecTrustSettingsPolicy", "<string>SSL</string>")), trusted: true},
		{name: "SSL as a full DER OID", out: inSystem(ts("kSecTrustSettingsPolicy", data(0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x03))), trusted: true},
		{name: "SSL with the default result", out: inSystem(ssl()), trusted: true},
		{name: "SSL trustAsRoot", out: inSystem(ssl("kSecTrustSettingsResult", integer(2))), trusted: true},
		{name: "unconstrained trustRoot", out: inSystem(ts("kSecTrustSettingsResult", integer(1))), trusted: true},
		{name: "key usage any", out: inSystem(ssl("kSecTrustSettingsKeyUsage", integer(-1))), trusted: true},
		{name: "key usage any, unsigned", out: inSystem(ssl("kSecTrustSettingsKeyUsage", integer(0xffffffff))), trusted: true},
		{name: "key usage sign cert", out: inSystem(ssl("kSecTrustSettingsKeyUsage", integer(0x04))), trusted: true},
		{name: "key usage none", out: inSystem(ssl("kSecTrustSettingsKeyUsage", integer(0))), detail: "do not trust it as a root for SSL"},
		{name: "key usage signature only", out: inSystem(ssl("kSecTrustSettingsKeyUsage", integer(0x01))), detail: "do not trust it as a root for SSL"},
		{name: "deny", out: inSystem(ts("kSecTrustSettingsResult", integer(3))), detail: "deny SSL"},
		{name: "SSL deny wins over an unconstrained trustRoot", out: inSystem(ts(), ssl("kSecTrustSettingsResult", integer(3))), detail: "deny SSL"},
		{name: "an app-scoped SSL deny still denies", out: inSystem(ts(), ssl("kSecTrustSettingsResult", integer(3), "kSecTrustSettingsApplication", data(1))), detail: "deny SSL"},
		{name: "an S/MIME deny does not touch SSL", out: inSystem(ts("kSecTrustSettingsPolicy", smimeOID, "kSecTrustSettingsResult", integer(3)), ssl()), trusted: true},
		{name: "S/MIME only", out: inSystem(ts("kSecTrustSettingsPolicy", smimeOID)), detail: "do not trust it as a root for SSL"},
		{name: "unspecified", out: inSystem(ssl("kSecTrustSettingsResult", integer(4))), detail: "do not trust it as a root for SSL"},
		{name: "an unknown result", out: inSystem(ssl("kSecTrustSettingsResult", integer(9))), detail: "do not trust it as a root for SSL"},
		{name: "one application only", out: inSystem(ssl("kSecTrustSettingsApplication", data(1, 2))), detail: "do not trust it as a root for SSL"},
		{name: "one host name only", out: inSystem(ssl("kSecTrustSettingsPolicyString", "<string>shop.localhost</string>")), detail: "do not trust it as a root for SSL"},
		{name: "trustSettings not an array", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict>"+identity+"<key>trustSettings</key><dict/></dict>"))}, detail: "malformed (trustSettings is not an array)"},
		{name: "an empty record dict", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict/>"))}, detail: "malformed (issuerName is missing)"},
		{name: "a record with no serialNumber", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict><key>issuerName</key><data>qqqqqg==</data><key>modDate</key><date>2026-01-01T00:00:00Z</date></dict>"))}, detail: "malformed (serialNumber is missing)"},
		{name: "a record with no modDate", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict><key>issuerName</key><data>qqqqqg==</data><key>serialNumber</key><data>AQ==</data></dict>"))}, detail: "malformed (modDate is missing)"},
		{name: "a record with empty issuerName data", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict><key>issuerName</key><data></data><key>serialNumber</key><data>AQ==</data><key>modDate</key><date>2026-01-01T00:00:00Z</date></dict>"))}, detail: "malformed (issuerName is not non-empty data)"},
		{name: "a record with a string serialNumber", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict><key>issuerName</key><data>qqqqqg==</data><key>serialNumber</key><string>01</string><key>modDate</key><date>2026-01-01T00:00:00Z</date></dict>"))}, detail: "malformed (serialNumber is not non-empty data)"},
		{name: "a record with a string modDate", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<dict><key>issuerName</key><data>qqqqqg==</data><key>serialNumber</key><data>AQ==</data><key>modDate</key><string>2026-01-01T00:00:00Z</string></dict>"))}, detail: "malformed (modDate is not a date)"},
		{name: "a record that is not a dict", out: map[string]string{findSystem: mine, exportCmd: trustList(rawRecord(fp, "<string>x</string>"))}, detail: "malformed (the record is not a dict)"},
		{name: "a setting that is not a dict", out: inSystem("<string>x</string>"), detail: "malformed (a trust setting is not a dict)"},
		{name: "a result that is not an integer", out: inSystem(ssl("kSecTrustSettingsResult", "<string>1</string>")), detail: "malformed (trust setting 0: kSecTrustSettingsResult"},
		{name: "a key usage that is not an integer", out: inSystem(ssl("kSecTrustSettingsKeyUsage", "<true/>")), detail: "malformed (trust setting 0: kSecTrustSettingsKeyUsage"},
		{name: "a policy that is neither data nor a string", out: inSystem(ts("kSecTrustSettingsPolicy", integer(3))), detail: "malformed (trust setting 0: kSecTrustSettingsPolicy"},
		{name: "a truncated policy OID", out: inSystem(ts("kSecTrustSettingsPolicy", data(0x2a, 0x86))), detail: "malformed (trust setting 0: kSecTrustSettingsPolicy is a truncated OID"},
		{
			name:   "only in the legacy login keychain",
			out:    map[string]string{findSystem: "", findLogin: mine},
			detail: "login.keychain-db",
			cmds:   []string{findSystem, findLogin},
		},
		{
			name:   "another CA with the same name in System.keychain",
			out:    map[string]string{findSystem: "SHA-1 hash: " + older + "\n", findLogin: notFound},
			err:    map[string]error{findLogin: errors.New("exit status 44")},
			detail: "not in /Library/Keychains/System.keychain",
			cmds:   []string{findSystem, findLogin},
		},
		{
			name:   "nowhere",
			out:    map[string]string{findSystem: notFound, findLogin: notFound},
			err:    map[string]error{findSystem: errors.New("exit status 44"), findLogin: errors.New("exit status 44")},
			detail: "not in /Library/Keychains/System.keychain",
			cmds:   []string{findSystem, findLogin},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cmds == nil {
				tc.cmds = []string{findSystem, exportCmd}
			}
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

// darwinReadFailures are probe outputs that are failures, not "not found":
// each must surface as an error from Status and from Untrust.
func darwinReadFailures(cn, fp string) []struct {
	name string
	out  map[string]string
	err  map[string]error
	want string
} {
	findSystem := "security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain"
	findLogin := "security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db"
	denied := errors.New("exit status 1")
	mine := "SHA-1 hash: " + fp + "\n"
	return []struct {
		name string
		out  map[string]string
		err  map[string]error
		want string
	}{
		{name: "permission denied on every probe", out: map[string]string{findSystem: "permission denied", findLogin: "permission denied", exportCmd: "permission denied"}, err: map[string]error{findSystem: denied, findLogin: denied, exportCmd: denied}, want: "permission denied"},
		{name: "permission denied on the login keychain", out: map[string]string{findSystem: "", findLogin: "permission denied", exportCmd: trustList()}, err: map[string]error{findLogin: denied}, want: "permission denied"},
		{name: "a failure with no output", out: map[string]string{findSystem: ""}, err: map[string]error{findSystem: errors.New(`exec: "security": executable file not found in $PATH`)}, want: "executable file not found"},
		{name: "permission denied on the trust export", out: map[string]string{findSystem: mine, findLogin: "", exportCmd: "Error (13) writing x."}, err: map[string]error{exportCmd: denied}, want: "Error (13)"},
		{name: "export is not XML", out: map[string]string{findSystem: mine, findLogin: "", exportCmd: "not a plist"}, want: "plist"},
		{name: "export is truncated", out: map[string]string{findSystem: mine, findLogin: "", exportCmd: strings.TrimSuffix(trustList(record(fp)), "</plist>\n")}, want: "plist"},
		{name: "export has no trustList", out: map[string]string{findSystem: mine, findLogin: "", exportCmd: `<plist version="1.0"><dict><key>trustVersion</key><integer>1</integer></dict></plist>`}, want: "no trustList"},
		{name: "export root is not a dict", out: map[string]string{findSystem: mine, findLogin: "", exportCmd: `<plist version="1.0"><array/></plist>`}, want: "not a dict"},
	}
}

func TestDarwinStatusReportsReadFailures(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range darwinReadFailures(ca.Subject.CommonName, CAFingerprint(ca)) {
		t.Run(tc.name, func(t *testing.T) {
			st, err := (&Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Runner: &recorder{out: tc.out, err: tc.err}}).Status(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || st.Trusted {
				t.Errorf("status = %+v, %v; want an error naming %q", st, err, tc.want)
			}
		})
	}
}

func TestDarwinUntrustReportsReadFailures(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range darwinReadFailures(ca.Subject.CommonName, CAFingerprint(ca)) {
		t.Run(tc.name, func(t *testing.T) {
			for _, dry := range []bool{true, false} {
				rec := &recorder{out: tc.out, err: tc.err}
				plan, err := (&Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Runner: rec, DryRun: dry, Root: func() bool { return false }}).Untrust(context.Background())
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(plan) != 0 {
					t.Errorf("dry run %v: plan %v, %v; want an error naming %q", dry, plan, err, tc.want)
				}
				for _, c := range rec.cmds {
					if !strings.HasPrefix(c, "security find-certificate ") && c != exportCmd {
						t.Errorf("dry run %v: ran %q after a failed read", dry, c)
					}
				}
			}
		})
	}
}

// exportNoFile is a runner whose trust export succeeds but writes nothing.
type exportNoFile struct{ fp string }

func (e exportNoFile) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if args[0] == "find-certificate" {
		return []byte("SHA-1 hash: " + e.fp + "\n"), nil
	}
	return nil, nil
}

func TestDarwinStatusExportWithoutAFile(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if st, err := (&Truster{Store: s, GOOS: "darwin", Home: "/Users/ada", Runner: exportNoFile{CAFingerprint(ca)}}).Status(context.Background()); err == nil || st.Trusted {
		t.Errorf("status = %+v, %v; want an error", st, err)
	}
}

func TestDarwinUntrustPlansWhatIsInstalled(t *testing.T) {
	s := NewStore(t.TempDir())
	ca, err := s.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	fp, cn := CAFingerprint(ca), ca.Subject.CommonName
	const older = "0123456789ABCDEF0123456789ABCDEF01234567"
	findSystem := "security find-certificate -a -Z -c " + cn + " /Library/Keychains/System.keychain"
	findLogin := "security find-certificate -a -Z -c " + cn + " /Users/ada/Library/Keychains/login.keychain-db"
	removeTrust := "sudo security remove-trusted-cert -d " + s.CAFile()
	deleteLogin := "security delete-certificate -Z " + fp + " /Users/ada/Library/Keychains/login.keychain-db"
	deleteSystem := "sudo security delete-certificate -Z " + fp + " /Library/Keychains/System.keychain"
	mine := "SHA-1 hash: " + fp + "\n"
	notFoundErr := errors.New("exit status 44")
	for _, tc := range []struct {
		name string
		out  map[string]string
		err  map[string]error
		plan []string
		fail string
	}{
		{
			name: "legacy login keychain only",
			out:  map[string]string{findSystem: "", findLogin: mine, exportCmd: trustList(record(fp))},
			plan: []string{removeTrust, deleteLogin},
		},
		{
			name: "legacy login keychain only, without admin trust",
			out:  map[string]string{findSystem: "", findLogin: mine, exportCmd: trustList()},
			plan: []string{deleteLogin},
		},
		{
			name: "admin trust for an older CA of the name only is left alone",
			out:  map[string]string{findSystem: "", findLogin: mine, exportCmd: trustList(record(older))},
			plan: []string{deleteLogin},
		},
		{
			name: "a malformed admin record for this CA is still removed",
			out:  map[string]string{findSystem: mine, findLogin: "", exportCmd: trustList(rawRecord(fp, "<string>x</string>"))},
			plan: []string{removeTrust, deleteSystem},
		},
		{
			name: "System.keychain only",
			out:  map[string]string{findSystem: mine, findLogin: "", exportCmd: trustList(record(fp))},
			plan: []string{removeTrust, deleteSystem},
		},
		{
			name: "another CA of the name in System.keychain is left alone",
			out:  map[string]string{findSystem: "SHA-1 hash: " + older + "\n", findLogin: mine, exportCmd: trustList(record(fp))},
			plan: []string{removeTrust, deleteLogin},
		},
		{
			name: "nowhere",
			out:  map[string]string{findSystem: notFound, findLogin: notFound, exportCmd: "SecTrustSettingsCreateExternalRepresentation: No Trust Settings were found."},
			err:  map[string]error{findSystem: notFoundErr, findLogin: notFoundErr, exportCmd: errors.New("exit status 1")},
		},
		{
			name: "a failed sudo is reported",
			out:  map[string]string{findSystem: "", findLogin: mine, exportCmd: trustList(record(fp)), removeTrust: "sudo: a password is required"},
			err:  map[string]error{removeTrust: errors.New("exit status 1")},
			plan: []string{removeTrust, deleteLogin},
			fail: "a password is required",
		},
		{
			name: "a failed login keychain delete is reported",
			out:  map[string]string{findSystem: "", findLogin: mine, exportCmd: trustList(), deleteLogin: "SecKeychainItemDelete: The user name or passphrase you entered is not correct."},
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
			want := append([]string{findSystem, findLogin, exportCmd}, tc.plan...)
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

// macExport has the shape of security trust-settings-export -d output from
// macOS 26 for a CA added with add-trusted-cert -d -r trustRoot, which
// leaves no trustSettings key. Every value in it is synthetic.
const macExport = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>trustList</key>
	<dict>
		<key>AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA</key>
		<dict>
			<key>issuerName</key>
			<data>
			qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq
			qqqqqqqq
			</data>
			<key>modDate</key>
			<date>2026-01-01T00:00:00Z</date>
			<key>serialNumber</key>
			<data>
			AQIDBAUGBwgJCgsMDQ4PEA==
			</data>
		</dict>
	</dict>
	<key>trustVersion</key>
	<integer>1</integer>
</dict>
</plist>
`

func TestParseAdminTrustMacExport(t *testing.T) {
	entries, err := parseAdminTrust([]byte(macExport))
	if err != nil {
		t.Fatal(err)
	}
	e, ok := entries["AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"]
	if len(entries) != 1 || !ok {
		t.Fatalf("entries = %v", entries)
	}
	if granted, denied, err := e.ssl(); !granted || denied || err != nil {
		t.Errorf("ssl() = %v, %v, %v; want an unconditional trustRoot", granted, denied, err)
	}
}

func TestParsePlistRejectsMalformed(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":                  "",
		"no plist element":       "<dict/>",
		"two root values":        `<plist><dict/><dict/></plist>`,
		"no root value":          `<plist></plist>`,
		"text after the plist":   `<plist><dict/></plist>x`,
		"a key with no value":    `<plist><dict><key>a</key></dict></plist>`,
		"a value with no key":    `<plist><dict><string>a</string></dict></plist>`,
		"a duplicate key":        `<plist><dict><key>a</key><true/><key>a</key><false/></dict></plist>`,
		"an unknown element":     `<plist><dict><key>a</key><blob/></dict></plist>`,
		"a bad integer":          `<plist><integer>x</integer></plist>`,
		"bad base64":             `<plist><data>!!</data></plist>`,
		"a bad date":             `<plist><date>yesterday</date></plist>`,
		"text between values":    `<plist><array>x<true/></array></plist>`,
		"an unclosed array":      `<plist><array><true/>`,
		"mismatched closing tag": `<plist><array></dict></plist>`,
	} {
		if v, err := parsePlist([]byte(doc)); err == nil {
			t.Errorf("%s: parsed as %#v", name, v)
		}
	}
}

func TestPolicyName(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want string
	}{
		{[]byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x03}, "1.2.840.113635.100.1.3"},
		{[]byte{0x06, 0x03, 0x55, 0x1d, 0x13}, "2.5.29.19"},
		{[]byte{0x88, 0x37}, "2.999"},
		{"SSL", "SSL"},
	} {
		if got, err := policyName(tc.in); got != tc.want || err != nil {
			t.Errorf("policyName(%v) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []any{[]byte{}, []byte{0x2a, 0x86}, int64(3)} {
		if got, err := policyName(bad); err == nil {
			t.Errorf("policyName(%v) = %q; want an error", bad, got)
		}
	}
}
