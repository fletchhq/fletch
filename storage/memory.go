package storage

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"
)

type memObject struct {
	data []byte
	mod  time.Time
}

type memoryStore struct {
	mu      sync.RWMutex
	objects map[string]memObject
}

// Memory returns an in-process store for tests and development.
func Memory() Store {
	return &memoryStore{objects: map[string]memObject{}}
}

func (m *memoryStore) Put(ctx context.Context, key string, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = memObject{data: data, mod: time.Now()}
	m.mu.Unlock()
	return nil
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
	return ObjectInfo{Key: key, Size: int64(len(o.data)), ModTime: o.mod}, nil
}

func (m *memoryStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func (m *memoryStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", ErrUnsupported
}

func (m *memoryStore) Describe() Description {
	return Description{Provider: "storage.memory"}
}
