package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Inspect loads the same layers as Load but into no struct, and returns a
// provenance report of every leaf the YAML, credentials, dotenv, providers
// and (with WithEnvPrefix) the OS environment set. It is for tools that
// have no typed config: struct defaults, env:"..." tags and Validate are
// not applied. A value is masked when it came from credentials, a Secret,
// a key whose name suggests a secret, or when it holds a URL with a
// password. On a load problem the report is
// still returned with a *ValidationError.
func Inspect(opts ...Option) (*Report, error) {
	o := buildOptions(opts)
	src := gather(o)
	rep := &Report{Env: src.env, LoadedFiles: src.files, Entries: []Entry{}}
	var walk func(m map[string]any, prefix string)
	walk = func(m map[string]any, prefix string) {
		for k, v := range m {
			p := joinPath(prefix, k)
			if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
				walk(sub, p)
				continue
			}
			og := src.tree.origins[p]
			e := Entry{Path: p, Source: og.source, Secret: og.secret || secretPath(p)}
			val := leafString(v)
			if o.envPrefix != "" {
				name := envVarName(o.envPrefix + "_" + p)
				e.EnvVar = name
				if ev, ok := src.lookupOS(name); ok {
					val, e.Source = ev, "env:"+name
				} else if dv, ok := src.dotenv[name]; ok {
					val, e.Source = dv, src.dotenvSrc[name]
				}
			}
			e.Secret = e.Secret || urlPasswordRE.MatchString(val)
			e.Value = maskIf(val, e.Secret)
			rep.Entries = append(rep.Entries, e)
		}
	}
	walk(src.tree.root, "")
	slices.SortStableFunc(rep.Entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	if len(src.issues) > 0 {
		return rep, &ValidationError{Errors: src.issues}
	}
	return rep, nil
}

// urlPasswordRE finds a password in the userinfo of a URL, such as a
// database DSN, wherever it sits in a value.
var urlPasswordRE = regexp.MustCompile(`://[^/\s:@"]*:[^/\s@"]+@`)

func secretPath(p string) bool {
	return slices.ContainsFunc(strings.Split(p, "."), sensitiveName)
}

func leafString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
	return fmt.Sprint(v)
}
