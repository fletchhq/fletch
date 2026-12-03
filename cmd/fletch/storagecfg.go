package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/config"
	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/s3"
)

// defaultSignedPath is where a scaffolded app mounts its default signed
// local disk.
const defaultSignedPath = "/_fletch/storage"

// signedPathFor matches signedPath in the scaffold's bootstrap/storage.go:
// the default disk at defaultSignedPath, other signed disks under it by
// name.
func signedPathFor(name, def string) string {
	if name == def {
		return defaultSignedPath
	}
	return defaultSignedPath + "/" + url.PathEscape(name)
}

// storageDiskConfig is one disk of the storage section of config/storage.yaml
// (or the storage: block of config/app.yaml).
type storageDiskConfig struct {
	Driver          string        `yaml:"driver"`
	Root            string        `yaml:"root"`
	URL             string        `yaml:"url"`
	SigningSecret   config.Secret `yaml:"signing_secret"`
	Bucket          string        `yaml:"bucket"`
	Region          string        `yaml:"region"`
	Endpoint        string        `yaml:"endpoint"`
	Prefix          string        `yaml:"prefix"`
	AccountID       string        `yaml:"account_id"`
	AccessKeyID     config.Secret `yaml:"access_key_id"`
	SecretAccessKey config.Secret `yaml:"secret_access_key"`
	SessionToken    config.Secret `yaml:"session_token"`
	PathStyle       *bool         `yaml:"path_style"`
	SSEKMSKeyID     string        `yaml:"sse_kms_key_id"`
}

type storageProjectConfig struct {
	App struct {
		URL string `yaml:"url"`
	} `yaml:"app"`
	Storage struct {
		Default string                       `yaml:"default"`
		Disks   map[string]storageDiskConfig `yaml:"disks"`
	} `yaml:"storage"`
}

// storageSet is the project's disks, built but not yet used: building does
// no I/O.
type storageSet struct {
	Source  string
	Default string
	Files   []string
	Names   []string
	Stores  map[string]storage.Store
	Errors  map[string]string
}

func (s *storageSet) manager() (*storage.Manager, error) {
	m := storage.NewManager("", nil)
	for _, n := range s.Names {
		st, ok := s.Stores[n]
		if !ok {
			continue
		}
		if err := m.Register(n, st); err != nil {
			return nil, err
		}
	}
	if err := m.SetDefault(s.Default); err != nil {
		return nil, fmt.Errorf("default disk %q: %w", s.Default, err)
	}
	return m, nil
}

// disk returns the named disk, or the default one for "".
func (s *storageSet) disk(name string) (storage.Store, string, error) {
	if name == "" {
		name = s.Default
	}
	if msg, bad := s.Errors[name]; bad {
		return nil, name, fmt.Errorf("disk %q is misconfigured: %s", name, msg)
	}
	st, ok := s.Stores[name]
	if !ok {
		return nil, name, fmt.Errorf("unknown disk %q; configured disks: %s", name, strings.Join(s.Names, ", "))
	}
	return st, name, nil
}

// loadStorage reads the project's storage disks from config/. With no
// disks configured it falls back to a local disk on ./storage when that
// directory exists. warn receives config problems that do not stop the
// storage disks from loading.
func loadStorage(env string, warn io.Writer) (*storageSet, error) {
	var cfg storageProjectConfig
	var files []string
	if fi, err := os.Stat(configDir); err == nil && fi.IsDir() {
		c, rep, err := config.LoadWithReport[storageProjectConfig](directConfigOptions(env)...)
		cfg = c
		if rep != nil {
			files = rep.LoadedFiles
		}
		if err != nil {
			if len(cfg.Storage.Disks) == 0 {
				return nil, fmt.Errorf("reading config: %w", err)
			}
			fmt.Fprintln(warn, "fletch storage: config problems outside the storage disks were ignored:", firstLine(err))
		}
	}
	set := &storageSet{Source: "config", Files: files, Stores: map[string]storage.Store{}, Errors: map[string]string{}}
	disks := cfg.Storage.Disks
	if len(disks) == 0 {
		fi, err := os.Stat("storage")
		if err != nil || !fi.IsDir() {
			return nil, errors.New("no storage disks configured: add config/storage.yaml (see docs/storage.md) or a storage/ directory")
		}
		set.Source = "default"
		disks = map[string]storageDiskConfig{"local": {Driver: "local", Root: "storage"}}
		cfg.Storage.Default = "local"
	}
	for name := range disks {
		set.Names = append(set.Names, name)
	}
	slices.Sort(set.Names)
	set.Default = cfg.Storage.Default
	if set.Default == "" {
		if slices.Contains(set.Names, "local") {
			set.Default = "local"
		} else {
			set.Default = set.Names[0]
		}
	}
	if !slices.Contains(set.Names, set.Default) {
		return nil, fmt.Errorf("storage.default %q is not one of the configured disks: %s", set.Default, strings.Join(set.Names, ", "))
	}
	for _, name := range set.Names {
		st, err := buildDisk(disks[name], cfg.App.URL, signedPathFor(name, set.Default))
		if err != nil {
			set.Errors[name] = err.Error()
			continue
		}
		set.Stores[name] = st
	}
	return set, nil
}

// buildDisk makes the store for one disk. The drivers are local (alias
// disk), memory, s3, r2, minio, and spaces.
func buildDisk(c storageDiskConfig, appURL, defaultPath string) (storage.Store, error) {
	switch strings.ToLower(c.Driver) {
	case "local", "disk":
		if c.Root == "" {
			return nil, errors.New("a local disk needs root")
		}
		inner := storage.Disk(c.Root)
		if c.SigningSecret.IsEmpty() {
			return inner, nil
		}
		base := c.URL
		if base == "" {
			base = defaultPath
		}
		if strings.HasPrefix(base, "/") && appURL != "" {
			base = strings.TrimRight(appURL, "/") + base
		}
		return storage.NewSignedDisk(inner, storage.SignedConfig{Secret: []byte(c.SigningSecret.Expose()), BaseURL: base})
	case "memory":
		return storage.Memory(), nil
	case "s3", "r2", "minio", "spaces":
		return buildS3(c)
	case "":
		return nil, errors.New("a disk needs driver: local, memory, s3, r2, minio, or spaces")
	}
	return nil, fmt.Errorf("unknown driver %q; use local, memory, s3, r2, minio, or spaces", c.Driver)
}

func buildS3(c storageDiskConfig) (storage.Store, error) {
	var opts []s3.Option
	if c.Region != "" && strings.ToLower(c.Driver) != "spaces" {
		opts = append(opts, s3.Region(c.Region))
	}
	if !c.AccessKeyID.IsEmpty() || !c.SecretAccessKey.IsEmpty() {
		opts = append(opts, s3.Credentials(c.AccessKeyID.Expose(), c.SecretAccessKey.Expose()))
	}
	if !c.SessionToken.IsEmpty() {
		opts = append(opts, s3.SessionToken(c.SessionToken.Expose()))
	}
	if c.PathStyle != nil {
		opts = append(opts, s3.PathStyle(*c.PathStyle))
	}
	if c.Prefix != "" {
		opts = append(opts, s3.Prefix(c.Prefix))
	}
	if c.SSEKMSKeyID != "" {
		opts = append(opts, s3.WithSSEKMS(c.SSEKMSKeyID))
	}
	switch strings.ToLower(c.Driver) {
	case "r2":
		return s3.R2(c.AccountID, c.Bucket, opts...)
	case "minio":
		return s3.MinIO(c.Endpoint, c.Bucket, opts...)
	case "spaces":
		return s3.Spaces(c.Region, c.Bucket, opts...)
	}
	if c.Bucket == "" {
		return nil, errors.New("an s3 disk needs bucket")
	}
	if c.Endpoint != "" {
		opts = append(opts, s3.Endpoint(c.Endpoint))
	}
	return s3.New(append(opts, s3.Bucket(c.Bucket))...), nil
}

// inspect describes every disk without touching any of them.
func (s *storageSet) inspect() ax.StorageInspect {
	out := ax.StorageInspect{Source: s.Source, Default: s.Default, Disks: []ax.DiskInspect{}, ConfigFiles: s.Files}
	for _, n := range s.Names {
		d := ax.DiskInspect{Name: n, Default: n == s.Default, Capabilities: []string{}}
		if msg, bad := s.Errors[n]; bad {
			d.Error = msg
			out.Disks = append(out.Disks, d)
			continue
		}
		st := s.Stores[n]
		desc := st.Describe()
		d.Provider, d.Capabilities = desc.Provider, storage.Capabilities(st)
		d.Settings = redactStorageSettings(desc.Settings)
		out.Disks = append(out.Disks, d)
	}
	return out
}

func redactStorageSettings(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v != "" && v != storage.Redacted && config.IsSensitiveName(k) {
			v = storage.Redacted
		}
		out[k] = v
	}
	return out
}

// staticStorageSection answers `fletch ax inspect storage` from the config
// files alone.
func staticStorageSection(stderr io.Writer) (ax.StorageInspect, error) {
	set, err := loadStorage("", stderr)
	if err != nil {
		return ax.StorageInspect{}, &ax.ToolError{Code: "no_storage", Message: err.Error(), Hint: "add config/storage.yaml, or run the inspection in a Fletch project"}
	}
	return set.inspect(), nil
}

// storageFromReport is the storage section of an inspected app.
func storageFromReport(rep ax.InspectReport) ax.StorageInspect {
	si := rep.Subsystems["storage"]
	disks := si.Disks
	if disks == nil {
		disks = []ax.DiskInspect{}
	}
	return ax.StorageInspect{Source: "app", Default: si.Default, Disks: disks}
}

// storageSection answers the storage section: the app's own report when
// the app can be inspected, else the config files.
func storageSection(ctx context.Context, stderr io.Writer) (ax.StorageInspect, error) {
	app, err := loadApp(ctx, stderr)
	if err == nil && app.fromApp {
		return storageFromReport(app.report), nil
	}
	out, serr := staticStorageSection(stderr)
	if serr != nil {
		if err != nil {
			return ax.StorageInspect{}, err
		}
		return ax.StorageInspect{}, serr
	}
	return out, nil
}
