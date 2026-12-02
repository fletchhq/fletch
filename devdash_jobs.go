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
		"jobs":      map[quiver.JobState][]quiver.JobInfo{},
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
	lists := map[quiver.JobState][]quiver.JobInfo{}
	for _, st := range []quiver.JobState{quiver.JobPending, quiver.JobRunning, quiver.JobFailed, quiver.JobCompleted} {
		jobs, err := m.Jobs(ctx, quiver.JobQuery{State: st, Kind: r.URL.Query().Get("kind"), Limit: limit})
		if err != nil {
			return nil, err
		}
		if jobs == nil {
			jobs = []quiver.JobInfo{}
		}
		lists[st] = jobs
	}
	out["managed"], out["counts"], out["jobs"] = true, counts, lists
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

// jobsPurge deletes the jobs of one kind, or of every kind; quiver keeps
// one queue per job kind, so "queue" is accepted as another name for it.
func (d *dashboard) jobsPurge(w http.ResponseWriter, r *http.Request) {
	m, req, ok := d.readJobsRequest(w, r)
	if !ok {
		return
	}
	switch req.State {
	case "", quiver.JobPending, quiver.JobFailed, quiver.JobCompleted:
	default:
		dashError(w, http.StatusBadRequest, "purge state must be pending, failed, completed, or empty")
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = req.Queue
	}
	n, err := m.Purge(r.Context(), kind, req.State)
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
