// Package pages holds TaskFlow's Live pages. task_board_crest.go is
// generated from task_board.crest by the Crest compiler; run `fletch gen`
// after changing the template.
package pages

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/examples/taskflow/app/data"
	"github.com/fletchhq/fletch/examples/taskflow/app/events"
	"github.com/fletchhq/fletch/examples/taskflow/app/policy"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/pubsub"
)

// actor is ctx with the signed-in user of the request that attached the
// Live session. Action inputs authorize with it, because the session
// context outlives, and is separate from, any one request.
func actor(ctx context.Context) context.Context {
	if lc, ok := ctx.(*live.Ctx); ok {
		if r := lc.Request(); r != nil {
			if u, ok := auth.User(r.Context()); ok {
				return auth.WithUser(ctx, u)
			}
		}
	}
	return ctx
}

// ToggleTask is the input of the done checkbox of one row.
type ToggleTask struct{ ID int64 }

// Authorize lets the board owner and the task's assignee toggle it.
func (in *ToggleTask) Authorize(ctx context.Context) error {
	return policy.CanEditTask(actor(ctx), fletch.DB(ctx), in.ID)
}

// NewTask is the input of the New task form.
type NewTask struct {
	BoardID int64  `live:"from=ID"`
	Title   string `form:"title"`
}

// Authorize lets the board owner add tasks.
func (in *NewTask) Authorize(ctx context.Context) error {
	return policy.CanEditBoard(actor(ctx), fletch.DB(ctx), in.BoardID)
}

// TaskBoard is the Live view of one board: its tasks, a done toggle on
// each, and a form that adds tasks. Every change is published on
// events.TaskChanged, so other tabs on the board follow.
type TaskBoard struct {
	ID    int64
	Name  string
	Tasks []data.Task
	// Notice says that the session was rebuilt after it was lost.
	Notice string
	Open   live.Shared[bool]
	Saving live.Shared[bool]
	Draft  live.Shared[string]

	db    *sql.DB
	topic pubsub.TypedTopic[events.TaskRef]
	now   func() time.Time
	// own holds the changes this view published, so it does not reload for
	// its own echo.
	own map[events.TaskRef]bool
}

// NewTaskBoard returns the view factory for the /boards/{id} route.
func NewTaskBoard(broker pubsub.Broker, now func() time.Time) func() live.Component {
	return func() live.Component {
		return &TaskBoard{topic: pubsub.Bind(broker, events.TaskChanged), now: now, own: map[events.TaskRef]bool{}}
	}
}

// Mount loads the board of the request path and follows its changes.
func (b *TaskBoard) Mount(c *live.Ctx) error {
	r := c.Request()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return err
	}
	b.db = fletch.DB(c)
	if err := policy.CanViewBoard(r.Context(), b.db, id); err != nil {
		return err
	}
	board, err := data.FindBoard(c, b.db, id)
	if err != nil {
		return err
	}
	b.ID, b.Name = board.ID, board.Name
	if b.Tasks, err = data.TasksForBoard(c, b.db, id, ""); err != nil {
		return err
	}
	return live.Subscribe(c, b.topic, b.changed)
}

// Recover restores what the visitor had typed after the session was lost,
// and says so.
func (b *TaskBoard) Recover(c *live.Ctx, r live.Recovery) error {
	r.Signal(&b.Draft)
	r.Signal(&b.Open)
	b.Notice = "Reconnected. Showing the latest tasks."
	return nil
}

// changed reloads the board when another view changed one of its tasks.
func (b *TaskBoard) changed(c *live.Ctx, ref events.TaskRef) error {
	if ref.BoardID != b.ID {
		return nil
	}
	if b.own[ref] {
		delete(b.own, ref)
		return nil
	}
	tasks, err := data.TasksForBoard(c, b.db, b.ID, "")
	if err != nil {
		return err
	}
	b.Tasks = tasks
	return nil
}

func (b *TaskBoard) publish(ctx context.Context, t data.Task) error {
	ref := events.TaskRef{ID: t.ID, BoardID: t.BoardID, Seq: t.Seq}
	b.own[ref] = true
	if err := b.topic.Publish(ctx, ref); err != nil {
		delete(b.own, ref)
		return err
	}
	return nil
}

// DoneCount is how many tasks of the board are done.
func (b *TaskBoard) DoneCount() int {
	n := 0
	for _, t := range b.Tasks {
		if t.Done {
			n++
		}
	}
	return n
}

// Toggle flips one task of this board.
func (b *TaskBoard) Toggle(ctx context.Context, in *ToggleTask) error {
	cur, err := data.FindTask(ctx, b.db, in.ID)
	if err != nil {
		return err
	}
	if cur.BoardID != b.ID {
		return policy.ErrForbidden
	}
	t, err := data.ToggleTask(ctx, b.db, in.ID)
	if err != nil {
		return err
	}
	for i := range b.Tasks {
		if b.Tasks[i].ID == t.ID {
			b.Tasks[i] = t
		}
	}
	return b.publish(ctx, t)
}

// maxTitle is the longest title Add accepts, in characters.
const maxTitle = 200

// Add creates a task from the quick-add line of the form. The page marks
// the form as saving before the server answers. A failure ends with saving
// false and the dialog and draft still as the visitor left them, and the
// error makes the client undo what it showed. The title is checked here, not
// when the input is bound, so every failure reaches this method and can say
// what the dialog and draft are; the server renders them after the action.
func (b *TaskBoard) Add(ctx context.Context, in *NewTask) error {
	fail := func(err error) error {
		b.Saving.Set(false)
		b.Open.Set(true)
		b.Draft.Set(in.Title)
		return err
	}
	if in.Title == "" {
		return fail(&slot.FieldError{Field: "title", Msg: "is required"})
	}
	if utf8.RuneCountInString(in.Title) > maxTitle {
		return fail(&slot.FieldError{Field: "title", Msg: "must be at most 200 characters"})
	}
	t, err := data.QuickAdd(ctx, b.db, b.ID, in.Title, b.now())
	if err != nil {
		if errors.Is(err, data.ErrEmptyTitle) {
			return fail(&slot.FieldError{Field: "title", Msg: "needs a title besides @, # and due: words"})
		}
		return fail(err)
	}
	b.Tasks = append(b.Tasks, t)
	b.Draft.Set("")
	b.Saving.Set(false)
	b.Open.Set(false)
	return b.publish(ctx, t)
}

// BoardGate answers 401 or 403 to a request for a board page that the
// caller may not see, before a Live session is made for it.
func BoardGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		switch err := policy.CanViewBoard(r.Context(), fletch.DB(r.Context()), id); {
		case err == nil:
			next.ServeHTTP(w, r)
		case errors.Is(err, policy.ErrUnauthenticated):
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
		case errors.Is(err, policy.ErrForbidden):
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
	})
}
