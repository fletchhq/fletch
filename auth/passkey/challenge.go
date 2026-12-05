package passkey

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Ceremony says which WebAuthn ceremony a challenge belongs to.
type Ceremony string

// The two ceremonies.
const (
	Registration Ceremony = "webauthn.create"
	Login        Ceremony = "webauthn.get"
)

// Session is the server-side state of one ceremony, saved by a Begin method
// and consumed by the matching Finish method.
type Session struct {
	Challenge []byte
	Ceremony  Ceremony
	// UserID is the user being registered, or the user a login is scoped
	// to. It is empty for a discoverable login.
	UserID []byte
	// AllowedCredentials are the credential IDs a scoped login accepts.
	AllowedCredentials [][]byte
	UserVerification   UserVerification
	Expires            time.Time
}

// ChallengeStore keeps sessions until they are used or expire. Take must be
// atomic and single-use: once a session is taken, no later Take returns it.
// Implementations for several processes can use a shared cache or table,
// keyed by the challenge, with a TTL from Session.Expires.
type ChallengeStore interface {
	Put(ctx context.Context, s Session) error
	// Take removes and returns the session for challenge, or returns
	// ErrChallenge when there is none or it has expired.
	Take(ctx context.Context, challenge []byte) (Session, error)
}

// ErrChallengeStoreFull means a MemoryChallengeStore is at its limit of
// unexpired sessions.
var ErrChallengeStoreFull = errors.New("passkey: challenge store full")

// MemoryChallengeStore is a ChallengeStore for a single process. It holds at
// most a fixed number of unexpired sessions, so unauthenticated Begin calls
// cannot grow it without bound.
type MemoryChallengeStore struct {
	mu   sync.Mutex
	max  int
	now  func() time.Time
	byCh map[string]Session
}

// NewMemoryChallengeStore returns a store that holds up to limit sessions;
// limit <= 0 means 10000.
func NewMemoryChallengeStore(limit int) *MemoryChallengeStore {
	if limit <= 0 {
		limit = 10000
	}
	return &MemoryChallengeStore{max: limit, now: time.Now, byCh: map[string]Session{}}
}

// Put implements ChallengeStore.
func (s *MemoryChallengeStore) Put(_ context.Context, sess Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.byCh) >= s.max {
		now := s.now()
		for k, v := range s.byCh {
			if !now.Before(v.Expires) {
				delete(s.byCh, k)
			}
		}
		if len(s.byCh) >= s.max {
			return ErrChallengeStoreFull
		}
	}
	s.byCh[string(sess.Challenge)] = sess
	return nil
}

// Take implements ChallengeStore.
func (s *MemoryChallengeStore) Take(_ context.Context, challenge []byte) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byCh[string(challenge)]
	if !ok {
		return Session{}, ErrChallenge
	}
	delete(s.byCh, string(challenge))
	if !s.now().Before(sess.Expires) {
		return Session{}, ErrChallenge
	}
	return sess, nil
}
