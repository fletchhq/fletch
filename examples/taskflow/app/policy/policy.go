// Package policy decides who may see and change what in TaskFlow, and how
// a request proves who it is: a signed session cookie for the browser and a
// bearer token for the JSON API. Both name a session in the same store.
package policy

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/examples/taskflow/app/data"
)

// Errors of the policy functions. Callers map them to a response:
// ErrUnauthenticated is a 401 and ErrForbidden a 403.
var (
	ErrUnauthenticated = auth.ErrUnauthenticated
	ErrForbidden       = auth.ErrForbidden
)

// Authenticator reads the caller from "Authorization: Bearer <session id>"
// first and from the session cookie second. The subject of a session is
// the user id.
type Authenticator struct {
	store  auth.SessionStore
	cookie *auth.SessionCookie
}

var _ auth.Authenticator = (*Authenticator)(nil)

// NewAuthenticator returns an Authenticator over store. secret signs the
// cookie and must be at least auth.MinSecretLen bytes.
func NewAuthenticator(store auth.SessionStore, secret []byte, opts ...auth.CookieOption) (*Authenticator, error) {
	c, err := auth.NewSessionCookie(store, secret, opts...)
	if err != nil {
		return nil, err
	}
	return &Authenticator{store: store, cookie: c}, nil
}

// Authenticate implements auth.Authenticator.
func (a *Authenticator) Authenticate(r *http.Request) (string, error) {
	if h := r.Header.Get("Authorization"); h != "" {
		token, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || token == "" {
			return "", ErrUnauthenticated
		}
		s, err := a.store.Load(r.Context(), token)
		if err != nil {
			if errors.Is(err, auth.ErrNotFound) {
				return "", ErrUnauthenticated
			}
			return "", err
		}
		return s.Subject, nil
	}
	return a.cookie.Authenticate(r)
}

// Describe implements auth.Authenticator.
func (a *Authenticator) Describe() auth.Description {
	d := a.cookie.Describe()
	d.Provider = "taskflow.policy"
	return d
}

// Login starts a cookie session for the user.
func (a *Authenticator) Login(w http.ResponseWriter, r *http.Request, userID int64) error {
	return a.cookie.Login(w, r, strconv.FormatInt(userID, 10), nil)
}

// Logout ends the cookie session of r.
func (a *Authenticator) Logout(w http.ResponseWriter, r *http.Request) error {
	return a.cookie.Logout(w, r)
}

// UserID returns the id of the user that auth.SessionMiddleware put in ctx,
// or ErrUnauthenticated.
func UserID(ctx context.Context) (int64, error) {
	s, ok := auth.User(ctx)
	if !ok {
		return 0, ErrUnauthenticated
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, ErrUnauthenticated
	}
	return id, nil
}

// CanViewBoard allows the owner of a board, and anyone who has a task on
// it. An unknown board is ErrForbidden too, so ids cannot be probed.
func CanViewBoard(ctx context.Context, db *sql.DB, boardID int64) error {
	uid, err := UserID(ctx)
	if err != nil {
		return err
	}
	var ok bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM boards b WHERE b.id = ?1 AND (b.owner_id = ?2
			OR EXISTS (SELECT 1 FROM tasks t WHERE t.board_id = b.id AND t.assignee_id = ?2)))`, boardID, uid).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}

// CanEditBoard allows the owner of a board to add tasks to it.
func CanEditBoard(ctx context.Context, db *sql.DB, boardID int64) error {
	uid, err := UserID(ctx)
	if err != nil {
		return err
	}
	b, err := data.FindBoard(ctx, db, boardID)
	if errors.Is(err, data.ErrNotFound) || err == nil && b.OwnerID != uid {
		return ErrForbidden
	}
	return err
}

// CanEditTask allows the owner of a task's board, and the task's assignee.
func CanEditTask(ctx context.Context, db *sql.DB, taskID int64) error {
	uid, err := UserID(ctx)
	if err != nil {
		return err
	}
	t, err := data.FindTask(ctx, db, taskID)
	if errors.Is(err, data.ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if t.AssigneeID == uid {
		return nil
	}
	return CanEditBoard(ctx, db, t.BoardID)
}
