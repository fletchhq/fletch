package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fletchhq/fletch/config"
	"gopkg.in/yaml.v3"
)

const credentialsUsage = `usage:
  fletch credentials init [--env <name>]
  fletch credentials edit [--env <name>] [--set key.path=value]... [--from-file <path>]
  fletch credentials show [--env <name>] [--redacted] [--get key.path]`

const credentialsStarter = `# Encrypted credentials. Change them with ` + "`fletch credentials edit`" + `, and read
# them with ` + "`fletch credentials show --redacted`" + `. fletch config treats every
# value in this file as a secret, and it overlays config/*.yaml.
#
# stripe:
#   secret_key: sk_live_replace_me
`

var envNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func credentialsCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, credentialsUsage)
		return 2
	}
	switch args[0] {
	case "init":
		return credentialsInit(args[1:], stdout, stderr)
	case "edit":
		return credentialsEdit(args[1:], stdout, stderr)
	case "show":
		return credentialsShow(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, credentialsUsage)
	return 2
}

// credentialsPaths are the key file and the encrypted file for env; env ""
// is the base credentials.
func credentialsPaths(env string) (key, enc string) {
	if env == "" {
		return filepath.Join(configDir, "master.key"), filepath.Join(configDir, "credentials.yaml.enc")
	}
	return filepath.Join(configDir, "credentials", env+".key"), filepath.Join(configDir, "credentials", env+".yaml.enc")
}

func credentialsEnvFlag(fl *flag.FlagSet) *string {
	return fl.String("env", "", "environment name: use config/credentials/<env>.* instead of the base files")
}

func checkEnvName(env string, stderr io.Writer, cmd string) bool {
	if env != "" && !envNameRE.MatchString(env) {
		fmt.Fprintf(stderr, "fletch credentials %s: %q is not an environment name\n", cmd, env)
		return false
	}
	return true
}

func credentialsInit(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("credentials init", stderr)
	env := credentialsEnvFlag(fl)
	if err := fl.Parse(interspersed(args)); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, credentialsUsage)
		return 2
	}
	if !checkEnvName(*env, stderr, "init") {
		return 2
	}
	keyPath, encPath := credentialsPaths(*env)
	if _, err := os.Lstat(encPath); err == nil {
		fmt.Fprintf(stderr, "fletch credentials init: %s already exists; refusing to overwrite it (change it with fletch credentials edit)\n", filepath.ToSlash(encPath))
		return 1
	}
	var key string
	created := false
	if b, err := os.ReadFile(keyPath); err == nil {
		key = strings.TrimSpace(string(b))
		if _, err := config.Encrypt(nil, key); err != nil {
			fmt.Fprintf(stderr, "fletch credentials init: %s: %v\n", filepath.ToSlash(keyPath), err)
			return 1
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if key, err = config.GenerateKey(); err != nil {
			fmt.Fprintln(stderr, "fletch credentials init:", err)
			return 1
		}
		if err := config.WriteKeyFile(keyPath, key); err != nil {
			fmt.Fprintln(stderr, "fletch credentials init:", err)
			return 1
		}
		created = true
	} else {
		fmt.Fprintln(stderr, "fletch credentials init:", err)
		return 1
	}
	if err := config.WriteEncryptedFile(encPath, []byte(credentialsStarter), key); err != nil {
		fmt.Fprintln(stderr, "fletch credentials init:", err)
		return 1
	}
	added, err := ensureGitignore(".gitignore", "config/master.key", "config/credentials/*.key")
	if err != nil {
		fmt.Fprintln(stderr, "fletch credentials init:", err)
		return 1
	}
	if created {
		fmt.Fprintf(stdout, "created %s (mode 0600): back it up, and give it to the deploy as FLETCH_MASTER_KEY\n", filepath.ToSlash(keyPath))
	} else {
		fmt.Fprintf(stdout, "kept the existing %s\n", filepath.ToSlash(keyPath))
	}
	fmt.Fprintf(stdout, "created %s\n", filepath.ToSlash(encPath))
	if len(added) > 0 {
		fmt.Fprintf(stdout, "added to .gitignore: %s\n", strings.Join(added, ", "))
	}
	fmt.Fprintln(stdout, "next: fletch credentials edit")
	return 0
}

// ensureGitignore appends the patterns path does not list yet, creating it
// when it is missing, and returns the ones it added.
func ensureGitignore(path string, patterns ...string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	have := map[string]bool{}
	for line := range strings.Lines(string(b)) {
		have[strings.TrimPrefix(strings.TrimSpace(line), "/")] = true
	}
	var add []string
	for _, p := range patterns {
		if !have[p] {
			add = append(add, p)
		}
	}
	if len(add) == 0 {
		return nil, nil
	}
	out := string(b)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	out += strings.Join(add, "\n") + "\n"
	return add, os.WriteFile(path, []byte(out), 0o644)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// credentialsKey resolves the master key for env and reads the current
// plaintext. exists is false when there is no encrypted file yet.
func credentialsKey(env string) (key, encPath string, plain []byte, exists bool, err error) {
	_, encPath = credentialsPaths(env)
	key, _, err = config.ResolveKey(configDir, env)
	if err != nil {
		return "", "", nil, false, fmt.Errorf("%w\nrun fletch credentials init%s to create one", err, envArg(env))
	}
	plain, err = config.ReadEncryptedFile(encPath, key)
	switch {
	case err == nil:
		return key, encPath, plain, true, nil
	case errors.Is(err, fs.ErrNotExist):
		return key, encPath, nil, false, nil
	}
	return "", "", nil, false, err
}

func envArg(env string) string {
	if env == "" {
		return ""
	}
	return " --env " + env
}

func credentialsEdit(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("credentials edit", stderr)
	env := credentialsEnvFlag(fl)
	var sets multiFlag
	fl.Var(&sets, "set", "key.path=value to set; repeatable")
	fromFile := fl.String("from-file", "", "replace the credentials with the YAML in this file")
	if err := fl.Parse(interspersed(args)); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, credentialsUsage)
		return 2
	}
	if !checkEnvName(*env, stderr, "edit") {
		return 2
	}
	if len(sets) > 0 && *fromFile != "" {
		fmt.Fprintln(stderr, "fletch credentials edit: --set and --from-file cannot be used together")
		return 2
	}
	key, encPath, plain, _, err := credentialsKey(*env)
	if err != nil {
		fmt.Fprintln(stderr, "fletch credentials edit:", err)
		return 1
	}
	var next []byte
	var cleanupErr error
	switch {
	case *fromFile != "":
		if next, err = os.ReadFile(*fromFile); err != nil {
			fmt.Fprintln(stderr, "fletch credentials edit:", err)
			return 1
		}
	case len(sets) > 0:
		next = plain
		for _, kv := range sets {
			path, val, ok := strings.Cut(kv, "=")
			if !ok || path == "" {
				fmt.Fprintf(stderr, "fletch credentials edit: --set wants key.path=value, got %q\n", path)
				return 2
			}
			if next, err = setYAMLPath(next, strings.Split(path, "."), val); err != nil {
				fmt.Fprintf(stderr, "fletch credentials edit: --set %s: %v\n", path, err)
				return 1
			}
		}
	default:
		next, err = editInEditor(plain)
		if cerr, ok := err.(*tempCleanupError); ok {
			// The edit itself worked: save it, then fail so the leftover
			// plaintext gets noticed.
			cleanupErr, err = cerr, nil
		}
		if err != nil {
			fmt.Fprintln(stderr, "fletch credentials edit:", err)
			return 1
		}
		if bytes.Equal(next, plain) {
			fmt.Fprintln(stdout, "no changes")
			return reportCleanup(stderr, cleanupErr)
		}
	}
	if err := config.ValidateCredentialsYAML(next); err != nil {
		fmt.Fprintln(stderr, "fletch credentials edit: not saved:", err)
		reportCleanup(stderr, cleanupErr)
		return 1
	}
	if err := config.WriteEncryptedFile(encPath, next, key); err != nil {
		fmt.Fprintln(stderr, "fletch credentials edit:", err)
		reportCleanup(stderr, cleanupErr)
		return 1
	}
	fmt.Fprintf(stdout, "updated %s\n", filepath.ToSlash(encPath))
	return reportCleanup(stderr, cleanupErr)
}

func reportCleanup(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "fletch credentials edit:", err)
	return 1
}

// tempCleanupError: the editor temp file or its directory could not be
// wiped and removed, so plaintext may be left on disk.
type tempCleanupError struct {
	dir string
	err error
}

func (e *tempCleanupError) Error() string {
	return fmt.Sprintf("could not remove the editor temp files in %s; delete them by hand: %v", e.dir, e.err)
}

func (e *tempCleanupError) Unwrap() error { return e.err }

// editInEditor opens plain in $VISUAL or $EDITOR from a 0600 file in a
// private 0700 temporary directory, and returns the result. Afterwards the
// file is zeroed and synced, and the file and directory are removed; a
// failure there comes back as a *tempCleanupError (joined to any other
// error) along with the result.
func editInEditor(plain []byte) (out []byte, err error) {
	editor := os.Getenv("VISUAL")
	if strings.TrimSpace(editor) == "" {
		editor = os.Getenv("EDITOR")
	}
	argv := strings.Fields(editor)
	if len(argv) == 0 {
		return nil, errors.New("no editor: set $VISUAL or $EDITOR, or use --set or --from-file")
	}
	dir, err := os.MkdirTemp("", "fletch-cred-*")
	if err != nil {
		return nil, err
	}
	name := filepath.Join(dir, "credentials.yaml")
	defer func() {
		if werr := wipeTempDir(dir, name); werr != nil {
			cerr := &tempCleanupError{dir: dir, err: werr}
			if err == nil {
				err = cerr
			} else {
				err = errors.Join(err, cerr)
			}
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(plain); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], append(argv[1:], name)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("editor %s: %w", argv[0], err)
	}
	return os.ReadFile(name)
}

// wipeTempDir zeroes name when it is still a regular file (an editor may
// have replaced it by a rename; a symlink is removed, not followed), then
// removes it and dir with anything the editor left there. Zeroing is best
// effort: copy-on-write filesystems and SSDs can keep the old blocks.
func wipeTempDir(dir, name string) error {
	var errs []error
	if before, err := os.Lstat(name); err == nil && before.Mode().IsRegular() {
		if f, err := os.OpenFile(name, os.O_WRONLY, 0); err != nil {
			errs = append(errs, err)
		} else {
			if after, err := f.Stat(); err != nil {
				errs = append(errs, err)
			} else if !os.SameFile(before, after) {
				errs = append(errs, fmt.Errorf("%s changed while it was being wiped", name))
			} else if _, err := f.Write(make([]byte, after.Size())); err != nil {
				errs = append(errs, err)
			} else if err := f.Sync(); err != nil {
				errs = append(errs, err)
			}
			errs = append(errs, f.Close())
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		errs = append(errs, err)
	}
	if _, err := os.Lstat(dir); err == nil {
		errs = append(errs, fmt.Errorf("%s still exists", dir))
	}
	return errors.Join(errs...)
}

func credentialsShow(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("credentials show", stderr)
	env := credentialsEnvFlag(fl)
	redact := fl.Bool("redacted", false, `replace every value with "[REDACTED]"`)
	get := fl.String("get", "", "print only the value at this dotted key.path")
	if err := fl.Parse(interspersed(args, "redacted")); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, credentialsUsage)
		return 2
	}
	if !checkEnvName(*env, stderr, "show") {
		return 2
	}
	_, encPath, plain, exists, err := credentialsKey(*env)
	if err != nil {
		fmt.Fprintln(stderr, "fletch credentials show:", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "fletch credentials show: %s does not exist: run fletch credentials init%s\n", filepath.ToSlash(encPath), envArg(*env))
		return 1
	}
	if *get != "" {
		out, err := getYAMLPath(plain, strings.Split(*get, "."), *redact)
		if err != nil {
			fmt.Fprintf(stderr, "fletch credentials show: --get %s: %v\n", *get, err)
			return 1
		}
		_, _ = io.WriteString(stdout, out)
		return 0
	}
	if !*redact {
		stdout.Write(plain)
		if len(plain) > 0 && !bytes.HasSuffix(plain, []byte("\n")) {
			fmt.Fprintln(stdout)
		}
		return 0
	}
	out, err := redactYAML(plain)
	if err != nil {
		fmt.Fprintln(stderr, "fletch credentials show:", err)
		return 1
	}
	stdout.Write(out)
	return 0
}

func marshalNode(n *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// parseRoot returns the document's top-level mapping, or nil with ok true
// when the document is empty or only comments.
func parseRoot(b []byte) (doc *yaml.Node, root *yaml.Node, err error) {
	doc = &yaml.Node{}
	if err := yaml.Unmarshal(b, doc); err != nil {
		return nil, nil, fmt.Errorf("invalid YAML: %w", err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return doc, nil, nil
	}
	root = doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("invalid YAML: the top level must be a mapping")
	}
	return doc, root, nil
}

func mapChild(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setYAMLPath sets the string val at the dotted path, keeping the comments
// and order of the rest. Missing mappings on the way are created.
func setYAMLPath(b []byte, path []string, val string) ([]byte, error) {
	for _, seg := range path {
		if seg == "" {
			return nil, errors.New("the key path has an empty segment")
		}
	}
	doc, root, err := parseRoot(b)
	if err != nil {
		return nil, err
	}
	appended := root == nil
	if appended {
		root = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		doc = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	}
	cur := root
	for i, seg := range path {
		last := i == len(path)-1
		next := mapChild(cur, seg)
		switch {
		case last && next == nil:
			cur.Content = append(cur.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: seg},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val})
		case last && next.Kind == yaml.ScalarNode:
			next.Tag, next.Value, next.Style = "!!str", val, 0
		case last:
			return nil, fmt.Errorf("%s is a mapping or list, not a value", strings.Join(path, "."))
		case next == nil:
			child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			cur.Content = append(cur.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: seg}, child)
			cur = child
		case next.Kind == yaml.MappingNode:
			cur = next
		default:
			return nil, fmt.Errorf("%s is not a mapping", strings.Join(path[:i+1], "."))
		}
	}
	if !appended {
		return marshalNode(doc)
	}
	added, err := marshalNode(root)
	if err != nil {
		return nil, err
	}
	head := strings.TrimRight(string(b), "\n")
	if head != "" {
		head += "\n\n"
	}
	return []byte(head + string(added)), nil
}

const redactedValue = "[REDACTED]"

func redactNode(n *yaml.Node) {
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			n.Content[i].HeadComment, n.Content[i].LineComment, n.Content[i].FootComment = "", "", ""
			redactNode(n.Content[i+1])
		}
	case yaml.SequenceNode, yaml.DocumentNode:
		for _, c := range n.Content {
			redactNode(c)
		}
	default:
		*n = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: redactedValue}
	}
}

// redactYAML keeps the keys and structure of b and replaces every leaf
// value, and every comment, with a mask.
func redactYAML(b []byte) ([]byte, error) {
	doc, root, err := parseRoot(b)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return []byte("{}\n"), nil
	}
	redactNode(doc)
	return marshalNode(doc)
}

// getYAMLPath prints the value at the dotted path: a scalar as its text, a
// mapping or list as YAML.
func getYAMLPath(b []byte, path []string, redact bool) (string, error) {
	_, root, err := parseRoot(b)
	if err != nil {
		return "", err
	}
	n := root
	for _, seg := range path {
		if n == nil || n.Kind != yaml.MappingNode {
			return "", errors.New("not found")
		}
		n = mapChild(n, seg)
	}
	if n == nil {
		return "", errors.New("not found")
	}
	if redact {
		redactNode(n)
	}
	if n.Kind == yaml.ScalarNode {
		return n.Value + "\n", nil
	}
	out, err := marshalNode(n)
	return string(out), err
}
