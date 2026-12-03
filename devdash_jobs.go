package fletch

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/fletchhq/fletch/quiver"
)

// dashJobsLimit is how many jobs of each state the jobs panel lists.
const dashJobsLimit = 100

func (d *dashboard) jobs(r *http.Request) (any, error) {
	q := d.app.describeQueue()
	out := map[string]any{
		"provider":  q.Provider,
		"settings":  q.Settings,
		"listed":    false,
		"handlers":  []string{},
		"schedules": []quiver.ScheduleState{},
		"summary":   nil,
		"managed":   false,
		"counts":    map[quiver.JobState]int{},
		"queues":    []quiver.QueueStats{},
		"jobs":      map[quiver.JobState][]*quiver.RawJob{},
	}
	if in, ok := d.app.queue.(quiver.Inspector); ok {
		out["listed"] = true
		if k := in.Kinds(); k != nil {
			out["handlers"] = k
		}
		out["schedules"] = in.Schedules()
	}
	if res, terr := d.app.devJobs(r, nil); terr == nil {
		if jr, ok := res.(JobsResult); ok && jr.Summary != nil {
			out["summary"] = jr.Summary
		}
	}
	m, ok := d.app.queue.(quiver.Manager)
	if !ok {
		return out, nil
	}
	ctx := r.Context()
	if states, err := m.ScheduleStates(ctx); err == nil {
		out["schedules"] = states
	}
	counts, err := m.JobCounts(ctx)
	if errors.Is(err, quiver.ErrNotManaged) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	limit := dashJobsLimit
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < limit {
		limit = n
	}
	queues, err := m.QueueStats(ctx)
	if err != nil {
		return nil, err
	}
	if queues == nil {
		queues = []quiver.QueueStats{}
	}
	lists := map[quiver.JobState][]*quiver.RawJob{}
	for _, st := range quiver.JobStates {
		jobs, err := m.Jobs(ctx, quiver.JobFilter{State: st, Kind: r.URL.Query().Get("kind"), Queue: r.URL.Query().Get("queue"), Limit: limit})
		if err != nil {
			return nil, err
		}
		if jobs == nil {
			jobs = []*quiver.RawJob{}
		}
		lists[st] = jobs
	}
	out["managed"], out["counts"], out["jobs"], out["queues"] = true, counts, lists, queues
	return out, nil
}

// jobsManager is the queue's Manager, or a 501 when it has none.
func (d *dashboard) jobsManager(w http.ResponseWriter) (quiver.Manager, bool) {
	m, ok := d.app.queue.(quiver.Manager)
	if !ok {
		dashError(w, http.StatusNotImplemented, "the job queue "+d.app.queue.Describe().Provider+" cannot be managed from the dashboard")
	}
	return m, ok
}

// writeJobsResult maps a Manager error to a status: 404 for an unknown job
// or schedule, 501 for a backend that cannot manage jobs.
func writeJobsResult(w http.ResponseWriter, err error, ok any) {
	switch {
	case err == nil:
		writeDashJSON(w, http.StatusOK, ok)
	case errors.Is(err, quiver.ErrJobNotFound), errors.Is(err, quiver.ErrUnknownSchedule):
		dashError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, quiver.ErrNotManaged):
		dashError(w, http.StatusNotImplemented, err.Error())
	default:
		dashError(w, http.StatusInternalServerError, err.Error())
	}
}

type jobsRequest struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Kind  string          `json:"kind"`
	Queue string          `json:"queue"`
	State quiver.JobState `json:"state"`
}

func (d *dashboard) readJobsRequest(w http.ResponseWriter, r *http.Request) (quiver.Manager, jobsRequest, bool) {
	var req jobsRequest
	m, ok := d.jobsManager(w)
	if !ok || !readDashJSON(w, r, &req) {
		return nil, req, false
	}
	return m, req, true
}

func (d *dashboard) jobsRetry(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	if req.ID == "" {
		dashError(w, http.StatusBadRequest, `retry needs {"id": "<job id>"}`)
		return
	}
	writeJobsResult(w, m.Retry(r.Context(), req.ID), map[string]any{"ok": true, "id": req.ID})
}

func (d *dashboard) jobsCancel(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	if req.ID == "" {
		dashError(w, http.StatusBadRequest, `cancel needs {"id": "<job id>"}`)
		return
	}
	writeJobsResult(w, m.Cancel(r.Context(), req.ID), map[string]any{"ok": true, "id": req.ID})
}

// jobsPauseQueue and jobsResumeQueue take the queue from the path, so a
// queue name never has to travel in a body.
func (d *dashboard) jobsPauseQueue(w http.ResponseWriter, r *http.Request) {
	d.setQueuePaused(w, r, true)
}

func (d *dashboard) jobsResumeQueue(w http.ResponseWriter, r *http.Request) {
	d.setQueuePaused(w, r, false)
}

func (d *dashboard) setQueuePaused(w http.ResponseWriter, r *http.Request, paused bool) {
	m, ok := d.jobsManager(w)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		dashError(w, http.StatusBadRequest, "queue name is empty")
		return
	}
	var err error
	if paused {
		err = m.PauseQueue(r.Context(), name)
	} else {
		err = m.ResumeQueue(r.Context(), name)
	}
	writeJobsResult(w, err, map[string]any{"ok": true, "queue": name, "paused": paused})
}

func (d *dashboard) jobsDelete(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	if req.ID == "" {
		dashError(w, http.StatusBadRequest, `delete needs {"id": "<job id>"}`)
		return
	}
	writeJobsResult(w, m.Delete(r.Context(), req.ID), map[string]any{"ok": true, "id": req.ID})
}

// jobsPurge deletes the jobs of one kind or queue, or of every one.
func (d *dashboard) jobsPurge(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	switch req.State {
	case "", quiver.JobPending, quiver.JobFailed, quiver.JobCompleted, quiver.JobCancelled:
	default:
		dashError(w, http.StatusBadRequest, "purge state must be pending, failed, completed, cancelled, or empty")
		return
	}
	n, err := m.Purge(r.Context(), quiver.JobFilter{Kind: req.Kind, Queue: req.Queue, State: req.State})
	writeJobsResult(w, err, map[string]any{"ok": true, "deleted": n})
}

func (d *dashboard) jobsRunSchedule(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	if req.Name == "" {
		dashError(w, http.StatusBadRequest, `schedule/run needs {"name": "<schedule name>"}`)
		return
	}
	writeJobsResult(w, m.RunScheduleNow(r.Context(), req.Name), map[string]any{"ok": true, "name": req.Name})
}
