// Package jobs holds TaskFlow's background work.
package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/fletchhq/fletch/examples/taskflow/app/data"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
)

// From is the sender of the digest.
const From = "taskflow@example.com"

// Schedule is when the digest goes out: 08:00 UTC every day.
const Schedule = "0 8 * * *"

// SendDigest emails one user the tasks assigned to them that are not done.
type SendDigest struct {
	UserID int64 `json:"user_id"`
}

// Kind implements quiver.JobArgs.
func (SendDigest) Kind() string { return "taskflow.send_digest" }

// Register adds the SendDigest handler to q.
func Register(q quiver.Queue, db *sql.DB, m mail.Mailer) {
	quiver.Handle(q, func(ctx context.Context, job *quiver.Job[SendDigest]) error {
		a := job.Args
		u, err := data.FindUser(ctx, db, a.UserID)
		if err != nil {
			return err
		}
		tasks, err := data.OpenTasksFor(ctx, db, u.ID)
		if err != nil {
			return err
		}
		if len(tasks) == 0 {
			return nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Hi @%s, you have %d open tasks:\n\n", u.Handle, len(tasks))
		for _, t := range tasks {
			b.WriteString("- " + t.Title)
			if t.DueOn != "" {
				b.WriteString(" (due " + t.DueOn + ")")
			}
			b.WriteString("\n")
		}
		return m.Send(ctx, mail.Message{
			From:    From,
			To:      []string{u.Email},
			Subject: fmt.Sprintf("Your %d open tasks", len(tasks)),
			Text:    b.String(),
		})
	})
}

// RegisterDigestSchedule registers the SendDigest handler and the daily
// schedule that enqueues one SendDigest per user with open tasks.
func RegisterDigestSchedule(q quiver.Queue, db *sql.DB, m mail.Mailer) error {
	Register(q, db, m)
	sched, err := quiver.Cron(Schedule)
	if err != nil {
		return err
	}
	return quiver.Every(q, "daily-digest", sched, func(ctx context.Context) error {
		digests, err := data.UsersForDigest(ctx, db)
		if err != nil {
			return err
		}
		for _, d := range digests {
			if _, err := quiver.Enqueue(ctx, q, SendDigest{UserID: d.User.ID}); err != nil {
				return err
			}
		}
		return nil
	})
}
