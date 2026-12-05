package router

import (
	"fmt"
	"slices"
)

// HostGroupInfo describes one Host group. Kind is "exact", "param", or "any".
type HostGroupInfo struct {
	Pattern string `json:"pattern"`
	Kind    string `json:"kind"`
	// Routes counts the routes and mounts registered in the group.
	Routes int `json:"routes"`
}

// ForwardedInfo reports the WithForwarded configuration.
type ForwardedInfo struct {
	Enabled bool `json:"enabled"`
	Proto   bool `json:"proto"`
	Host    bool `json:"host"`
	// Trusted lists the peer CIDRs as given.
	Trusted []string `json:"trusted"`
}

// HostGroups lists the Host groups in precedence order: exact hosts sorted
// by name, parameter patterns in matching order, then "*". It is empty for
// a router that never called Host.
func (rt *Router) HostGroups() []HostGroupInfo {
	t := rt.st.hosts
	if t == nil {
		return []HostGroupInfo{}
	}
	counts := map[*hostGroup]int{}
	for _, r := range rt.st.routes {
		if r.host != nil {
			counts[r.host]++
		}
	}
	for _, m := range rt.st.hostMounts {
		counts[m.host]++
	}
	out := []HostGroupInfo{}
	exact := make([]*hostGroup, 0, len(t.exact))
	for _, g := range t.exact {
		exact = append(exact, g)
	}
	slices.SortFunc(exact, func(a, b *hostGroup) int {
		switch {
		case a.pattern < b.pattern:
			return -1
		case a.pattern > b.pattern:
			return 1
		}
		return 0
	})
	for _, g := range exact {
		out = append(out, HostGroupInfo{Pattern: g.pattern, Kind: "exact", Routes: counts[g]})
	}
	params := slices.Clone(t.params)
	sortParamGroups(params)
	for _, g := range params {
		out = append(out, HostGroupInfo{Pattern: g.pattern, Kind: "param", Routes: counts[g]})
	}
	if t.any != nil {
		out = append(out, HostGroupInfo{Pattern: "*", Kind: "any", Routes: counts[t.any]})
	}
	return out
}

// HostFallthrough reports whether a request whose Host group has no match
// goes on to the host-agnostic routes; see WithHostFallthrough.
func (rt *Router) HostFallthrough() bool { return !rt.st.hostStrict }

// Forwarded reports the WithForwarded configuration, or the zero value.
func (rt *Router) Forwarded() ForwardedInfo {
	f := rt.st.forwardedInfo
	if f.Trusted == nil {
		f.Trusted = []string{}
	}
	return f
}

// RoutesFor lists the routes a request for host can reach, using the same
// matching as ServeHTTP: the host's own group, then, with fallthrough on,
// the host-agnostic routes. A router with no Host groups reaches every
// route on every host. It returns an error for a host NormalizeHost rejects.
func (rt *Router) RoutesFor(host string) ([]Route, error) {
	all := rt.RouteTable()
	s := rt.st
	if s.hosts == nil {
		return all, nil
	}
	h, ok := NormalizeHost(host)
	if !ok {
		return nil, fmt.Errorf("router: invalid host %q", host)
	}
	pattern := hostPattern(s.hosts.matchSorted(h, &Ctx{}))
	out := make([]Route, 0, len(all))
	for _, r := range all {
		switch {
		case r.Host != "" && r.Host == pattern:
			out = append(out, r)
		case r.Host == "" && (pattern == "" || !s.hostStrict):
			out = append(out, r)
		}
	}
	return out, nil
}
