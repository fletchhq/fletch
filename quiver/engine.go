package quiver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QueueConfig is one lane of Run: workers that claim only from the named
// queue, so a flood of bulk jobs cannot starve a critical queue.
type QueueConfig struct {
	Name        string
	Concurrency int
}

// Config is the resolved queue configuration.
type Config struct {
	Clock             func() time.Time
	VisibilityTimeout time.Duration
	// Heartbeat is how often a running job's lease is renewed. Zero means
	// a third of VisibilityTimeout.
	Heartbeat    time.Duration
	Backoff      func(attempt int) time.Duration
	PollInterval time.Duration
	// Concurrency is the worker count of the DefaultQueue lane when Queues
	// does not name it.
	Concurrency int
	MaxAttempts int
	// Retention is how long finished jobs stay inspectable.
	Retention  time.Duration
	Queues     []QueueConfig
	Middleware []Middleware
	OnError    func(error)
	Observer   Observer
	// Outbox, when set, gives EnqueueTx to drivers without TxDriver.
	Outbox *sql.DB
	// Schedules stores schedules in place of the driver.
	Schedules ScheduleDriver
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

// WithVisibilityTimeout sets how long a claimed job stays hidden without a
// heartbeat before it is delivered again.
func WithVisibilityTimeout(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.VisibilityTimeout = d
		}
	}
}

// WithHeartbeat sets how often a running job's lease is renewed.
func WithHeartbeat(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.Heartbeat = d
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

// WithPollInterval sets how often an idle lane looks for work when the
// driver cannot wake it.
func WithPollInterval(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.PollInterval = d
		}
	}
}

// WithConcurrency sets the worker count of the default queue's lane.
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

// WithRetention keeps completed, failed, and cancelled jobs for d before
// they are pruned. Default 24h.
func WithRetention(d time.Duration) Option {
	return func(c *Config) {
		if d > 0 {
			c.Retention = d
		}
	}
}

// Queues sets the lanes Run works. A lane with Concurrency 0 is not
// worked by this process. The default queue gets a lane of WithConcurrency
// workers unless it is listed.
func Queues(queues ...QueueConfig) Option {
	return func(c *Config) { c.Queues = append(c.Queues, queues...) }
}

// Use adds middleware around every handler; the first runs outermost.
func Use(mw ...Middleware) Option {
	return func(c *Config) { c.Middleware = append(c.Middleware, mw...) }
}

// WithErrorHandler receives driver errors that Run cannot return.
func WithErrorHandler(fn func(error)) Option {
	return func(c *Config) { c.OnError = fn }
}

// WithOutbox gives a driver without transactions EnqueueTx: jobs are
// written to a quiver_outbox table in db inside the caller's transaction,
// and Run relays them to the driver after commit. Delivery stays
// at-least-once. db is Postgres or SQLite.
func WithOutbox(db *sql.DB) Option { return func(c *Config) { c.Outbox = db } }

// WithScheduleDriver stores schedules in sd, for drivers such as quiver/sqs
// that cannot.
func WithScheduleDriver(sd ScheduleDriver) Option { return func(c *Config) { c.Schedules = sd } }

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
		PollInterval: time.Second, Concurrency: 4, MaxAttempts: 5, Retention: 24 * time.Hour,
	}
	for _, o := range opts {
		o(&c)
	}
	return c
}

func (c Config) heartbeat() time.Duration {
	if c.Heartbeat > 0 {
		return c.Heartbeat
	}
	return max(c.VisibilityTimeout/3, time.Millisecond)
}

// lanes returns the configured lanes with the default lane added.
func (c Config) lanes() []QueueConfig {
	out := slices.Clone(c.Queues)
	if !slices.ContainsFunc(out, func(q QueueConfig) bool { return q.Name == DefaultQueue }) {
		out = append([]QueueConfig{{Name: DefaultQueue, Concurrency: c.Concurrency}}, out...)
	}
	return out
}

// Settings returns the non-secret configuration for Describe.
func (c Config) Settings() map[string]string {
	var lanes []string
	for _, l := range c.lanes() {
		lanes = append(lanes, l.Name+"="+strconv.Itoa(l.Concurrency))
	}
	return map[string]string{
		"visibility_timeout": c.VisibilityTimeout.String(),
		"heartbeat":          c.heartbeat().String(),
		"poll_interval":      c.PollInterval.String(),
		"concurrency":        strconv.Itoa(c.Concurrency),
		"max_attempts":       strconv.Itoa(c.MaxAttempts),
		"retention":          c.Retention.String(),
		"queues":             strings.Join(lanes, ","),
	}
}

const everyPrefix = "quiver.every:"

type periodic struct {
	spec   Spec
	kind   string
	job    func() EnqueueItem
	anchor time.Time
	synced bool
}

type engine struct {
	d    Driver
	cfg  Config
	desc Description
	caps map[string]bool
	// nativeTx: the driver itself enqueues inside transactions.
	nativeTx bool
	sched    ScheduleDriver
	outbox   *outbox

	mu         sync.RWMutex
	handlers   map[string]HandlerFunc
	backoffs   map[string]func(attempt int) time.Duration
	timeouts   map[string]time.Duration
	middleware []Middleware
	periodic   map[string]*periodic

	wakeMu sync.Mutex
	wake   map[string]chan struct{}

	only []string
}

// New builds a Queue on d. It does no I/O.
func New(d Driver, opts ...Option) Queue {
	cfg := NewConfig(opts...)
	e := &engine{
		d: d, cfg: cfg, middleware: slices.Clone(cfg.Middleware),
		handlers: map[string]HandlerFunc{}, backoffs: map[string]func(int) time.Duration{},
		timeouts: map[string]time.Duration{}, periodic: map[string]*periodic{}, wake: map[string]chan struct{}{},
	}
	e.desc = Description{Provider: "quiver", Settings: cfg.Settings()}
	var driverCaps []string
	if ds, ok := d.(Describer); ok {
		dd := ds.Describe()
		e.desc.Provider = dd.Provider
		maps.Copy(e.desc.Settings, dd.Settings)
		driverCaps = dd.Capabilities
	}
	e.caps = map[string]bool{}
	_, e.caps["tx"] = d.(TxDriver)
	_, e.caps["unique"] = d.(UniqueDriver)
	_, e.caps["schedule"] = d.(ScheduleDriver)
	_, e.caps["admin"] = d.(AdminDriver)
	if driverCaps != nil {
		for c := range e.caps {
			e.caps[c] = e.caps[c] && slices.Contains(driverCaps, c)
		}
	}
	if sd, ok := d.(ScheduleDriver); ok && e.caps["schedule"] {
		e.sched = sd
	}
	if cfg.Schedules != nil {
		e.sched, e.caps["schedule"] = cfg.Schedules, true
	}
	e.nativeTx = e.caps["tx"]
	if cfg.Outbox != nil {
		e.outbox = newOutbox(cfg.Outbox)
		e.desc.Settings["outbox"] = outboxTable
		e.caps["tx"] = true
	}
	for _, c := range []string{"tx", "unique", "schedule", "admin"} {
		if e.caps[c] {
			e.desc.Capabilities = append(e.desc.Capabilities, c)
		}
	}
	return e
}

func (e *engine) Describe() Description {
	d := e.desc
	d.Settings = maps.Clone(d.Settings)
	d.Capabilities = slices.Clone(d.Capabilities)
	return d
}

func (e *engine) HandleRaw(kind string, h HandlerFunc) {
	e.mu.Lock()
	e.handlers[kind] = h
	e.mu.Unlock()
}

func (e *engine) Use(mw ...Middleware) {
	e.mu.Lock()
	e.middleware = append(e.middleware, mw...)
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

// build turns items into jobs ready for the driver.
func (e *engine) build(items []EnqueueItem) ([]*RawJob, error) {
	if len(items) == 0 {
		return nil, errors.New("quiver: nothing to enqueue")
	}
	now := e.cfg.Clock()
	jobs := make([]*RawJob, len(items))
	for i, it := range items {
		if it.err != nil {
			return nil, it.err
		}
		o := it.Options
		if it.Kind == "" {
			return nil, errors.New("quiver: empty job kind")
		}
		payload := it.Payload
		if len(payload) == 0 {
			payload = []byte("null")
		}
		if !json.Valid(payload) {
			return nil, fmt.Errorf("quiver: %s payload is not JSON", it.Kind)
		}
		if o.Priority == 0 {
			o.Priority = DefaultPriority
		}
		if o.Priority < MinPriority || o.Priority > MaxPriority {
			return nil, fmt.Errorf("quiver: priority %d out of range %d-%d", o.Priority, MinPriority, MaxPriority)
		}
		if o.Queue == "" {
			o.Queue = DefaultQueue
		}
		runAt := o.RunAt
		if runAt.IsZero() {
			runAt = now.Add(max(o.Delay, 0))
		}
		attempts := o.MaxAttempts
		if attempts <= 0 {
			attempts = e.cfg.MaxAttempts
		}
		j := &RawJob{
			ID: NewID(), Kind: it.Kind, Queue: o.Queue, Priority: o.Priority, Payload: slices.Clone(payload),
			State: JobPending, MaxAttempts: attempts, Tags: slices.Clone(o.Tags), Meta: maps.Clone(o.Meta),
			UniqueKey: o.UniqueKey, Timeout: max(o.Timeout, 0), EnqueuedAt: now, ScheduledAt: runAt,
		}
		if o.UniqueKey != "" && o.UniqueFor > 0 {
			j.UniqueUntil = now.Add(o.UniqueFor)
		}
		if j.UniqueKey != "" && !e.caps["unique"] {
			return nil, ErrNoUnique
		}
		jobs[i] = j
	}
	return jobs, nil
}

func (e *engine) observeEnqueue(ctx context.Context, jobs []*RawJob) (context.Context, func(error)) {
	obs := e.cfg.Observer
	if obs == nil {
		return ctx, func(error) {}
	}
	ends := make([]func(error), len(jobs))
	for i, j := range jobs {
		var c context.Context
		c, j.Trace, ends[i] = obs.StartEnqueue(ctx, j.Kind)
		if i == 0 {
			ctx = c
		}
	}
	return ctx, func(err error) {
		for _, end := range ends {
			end(err)
		}
	}
}

func ids(jobs []*RawJob) []string {
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.ID
	}
	return out
}

func (e *engine) EnqueueRaw(ctx context.Context, items ...EnqueueItem) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	jobs, err := e.build(items)
	if err != nil {
		return nil, err
	}
	ctx, end := e.observeEnqueue(ctx, jobs)
	err = e.store(ctx, jobs)
	end(err)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		e.poke(j.Queue)
	}
	return ids(jobs), nil
}

// store hands jobs to the driver: unique ones one at a time, the rest in
// one batch.
func (e *engine) store(ctx context.Context, jobs []*RawJob) error {
	var plain []*RawJob
	for _, j := range jobs {
		if j.UniqueKey == "" {
			plain = append(plain, j)
			continue
		}
		if _, err := e.d.(UniqueDriver).EnqueueUnique(ctx, j); err != nil {
			return err
		}
	}
	switch len(plain) {
	case 0:
		return nil
	case 1:
		return e.d.Enqueue(ctx, plain[0])
	}
	return e.d.EnqueueBatch(ctx, plain)
}

func (e *engine) EnqueueRawTx(ctx context.Context, tx any, items ...EnqueueItem) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, ErrNoTx
	}
	jobs, err := e.build(items)
	if err != nil {
		return nil, err
	}
	ctx, end := e.observeEnqueue(ctx, jobs)
	err = e.storeTx(ctx, tx, jobs)
	end(err)
	if err != nil {
		return nil, err
	}
	return ids(jobs), nil
}

func (e *engine) storeTx(ctx context.Context, tx any, jobs []*RawJob) error {
	if e.nativeTx {
		td := e.d.(TxDriver)
		err := td.EnqueueTx(ctx, tx, jobs[0])
		if err == nil {
			for _, j := range jobs[1:] {
				if err := td.EnqueueTx(ctx, tx, j); err != nil {
					return err
				}
			}
			return nil
		}
		if !errors.Is(err, ErrNoTx) || e.outbox == nil {
			return err
		}
	}
	if e.outbox == nil {
		return ErrNoTx
	}
	stx, ok := StdTx(tx)
	if !ok {
		return ErrNoTx
	}
	return e.outbox.insert(ctx, stx, jobs)
}

func (e *engine) kinds() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Sorted(maps.Keys(e.handlers))
}

func (e *engine) Kinds() []string {
	var out []string
	for _, k := range e.kinds() {
		if !strings.HasPrefix(k, everyPrefix) {
			out = append(out, k)
		}
	}
	return out
}

type delivery int

const (
	idle delivery = iota
	skipped
	handled
)

// processOne claims one job from queues and runs it.
func (e *engine) processOne(ctx, handlerCtx context.Context, queues []string) (delivery, error) {
	kinds := e.kinds()
	if len(kinds) == 0 {
		return idle, nil
	}
	now := e.cfg.Clock()
	j, err := e.d.Claim(ctx, ClaimRequest{Queues: queues, Kinds: kinds, Now: now, LeaseUntil: now.Add(e.cfg.VisibilityTimeout)})
	if err != nil || j == nil {
		return idle, err
	}
	e.mu.RLock()
	h := e.handlers[j.Kind]
	backoff := e.backoffs[j.Kind]
	timeout := e.timeouts[j.Kind]
	mw := slices.Clone(e.middleware)
	e.mu.RUnlock()
	done := context.WithoutCancel(handlerCtx)
	if h == nil {
		return skipped, e.d.Snooze(done, j, now.Add(e.cfg.PollInterval))
	}
	if backoff == nil {
		backoff = e.cfg.Backoff
	}
	if j.Timeout > 0 {
		timeout = j.Timeout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		handlerCtx, cancel = context.WithTimeout(handlerCtx, timeout)
		defer cancel()
	}
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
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
	now = e.cfg.Clock()
	if delay, ok := snoozeDelay(herr); ok {
		return handled, e.d.Snooze(done, j, now.Add(delay))
	}
	switch {
	case herr == nil:
		return handled, e.d.Ack(done, j, now)
	case IsDiscard(herr) || j.Attempt >= j.MaxAttempts:
		return handled, e.d.Bury(done, j, now, herr.Error())
	}
	return handled, e.d.Retry(done, j, now.Add(max(backoff(j.Attempt), time.Nanosecond)), herr.Error())
}

// heartbeat renews j's lease while its handler runs. The returned func
// stops it.
func (e *engine) heartbeat(ctx context.Context, j *RawJob) (stop func()) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(e.cfg.heartbeat())
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				until := e.cfg.Clock().Add(e.cfg.VisibilityTimeout)
				e.report(e.d.ExtendLease(context.WithoutCancel(ctx), j, until))
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func runHandler(ctx context.Context, h HandlerFunc, j *RawJob) (err error) {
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
	if err := e.housekeep(ctx); err != nil {
		return 0, err
	}
	n := 0
	for range maxDueBatch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		got, err := e.processOne(ctx, ctx, nil)
		if err != nil {
			return n, err
		}
		if got == idle {
			break
		}
		if got == handled {
			n++
		}
	}
	return n, nil
}

// housekeep relays the outbox, fires due schedules, and prunes.
func (e *engine) housekeep(ctx context.Context) error {
	if e.outbox != nil {
		if err := e.outbox.relay(ctx, e.store); err != nil {
			return err
		}
	}
	if err := e.tickSchedules(ctx); err != nil {
		return err
	}
	if ad, ok := e.d.(AdminDriver); ok && e.caps["admin"] {
		if _, err := ad.Prune(ctx, e.cfg.Clock().Add(-e.cfg.Retention)); err != nil {
			return err
		}
	}
	return nil
}

func (e *engine) report(err error) {
	if err != nil && e.cfg.OnError != nil {
		e.cfg.OnError(err)
	}
}

// laneSignal returns the channel that closes on the next wake of queue.
func (e *engine) laneSignal(queue string) <-chan struct{} {
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	ch, ok := e.wake[queue]
	if !ok {
		ch = make(chan struct{})
		e.wake[queue] = ch
	}
	return ch
}

// poke wakes the idle workers of queue's lane.
func (e *engine) poke(queue string) {
	e.wakeMu.Lock()
	defer e.wakeMu.Unlock()
	if ch, ok := e.wake[queue]; ok {
		close(ch)
		delete(e.wake, queue)
	}
}

func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-wake:
	}
}

func (e *engine) WorkQueues(names ...string) {
	e.mu.Lock()
	e.only = slices.Clone(names)
	e.mu.Unlock()
}

// runLanes is the lanes Run works: every lane, or the ones WorkQueues named.
func (e *engine) runLanes() []QueueConfig {
	lanes := e.cfg.lanes()
	e.mu.RLock()
	only := e.only
	e.mu.RUnlock()
	if len(only) == 0 {
		return lanes
	}
	var out []QueueConfig
	for _, name := range only {
		if slices.ContainsFunc(out, func(l QueueConfig) bool { return l.Name == name }) {
			continue
		}
		i := slices.IndexFunc(lanes, func(l QueueConfig) bool { return l.Name == name })
		if i < 0 {
			out = append(out, QueueConfig{Name: name, Concurrency: e.cfg.Concurrency})
		} else {
			out = append(out, lanes[i])
		}
	}
	return out
}

func (e *engine) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	handlerCtx := context.WithoutCancel(ctx)
	wg.Go(func() {
		for ctx.Err() == nil {
			e.report(e.housekeep(ctx))
			sleep(ctx, e.cfg.PollInterval, nil)
		}
	})
	if w, ok := e.d.(Waker); ok {
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := w.Wake(ctx, e.poke); err != nil && ctx.Err() == nil {
					e.report(err)
					sleep(ctx, e.cfg.PollInterval, nil)
				}
			}
		})
	}
	for _, lane := range e.runLanes() {
		queues := []string{lane.Name}
		for range lane.Concurrency {
			wg.Go(func() {
				for ctx.Err() == nil {
					wake := e.laneSignal(lane.Name)
					got, err := e.processOne(ctx, handlerCtx, queues)
					e.report(err)
					if got == idle || err != nil {
						sleep(ctx, e.cfg.PollInterval, wake)
					}
				}
			})
		}
	}
	wg.Wait()
	return nil
}
