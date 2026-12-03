package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// sources is everything read before decoding into the struct.
type sources struct {
	env       string
	tree      *tree
	dotenv    map[string]string
	dotenvSrc map[string]string
	lookupOS  func(string) (string, bool)
	files     []string
	issues    []*FieldError
}

func (s *sources) issue(source string, err error) {
	s.issues = append(s.issues, &FieldError{Source: source, Err: err})
}

// lookup reads a variable from the OS environment, then dotenv.
func (s *sources) lookup(name string) (string, bool) {
	if v, ok := s.lookupOS(name); ok {
		return v, true
	}
	v, ok := s.dotenv[name]
	return v, ok
}

// envOverride is the environment value that beats the current one (cur,
// when have is true) for the first of names that is set: the OS environment
// always wins, and dotenv wins over anything ranked below it, so a provider
// beats dotenv. Load and Inspect both use it.
func (s *sources) envOverride(names []string, cur origin, have bool) (origin, string, string, bool) {
	for _, n := range names {
		if v, ok := s.lookupOS(n); ok {
			return origin{source: "env:" + n, rank: rankOSEnv}, v, n, true
		}
	}
	if have && cur.rank >= rankDotEnv {
		return origin{}, "", "", false
	}
	for _, n := range names {
		if v, ok := s.dotenv[n]; ok {
			return origin{source: s.dotenvSrc[n], rank: rankDotEnv}, v, n, true
		}
	}
	return origin{}, "", "", false
}

func gather(o *options) *sources {
	s := &sources{tree: newTree(), dotenv: map[string]string{}, dotenvSrc: map[string]string{}, lookupOS: os.LookupEnv}
	if !o.noDotEnv {
		s.readDotEnv(filepath.Join(o.dotenvDir, ".env"))
	}
	s.env = resolveEnv(o.env, s.lookup)
	if !o.noDotEnv {
		for _, name := range []string{".env." + s.env, ".env.local", ".env." + s.env + ".local"} {
			s.readDotEnv(filepath.Join(o.dotenvDir, name))
		}
	}

	cfg, label, files := configFS(o)
	s.readYAML(cfg, label, files)
	s.readCredentials(o, cfg, label)
	for _, p := range o.providers {
		m, err := p.Load(o.ctx)
		src := "provider:" + p.Name()
		if err != nil {
			s.issue(src, err)
			continue
		}
		if n, ok := normalize(map[string]any(m)).(map[string]any); ok {
			s.tree.merge("", n, origin{source: src, rank: rankProvider})
		}
	}
	return s
}

// resolveEnv is explicit, else FLETCH_ENV, else APP_ENV, else development.
func resolveEnv(explicit string, lookup func(string) (string, bool)) string {
	if explicit != "" {
		return explicit
	}
	for _, name := range []string{"FLETCH_ENV", "APP_ENV"} {
		if v, ok := lookup(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return "development"
}

func (s *sources) readDotEnv(file string) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	label := filepath.ToSlash(file)
	if err != nil {
		s.issue("dotenv:"+label, err)
		return
	}
	vars, err := parseDotEnv(string(b))
	if err != nil {
		s.issue("dotenv:"+label, err)
		return
	}
	s.files = append(s.files, label)
	for k, v := range vars {
		s.dotenv[k] = v
		s.dotenvSrc[k] = "dotenv:" + label
	}
}

// configFS returns the config dir, its display label, and the base YAML
// files to read (nil means every *.yaml and *.yml at its root).
func configFS(o *options) (fs.FS, string, []string) {
	switch {
	case o.fsys != nil:
		return o.fsys, "", nil
	case o.file != "":
		dir := filepath.Dir(o.file)
		return os.DirFS(dir), labelDir(dir), []string{filepath.Base(o.file)}
	default:
		return os.DirFS(o.dir), labelDir(o.dir), nil
	}
}

func labelDir(dir string) string {
	if dir == "." {
		return ""
	}
	return filepath.ToSlash(dir)
}

func joinLabel(label, name string) string {
	if label == "" {
		return name
	}
	return label + "/" + name
}

func isYAMLName(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

func (s *sources) readYAML(cfg fs.FS, label string, files []string) {
	explicit := files != nil
	if !explicit {
		entries, err := fs.ReadDir(cfg, ".")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.issue("yaml:"+joinLabel(label, "."), err)
		}
		for _, e := range entries {
			if !e.IsDir() && isYAMLName(e.Name()) {
				files = append(files, e.Name())
			}
		}
		slices.SortFunc(files, func(a, b string) int {
			if sa, sb := sectionName(a) == "app", sectionName(b) == "app"; sa != sb {
				if sa {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
	}
	// Every base layer merges before any env overlay, so a later base file
	// never overwrites an earlier file's env section.
	type layer struct {
		prefix string
		m      map[string]any
		o      origin
	}
	var overlays []layer
	for _, name := range files {
		m, ok := s.parseYAMLFile(cfg, label, name, explicit)
		if !ok {
			continue
		}
		section := sectionName(name)
		if explicit {
			section = "app"
		}
		src := "yaml:" + joinLabel(label, name)
		if isEnvSectioned(m, s.env) {
			base, _ := m["default"].(map[string]any)
			over, _ := m[s.env].(map[string]any)
			s.interpolateMap(base, "default", src)
			s.interpolateMap(over, s.env, src)
			prefix := mountPoint(section, append(mapKeys(base), mapKeys(over)...))
			if base != nil {
				s.tree.merge(prefix, base, origin{source: src, rank: rankYAML})
			}
			if over != nil {
				overlays = append(overlays, layer{prefix, over, origin{source: src + "#" + s.env, rank: rankEnvYAML}})
			}
			continue
		}
		s.interpolateMap(m, "", src)
		s.tree.merge(mountPoint(section, mapKeys(m)), m, origin{source: src, rank: rankYAML})
	}
	for _, ext := range []string{".yaml", ".yml"} {
		name := path.Join("environments", s.env+ext)
		if m, ok := s.parseYAMLFile(cfg, label, name, false); ok {
			src := "yaml:" + joinLabel(label, name)
			s.interpolateMap(m, "", src)
			overlays = append(overlays, layer{"", m, origin{source: src, rank: rankEnvYAML}})
		}
	}
	for _, l := range overlays {
		s.tree.merge(l.prefix, l.m, l.o)
	}
}

func sectionName(file string) string {
	return strings.TrimSuffix(strings.TrimSuffix(file, ".yaml"), ".yml")
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// mountPoint is where a <section>.yaml merges: the root for app.yaml and
// for a file whose only top-level key is already the section name, else
// under the section.
func mountPoint(section string, keys []string) string {
	if section == "app" {
		return ""
	}
	slices.Sort(keys)
	if keys = slices.Compact(keys); len(keys) == 1 && keys[0] == section {
		return ""
	}
	return section
}

var envSectionNames = []string{"default", "development", "dev", "test", "staging", "production", "prod"}

// isEnvSectioned: every top-level key is an environment name holding a
// mapping, and at least one is default, development, test, or production.
func isEnvSectioned(m map[string]any, env string) bool {
	anchor := false
	for k, v := range m {
		if !slices.Contains(envSectionNames, k) && k != env {
			return false
		}
		if _, ok := v.(map[string]any); !ok && v != nil {
			return false
		}
		anchor = anchor || k == "default" || k == "development" || k == "test" || k == "production"
	}
	return anchor
}

// parseYAMLFile reads and parses one file; the caller interpolates the
// parts it uses. A missing file is an issue only when required.
func (s *sources) parseYAMLFile(cfg fs.FS, label, name string, required bool) (map[string]any, bool) {
	src := "yaml:" + joinLabel(label, name)
	b, err := fs.ReadFile(cfg, name)
	if errors.Is(err, fs.ErrNotExist) && !required {
		return nil, false
	}
	if err != nil {
		s.issue(src, err)
		return nil, false
	}
	s.files = append(s.files, joinLabel(label, name))
	m, err := parseYAMLMap(b)
	if err != nil {
		s.issue(src, err)
		return nil, false
	}
	return m, m != nil
}

func parseYAMLMap(b []byte) (map[string]any, error) {
	var raw any
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	m, ok := normalize(raw).(map[string]any)
	if !ok {
		return nil, errors.New("top level must be a mapping")
	}
	return m, nil
}

func (s *sources) interpolateMap(m map[string]any, prefix, src string) {
	for k, v := range m {
		m[k] = s.interpolateValue(v, joinPath(prefix, k), src)
	}
}

func (s *sources) interpolateValue(v any, p, src string) any {
	switch x := v.(type) {
	case string:
		out, err := interpolate(x, s.lookup)
		if err != nil {
			s.issues = append(s.issues, &FieldError{Path: p, Source: src, Err: err})
			return x
		}
		return out
	case map[string]any:
		s.interpolateMap(x, p, src)
	case []any:
		for i, e := range x {
			x[i] = s.interpolateValue(e, fmt.Sprintf("%s[%d]", p, i), src)
		}
	}
	return v
}

// ErrInterpolation wraps every ${...} expansion error.
var ErrInterpolation = errors.New("interpolation failed")

// interpolate expands ${VAR}, ${VAR:-default}, and ${VAR:?message}; $$ is
// a literal $. Any other $ is kept as is.
func interpolate(s string, lookup func(string) (string, bool)) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '{':
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("%w: unterminated ${", ErrInterpolation)
			}
			expr := s[i+2 : i+2+end]
			val, err := expand(expr, lookup)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i += 2 + end
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

func expand(expr string, lookup func(string) (string, bool)) (string, error) {
	name, op, arg := expr, "", ""
	if i := strings.Index(expr, ":"); i >= 0 {
		name, op = expr[:i], expr[i:]
		if len(op) < 2 || (op[1] != '-' && op[1] != '?') {
			return "", fmt.Errorf("%w: bad expression ${%s}", ErrInterpolation, expr)
		}
		op, arg = op[:2], op[2:]
	}
	if name == "" || strings.IndexFunc(name, func(r rune) bool {
		return !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) >= 0 {
		return "", fmt.Errorf("%w: bad variable name in ${%s}", ErrInterpolation, expr)
	}
	v, _ := lookup(name)
	if v != "" {
		return v, nil
	}
	switch op {
	case ":-":
		return arg, nil
	case ":?":
		msg := arg
		if msg == "" {
			msg = "is required"
		}
		return "", fmt.Errorf("%w: %s: %s", ErrInterpolation, name, msg)
	}
	return "", nil
}

func (s *sources) readCredentials(o *options, cfg fs.FS, label string) {
	for _, f := range []struct{ name, env string }{
		{credentialsFile, ""},
		{path.Join("credentials", s.env+".yaml.enc"), s.env},
	} {
		display := joinLabel(label, f.name)
		src := "credentials:" + display
		b, err := fs.ReadFile(cfg, f.name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.issue(src, err)
			continue
		}
		s.files = append(s.files, display)
		key, keySrc := o.masterKey, "WithMasterKey"
		if key == "" {
			key, keySrc, err = resolveKey(cfg, label, f.env, s.lookup)
			if err != nil {
				s.issue(src, fmt.Errorf("cannot decrypt %s: %w", display, err))
				continue
			}
		}
		plain, err := Decrypt(b, key)
		if err != nil {
			s.issue(src, fmt.Errorf("cannot decrypt %s with the key from %s: %w", display, keySrc, err))
			continue
		}
		if err := ValidateCredentialsYAML(plain); err != nil {
			s.issue(src, fmt.Errorf("%s: decrypted content: %w", display, err))
			continue
		}
		m, err := parseYAMLMap(plain)
		if err != nil {
			s.issue(src, fmt.Errorf("%s: decrypted content: %w", display, err))
			continue
		}
		if m != nil {
			s.tree.merge("", m, origin{source: src, rank: rankCredentials, secret: true})
		}
	}
}
