package quiver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Backend is the storage a queue engine runs on. Memory and quiver/goqite
// implement it. Claims and acks are keyed by Job.Attempt, which increases on
// every delivery, so a worker whose lease has expired cannot ack or retry the
// delivery that replaced it.
type Backend interface {
	// Enqueue stores j (with ID, Kind, Payload, MaxAttempts set) to become
	// visible at runAt.
	Enqueue(ctx context.Context, j Job, runAt time.Time) error
	// Claim returns the oldest visible job of one of kinds, incrementing its
	// Attempt and hiding it for lease. ok is false when nothing is due.
	Claim(ctx context.Context, kinds []string, now time.Time, lease time.Duration) (j Job, ok bool, err error)
	// Ack deletes the delivery. It is a no-op for a stale Attempt.
	Ack(ctx context.Context, j Job) error
	// Retry makes the delivery visible again at the given time.
	Retry(ctx context.Context, j Job, at time.Time) error
	// Bury stops delivering the job.
	Bury(ctx context.Context, j Job, reason string) error

	// RegisterSchedule records a schedule, keeping an existing next time
	// unless the spec changed.
	RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error
	// DueSchedules lists schedules whose next time is at or before now.
	DueSchedules(ctx context.Context, now time.Time) ([]DueSchedule, error)
	// AdvanceSchedule moves a schedule from one next time to another and
	// reports whether this caller won; only the winner runs the occurrence.
	AdvanceSchedule(ctx context.Context, name string, from, to time.Time) (bool, error)
}

// DueSchedule is a schedule that is ready to fire.
type DueSchedule struct {
	Name string
	Next time.Time
}

// Config is the resolved queue configuration.
type Config struct {
	Clock             func() time.Time
	VisibilityTimeout time.Duration
	Backoff           func(attempt int) time.Duration
	PollInterval      time.Duration
	Concurrency       int
	MaxAttempts       int
	OnError           func(error)
	Observer          Observer
}

// Option configures a queue.
type Option func(*Config)

// WithClock sets the clock for scheduling, leases, and backoff, so tests can
// run on virtual time.
func WithClock(now func() time.Time) Option {
	return func(c *Config) {
		if now != nil {
			c.Clock = now
		}
	}
}

// WithVisibilityTimeout sets how long a delivered job stays hidden before it
// is delivered again. Handlers that run longer are delivered twice.
func WithVisibilityTimeout(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.VisibilityTimeout = d
		}
	}
}

// WithBackoff sets the delay before retrying after the nth failed attempt.
func WithBackoff(fn func(attempt int) time.Duration) Option {
	return func(c *Config) {
		if fn != nil {
			c.Backoff = fn
		}
	}
}

// WithPollInterval sets how often Run looks for work.
func WithPollInterval(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.PollInterval = d
		}
	}
}

// WithConcurrency sets how many jobs Run handles at once.
func WithConcurrency(n int) Option {
	return func(c *Config) {
		if n > 0 {
			c.Concurrency = n
		}
	}
}

// WithDefaultMaxAttempts sets the attempts for jobs enqueued without
// MaxAttempts.
func WithDefaultMaxAttempts(n int) Option {
	return func(c *Config) {
		if n > 0 {
			c.MaxAttempts = n
		}
	}
}

// WithErrorHandler receives backend errors that Run cannot return.
func WithErrorHandler(fn func(error)) Option {
	return func(c *Config) { c.OnError = fn }
}

// DefaultBackoff doubles from one second and caps at one hour.
func DefaultBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 12 {
		return time.Hour
	}
	return min(time.Second<<(attempt-1), time.Hour)
}

// NewConfig applies opts over the defaults.
func NewConfig(opts ...Option) Config {
	c := Config{
		Clock: time.Now, VisibilityTimeout: 30 * time.Second, Backoff: DefaultBackoff,
		PollInterval: time.Second, Concurrency: 4, MaxAttempts: 5,
	}
	for _, o := range opts {
		o(&c)
	}
	return c
}

// Settings returns the non-secret configuration for Describe.
func (c Config) Settings() map[string]string {
	return map[string]string{
		"visibility_timeout": c.VisibilityTimeout.String(),
		"poll_interval":      c.PollInterval.String(),
		"concurrency":        strconv.Itoa(c.Concurrency),
		"max_attempts":       strconv.Itoa(c.MaxAttempts),
	}
}

// NewID returns a random job id.
func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

const periodicPrefix = "quiver.every:"

type engine struct {
	b    Backend
	cfg  Config
	desc Description

	mu       sync.RWMutex
	handlers map[string]HandlerFunc
	backoffs map[string]func(attempt int) time.Duration
	timeouts map[string]time.Duration
	periodic map[string]Schedule
	anchors  map[string]time.Time
	synced   map[string]bool
}

// NewQueue builds a Queue on top of b. desc names the provider and carries
// extra non-secret settings.
func NewQueue(b Backend, cfg Config, desc Description) Queue {
	settings := cfg.Settings()
	maps.Copy(settings, desc.Settings)
	desc.Settings = settings
	return &engine{
		b: b, cfg: cfg, desc: desc,
		handlers: map[string]HandlerFunc{}, backoffs: map[string]func(int) time.Duration{},
		timeouts: map[string]time.Duration{},
		periodic: map[string]Schedule{}, anchors: map[string]time.Time{}, synced: map[string]bool{},
	}
}

func (e *engine) Describe() Description {
	d := e.desc
	d.Settings = maps.Clone(d.Settings)
	return d
}

func (e *engine) HandleRaw(kind string, h HandlerFunc) {
	e.mu.Lock()
	e.handlers[kind] = h
	e.mu.Unlock()
}

func (e *engine) BackoffRaw(kind string, fn func(attempt int) time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if fn == nil {
		delete(e.backoffs, kind)
		return
	}
	e.backoffs[kind] = fn
}

func (e *engine) TimeoutRaw(kind string, d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if d <= 0 {
		delete(e.timeouts, kind)
		return
	}
	e.timeouts[kind] = d
}

func (e *engine) EnqueueRaw(ctx context.Context, kind string, payload []byte, o EnqueueOptions) error {
	store := e.b.Enqueue
	if o.UniqueKey != "" {
		ub, ok := e.b.(UniqueBackend)
		if !ok {
			return ErrNoUnique
		}
		store = ub.EnqueueUnique
	}
	return e.enqueue(ctx, kind, payload, o, store)
}

// EnqueueRawTx implements TxEnqueuer for backends that implement TxBackend.
func (e *engine) EnqueueRawTx(ctx context.Context, tx any, kind string, payload []byte, o EnqueueOptions) error {
	tb, ok := e.b.(TxBackend)
	if !ok || tx == nil {
		return ErrNoTx
	}
	return e.enqueue(ctx, kind, payload, o, func(ctx context.Context, j Job, runAt time.Time) error {
		return tb.EnqueueTx(ctx, tx, j, runAt)
	})
}

func (e *engine) enqueue(ctx context.Context, kind string, payload []byte, o EnqueueOptions, store func(context.Context, Job, time.Time) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if kind == "" {
		return errors.New("quiver: empty job kind")
	}
	now := e.cfg.Clock()
	runAt := o.RunAt
	if runAt.IsZero() {
		runAt = now.Add(max(o.Delay, 0))
	}
	attempts := o.MaxAttempts
	if attempts <= 0 {
		attempts = e.cfg.MaxAttempts
	}
	j := Job{ID: NewID(), Kind: kind, Payload: append([]byte(nil), payload...), MaxAttempts: attempts, UniqueKey: o.UniqueKey}
	obs := e.cfg.Observer
	if obs == nil {
		return store(ctx, j, runAt)
	}
	ctx, trace, end := obs.StartEnqueue(ctx, kind)
	j.Trace = trace
	err := store(ctx, j, runAt)
	end(err)
	return err
}

func (e *engine) EveryRaw(name string, s Schedule, fn func(context.Context) error) error {
	if name == "" || s == nil || fn == nil {
		return errors.New("quiver: Every needs a name, a schedule, and a function")
	}
	if v, ok := s.(interface{ validate() error }); ok {
		if err := v.validate(); err != nil {
			return err
		}
	}
	now := e.cfg.Clock()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.periodic[name] = s
	e.anchors[name] = now
	delete(e.synced, name)
	e.handlers[periodicPrefix+name] = func(ctx context.Context, _ Job) error { return fn(ctx) }
	return nil
}

func (e *engine) tickSchedules(ctx context.Context) error {
	e.mu.RLock()
	if len(e.periodic) == 0 {
		e.mu.RUnlock()
		return nil
	}
	local := maps.Clone(e.periodic)
	anchors := maps.Clone(e.anchors)
	synced := maps.Clone(e.synced)
	e.mu.RUnlock()

	now := e.cfg.Clock()
	for name, s := range local {
		if synced[name] {
			continue
		}
		if err := e.b.RegisterSchedule(ctx, name, s.String(), nextOrFar(s, anchors[name])); err != nil {
			return err
		}
		e.mu.Lock()
		e.synced[name] = true
		e.mu.Unlock()
	}
	due, err := e.b.DueSchedules(ctx, now)
	if err != nil {
		return err
	}
	for _, d := range due {
		s, ok := local[d.Name]
		if !ok {
			continue
		}
		next := nextOrFar(s, now)
		won, err := e.b.AdvanceSchedule(ctx, d.Name, d.Next, next)
		if err != nil {
			return err
		}
		if !won {
			continue
		}
		job := Job{ID: NewID(), Kind: periodicPrefix + d.Name, MaxAttempts: 1}
		if err := e.b.Enqueue(ctx, job, now); err != nil {
			if _, rerr := e.b.AdvanceSchedule(context.WithoutCancel(ctx), d.Name, next, d.Next); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return err
		}
	}
	return nil
}

func nextOrFar(s Schedule, now time.Time) time.Time {
	if n := s.Next(now); !n.IsZero() {
		return n
	}
	return now.AddDate(100, 0, 0)
}

func (e *engine) kinds() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Sorted(maps.Keys(e.handlers))
}

func (e *engine) Kinds() []string {
	var out []string
	for _, k := range e.kinds() {
		if !strings.HasPrefix(k, periodicPrefix) {
			out = append(out, k)
		}
	}
	return out
}

func (e *engine) Schedules() []ScheduleInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]ScheduleInfo, 0, len(e.periodic))
	for _, name := range slices.Sorted(maps.Keys(e.periodic)) {
		out = append(out, ScheduleInfo{Name: name, Spec: e.periodic[name].String()})
	}
	return out
}

func (e *engine) processOne(ctx, handlerCtx context.Context) (bool, error) {
	kinds := e.kinds()
	if len(kinds) == 0 {
		return false, nil
	}
	j, ok, err := e.b.Claim(ctx, kinds, e.cfg.Clock(), e.cfg.VisibilityTimeout)
	if err != nil || !ok {
		return false, err
	}
	e.mu.RLock()
	h := e.handlers[j.Kind]
	backoff := e.backoffs[j.Kind]
	timeout := e.timeouts[j.Kind]
	e.mu.RUnlock()
	if backoff == nil {
		backoff = e.cfg.Backoff
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		handlerCtx, cancel = context.WithTimeout(handlerCtx, timeout)
		defer cancel()
	}
	stopHeartbeat := e.heartbeat(handlerCtx, j)
	var herr error
	if o := e.cfg.Observer; o != nil {
		jctx, end := o.StartJob(handlerCtx, j)
		herr = runHandler(jctx, h, j)
		end(herr)
	} else {
		herr = runHandler(handlerCtx, h, j)
	}
	stopHeartbeat()
	done := context.WithoutCancel(handlerCtx)
	switch {
	case herr == nil:
		return true, e.b.Ack(done, j)
	case j.Attempt >= j.MaxAttempts:
		return true, e.b.Bury(done, j, herr.Error())
	default:
		if fr, ok := e.b.(FailureRecorder); ok {
			if err := fr.RecordFailure(done, j, herr.Error()); err != nil {
				e.report(err)
			}
		}
		return true, e.b.Retry(done, j, e.cfg.Clock().Add(max(backoff(j.Attempt), time.Nanosecond)))
	}
}

// heartbeat renews j's lease every third of the visibility timeout while
// its handler runs, when the backend can. The returned func stops it.
func (e *engine) heartbeat(ctx context.Context, j Job) (stop func()) {
	le, ok := e.b.(LeaseExtender)
	lease := e.cfg.VisibilityTimeout
	if !ok || lease <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(max(lease/3, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				e.report(le.ExtendLease(context.WithoutCancel(ctx), j, e.cfg.Clock(), lease))
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func runHandler(ctx context.Context, h HandlerFunc, j Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("quiver: handler for %s panicked: %v", j.Kind, r)
		}
	}()
	return h(ctx, j)
}

const maxDueBatch = 10000

func (e *engine) RunDue(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := e.tickSchedules(ctx); err != nil {
		return 0, err
	}
	n := 0
	for n < maxDueBatch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		ok, err := e.processOne(ctx, ctx)
		if err != nil {
			return n, err
		}
		if !ok {
			break
		}
		n++
	}
	return n, nil
}

func (e *engine) report(err error) {
	if err != nil && e.cfg.OnError != nil {
		e.cfg.OnError(err)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (e *engine) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	handlerCtx := context.WithoutCancel(ctx)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			e.report(e.tickSchedules(ctx))
			sleep(ctx, e.cfg.PollInterval)
		}
	}()
	for range e.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				ok, err := e.processOne(ctx, handlerCtx)
				if err != nil {
					e.report(err)
				}
				if !ok || err != nil {
					sleep(ctx, e.cfg.PollInterval)
				}
			}
		}()
	}
	wg.Wait()
	return nil
}
