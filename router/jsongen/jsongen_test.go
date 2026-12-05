package jsongen

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureDir = "internal/jsonfixture"

// TestFixtureIsCurrent: the checked-in generated fixture, which the
// fixture's differential and fuzz tests compare with encoding/json, is what
// the generator writes today.
func TestFixtureIsCurrent(t *testing.T) {
	want, err := File(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(fixtureDir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s/%s is stale; regenerate it with jsongen.Generate", fixtureDir, FileName)
	}
}

func TestKeysMatchMarshal(t *testing.T) {
	for _, k := range []string{"id", "<html>&", "ünï", "a b", "-", "x y"} {
		want, _ := json.Marshal(map[string]int{k: 0})
		if got := "{" + string(appendKey(k)) + "0}"; got != string(want) {
			t.Errorf("key %q: %s, want %s", k, got, want)
		}
	}
}

func writePkg(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.invalid/p\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRefusesWhatItCannotMatch(t *testing.T) {
	for name, tc := range map[string]struct{ src, err string }{
		"pointer marshaler": {`package p
type T struct{ N int }
func (t *T) MarshalJSON() ([]byte, error) { return nil, nil }
//fletch:json
type Out struct{ V T }
`, "on its pointer"},
		"own marshaler": {`package p
//fletch:json
type Out struct{ V int }
func (Out) MarshalJSON() ([]byte, error) { return nil, nil }
`, "MarshalJSON or MarshalText"},
		"promoted marshaler": {`package p
type In struct{}
func (In) MarshalText() ([]byte, error) { return nil, nil }
//fletch:json
type Out struct{ In }
`, "MarshalJSON or MarshalText"},
		"foreign embed": {`package p
import "time"
//fletch:json
type Out struct{ time.Time ` + "`json:\"t\"`" + ` }
`, "another package"},
		"invalid name": {`package p
//fletch:json
type Out struct{ V int ` + "`json:\"a\\\\b\"`" + ` }
`, "does not accept"},
		"string option on foreign": {`package p
import "time"
//fletch:json
type Out struct{ V time.Duration ` + "`json:\",string\"`" + ` }
`, "string option"},
		"map": {`package p
//fletch:json
type Out map[string]int
`, "only struct and slice"},
		"generic": {`package p
//fletch:json
type Out[T any] struct{ V T }
`, "generic"},
		"own AppendJSON": {`package p
//fletch:json
type Out struct{ V int }
func (Out) AppendJSON(b []byte) []byte { return b }
`, "already declares"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := File(writePkg(t, tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error %v, want one containing %q", err, tc.err)
			}
		})
	}
}

func TestGenerateWritesAndRemoves(t *testing.T) {
	dir := writePkg(t, "package p\n\n//fletch:json\ntype Out struct{ V int }\n")
	path, err := Generate(dir)
	if err != nil || path != filepath.Join(dir, FileName) {
		t.Fatalf("Generate: %q %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte("package p\n\ntype Out struct{ V int }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if path, err := Generate(dir); err != nil || path != "" {
		t.Fatalf("Generate with nothing marked: %q %v", path, err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("stale %s not removed: %v", FileName, err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(dir); err == nil {
		t.Fatal("Generate replaced a hand-written " + FileName)
	}
}
