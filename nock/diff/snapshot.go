package diff

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/nock/schema"
)

// SnapshotFile is the file in the migrations directory that records the
// schema the last generated migration produced.
const SnapshotFile = "snapshot.json"

const snapshotVersion = 1

type snapshotDoc struct {
	Version int                `json:"version"`
	Tables  []schema.TableSpec `json:"tables"`
}

// MarshalSnapshot renders s as canonical JSON: tables sorted by name,
// columns in declared order, indexes sorted by name, two-space indent.
func MarshalSnapshot(s *Schema) ([]byte, error) {
	doc := snapshotDoc{Version: snapshotVersion, Tables: make([]schema.TableSpec, len(s.Tables))}
	copy(doc.Tables, s.Tables)
	slices.SortFunc(doc.Tables, func(a, b schema.TableSpec) int { return strings.Compare(a.Name, b.Name) })
	for i := range doc.Tables {
		ix := slices.Clone(doc.Tables[i].Indexes)
		slices.SortFunc(ix, func(a, b schema.IndexSpec) int { return strings.Compare(a.Name, b.Name) })
		doc.Tables[i].Indexes = ix
	}
	if doc.Tables == nil {
		doc.Tables = []schema.TableSpec{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UnmarshalSnapshot reads a snapshot written by MarshalSnapshot.
func UnmarshalSnapshot(b []byte) (*Schema, error) {
	var doc snapshotDoc
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("diff: read snapshot: %w", err)
	}
	if doc.Version != snapshotVersion {
		return nil, fmt.Errorf("diff: snapshot version %d is not supported", doc.Version)
	}
	return &Schema{Tables: doc.Tables}, nil
}

// LoadSnapshot reads dir/snapshot.json. A missing file is an empty schema.
func LoadSnapshot(dir string) (*Schema, error) {
	b, err := os.ReadFile(filepath.Join(dir, SnapshotFile))
	if errors.Is(err, fs.ErrNotExist) {
		return &Schema{}, nil
	}
	if err != nil {
		return nil, err
	}
	return UnmarshalSnapshot(b)
}

// SaveSnapshot writes dir/snapshot.json.
func SaveSnapshot(dir string, s *Schema) error {
	b, err := MarshalSnapshot(s)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, SnapshotFile), b, 0o644)
}

var (
	nameClean   = regexp.MustCompile(`[^a-z0-9]+`)
	versionHead = regexp.MustCompile(`^(\d+)_`)
)

// WriteMigration writes res as dir/<version>_<name>.sql and saves next as
// the snapshot. The version is now as YYYYMMDDHHMMSS (UTC), raised past the
// newest existing migration so files stay in order. It never overwrites a
// file, and touches no other migration.
func WriteMigration(dir, name string, now time.Time, res *Result, next *Schema) (string, error) {
	if res.Empty() {
		return "", errors.New("diff: nothing to migrate")
	}
	slug := strings.Trim(nameClean.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if slug == "" {
		slug = "schema"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	version, _ := strconv.ParseUint(now.UTC().Format("20060102150405"), 10, 64)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if m := versionHead.FindStringSubmatch(e.Name()); m != nil {
			if v, err := strconv.ParseUint(m[1], 10, 64); err == nil && v >= version {
				version = v + 1
			}
		}
	}
	path := filepath.Join(dir, fmt.Sprintf("%d_%s.sql", version, slug))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(res.File()); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return path, SaveSnapshot(dir, next)
}
