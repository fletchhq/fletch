// Package data holds TaskFlow's SQL: typed query functions over *sql.DB.
// Each function is one statement or two, so a reader sees the SQL that
// runs.
package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/examples/taskflow/app/quick"
)

var (
	// ErrNotFound means no row has the id.
	ErrNotFound = errors.New("data: not found")
	// ErrBadStatus means a status filter other than "", "open", or "done".
	ErrBadStatus = errors.New(`data: status must be "open" or "done"`)
	// ErrEmptyTitle means a task line with nothing left for the title.
	ErrEmptyTitle = errors.New("data: a task needs a title")
)

// User is a row of users.
type User struct {
	ID     int64
	Email  string
	Handle string
}

// Board is a row of boards.
type Board struct {
	ID      int64
	OwnerID int64
	Name    string
}

// Task is a row of tasks, with the handle of its assignee.
type Task struct {
	ID         int64
	BoardID    int64
	AssigneeID int64
	Assignee   string
	Title      string
	Done       bool
	Position   int64
	DueOn      string
	// Seq counts the changes of the task, so views can tell a change they
	// already show from a new one.
	Seq int64
}

const taskColumns = `t.id, t.board_id, COALESCE(t.assignee_id, 0), COALESCE(u.handle, ''), t.title, t.done, t.position, COALESCE(t.due_on, ''), t.seq`

const taskFrom = ` FROM tasks t LEFT JOIN users u ON u.id = t.assignee_id`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.BoardID, &t.AssigneeID, &t.Assignee, &t.Title, &t.Done, &t.Position, &t.DueOn, &t.Seq)
	return t, err
}

func notFound(err error, what string, id any) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s %v", ErrNotFound, what, id)
	}
	return err
}

// FindUser returns the user with the id.
func FindUser(ctx context.Context, db *sql.DB, id int64) (User, error) {
	var u User
	err := db.QueryRowContext(ctx, `SELECT id, email, handle FROM users WHERE id = ?`, id).Scan(&u.ID, &u.Email, &u.Handle)
	return u, notFound(err, "user", id)
}

// FindUserByHandle returns the user with the handle.
func FindUserByHandle(ctx context.Context, db *sql.DB, handle string) (User, error) {
	var u User
	err := db.QueryRowContext(ctx, `SELECT id, email, handle FROM users WHERE handle = ?`, handle).Scan(&u.ID, &u.Email, &u.Handle)
	return u, notFound(err, "user", handle)
}

// FindBoard returns the board with the id.
func FindBoard(ctx context.Context, db *sql.DB, id int64) (Board, error) {
	var b Board
	err := db.QueryRowContext(ctx, `SELECT id, owner_id, name FROM boards WHERE id = ?`, id).Scan(&b.ID, &b.OwnerID, &b.Name)
	return b, notFound(err, "board", id)
}

// FindTask returns the task with the id.
func FindTask(ctx context.Context, db *sql.DB, id int64) (Task, error) {
	t, err := scanTask(db.QueryRowContext(ctx, `SELECT `+taskColumns+taskFrom+` WHERE t.id = ?`, id))
	return t, notFound(err, "task", id)
}

// TasksForBoard lists the tasks of a board in position order. status is ""
// for every task, "open" for the undone ones, or "done".
func TasksForBoard(ctx context.Context, db *sql.DB, boardID int64, status string) ([]Task, error) {
	q := `SELECT ` + taskColumns + taskFrom + ` WHERE t.board_id = ?`
	switch status {
	case "":
	case "open":
		q += ` AND t.done = 0`
	case "done":
		q += ` AND t.done = 1`
	default:
		return nil, ErrBadStatus
	}
	rows, err := db.QueryContext(ctx, q+` ORDER BY t.position, t.id`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ToggleTask flips done on a task, bumps its seq, and returns the result.
func ToggleTask(ctx context.Context, db *sql.DB, id int64) (Task, error) {
	res, err := db.ExecContext(ctx, `UPDATE tasks SET done = 1 - done, seq = seq + 1 WHERE id = ?`, id)
	if err != nil {
		return Task{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Task{}, fmt.Errorf("%w: task %d", ErrNotFound, id)
	}
	return FindTask(ctx, db, id)
}

// NewTask is the input of CreateTask. A zero AssigneeID leaves the task
// unassigned, and an empty DueOn leaves it without a date.
type NewTask struct {
	BoardID    int64
	AssigneeID int64
	Title      string
	DueOn      string
}

// CreateTask adds a task at the end of its board and returns it.
func CreateTask(ctx context.Context, db *sql.DB, in NewTask) (Task, error) {
	if in.Title == "" {
		return Task{}, ErrEmptyTitle
	}
	var assignee, due any
	if in.AssigneeID != 0 {
		assignee = in.AssigneeID
	}
	if in.DueOn != "" {
		due = in.DueOn
	}
	var id int64
	err := db.QueryRowContext(ctx, `INSERT INTO tasks (board_id, assignee_id, title, position, due_on)
		VALUES (?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM tasks WHERE board_id = ?), ?)
		RETURNING id`, in.BoardID, assignee, in.Title, in.BoardID, due).Scan(&id)
	if err != nil {
		return Task{}, err
	}
	return FindTask(ctx, db, id)
}

// QuickAdd parses a quick-add line (see package quick) and creates the
// task. An @handle that matches no user is dropped; an unreadable due: is
// dropped; relative dates count from now.
func QuickAdd(ctx context.Context, db *sql.DB, boardID int64, line string, now time.Time) (Task, error) {
	q := quick.Parse(line)
	in := NewTask{BoardID: boardID, Title: q.Title}
	if q.Assignee != "" {
		if u, err := FindUserByHandle(ctx, db, q.Assignee); err == nil {
			in.AssigneeID = u.ID
		} else if !errors.Is(err, ErrNotFound) {
			return Task{}, err
		}
	}
	if due, ok := q.DueOn(now); ok {
		in.DueOn = due
	}
	return CreateTask(ctx, db, in)
}

// Digest is one user's morning summary.
type Digest struct {
	User User
	// Open counts the undone tasks assigned to the user.
	Open int
}

// UsersForDigest lists the users who have undone tasks assigned to them.
func UsersForDigest(ctx context.Context, db *sql.DB) ([]Digest, error) {
	rows, err := db.QueryContext(ctx, `SELECT u.id, u.email, u.handle, count(*)
		FROM users u JOIN tasks t ON t.assignee_id = u.id AND t.done = 0
		GROUP BY u.id ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Digest
	for rows.Next() {
		var d Digest
		if err := rows.Scan(&d.User.ID, &d.User.Email, &d.User.Handle, &d.Open); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// OpenTasksFor lists the undone tasks assigned to a user, oldest board
// position first.
func OpenTasksFor(ctx context.Context, db *sql.DB, userID int64) ([]Task, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+taskColumns+taskFrom+`
		WHERE t.assignee_id = ? AND t.done = 0 ORDER BY t.board_id, t.position, t.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
