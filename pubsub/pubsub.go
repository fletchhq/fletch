// Package pubsub is Fletch's in-app message broker contract with a default
// in-process implementation. It depends on nothing outside the standard
// library. TypedTopic satisfies Live's structural subscription interface
// without importing it.
package pubsub

import (
	"context"
	"encoding/json"
	"fmt"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// Description is what a Broker reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Broker fans messages out to subscribers by topic name. Implementations must
// not do I/O in their constructors.
type Broker interface {
	// Publish delivers payload to every current subscriber of topic. It does
	// not wait for subscribers to handle it.
	Publish(ctx context.Context, topic string, payload []byte) error
	// Subscribe calls fn for each message on topic, one at a time and in
	// publish order, until cancel is called or ctx is done. cancel is safe to
	// call more than once and from inside fn.
	Subscribe(ctx context.Context, topic string, fn func([]byte)) (cancel func(), err error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// Topic names a channel that carries values of type T as JSON.
type Topic[T any] struct{ name string }

// NewTopic returns the topic with the given name.
func NewTopic[T any](name string) Topic[T] { return Topic[T]{name: name} }

// Name returns the topic name.
func (t Topic[T]) Name() string { return t.name }

// Publish encodes msg as JSON and publishes it on topic.
func Publish[T any](ctx context.Context, b Broker, topic Topic[T], msg T) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("pubsub: encode %q: %w", topic.name, err)
	}
	return b.Publish(ctx, topic.name, payload)
}

// Subscribe calls fn with each decoded message on topic. Messages that do not
// decode as T are dropped.
func Subscribe[T any](ctx context.Context, b Broker, topic Topic[T], fn func(T)) (func(), error) {
	return b.Subscribe(ctx, topic.name, func(p []byte) {
		var v T
		if err := json.Unmarshal(p, &v); err != nil {
			return
		}
		fn(v)
	})
}

// TypedTopic is a Topic bound to a Broker.
type TypedTopic[T any] struct {
	broker Broker
	topic  Topic[T]
}

// Bind attaches topic to b.
func Bind[T any](b Broker, topic Topic[T]) TypedTopic[T] {
	return TypedTopic[T]{broker: b, topic: topic}
}

// Publish publishes msg on the bound topic.
func (t TypedTopic[T]) Publish(ctx context.Context, msg T) error {
	return Publish(ctx, t.broker, t.topic, msg)
}

// Subscribe calls fn with each message on the bound topic.
func (t TypedTopic[T]) Subscribe(ctx context.Context, fn func(T)) (func(), error) {
	return Subscribe(ctx, t.broker, t.topic, fn)
}
