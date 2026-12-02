// Package api is TaskFlow's JSON API: typed routes whose input types bind
// the request, authorize the caller, and validate before a handler runs.
package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/examples/taskflow/app/data"
	"github.com/fletchhq/fletch/examples/taskflow/app/events"
	"github.com/fletchhq/fletch/examples/taskflow/app/policy"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/router"
)

// TaskDTO is a task as the API sends it.
type TaskDTO struct {
	ID       int64  `json:"id"`
	BoardID  int64  `json:"board_id"`
	Title    string `json:"title"`
	Done     bool   `json:"done"`
	Assignee string `json:"assignee,omitempty"`
	DueOn    string `json:"due_on,omitempty"`
	Seq      int64  `json:"seq"`
}

func toDTO(t data.Task) TaskDTO {
	return TaskDTO{ID: t.ID, BoardID: t.BoardID, Title: t.Title, Done: t.Done, Assignee: t.Assignee, DueOn: t.DueOn, Seq: t.Seq}
}

// httpError gives the router the status of a policy error: Authorize
// errors are otherwise a 403.
func httpError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, policy.ErrUnauthenticated):
		return &router.StatusError{Status: http.StatusUnauthorized, Message: "unauthenticated"}
	case errors.Is(err, policy.ErrForbidden):
		return &router.StatusError{Status: http.StatusForbidden, Message: "forbidden"}
	}
	return err
}

// ListTasks is GET /boards/{id}/tasks[?status=open|done].
type ListTasks struct {
	ID     int64  `path:"id"`
	Status string `query:"status" validate:"omitempty,oneof=open done"`
}

// Bind implements router.Input.
func (in *ListTasks) Bind(c *fletch.Ctx) error { return router.BindStruct(c, in) }

// Authorize implements router.Input: the caller must see the board.
func (in *ListTasks) Authorize(ctx context.Context) error {
	return httpError(policy.CanViewBoard(ctx, fletch.DB(ctx), in.ID))
}

// CreateTask is POST /boards/{id}/tasks with {"title": "Fix login @chris due:fri"}.
type CreateTask struct {
	ID    int64  `path:"id" json:"-"`
	Title string `json:"title" validate:"required,max=200"`
}

// Bind implements router.Input.
func (in *CreateTask) Bind(c *fletch.Ctx) error { return router.BindStruct(c, in) }

// Authorize implements router.Input: the caller must own the board.
func (in *CreateTask) Authorize(ctx context.Context) error {
	return httpError(policy.CanEditBoard(ctx, fletch.DB(ctx), in.ID))
}

// API serves the JSON routes.
type API struct {
	PubSub pubsub.Broker
	Now    func() time.Time
}

// Routes registers the routes on r, which carries the /api/v1 prefix.
func (a API) Routes(r *router.Router) {
	router.GetJSON(r, "tasks.list", "/boards/{id}/tasks", a.list)
	router.PostJSON(r, "tasks.create", "/boards/{id}/tasks", a.create)
}

func (a API) list(c *fletch.Ctx, in *ListTasks) ([]TaskDTO, error) {
	tasks, err := data.TasksForBoard(c.Context(), fletch.DB(c.Context()), in.ID, in.Status)
	if err != nil {
		return nil, err
	}
	out := make([]TaskDTO, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, toDTO(t))
	}
	return out, nil
}

func (a API) create(c *fletch.Ctx, in *CreateTask) (TaskDTO, error) {
	ctx := c.Context()
	t, err := data.QuickAdd(ctx, fletch.DB(ctx), in.ID, in.Title, a.Now())
	if errors.Is(err, data.ErrEmptyTitle) {
		return TaskDTO{}, &router.StatusError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	if err != nil {
		return TaskDTO{}, err
	}
	ref := events.TaskRef{ID: t.ID, BoardID: t.BoardID, Seq: t.Seq}
	if err := pubsub.Publish(ctx, a.PubSub, events.TaskChanged, ref); err != nil {
		return TaskDTO{}, err
	}
	return toDTO(t), nil
}
