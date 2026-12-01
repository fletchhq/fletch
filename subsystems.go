package fletch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/fletchhq/fletch/ax"
)

// These are the Phase 0 seams of the pluggable subsystems. Each moves to its
// own module (storage, cache, quiver, auth, pubsub, mail) in v0.1; until then
// the app holds them here so fletch.New and fletch ax inspect work end to end.
// Constructors of every provider must do no I/O, and Describe must return
// redacted settings only.

// ErrNotFound is returned by StorageStore.Open and SessionStore.Load for a
// missing key.
var ErrNotFound = errors.New("fletch: not found")

// ErrUnauthenticated is returned by Authenticator.Authenticate when the
// request carries no valid credentials.
var ErrUnauthenticated = errors.New("fletch: unauthenticated")

// StorageStore holds uploaded files by key.
type StorageStore interface {
	Put(ctx context.Context, key string, r io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	Describe() ax.SubsystemInfo
}

// Cache is a byte cache. A ttl of zero means no expiry.
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
	Describe() ax.SubsystemInfo
}

// Job is one unit of background work.
type Job struct {
	Kind    string
	Payload []byte
}

// Queue is the Quiver job queue. Dequeue blocks until a job is ready or ctx
// is done.
type Queue interface {
	Enqueue(ctx context.Context, job Job) error
	Dequeue(ctx context.Context) (Job, error)
	Describe() ax.SubsystemInfo
}

// SessionStore keeps server-side session data by session ID.
type SessionStore interface {
	Load(ctx context.Context, id string) ([]byte, error)
	Save(ctx context.Context, id string, data []byte, ttl time.Duration) error
	Delete(ctx context.Context, id string) error
	Describe() ax.SubsystemInfo
}

// Authenticator identifies the caller of a request and returns a stable
// subject ID, or ErrUnauthenticated.
type Authenticator interface {
	Authenticate(r *http.Request) (subject string, err error)
	Describe() ax.SubsystemInfo
}

// Broker carries pub/sub messages between Live sessions. The returned cancel
// function ends the subscription.
type Broker interface {
	Publish(ctx context.Context, topic string, msg []byte) error
	Subscribe(ctx context.Context, topic string, fn func(msg []byte)) (cancel func(), err error)
	Describe() ax.SubsystemInfo
}

// Message is one outgoing email.
type Message struct {
	From    string
	To      []string
	Subject string
	Text    string
	HTML    string
}

// Mailer sends email.
type Mailer interface {
	Send(ctx context.Context, m Message) error
	Describe() ax.SubsystemInfo
}
