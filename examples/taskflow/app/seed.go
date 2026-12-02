package app

import (
	"context"
	"database/sql"
)

// Seed fills an empty database with a demo: two users, one board, and a few
// tasks. It does nothing when there are users already.
func Seed(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil || n > 0 {
		return err
	}
	for _, q := range []string{
		`INSERT INTO users (id, email, handle) VALUES (1, 'ada@example.com', 'ada'), (2, 'chris@example.com', 'chris')`,
		`INSERT INTO boards (id, owner_id, name) VALUES (1, 1, 'Launch week')`,
		`INSERT INTO tasks (board_id, assignee_id, title, position, due_on) VALUES
			(1, 2, 'Write the release notes', 1, NULL),
			(1, 1, 'Ship the Live runtime', 2, NULL),
			(1, NULL, 'Book the demo room', 3, NULL)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
