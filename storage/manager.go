package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

var errNoDefault = errors.New("storage: manager has no default disk")

// Manager holds named stores ("disks"). As a Store it uses its default
// disk.
type Manager struct {
	mu    sync.RWMutex
	disks map[string]Store
	def   string
}

var (
	_ Store        = (*Manager)(nil)
	_ UploadSigner = (*Manager)(nil)
)

// NewManager returns a Manager whose default disk is defaultStore under
// defaultName. With an empty name or a nil store it starts empty; add disks
// with Register and pick the default with SetDefault.
func NewManager(defaultName string, defaultStore Store) *Manager {
	m := &Manager{disks: map[string]Store{}}
	if defaultName != "" && defaultStore != nil {
		m.disks[defaultName] = defaultStore
		m.def = defaultName
	}
	return m
}

// Register adds a disk. The first disk registered on an empty Manager
// becomes its default.
func (m *Manager) Register(name string, store Store) error {
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("storage: invalid disk name %q", name)
	}
	if store == nil {
		return fmt.Errorf("storage: disk %q has a nil store", name)
	}
	if store == Store(m) {
		return fmt.Errorf("storage: disk %q cannot be the manager itself", name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.disks[name]; dup {
		return fmt.Errorf("storage: disk %q is already registered", name)
	}
	m.disks[name] = store
	if m.def == "" {
		m.def = name
	}
	return nil
}

// SetDefault makes a registered disk the default.
func (m *Manager) SetDefault(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.disks[name]; !ok {
		return fmt.Errorf("%w: %q", ErrUnknownDisk, name)
	}
	m.def = name
	return nil
}

// Disk returns the named disk. An empty name is the default disk.
func (m *Manager) Disk(name string) (Store, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if name == "" {
		name = m.def
	}
	s, ok := m.disks[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDisk, name)
	}
	return s, nil
}

// MustDisk is Disk that panics on an unknown name, for wiring code.
func (m *Manager) MustDisk(name string) Store {
	s, err := m.Disk(name)
	if err != nil {
		panic(err)
	}
	return s
}

// Default returns the default disk, or nil when there is none.
func (m *Manager) Default() Store {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.disks[m.def]
}

// DefaultName returns the default disk's name, or "".
func (m *Manager) DefaultName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.def
}

// Names returns the disk names in sorted order.
func (m *Manager) Names() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.disks))
	for n := range m.disks {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// DiskDescription is one disk of a ManagerDescription.
type DiskDescription struct {
	Name         string      `json:"name"`
	Default      bool        `json:"default"`
	Description  Description `json:"description"`
	Capabilities []string    `json:"capabilities"`
}

// ManagerDescription is what a Manager reports for AX inspection.
type ManagerDescription struct {
	Default string            `json:"default"`
	Disks   []DiskDescription `json:"disks"`
}

// DescribeManager describes every disk, in name order.
func (m *Manager) DescribeManager() ManagerDescription {
	def := m.DefaultName()
	out := ManagerDescription{Default: def, Disks: []DiskDescription{}}
	for _, n := range m.Names() {
		s, err := m.Disk(n)
		if err != nil {
			continue
		}
		out.Disks = append(out.Disks, DiskDescription{Name: n, Default: n == def, Description: s.Describe(), Capabilities: Capabilities(s)})
	}
	return out
}

func (m *Manager) defaultStore() (Store, error) {
	if s := m.Default(); s != nil {
		return s, nil
	}
	return nil, errNoDefault
}

// Put writes r to key on the default disk.
func (m *Manager) Put(ctx context.Context, key string, r io.Reader) error {
	s, err := m.defaultStore()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return s.Put(ctx, key, r)
}

// Open opens key on the default disk.
func (m *Manager) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	s, err := m.defaultStore()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return s.Open(ctx, key)
}

// Stat returns the size and modification time of key on the default disk.
func (m *Manager) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	s, err := m.defaultStore()
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return s.Stat(ctx, key)
}

// Delete removes key from the default disk.
func (m *Manager) Delete(ctx context.Context, key string) error {
	s, err := m.defaultStore()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return s.Delete(ctx, key)
}

// SignedURL returns a URL for key on the default disk that is valid for ttl.
func (m *Manager) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	s, err := m.defaultStore()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return s.SignedURL(ctx, key, ttl)
}

// Describe reports the default disk's provider name and the disk names.
func (m *Manager) Describe() Description {
	set := map[string]string{"default": m.DefaultName(), "disks": strings.Join(m.Names(), ",")}
	if s := m.Default(); s != nil {
		set["default_provider"] = s.Describe().Provider
	}
	return Description{Provider: "storage.manager", Settings: set}
}

// List lists the default disk's objects under prefix.
func (m *Manager) List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error) {
	s, err := m.defaultStore()
	if err != nil {
		return ListPage{}, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return List(ctx, s, prefix, opts)
}

// Copy copies srcKey to dstKey on the default disk.
func (m *Manager) Copy(ctx context.Context, srcKey, dstKey string) error {
	s, err := m.defaultStore()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return Copy(ctx, s, srcKey, dstKey)
}

// DeleteMany removes keys from the default disk.
func (m *Manager) DeleteMany(ctx context.Context, keys []string) error {
	s, err := m.defaultStore()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return DeleteMany(ctx, s, keys)
}

// OpenRange opens length bytes of key from offset on the default disk.
func (m *Manager) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	s, err := m.defaultStore()
	if err != nil {
		return nil, ObjectMeta{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return OpenRange(ctx, s, key, offset, length)
}

// PutWithOptions writes r to key on the default disk with opts.
func (m *Manager) PutWithOptions(ctx context.Context, key string, r io.Reader, opts PutOptions) (ObjectMeta, error) {
	s, err := m.defaultStore()
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return PutWithOptions(ctx, s, key, r, opts)
}

// StatMeta returns the full metadata of key on the default disk.
func (m *Manager) StatMeta(ctx context.Context, key string) (ObjectMeta, error) {
	s, err := m.defaultStore()
	if err != nil {
		return ObjectMeta{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return StatMeta(ctx, s, key)
}

// PresignPut returns a presigned PUT upload for key on the default disk,
// which must implement UploadSigner.
func (m *Manager) PresignPut(ctx context.Context, key string, opts UploadSignOptions) (PresignedUpload, error) {
	s, err := m.defaultStore()
	if err != nil {
		return PresignedUpload{}, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	u, ok := s.(UploadSigner)
	if !ok {
		return PresignedUpload{}, fmt.Errorf("%w: %s cannot sign uploads", ErrUnsupported, s.Describe().Provider)
	}
	return u.PresignPut(ctx, key, opts)
}

// PresignPost returns a presigned POST form for key on the default disk,
// which must implement UploadSigner.
func (m *Manager) PresignPost(ctx context.Context, key string, opts UploadSignOptions) (PresignedPost, error) {
	s, err := m.defaultStore()
	if err != nil {
		return PresignedPost{}, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	u, ok := s.(UploadSigner)
	if !ok {
		return PresignedPost{}, fmt.Errorf("%w: %s cannot sign uploads", ErrUnsupported, s.Describe().Provider)
	}
	return u.PresignPost(ctx, key, opts)
}
