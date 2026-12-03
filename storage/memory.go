package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

type memObject struct {
	data []byte
	meta ObjectMeta
}

type memoryStore struct {
	mu      sync.RWMutex
	objects map[string]memObject
}

var (
	_ Lister       = (*memoryStore)(nil)
	_ Copier       = (*memoryStore)(nil)
	_ BatchDeleter = (*memoryStore)(nil)
	_ RangeReader  = (*memoryStore)(nil)
	_ OptionPutter = (*memoryStore)(nil)
	_ MetaStatter  = (*memoryStore)(nil)
)

// Memory returns an in-process store for tests and development. It
// implements every optional interface except UploadSigner.
func Memory() Store {
	return &memoryStore{objects: map[string]memObject{}}
}

func (m *memoryStore) Put(ctx context.Context, key string, r io.Reader) error {
	_, err := m.PutWithOptions(ctx, key, r, PutOptions{})
	return err
}

func newMeta(key string, data []byte, opts PutOptions, now time.Time) ObjectMeta {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	ct := opts.ContentType
	if ct == "" {
		ct = DetectContentType(key, data)
	}
	return ObjectMeta{
		Key:                key,
		Size:               int64(len(data)),
		ModTime:            now,
		ContentType:        ct,
		ETag:               ETagFor(digest),
		SHA256:             digest,
		CacheControl:       opts.CacheControl,
		ContentDisposition: opts.ContentDisposition,
		Visibility:         opts.Visibility,
		Metadata:           cloneMeta(opts.Metadata),
	}
}

func (m *memoryStore) PutWithOptions(ctx context.Context, key string, r io.Reader, opts PutOptions) (ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return ObjectMeta{}, err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	data, err := io.ReadAll(&ctxReader{ctx: ctx, r: r})
	if err != nil {
		return ObjectMeta{}, err
	}
	meta := newMeta(key, data, opts, time.Now())
	m.mu.Lock()
	m.objects[key] = memObject{data: data, meta: meta}
	m.mu.Unlock()
	return copyMeta(meta), nil
}

func copyMeta(m ObjectMeta) ObjectMeta {
	m.Metadata = cloneMeta(m.Metadata)
	return m
}

func (m *memoryStore) get(ctx context.Context, key string) (memObject, string, error) {
	if err := ctx.Err(); err != nil {
		return memObject{}, "", err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return memObject{}, "", err
	}
	m.mu.RLock()
	o, ok := m.objects[key]
	m.mu.RUnlock()
	if !ok {
		return memObject{}, key, ErrNotFound
	}
	return o, key, nil
}

func (m *memoryStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	o, _, err := m.get(ctx, key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(o.data)), nil
}

func (m *memoryStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	o, key, err := m.get(ctx, key)
	if err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{Key: key, Size: int64(len(o.data)), ModTime: o.meta.ModTime}, nil
}

func (m *memoryStore) StatMeta(ctx context.Context, key string) (ObjectMeta, error) {
	o, _, err := m.get(ctx, key)
	if err != nil {
		return ObjectMeta{}, err
	}
	return copyMeta(o.meta), nil
}

func (m *memoryStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	o, _, err := m.get(ctx, key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	size := int64(len(o.data))
	if err := checkRange(offset, size); err != nil {
		return nil, ObjectMeta{}, err
	}
	end := size
	if length > 0 && offset+length < size {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(o.data[offset:end])), copyMeta(o.meta), nil
}

func (m *memoryStore) Delete(ctx context.Context, key string) error {
	return m.DeleteMany(ctx, []string{key})
}

func (m *memoryStore) DeleteMany(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := ValidateKey(k); err != nil {
			return err
		}
	}
	m.mu.Lock()
	for _, k := range keys {
		delete(m.objects, k)
	}
	m.mu.Unlock()
	return nil
}

func (m *memoryStore) Copy(ctx context.Context, srcKey, dstKey string) error {
	o, _, err := m.get(ctx, srcKey)
	if err != nil {
		return err
	}
	dstKey, err = ValidateKey(dstKey)
	if err != nil {
		return err
	}
	meta := copyMeta(o.meta)
	meta.Key = dstKey
	meta.ModTime = time.Now()
	m.mu.Lock()
	m.objects[dstKey] = memObject{data: o.data, meta: meta}
	m.mu.Unlock()
	return nil
}

func (m *memoryStore) List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error) {
	if err := ctx.Err(); err != nil {
		return ListPage{}, err
	}
	prefix, err := validatePrefix(prefix)
	if err != nil {
		return ListPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	objs, prefixes, next, err := paginate(keys, prefix, opts)
	if err != nil {
		return ListPage{}, err
	}
	page := ListPage{Prefixes: prefixes, NextCursor: next, Objects: make([]ObjectMeta, 0, len(objs))}
	for _, k := range objs {
		page.Objects = append(page.Objects, copyMeta(m.objects[k].meta))
	}
	return page, nil
}

func (m *memoryStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", ErrUnsupported
}

func (m *memoryStore) Describe() Description {
	return Description{Provider: "storage.memory"}
}
