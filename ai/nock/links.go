package ainock

import (
	"context"

	"github.com/fletchhq/fletch/nock"
)

// LinkStore keeps Converse's links in converse_links: platform threads to
// agent threads, and platform users to app users. It satisfies
// converse.LinkStore without importing it. It is safe for concurrent use.
type LinkStore struct {
	db nock.DB
}

// Links returns a LinkStore on db, whose tables must exist.
func Links(db nock.DB) *LinkStore { return &LinkStore{db: db} }

const (
	linkThread = "thread"
	linkUser   = "user"
)

func (s *LinkStore) target(ctx context.Context, kind, platform, channel, thread, user string) (string, error) {
	rows, err := queryRows(ctx, s.db, `SELECT target FROM converse_links WHERE kind = ? AND platform = ? AND channel = ? AND thread = ? AND platform_user = ?`,
		kind, platform, channel, thread, user)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out string
	if rows.Next() {
		if err := rows.Scan(&out); err != nil {
			return "", err
		}
	}
	return out, rows.Err()
}

// Thread returns the agent thread linked to a platform thread, or "".
func (s *LinkStore) Thread(ctx context.Context, platform, channel, thread string) (string, error) {
	return s.target(ctx, linkThread, platform, channel, thread, "")
}

// LinkThread links a platform thread to threadID unless it is linked
// already, and returns the thread it is linked to: of concurrent calls,
// the first wins.
func (s *LinkStore) LinkThread(ctx context.Context, platform, channel, thread, threadID string) (string, error) {
	_, err := exec(ctx, s.db, `INSERT INTO converse_links (kind, platform, channel, thread, platform_user, target, created_at) VALUES (?, ?, ?, ?, '', ?, ?)
		ON CONFLICT (kind, platform, channel, thread, platform_user) DO NOTHING`, linkThread, platform, channel, thread, threadID, now())
	if err != nil {
		return "", err
	}
	return s.Thread(ctx, platform, channel, thread)
}

// User returns the app user linked to a platform user, or "".
func (s *LinkStore) User(ctx context.Context, platform, platformUser string) (string, error) {
	return s.target(ctx, linkUser, platform, "", "", platformUser)
}

// LinkUser links a platform user to userID, replacing any earlier link.
func (s *LinkStore) LinkUser(ctx context.Context, platform, platformUser, userID string) error {
	_, err := exec(ctx, s.db, `INSERT INTO converse_links (kind, platform, channel, thread, platform_user, target, created_at) VALUES (?, ?, '', '', ?, ?, ?)
		ON CONFLICT (kind, platform, channel, thread, platform_user) DO UPDATE SET target = excluded.target, created_at = excluded.created_at`,
		linkUser, platform, platformUser, userID, now())
	return err
}
