package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"
)

// metaDir holds the disk store's sidecar metadata, one JSON file per key,
// named by the key's SHA-256. Keys under it are rejected so callers cannot
// read or replace sidecars.
const metaDir = ".fletch-meta"

type diskStore struct {
	root string
}

var (
	_ Lister       = (*diskStore)(nil)
	_ Copier       = (*diskStore)(nil)
	_ BatchDeleter = (*diskStore)(nil)
	_ RangeReader  = (*diskStore)(nil)
	_ OptionPutter = (*diskStore)(nil)
	_ MetaStatter  = (*diskStore)(nil)
)

// Disk returns a store that keeps objects as files under root, with their
// metadata in JSON sidecars under root/.fletch-meta. The root is created on
// the first Put, not by this call. It implements every optional interface
// except UploadSigner; wrap it in a SignedDisk for signed URLs.
func Disk(root string) Store {
	return &diskStore{root: root}
}

func (d *diskStore) key(key string) (string, error) {
	key, err := ValidateKey(key)
	if err != nil {
		return "", err
	}
	if reservedKey(key) {
		return "", ErrInvalidKey
	}
	return key, nil
}

// reservedKey reports keys inside the sidecar directory (in any letter
// case, as macOS and Windows file systems fold case) or naming a temp file.
func reservedKey(key string) bool {
	first, _, _ := strings.Cut(key, "/")
	if strings.EqualFold(first, metaDir) {
		return true
	}
	for _, seg := range strings.Split(key, "/") {
		if strings.HasPrefix(strings.ToLower(seg), tempPrefix) {
			return true
		}
	}
	return false
}

// sidecarPath is flat and hashed, so no two keys share a sidecar: "a" and
// "a.json/b" would collide under a mirrored layout.
func sidecarPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return metaDir + "/" + h[:2] + "/" + h + ".json"
}

// checkNoSymlink rejects a key when it or any parent directory inside the
// root is a symlink. os.Root keeps links from leaving the root, but an
// in-root link could still reach the sidecar directory.
func checkNoSymlink(root *os.Root, key string) error {
	parts := strings.Split(key, "/")
	for i := range parts {
		st, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || isNotDir(err) {
				return nil
			}
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return ErrInvalidKey
		}
	}
	return nil
}

func (d *diskStore) openRoot() (*os.Root, error) {
	return os.OpenRoot(d.root)
}

const tempPrefix = ".fletch-tmp-"

func tempName(dir string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return path.Join(dir, tempPrefix+hex.EncodeToString(b[:])), nil
}

// isTempName also matches the ".put-<16 hex>" names of earlier releases,
// which a crash may have left behind.
func isTempName(name string) bool {
	if strings.HasPrefix(name, tempPrefix) {
		return true
	}
	hexPart, ok := strings.CutPrefix(name, ".put-")
	if !ok || len(hexPart) != 16 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

// stageTemp writes r to a synced temp file next to name and returns the
// temp file's name. The caller renames or removes it.
func stageTemp(root *os.Root, name string, r io.Reader) (string, error) {
	dir := path.Dir(name)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmpName, err := tempName(dir)
	if err != nil {
		return "", err
	}
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		tmp.Close()
		_ = root.Remove(tmpName)
		return "", err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = root.Remove(tmpName)
		return "", err
	}
	if err := root.Chmod(tmpName, 0o644); err != nil {
		_ = root.Remove(tmpName)
		return "", err
	}
	return tmpName, nil
}

// writeAtomic writes r to name in root through a temp file and a rename.
func writeAtomic(root *os.Root, name string, r io.Reader) error {
	tmpName, err := stageTemp(root, name, r)
	if err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	return nil
}

type sidecar struct {
	ModTimeNano        int64             `json:"mod_time_ns"`
	Size               int64             `json:"size"`
	ContentType        string            `json:"content_type,omitempty"`
	SHA256             string            `json:"sha256,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	Visibility         Visibility        `json:"visibility,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

func (s sidecar) meta(key string, st fs.FileInfo) ObjectMeta {
	m := ObjectMeta{
		Key:                key,
		Size:               st.Size(),
		ModTime:            st.ModTime(),
		ContentType:        s.ContentType,
		SHA256:             s.SHA256,
		CacheControl:       s.CacheControl,
		ContentDisposition: s.ContentDisposition,
		Visibility:         s.Visibility,
		Metadata:           cloneMeta(s.Metadata),
	}
	if s.SHA256 != "" {
		m.ETag = ETagFor(s.SHA256)
	}
	return m
}

func (d *diskStore) Put(ctx context.Context, key string, r io.Reader) error {
	_, err := d.PutWithOptions(ctx, key, r, PutOptions{})
	return err
}

func (d *diskStore) PutWithOptions(ctx context.Context, key string, r io.Reader, opts PutOptions) (ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return ObjectMeta{}, err
	}
	key, err := d.key(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	if err := os.MkdirAll(d.root, 0o755); err != nil {
		return ObjectMeta{}, err
	}
	root, err := d.openRoot()
	if err != nil {
		return ObjectMeta{}, err
	}
	defer root.Close()
	if err := checkNoSymlink(root, key); err != nil {
		return ObjectMeta{}, err
	}
	hr := newHashingReader(&ctxReader{ctx: ctx, r: r})
	tmpName, err := stageTemp(root, key, hr)
	if err != nil {
		return ObjectMeta{}, err
	}
	st, err := root.Stat(tmpName)
	if err != nil {
		_ = root.Remove(tmpName)
		return ObjectMeta{}, err
	}
	ct := opts.ContentType
	if ct == "" {
		ct = DetectContentType(key, hr.head)
	}
	sc := sidecar{
		ModTimeNano:        st.ModTime().UnixNano(),
		Size:               st.Size(),
		ContentType:        ct,
		SHA256:             hr.sum(),
		CacheControl:       opts.CacheControl,
		ContentDisposition: opts.ContentDisposition,
		Visibility:         opts.Visibility,
		Metadata:           cloneMeta(opts.Metadata),
	}
	b, err := json.Marshal(sc)
	if err != nil {
		_ = root.Remove(tmpName)
		return ObjectMeta{}, err
	}
	// The sidecar goes first so that a committed object always has its
	// metadata; it matches the object by size and modification time, which
	// the rename keeps.
	if err := writeAtomic(root, sidecarPath(key), bytes.NewReader(b)); err != nil {
		_ = root.Remove(tmpName)
		return ObjectMeta{}, err
	}
	if err := root.Rename(tmpName, key); err != nil {
		_ = root.Remove(tmpName)
		_ = root.Remove(sidecarPath(key))
		return ObjectMeta{}, mapErr(err)
	}
	return sc.meta(key, st), nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (d *diskStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := d.key(key)
	if err != nil {
		return nil, err
	}
	root, err := d.openRoot()
	if err != nil {
		return nil, mapErr(err)
	}
	defer root.Close()
	if err := checkNoSymlink(root, key); err != nil {
		return nil, err
	}
	f, err := root.Open(key)
	if err != nil {
		return nil, mapErr(err)
	}
	if st, err := f.Stat(); err != nil || st.IsDir() {
		f.Close()
		return nil, ErrNotFound
	}
	return f, nil
}

func (d *diskStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	key, err := d.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	root, err := d.openRoot()
	if err != nil {
		return ObjectInfo{}, mapErr(err)
	}
	defer root.Close()
	if err := checkNoSymlink(root, key); err != nil {
		return ObjectInfo{}, err
	}
	st, err := root.Stat(key)
	if err != nil {
		return ObjectInfo{}, mapErr(err)
	}
	if st.IsDir() {
		return ObjectInfo{}, ErrNotFound
	}
	return ObjectInfo{Key: key, Size: st.Size(), ModTime: st.ModTime()}, nil
}

// readSidecar returns the sidecar of key when it matches the file's size
// and modification time.
func readSidecar(root *os.Root, key string, st fs.FileInfo) (sidecar, bool) {
	f, err := root.Open(sidecarPath(key))
	if err != nil {
		return sidecar{}, false
	}
	defer f.Close()
	var sc sidecar
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&sc); err != nil {
		return sidecar{}, false
	}
	if sc.Size != st.Size() || sc.ModTimeNano != st.ModTime().UnixNano() {
		return sidecar{}, false
	}
	return sc, true
}

// statMeta reads key's metadata. Without a current sidecar, deep hashes
// the file and records a new sidecar unless one appeared meanwhile; a
// shallow read reports size, time, and an extension Content-Type only.
func (d *diskStore) statMeta(root *os.Root, key string, deep bool) (ObjectMeta, error) {
	if err := checkNoSymlink(root, key); err != nil {
		return ObjectMeta{}, err
	}
	st, err := root.Stat(key)
	if err != nil {
		return ObjectMeta{}, mapErr(err)
	}
	if !st.Mode().IsRegular() {
		return ObjectMeta{}, ErrNotFound
	}
	if sc, ok := readSidecar(root, key, st); ok {
		return sc.meta(key, st), nil
	}
	if !deep {
		return ObjectMeta{Key: key, Size: st.Size(), ModTime: st.ModTime(), ContentType: extContentType(key)}, nil
	}
	f, err := root.Open(key)
	if err != nil {
		return ObjectMeta{}, mapErr(err)
	}
	defer f.Close()
	hr := newHashingReader(f)
	if _, err := io.Copy(io.Discard, hr); err != nil {
		return ObjectMeta{}, err
	}
	sc := sidecar{ModTimeNano: st.ModTime().UnixNano(), Size: st.Size(), ContentType: DetectContentType(key, hr.head), SHA256: hr.sum()}
	if hr.n != st.Size() {
		return sc.meta(key, st), nil
	}
	d.backfillSidecar(root, key, sc)
	return sc.meta(key, st), nil
}

// backfillSidecar records metadata for a file written without one. It
// never replaces an existing sidecar, so it cannot undo a concurrent Put.
func (d *diskStore) backfillSidecar(root *os.Root, key string, sc sidecar) {
	b, err := json.Marshal(sc)
	if err != nil {
		return
	}
	name := sidecarPath(key)
	if root.MkdirAll(path.Dir(name), 0o755) != nil {
		return
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	f.Close()
}

func (d *diskStore) StatMeta(ctx context.Context, key string) (ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return ObjectMeta{}, err
	}
	key, err := d.key(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	root, err := d.openRoot()
	if err != nil {
		return ObjectMeta{}, mapErr(err)
	}
	defer root.Close()
	return d.statMeta(root, key, true)
}

func (d *diskStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectMeta{}, err
	}
	key, err := d.key(key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	root, err := d.openRoot()
	if err != nil {
		return nil, ObjectMeta{}, mapErr(err)
	}
	defer root.Close()
	meta, err := d.statMeta(root, key, true)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	f, err := root.Open(key)
	if err != nil {
		return nil, ObjectMeta{}, mapErr(err)
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, ObjectMeta{}, ErrNotFound
	}
	if err := checkRange(offset, st.Size()); err != nil {
		f.Close()
		return nil, ObjectMeta{}, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return nil, ObjectMeta{}, err
	}
	return limitCloser(f, length), meta, nil
}

func (d *diskStore) Delete(ctx context.Context, key string) error {
	return d.DeleteMany(ctx, []string{key})
}

func (d *diskStore) DeleteMany(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := d.key(k); err != nil {
			return err
		}
	}
	root, err := d.openRoot()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkNoSymlink(root, k); err != nil {
			return err
		}
		if err := root.Remove(k); err != nil && !errors.Is(err, fs.ErrNotExist) && !isNotDir(err) {
			return err
		}
		if err := root.Remove(sidecarPath(k)); err != nil && !errors.Is(err, fs.ErrNotExist) && !isNotDir(err) {
			return err
		}
	}
	return nil
}

func isNotDir(err error) bool {
	if errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	var pe *fs.PathError
	return errors.As(err, &pe) && pe.Err.Error() == "not a directory"
}

func (d *diskStore) Copy(ctx context.Context, srcKey, dstKey string) error {
	if _, err := d.key(dstKey); err != nil {
		return err
	}
	meta, err := d.StatMeta(ctx, srcKey)
	if err != nil {
		return err
	}
	rc, err := d.Open(ctx, srcKey)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = d.PutWithOptions(ctx, dstKey, rc, metaOptions(meta))
	return err
}

func (d *diskStore) List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error) {
	if err := ctx.Err(); err != nil {
		return ListPage{}, err
	}
	prefix, err := validatePrefix(prefix)
	if err != nil {
		return ListPage{}, err
	}
	if prefix != "" && reservedKey(prefix) {
		return ListPage{}, ErrInvalidKey
	}
	root, err := d.openRoot()
	if errors.Is(err, fs.ErrNotExist) {
		return ListPage{Objects: []ObjectMeta{}}, nil
	}
	if err != nil {
		return ListPage{}, err
	}
	defer root.Close()
	start := "."
	if i := strings.LastIndex(prefix, "/"); i > 0 {
		start = prefix[:i]
	}
	var keys []string
	err = fs.WalkDir(root.FS(), start, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if p == start && (errors.Is(err, fs.ErrNotExist) || isNotDir(err)) {
				return fs.SkipAll
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() {
			if strings.EqualFold(p, metaDir) {
				return fs.SkipDir
			}
			if p != "." && !strings.HasPrefix(p+"/", prefix) && !strings.HasPrefix(prefix, p+"/") {
				return fs.SkipDir
			}
			return nil
		}
		if e.Type().IsRegular() && !isTempName(e.Name()) && strings.HasPrefix(p, prefix) {
			keys = append(keys, p)
		}
		return nil
	})
	if err != nil {
		return ListPage{}, err
	}
	slices.Sort(keys)
	objs, prefixes, next, err := paginate(keys, prefix, opts)
	if err != nil {
		return ListPage{}, err
	}
	page := ListPage{Prefixes: prefixes, NextCursor: next, Objects: make([]ObjectMeta, 0, len(objs))}
	for _, k := range objs {
		m, err := d.statMeta(root, k, false)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return ListPage{}, err
		}
		page.Objects = append(page.Objects, m)
	}
	return page, nil
}

func (d *diskStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", ErrUnsupported
}

func (d *diskStore) Describe() Description {
	return Description{Provider: "storage.disk", Settings: map[string]string{"root": d.root}}
}

func mapErr(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	if isNotDir(err) {
		return ErrNotFound
	}
	return err
}
