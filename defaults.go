package fletch

import (
	"container/list"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/fletchhq/fletch/ax"
)

// diskStore keeps uploads under one directory, opened on first use through
// os.Root so a key can never escape it.
type diskStore struct {
	dir  string
	once sync.Once
	root *os.Root
	err  error
}

func newDiskStore(dir string) *diskStore { return &diskStore{dir: dir} }

func (s *diskStore) open() (*os.Root, error) {
	s.once.Do(func() {
		if s.err = os.MkdirAll(s.dir, 0o755); s.err == nil {
			s.root, s.err = os.OpenRoot(s.dir)
		}
	})
	return s.root, s.err
}

func (s *diskStore) Put(ctx context.Context, key string, r io.Reader) error {
	root, err := s.open()
	if err != nil {
		return err
	}
	if dir := path.Dir(key); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := root.Create(key)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (s *diskStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	root, err := s.open()
	if err != nil {
		return nil, err
	}
	f, err := root.Open(key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

func (s *diskStore) Delete(ctx context.Context, key string) error {
	root, err := s.open()
	if err != nil {
		return err
	}
	if err := root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *diskStore) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "storage.disk", Settings: map[string]string{"root": s.dir}}
}

// memoryCache is a byte-bounded LRU.
type memoryCache struct {
	mu       sync.Mutex
	maxBytes int
	size     int
	order    *list.List
	items    map[string]*list.Element
	now      func() time.Time
}

type cacheEntry struct {
	key     string
	value   []byte
	expires time.Time
}

func newMemoryCache(maxBytes int) *memoryCache {
	return &memoryCache{maxBytes: maxBytes, order: list.New(), items: map[string]*list.Element{}, now: time.Now}
}

func (c *memoryCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false, nil
	}
	e := el.Value.(*cacheEntry)
	if !e.expires.IsZero() && !c.now().Before(e.expires) {
		c.remove(el)
		return nil, false, nil
	}
	c.order.MoveToFront(el)
	return append([]byte(nil), e.value...), true, nil
}

func (c *memoryCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if len(value) > c.maxBytes {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	e := &cacheEntry{key: key, value: append([]byte(nil), value...)}
	if ttl > 0 {
		e.expires = c.now().Add(ttl)
	}
	c.items[key] = c.order.PushFront(e)
	c.size += len(value)
	for c.size > c.maxBytes {
		c.remove(c.order.Back())
	}
	return nil
}

func (c *memoryCache) Delete(ctx context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	return nil
}

func (c *memoryCache) remove(el *list.Element) {
	e := c.order.Remove(el).(*cacheEntry)
	delete(c.items, e.key)
	c.size -= len(e.value)
}

func (c *memoryCache) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "cache.memory", Settings: map[string]string{"max_bytes": strconv.Itoa(c.maxBytes)}}
}

// memoryQueue is an in-process FIFO.
type memoryQueue struct {
	jobs chan Job
}

func newMemoryQueue(capacity int) *memoryQueue { return &memoryQueue{jobs: make(chan Job, capacity)} }

func (q *memoryQueue) Enqueue(ctx context.Context, job Job) error {
	select {
	case q.jobs <- job:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *memoryQueue) Dequeue(ctx context.Context) (Job, error) {
	select {
	case j := <-q.jobs:
		return j, nil
	case <-ctx.Done():
		return Job{}, ctx.Err()
	}
}

func (q *memoryQueue) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "quiver.memory", Settings: map[string]string{"capacity": strconv.Itoa(cap(q.jobs))}}
}

// memorySessions keeps sessions in process; they do not survive a restart.
type memorySessions struct {
	mu   sync.Mutex
	data map[string]cacheEntry
	now  func() time.Time
}

func newMemorySessions() *memorySessions {
	return &memorySessions{data: map[string]cacheEntry{}, now: time.Now}
}

func (s *memorySessions) Load(ctx context.Context, id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.data[id]
	if ok && !e.expires.IsZero() && !s.now().Before(e.expires) {
		delete(s.data, id)
		ok = false
	}
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), e.value...), nil
}

func (s *memorySessions) Save(ctx context.Context, id string, data []byte, ttl time.Duration) error {
	e := cacheEntry{key: id, value: append([]byte(nil), data...)}
	if ttl > 0 {
		e.expires = s.now().Add(ttl)
	}
	s.mu.Lock()
	s.data[id] = e
	s.mu.Unlock()
	return nil
}

func (s *memorySessions) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	delete(s.data, id)
	s.mu.Unlock()
	return nil
}

func (s *memorySessions) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "auth.memorysessions"}
}

// noAuth authenticates nobody until an Authenticator is configured.
type noAuth struct{}

func (noAuth) Authenticate(*http.Request) (string, error) { return "", ErrUnauthenticated }

func (noAuth) Describe() ax.SubsystemInfo { return ax.SubsystemInfo{Provider: "auth.none"} }

// memoryBroker delivers each message synchronously to every subscriber of its
// topic in the same process.
type memoryBroker struct {
	mu     sync.Mutex
	nextID int
	subs   map[string]map[int]func([]byte)
}

func newMemoryBroker() *memoryBroker { return &memoryBroker{subs: map[string]map[int]func([]byte){}} }

func (b *memoryBroker) Publish(ctx context.Context, topic string, msg []byte) error {
	b.mu.Lock()
	fns := make([]func([]byte), 0, len(b.subs[topic]))
	for _, fn := range b.subs[topic] {
		fns = append(fns, fn)
	}
	b.mu.Unlock()
	for _, fn := range fns {
		fn(msg)
	}
	return nil
}

func (b *memoryBroker) Subscribe(ctx context.Context, topic string, fn func([]byte)) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID
	b.nextID++
	if b.subs[topic] == nil {
		b.subs[topic] = map[int]func([]byte){}
	}
	b.subs[topic][id] = fn
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs[topic], id)
		if len(b.subs[topic]) == 0 {
			delete(b.subs, topic)
		}
	}, nil
}

func (b *memoryBroker) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "pubsub.memory"}
}

// outbox records sent mail in process instead of delivering it.
type outbox struct {
	mu   sync.Mutex
	sent []Message
}

func (o *outbox) Send(ctx context.Context, m Message) error {
	o.mu.Lock()
	o.sent = append(o.sent, m)
	o.mu.Unlock()
	return nil
}

func (o *outbox) Describe() ax.SubsystemInfo { return ax.SubsystemInfo{Provider: "mail.outbox"} }

// noAssets is the file system behind the default asset Resolver before a
// pipeline build exists: an empty manifest over nothing.
type noAssets struct{}

func (noAssets) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}
