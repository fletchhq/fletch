package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"time"
)

// SessionInfo describes one session for a "your devices" page. It carries
// no session id: Handle names the session to RevokeSession and cannot be
// turned back into a credential.
type SessionInfo struct {
	Handle string `json:"handle"`
	// Current is true for the session in the context, from SessionMiddleware.
	Current    bool      `json:"current"`
	IP         string    `json:"ip,omitempty"`
	UserAgent  string    `json:"user_agent,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
	LastSeenAt time.Time `json:"last_seen_at,omitzero"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	// Impersonated marks a session in which someone else acts as the user.
	// Its IP and UserAgent, the impersonator's, are left out.
	Impersonated bool `json:"impersonated,omitempty"`
}

// sessionHandle is the public handle of session id that SessionInfo shows.
func sessionHandle(id string) string {
	sum := sha256.Sum256([]byte("fletch-session-handle:" + id))
	return hex.EncodeToString(sum[:16])
}

func (c *SessionCookie) userStore() (UserSessionStore, error) {
	us, ok := c.store.(UserSessionStore)
	if !ok {
		return nil, errors.New("auth: listing sessions needs a UserSessionStore")
	}
	return us, nil
}

// ListSessions returns the live sessions of userID, soonest expiry first.
// The one SessionFromContext(ctx) holds is marked Current. The store must
// implement UserSessionStore.
func (c *SessionCookie) ListSessions(ctx context.Context, userID string) ([]SessionInfo, error) {
	us, err := c.userStore()
	if err != nil {
		return nil, err
	}
	list, err := us.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	current, _ := SessionFromContext(ctx)
	out := make([]SessionInfo, 0, len(list))
	for _, s := range list {
		info := SessionInfo{
			Handle: sessionHandle(s.ID), Current: current.ID != "" && s.ID == current.ID,
			IP: s.IP, UserAgent: s.UserAgent, CreatedAt: s.CreatedAt, LastSeenAt: s.LastSeenAt, ExpiresAt: s.ExpiresAt,
		}
		if s.ImpersonatorID != "" {
			info.Impersonated, info.IP, info.UserAgent = true, "", ""
		}
		out = append(out, info)
	}
	return out, nil
}

// RevokeOthers deletes every session of userID except keepSessionID, such as
// "sign out everywhere else" with the current session's id, and reports
// each to WithOnSessionRevoked. The store must implement UserSessionStore;
// a SessionManager does it in one step.
func (c *SessionCookie) RevokeOthers(ctx context.Context, userID, keepSessionID string) error {
	var ids []string
	if sm, ok := c.store.(SessionManager); ok {
		var err error
		if ids, err = sm.RevokeOthers(ctx, userID, keepSessionID); err != nil {
			return err
		}
	} else {
		us, err := c.userStore()
		if err != nil {
			return err
		}
		list, err := us.ListByUser(ctx, userID)
		if err != nil {
			return err
		}
		for _, s := range list {
			if s.ID == keepSessionID {
				continue
			}
			if err := us.Delete(ctx, s.ID); err != nil {
				return err
			}
			ids = append(ids, s.ID)
		}
	}
	for _, id := range ids {
		c.revoked(id)
	}
	return nil
}

// RevokeSession deletes the session of userID that handle names, from
// SessionInfo.Handle, and reports it to WithOnSessionRevoked. A handle that
// names no session of userID is ErrNotFound, so a user can end only their
// own sessions.
func (c *SessionCookie) RevokeSession(ctx context.Context, userID, handle string) error {
	us, err := c.userStore()
	if err != nil {
		return err
	}
	list, err := us.ListByUser(ctx, userID)
	if err != nil {
		return err
	}
	for _, s := range list {
		if subtle.ConstantTimeCompare([]byte(sessionHandle(s.ID)), []byte(handle)) == 1 {
			return c.end(ctx, s.ID)
		}
	}
	return ErrNotFound
}
