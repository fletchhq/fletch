// Package pgnotify is the old name of pubsub/postgres, kept so existing
// imports build. Its Broker is a postgres.Broker and uses the same table
// and channel defaults, upgrading a pgnotify table in place on Start.
//
// Deprecated: use github.com/fletchhq/fletch/pubsub/postgres.
package pgnotify

import (
	"time"

	"github.com/fletchhq/fletch/pubsub/postgres"
)

// Broker is a postgres.Broker.
type Broker = postgres.Broker

// Option configures a Broker.
type Option = postgres.Option

// New is postgres.New.
func New(dsnOrPool any, opts ...Option) *Broker { return postgres.New(dsnOrPool, opts...) }

// WithTable is postgres.WithTable.
func WithTable(name string) Option { return postgres.WithTable(name) }

// WithChannel is postgres.WithChannel.
func WithChannel(name string) Option { return postgres.WithChannel(name) }

// WithRetention is postgres.WithRetention.
func WithRetention(d time.Duration) Option { return postgres.WithRetention(d) }

// WithReconnectDelay is postgres.WithReconnectDelay.
func WithReconnectDelay(d time.Duration) Option { return postgres.WithReconnectDelay(d) }

// WithPollInterval is postgres.WithPollInterval.
func WithPollInterval(d time.Duration) Option { return postgres.WithPollInterval(d) }
