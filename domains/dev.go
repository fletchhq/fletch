package domains

import (
	"context"
	"errors"
)

// DevAlwaysVerified wraps s for local development: every host Normalize
// accepts resolves as an active domain, so custom-domain flows work on
// names such as brand-a.shop.localhost with no DNS. Rows s holds keep
// their fields but read as active. Never use it in production.
func DevAlwaysVerified(s Store) Store { return devStore{s} }

type devStore struct{ s Store }

func (d devStore) Lookup(ctx context.Context, host string) (Domain, error) {
	got, err := d.s.Lookup(ctx, host)
	switch {
	case err == nil:
		got.State = StateActive
		return got, nil
	case !errors.Is(err, ErrNotFound):
		return Domain{}, err
	}
	h, apex, nerr := Normalize(host)
	if nerr != nil {
		return Domain{}, ErrNotFound
	}
	return Domain{Host: h, Apex: apex, State: StateActive}, nil
}
