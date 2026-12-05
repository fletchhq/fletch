package images

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
)

type memoryVariants struct {
	mu   sync.RWMutex
	data map[VariantKey]memoryVariant
}

type memoryVariant struct {
	data []byte
	info Info
}

// MemoryVariants returns an in-process VariantStore, for tests and
// single-process apps that accept re-encoding after a restart.
func MemoryVariants() VariantStore {
	return &memoryVariants{data: map[VariantKey]memoryVariant{}}
}

func (m *memoryVariants) Name() string { return "memory" }

func (m *memoryVariants) Get(ctx context.Context, key VariantKey) (io.ReadCloser, Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, Info{}, err
	}
	m.mu.RLock()
	v, ok := m.data[key]
	m.mu.RUnlock()
	if !ok {
		return nil, Info{}, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(v.data)), v.info, nil
}

func (m *memoryVariants) Put(ctx context.Context, key VariantKey, r io.Reader, info Info) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	info.Size = int64(len(b))
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; !ok {
		m.data[key] = memoryVariant{data: b, info: info}
	}
	return nil
}

func (m *memoryVariants) PublicURL(context.Context, VariantKey) (string, bool) { return "", false }

type diskVariants struct {
	dir  string
	once sync.Once
	root *os.Root
	err  error
}

// DiskVariants returns a VariantStore under dir. The directory is created
// and opened on first use, and every access is confined to it with
// os.Root, so a symlink inside dir cannot reach outside it. Each variant is
// one file, written to a temp name and renamed into place.
func DiskVariants(dir string) VariantStore {
	return &diskVariants{dir: dir}
}

func (d *diskVariants) Name() string { return "disk:" + d.dir }

func (d *diskVariants) open() (*os.Root, error) {
	d.once.Do(func() {
		if err := os.MkdirAll(d.dir, 0o755); err != nil {
			d.err = err
			return
		}
		d.root, d.err = os.OpenRoot(d.dir)
	})
	return d.root, d.err
}

func variantPath(key VariantKey) string {
	k := key.String()
	return path.Join(k[:2], k)
}

// A variant file is a 4-byte big-endian header length, the Info as JSON,
// then the encoded image.
func (d *diskVariants) Get(ctx context.Context, key VariantKey) (io.ReadCloser, Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, Info{}, err
	}
	root, err := d.open()
	if err != nil {
		return nil, Info{}, err
	}
	f, err := root.Open(variantPath(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Info{}, ErrNotFound
	}
	if err != nil {
		return nil, Info{}, err
	}
	info, err := readHeader(f)
	if err != nil {
		f.Close()
		return nil, Info{}, fmt.Errorf("images: variant %s: %w", key, err)
	}
	return f, info, nil
}

func readHeader(r io.Reader) (Info, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return Info{}, err
	}
	if n > 4096 {
		return Info{}, fmt.Errorf("header length %d", n)
	}
	hdr := make([]byte, n)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return Info{}, err
	}
	var info Info
	err := json.Unmarshal(hdr, &info)
	return info, err
}

func (d *diskVariants) Put(ctx context.Context, key VariantKey, r io.Reader, info Info) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := d.open()
	if err != nil {
		return err
	}
	name := variantPath(key)
	if _, err := root.Stat(name); err == nil {
		_, err := io.Copy(io.Discard, r)
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	info.Size = int64(len(data))
	hdr, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	tmp := name + ".tmp-" + hex.EncodeToString(suffix[:])
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	werr := binary.Write(f, binary.BigEndian, uint32(len(hdr)))
	if werr == nil {
		_, werr = f.Write(hdr)
	}
	if werr == nil {
		_, werr = f.Write(data)
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = root.Rename(tmp, name)
	}
	if werr != nil {
		_ = root.Remove(tmp)
	}
	return werr
}

func (d *diskVariants) PublicURL(context.Context, VariantKey) (string, bool) { return "", false }
