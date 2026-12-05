package admin

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
)

const (
	runMetaKey    = "admin.run"
	runHeartbeat  = 10 * time.Second
	progressEvery = 250 * time.Millisecond
	// runCommitGrace is how long a job waits for its run to become visible:
	// a queue without transactions takes the job before the run commits.
	runCommitGrace = 5 * time.Second
	runCommitPoll  = 50 * time.Millisecond
)

// RunEvent is a change of an action run, published on the topic
// "admin.run.<id>" of the panel's broker.
type RunEvent struct {
	ID     string   `json:"id"`
	State  RunState `json:"state"`
	Done   int      `json:"done"`
	Total  int      `json:"total"`
	Note   string   `json:"note,omitempty"`
	Result string   `json:"result,omitempty"`
	Error  string   `json:"error,omitempty"`
}

func runTopic(id string) pubsub.Topic[RunEvent] { return pubsub.NewTopic[RunEvent]("admin.run." + id) }

func eventOf(r RunRecord) RunEvent {
	return RunEvent{ID: r.ID, State: r.State, Done: r.Done, Total: r.Total, Note: r.Note, Result: r.Result, Error: r.Error}
}

// RunMeta returns the enqueue options that attach a job to an admin run,
// for services that enqueue inside their own transaction with
// quiver.EnqueueTx.
func RunMeta(run RunInfo) []quiver.EnqueueOption {
	return []quiver.EnqueueOption{quiver.Meta(runMetaKey, run.ID), quiver.Unique("admin-run:" + run.ID)}
}

// stateStore returns the panel's StateStore, choosing the default the first
// time, so a worker process that never serves the panel can record runs.
func (p *Panel) stateStore() StateStore {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		p.state = MemoryState()
		if p.db != nil {
			p.state = NockState(p.db)
		}
	}
	return p.state
}

// updateRun records u and publishes the run's new state.
func (p *Panel) updateRun(ctx context.Context, id string, u RunUpdate) {
	st := p.stateStore()
	if err := st.UpdateRun(ctx, id, u); err != nil {
		slog.ErrorContext(ctx, "admin: updating run failed", "run", id, "err", err)
		return
	}
	p.publishRun(ctx, id)
}

func (p *Panel) publishRun(ctx context.Context, id string) {
	if p.broker == nil {
		return
	}
	r, err := p.stateStore().Run(ctx, id)
	if err != nil {
		return
	}
	if err := pubsub.Publish(context.WithoutCancel(ctx), p.broker, runTopic(id), eventOf(r)); err != nil {
		slog.WarnContext(ctx, "admin: publishing run progress failed", "run", id, "err", err)
	}
}

type runKeyType struct{}

// runCtx is the admin run a job is working on.
type runCtx struct {
	p    *Panel
	info RunInfo

	mu       sync.Mutex
	last     time.Time
	lastFrac float64
	progress *RunProgress
}

// RunFrom returns the admin run a job is working on, when it carries one.
func RunFrom(ctx context.Context) (RunInfo, bool) {
	rc, ok := ctx.Value(runKeyType{}).(*runCtx)
	if !ok {
		return RunInfo{}, false
	}
	return rc.info, true
}

// Progress reports how far the current admin run is: done of total, with a
// note such as the partner being paid. It sets the numbers rather than
// adding to them, so a redelivered job reports the same. It is a no-op
// outside an admin run and is throttled to one update per 250ms or 1%.
func Progress(ctx context.Context, done, total int, note string) {
	rc, ok := ctx.Value(runKeyType{}).(*runCtx)
	if !ok {
		return
	}
	pr := RunProgress{Done: done, Total: total, Note: note}
	frac := 0.0
	if total > 0 {
		frac = float64(done) / float64(total)
	}
	rc.mu.Lock()
	rc.progress = &pr
	now := time.Now()
	due := now.Sub(rc.last) >= progressEvery || frac-rc.lastFrac >= 0.01 || frac-rc.lastFrac <= -0.01 || done == total
	if due {
		rc.last, rc.lastFrac = now, frac
	}
	rc.mu.Unlock()
	if due {
		rc.p.updateRun(ctx, rc.info.ID, RunUpdate{Progress: &pr})
	}
}

// RunMiddleware tracks the jobs of queued actions and of Enqueue: it marks
// the run running, lets Progress report, heartbeats the run, and records
// whether the job succeeded, will be retried, or failed. The panel adds it
// to its WithQueue queue; add it yourself to queues of worker processes
// that do not serve the panel.
func (p *Panel) RunMiddleware() quiver.Middleware {
	return func(next quiver.HandlerFunc) quiver.HandlerFunc {
		return func(ctx context.Context, j *quiver.RawJob) error {
			id := j.Meta[runMetaKey]
			if id == "" || ctx.Value(runKeyType{}) != nil {
				return next(ctx, j)
			}
			if _, err := p.stateStore().Run(ctx, id); err != nil {
				if errors.Is(err, ErrNotFound) && !j.EnqueuedAt.IsZero() && time.Since(j.EnqueuedAt) < runCommitGrace {
					return quiver.Snooze(runCommitPoll)
				}
				return next(ctx, j)
			}
			rc := &runCtx{p: p, info: RunInfo{ID: id}}
			p.updateRun(ctx, id, RunUpdate{State: RunRunning})
			hctx, stop := context.WithCancel(context.WithoutCancel(ctx))
			go func() {
				t := time.NewTicker(runHeartbeat)
				defer t.Stop()
				for {
					select {
					case <-hctx.Done():
						return
					case <-t.C:
						_ = p.stateStore().UpdateRun(hctx, id, RunUpdate{})
					}
				}
			}()
			err := next(context.WithValue(ctx, runKeyType{}, rc), j)
			stop()
			rc.mu.Lock()
			pr := rc.progress
			rc.mu.Unlock()
			switch {
			case err == nil:
				p.updateRun(ctx, id, RunUpdate{State: RunSucceeded, Progress: pr})
			case quiver.IsSnooze(err):
				p.updateRun(ctx, id, RunUpdate{State: RunQueued})
			case quiver.IsDiscard(err) || j.Attempt >= j.MaxAttempts:
				p.updateRun(ctx, id, RunUpdate{State: RunFailed, Error: err.Error(), Progress: pr})
			default:
				p.updateRun(ctx, id, RunUpdate{State: RunRetrying, Error: err.Error(), Progress: pr})
			}
			return err
		}
	}
}

// useQueue adds RunMiddleware to the panel's queue once.
func (p *Panel) useQueue() {
	if p.queue != nil && !p.queueUsed {
		p.queueUsed = true
		p.queue.Use(p.RunMiddleware())
	}
}

// enqueueRun enqueues item for a run, without the unique key on queues that
// cannot hold one.
func (p *Panel) enqueueRun(ctx context.Context, args quiver.JobArgs, run RunInfo, opts ...quiver.EnqueueOption) error {
	item := quiver.NewEnqueueItem(args, append(RunMeta(run), opts...)...)
	_, err := p.queue.EnqueueRaw(ctx, item)
	if errors.Is(err, quiver.ErrNoUnique) {
		item = quiver.NewEnqueueItem(args, append([]quiver.EnqueueOption{quiver.Meta(runMetaKey, run.ID)}, opts...)...)
		_, err = p.queue.EnqueueRaw(ctx, item)
	}
	return err
}

// Enqueue starts a run named label for a custom page and enqueues args
// for it. Watch it with WatchRun.
func Enqueue[A quiver.JobArgs](ctx context.Context, label string, args A, opts ...quiver.EnqueueOption) (RunInfo, error) {
	ctx = adminContext(ctx)
	p := panelFrom(ctx)
	if p == nil {
		return RunInfo{}, errors.New("admin: Enqueue needs a panel request context")
	}
	if p.queue == nil {
		return RunInfo{}, errors.New("admin: Enqueue needs a panel WithQueue")
	}
	info := RunInfo{ID: newRunID()}
	if _, _, err := p.stateStore().BeginRun(ctx, RunRecord{ID: info.ID, Panel: p.id, Action: label, Subject: Actor(ctx), State: RunQueued}); err != nil {
		return RunInfo{}, err
	}
	if err := p.enqueueRun(ctx, args, info, opts...); err != nil {
		p.updateRun(ctx, info.ID, RunUpdate{State: RunFailed, Error: "could not queue the job"})
		return RunInfo{}, err
	}
	return info, nil
}

// WatchRun calls fn on the session's goroutine with each change of run id,
// through the panel's broker. Without a broker it returns an error; poll
// the panel's StateStore instead.
func WatchRun(c *live.Ctx, id string, fn func(c *live.Ctx, ev RunEvent) error) error {
	p := panelFrom(c.Request().Context())
	if p == nil {
		return errors.New("admin: WatchRun needs a panel request")
	}
	if p.broker == nil {
		return errors.New("admin: WatchRun needs a panel WithBroker")
	}
	return live.Subscribe(c, pubsub.Bind(p.broker, runTopic(id)), fn)
}

// runTray is the runs a view watches, shown in its run tray.
type runTray struct {
	ids   []string
	recs  map[string]RunRecord
	label map[string]string
}

const maxTrayRuns = 5

func (t *runTray) add(r RunRecord, label string) {
	if t.recs == nil {
		t.recs, t.label = map[string]RunRecord{}, map[string]string{}
	}
	if _, ok := t.recs[r.ID]; !ok {
		t.ids = append(t.ids, r.ID)
		if len(t.ids) > maxTrayRuns {
			old := t.ids[0]
			t.ids = t.ids[1:]
			delete(t.recs, old)
			delete(t.label, old)
		}
	}
	t.recs[r.ID], t.label[r.ID] = r, label
}

func terminal(s RunState) bool { return s == RunSucceeded || s == RunFailed }

// apply records ev and reports whether the run just finished.
func (t *runTray) apply(ev RunEvent) (finished bool, r RunRecord) {
	r, ok := t.recs[ev.ID]
	if !ok || terminal(r.State) {
		return false, r
	}
	r.State, r.Done, r.Total, r.Note, r.Result, r.Error = ev.State, ev.Done, ev.Total, ev.Note, ev.Result, ev.Error
	r.UpdatedAt = time.Now()
	t.recs[ev.ID] = r
	return terminal(r.State), r
}

func (t *runTray) active() []string {
	var out []string
	for _, id := range t.ids {
		if !terminal(t.recs[id].State) {
			out = append(out, id)
		}
	}
	return out
}

func (t *runTray) items() []views.RunItem {
	var out []views.RunItem
	for i := len(t.ids) - 1; i >= 0; i-- {
		r := t.recs[t.ids[i]]
		it := views.RunItem{ID: r.ID, Label: t.label[r.ID], State: string(r.State), Note: r.Note, Done: r.Done, Total: r.Total, Active: !terminal(r.State), Failed: r.State == RunFailed}
		switch r.State {
		case RunQueued:
			it.StateText = "Queued"
		case RunRunning:
			it.StateText = "Running"
			if !r.UpdatedAt.IsZero() && time.Since(r.UpdatedAt) > 2*runHeartbeat {
				it.State, it.StateText = "stalled", "Stalled"
			}
		case RunRetrying:
			it.StateText = "Retrying"
		case RunSucceeded:
			it.StateText = "Done"
		case RunFailed:
			it.StateText = "Failed"
		}
		if it.Total > 0 {
			it.Note = trimNote(it.Note, it.Done, it.Total)
		}
		out = append(out, it)
	}
	return out
}

func trimNote(note string, done, total int) string {
	s := groupDigits(strconv.Itoa(done)) + " of " + groupDigits(strconv.Itoa(total))
	if note != "" {
		s += " · " + note
	}
	return s
}

// watch starts following run r in a Live session: through the broker when
// there is one, and through polling either way.
func (p *Panel) watch(c *live.Ctx, tray *runTray, r RunRecord, label string, onChange func(c *live.Ctx) error) {
	tray.add(r, label)
	if p.broker == nil {
		return
	}
	err := live.Subscribe(c, pubsub.Bind(p.broker, runTopic(r.ID)), func(c *live.Ctx, ev RunEvent) error {
		done, rec := tray.apply(ev)
		if done {
			p.notifyRun(c, rec, tray.label[rec.ID])
		}
		return onChange(c)
	})
	if err != nil {
		slog.WarnContext(c, "admin: watching run failed; the view polls instead", "run", r.ID, "err", err)
	}
}

// poll refreshes the tray's active runs from the StateStore, for nodes
// whose broker does not reach the worker.
func (p *Panel) poll(c *live.Ctx, tray *runTray) {
	for _, id := range tray.active() {
		r, err := p.stateStore().Run(c, id)
		if err != nil {
			continue
		}
		if done, rec := tray.apply(eventOf(r)); done {
			p.notifyRun(c, rec, tray.label[id])
		}
	}
}

func (p *Panel) notifyRun(c *live.Ctx, r RunRecord, label string) {
	switch r.State {
	case RunSucceeded:
		msg := r.Result
		if msg == "" {
			msg = label + " finished."
		}
		toast(c, Success, msg)
	case RunFailed:
		toast(c, Danger, label+" failed.")
	}
}

// Notify shows a toast in the user's view.
func Notify(c *live.Ctx, tone Tone, msg string) error {
	return c.PushEvent("admin:toast", map[string]string{"tone": string(tone), "msg": msg})
}

func toast(c *live.Ctx, tone Tone, msg string) {
	if err := Notify(c, tone, msg); err != nil {
		slog.WarnContext(c, "admin: toast failed", "err", err)
	}
}
