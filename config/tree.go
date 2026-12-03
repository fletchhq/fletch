package config

import (
	"fmt"
	"slices"
	"strings"
)

// Layer ranks; a higher rank wins.
const (
	rankDefault = iota
	rankYAML
	rankEnvYAML
	rankCredentials
	rankDotEnv
	rankProvider
	rankOSEnv
)

type origin struct {
	source string
	rank   int
	secret bool
}

// tree is the merged YAML, credentials, and provider data, with the origin
// of every leaf keyed by its dotted path. Lists are leaves.
type tree struct {
	root    map[string]any
	origins map[string]origin
}

func newTree() *tree { return &tree{root: map[string]any{}, origins: map[string]origin{}} }

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// merge deep-merges src into the tree at prefix (a dotted path, "" for the
// root). Values of type Secret are unwrapped and marked secret.
func (t *tree) merge(prefix string, src map[string]any, o origin) {
	dst := t.root
	if prefix != "" {
		cur := ""
		for _, seg := range strings.Split(prefix, ".") {
			cur = joinPath(cur, seg)
			next, ok := dst[seg].(map[string]any)
			if !ok {
				t.dropOrigins(cur)
				next = map[string]any{}
				dst[seg] = next
			}
			dst = next
		}
	}
	t.mergeInto(dst, prefix, src, o)
}

func (t *tree) mergeInto(dst map[string]any, prefix string, src map[string]any, o origin) {
	for k, v := range src {
		p := joinPath(prefix, k)
		if sm, ok := v.(map[string]any); ok {
			dm, ok := dst[k].(map[string]any)
			if !ok {
				delete(t.origins, p)
				dm = map[string]any{}
				dst[k] = dm
			}
			t.mergeInto(dm, p, sm, o)
			continue
		}
		t.dropOrigins(p)
		lo := o
		if s, ok := v.(Secret); ok {
			v, lo.secret = s.Expose(), true
		} else if containsSecret(v) {
			v, lo.secret = unwrapSecrets(v), true
		}
		dst[k] = v
		t.origins[p] = lo
	}
}

func (t *tree) dropOrigins(p string) {
	delete(t.origins, p)
	for k := range t.origins {
		if strings.HasPrefix(k, p+".") {
			delete(t.origins, k)
		}
	}
}

func containsSecret(v any) bool {
	switch x := v.(type) {
	case Secret:
		return true
	case []any:
		return slices.ContainsFunc(x, containsSecret)
	case map[string]any:
		for _, e := range x {
			if containsSecret(e) {
				return true
			}
		}
	}
	return false
}

func unwrapSecrets(v any) any {
	switch x := v.(type) {
	case Secret:
		return x.Expose()
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = unwrapSecrets(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = unwrapSecrets(e)
		}
		return out
	}
	return v
}

// originOf is the origin of path: its own, else the highest-ranked origin
// below it (secret if any of them is). ok is false when nothing set it.
func (t *tree) originOf(path string) (origin, bool) {
	if o, ok := t.origins[path]; ok {
		return o, true
	}
	var best origin
	found, secret := false, false
	for k, o := range t.origins {
		if !strings.HasPrefix(k, path+".") {
			continue
		}
		secret = secret || o.secret
		if !found || o.rank > best.rank || o.rank == best.rank && o.source > best.source {
			best, found = o, true
		}
	}
	best.secret = best.secret || secret
	return best, found
}

// child finds key in m: exactly, else case-insensitively ignoring _ and -.
func child(m map[string]any, key string) (string, any, bool) {
	if v, ok := m[key]; ok {
		return key, v, true
	}
	want := foldKey(key)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if foldKey(k) == want {
			return k, m[k], true
		}
	}
	return "", nil, false
}

func foldKey(s string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(s))
}

// normalize turns the map[any]any that YAML can produce into map[string]any.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
		return x
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[fmt.Sprint(k)] = normalize(e)
		}
		return out
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
		return x
	}
	return v
}
