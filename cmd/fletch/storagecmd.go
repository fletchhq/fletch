package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/config"
	"github.com/fletchhq/fletch/storage"
)

const storageUsage = `usage:
  fletch storage ls [prefix] [--disk <name>] [--delimiter /] [--limit 100] [--cursor <c>] [--json]
  fletch storage stat <key> [--disk <name>] [--json]
  fletch storage put <key> <local-file|-> [--disk <name>] [--content-type <t>] [--cache-control <v>] [--visibility public|private] [--json]
  fletch storage get <key> [dest-file|-] [--disk <name>]
  fletch storage rm <key...> [--disk <name>] [--prefix] [--json]
  fletch storage sign <key> [--disk <name>] [--ttl 15m] [--method GET|PUT] [--content-type <t>] [--max-size <bytes>] [--json]`

func storageCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, storageUsage)
		return 2
	}
	sub, rest := args[0], args[1:]
	var run func(context.Context, *storageEnv, []string) (int, error)
	switch sub {
	case "ls":
		run = storageLs
	case "stat":
		run = storageStat
	case "put":
		run = storagePut
	case "get":
		run = storageGet
	case "rm":
		run = storageRm
	case "sign":
		run = storageSign
	default:
		fmt.Fprintln(stderr, storageUsage)
		return 2
	}
	env := &storageEnv{stdin: stdin, stdout: stdout, stderr: stderr, name: "storage " + sub}
	code, err := run(ctx, env, rest)
	if err != nil {
		if code == 0 {
			code = 1
		}
		if env.wantsJSON() {
			writeJSONError(stdout, "storage_failed", err)
		} else {
			fmt.Fprintln(stderr, "fletch storage "+sub+":", err)
		}
	}
	return code
}

type storageEnv struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	name           string
	diskFlag       *string
	jsonFlag       *bool
}

// flags makes the flag set every subcommand shares: --disk and --json.
func (e *storageEnv) flags() *flag.FlagSet {
	f := newFlags(e.name, e.stderr)
	e.diskFlag = f.String("disk", "", "disk name (default: the configured default disk)")
	e.jsonFlag = f.Bool("json", false, "print JSON")
	return f
}

func (e *storageEnv) wantsJSON() bool { return e.jsonFlag != nil && *e.jsonFlag }

func (e *storageEnv) open() (storage.Store, string, error) {
	set, err := loadStorage("", e.stderr)
	if err != nil {
		return nil, "", err
	}
	return set.disk(*e.diskFlag)
}

func (e *storageEnv) printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = e.stdout.Write(append(b, '\n'))
	return err
}

// storageErr names the disk and key of a failed operation and gives the
// sentinel errors a code and a hint.
func storageErr(err error, disk, key string) error {
	where := fmt.Sprintf("%q on disk %q", key, disk)
	if disk == "" {
		where = fmt.Sprintf("%q", key)
	}
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return &ax.ToolError{Code: "not_found", Message: "object " + where + " not found", Hint: "list the keys with fletch storage ls --disk " + orDefault(disk, "<name>")}
	case errors.Is(err, storage.ErrInvalidKey):
		return &ax.ToolError{Code: "invalid_key", Message: "invalid key " + where, Hint: "keys are relative, slash-separated, and have no empty, . or .. parts"}
	}
	return err
}

func usageErr(e *storageEnv, line string) (int, error) {
	if e.wantsJSON() {
		writeJSONError(e.stdout, "bad_arguments", &ax.ToolError{Code: "bad_arguments", Message: "usage: fletch storage " + line})
		return 2, nil
	}
	fmt.Fprintln(e.stderr, "usage: fletch storage "+line)
	return 2, nil
}

func storageLs(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	delim := fl.String("delimiter", "/", "group keys below the next delimiter into prefixes; empty lists every key")
	limit := fl.Int("limit", 100, "most entries in one page")
	cursor := fl.String("cursor", "", "continue after a previous page's next cursor")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 1 {
		return usageErr(e, "ls [prefix] [--disk <name>] [--delimiter /] [--limit 100] [--cursor <c>] [--json]")
	}
	if *limit < 1 {
		return 2, errors.New("--limit must be at least 1")
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	prefix := fl.Arg(0)
	page, err := storage.List(ctx, st, prefix, storage.ListOptions{Delimiter: *delim, Cursor: *cursor, Limit: *limit})
	if err != nil {
		return 1, storageErr(err, disk, prefix)
	}
	if page.Objects == nil {
		page.Objects = []storage.ObjectMeta{}
	}
	if page.Prefixes == nil {
		page.Prefixes = []string{}
	}
	if *e.jsonFlag {
		return 0, e.printJSON(map[string]any{"disk": disk, "prefix": prefix, "delimiter": *delim, "prefixes": page.Prefixes, "objects": page.Objects, "next_cursor": page.NextCursor})
	}
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tSIZE\tTYPE\tMODIFIED")
	for _, p := range page.Prefixes {
		fmt.Fprintf(tw, "%s\t-\t-\t-\n", p)
	}
	for _, o := range page.Objects {
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", o.Key, o.Size, o.ContentType, o.ModTime.UTC().Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return 1, err
	}
	if page.NextCursor != "" {
		fmt.Fprintf(e.stdout, "next cursor: %s\n", page.NextCursor)
	}
	return 0, nil
}

func storageStat(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 1 {
		return usageErr(e, "stat <key> [--disk <name>] [--json]")
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	m, err := storage.StatMeta(ctx, st, fl.Arg(0))
	if err != nil {
		return 1, storageErr(err, disk, fl.Arg(0))
	}
	if m.Key == "" {
		m.Key = fl.Arg(0)
	}
	if *e.jsonFlag {
		return 0, e.printJSON(map[string]any{"disk": disk, "meta": m})
	}
	printMeta(e.stdout, disk, m)
	return 0, nil
}

func printMeta(w io.Writer, disk string, m storage.ObjectMeta) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(tw, "%s:\t%s\n", k, v)
		}
	}
	row("disk", disk)
	row("key", m.Key)
	row("size", fmt.Sprint(m.Size))
	row("type", m.ContentType)
	row("modified", m.ModTime.UTC().Format(time.RFC3339))
	row("etag", m.ETag)
	row("sha256", m.SHA256)
	row("cache-control", m.CacheControl)
	row("content-disposition", m.ContentDisposition)
	row("visibility", string(m.Visibility))
	for _, k := range sortedKeys(m.Metadata) {
		row("meta."+k, m.Metadata[k])
	}
	tw.Flush()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func storagePut(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	ct := fl.String("content-type", "", "Content-Type (default: detected)")
	cc := fl.String("cache-control", "", "Cache-Control")
	vis := fl.String("visibility", "", "public or private")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 2 {
		return usageErr(e, "put <key> <local-file|-> [--disk <name>] [--content-type <t>] [--cache-control <v>] [--visibility public|private] [--json]")
	}
	if *vis != "" && *vis != "public" && *vis != "private" {
		return 2, errors.New("--visibility must be public or private")
	}
	key, src := fl.Arg(0), fl.Arg(1)
	if _, err := storage.ValidateKey(key); err != nil {
		return 1, storageErr(err, *e.diskFlag, key)
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	var in io.Reader = e.stdin
	if src != "-" {
		f, err := os.Open(src)
		if err != nil {
			return 1, err
		}
		defer f.Close()
		in = f
	}
	m, err := storage.PutWithOptions(ctx, st, key, in, storage.PutOptions{ContentType: *ct, CacheControl: *cc, Visibility: storage.Visibility(*vis)})
	if err != nil {
		return 1, storageErr(err, disk, key)
	}
	if m.Key == "" {
		m.Key = key
	}
	if *e.jsonFlag {
		return 0, e.printJSON(map[string]any{"disk": disk, "meta": m})
	}
	fmt.Fprintf(e.stdout, "put %s:%s (%d bytes, %s)\n", disk, m.Key, m.Size, m.ContentType)
	return 0, nil
}

func storageGet(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() < 1 || fl.NArg() > 2 {
		return usageErr(e, "get <key> [dest-file|-] [--disk <name>]")
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	rc, err := st.Open(ctx, fl.Arg(0))
	if err != nil {
		return 1, storageErr(err, disk, fl.Arg(0))
	}
	defer rc.Close()
	dest := fl.Arg(1)
	if dest == "" || dest == "-" {
		_, err = io.Copy(e.stdout, rc)
		return 0, err
	}
	f, err := os.Create(dest)
	if err != nil {
		return 1, err
	}
	n, err := io.Copy(f, rc)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dest)
		return 1, err
	}
	fmt.Fprintf(e.stderr, "wrote %s (%d bytes)\n", dest, n)
	return 0, nil
}

func storageRm(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	byPrefix := fl.Bool("prefix", false, "treat each argument as a key prefix and remove everything under it")
	if err := fl.Parse(interspersed(args, "json", "prefix")); err != nil || fl.NArg() < 1 {
		return usageErr(e, "rm <key...> [--disk <name>] [--prefix] [--json]")
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	out := map[string]any{"disk": disk}
	if *byPrefix {
		total := 0
		for _, p := range fl.Args() {
			if p == "" {
				return 2, errors.New("refusing to remove every object: give a non-empty prefix")
			}
			n, err := storage.DeletePrefix(ctx, st, p)
			total += n
			if err != nil {
				return 1, fmt.Errorf("after removing %d objects: %w", total, storageErr(err, disk, p))
			}
		}
		out["prefixes"], out["deleted"] = fl.Args(), total
		if *e.jsonFlag {
			return 0, e.printJSON(out)
		}
		fmt.Fprintf(e.stdout, "removed %d objects from %s\n", total, disk)
		return 0, nil
	}
	var found, missing []string
	for _, k := range fl.Args() {
		if _, err := st.Stat(ctx, k); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				missing = append(missing, k)
				continue
			}
			return 1, storageErr(err, disk, k)
		}
		found = append(found, k)
	}
	if err := storage.DeleteMany(ctx, st, found); err != nil {
		return 1, storageErr(err, disk, strings.Join(found, ", "))
	}
	if found == nil {
		found = []string{}
	}
	if missing == nil {
		missing = []string{}
	}
	out["deleted"], out["missing"] = found, missing
	if *e.jsonFlag {
		return 0, e.printJSON(out)
	}
	for _, k := range found {
		fmt.Fprintf(e.stdout, "removed %s:%s\n", disk, k)
	}
	for _, k := range missing {
		fmt.Fprintf(e.stdout, "not found %s:%s\n", disk, k)
	}
	return 0, nil
}

func storageSign(ctx context.Context, e *storageEnv, args []string) (int, error) {
	fl := e.flags()
	ttl := fl.Duration("ttl", 15*time.Minute, "how long the URL is valid")
	method := fl.String("method", "GET", "GET for a download URL, PUT for an upload URL")
	ct := fl.String("content-type", "", "PUT only: the only Content-Type the upload may use")
	maxSize := fl.String("max-size", "", "PUT only: the largest upload, such as 5MiB")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() != 1 {
		return usageErr(e, "sign <key> [--disk <name>] [--ttl 15m] [--method GET|PUT] [--content-type <t>] [--max-size <bytes>] [--json]")
	}
	if *ttl <= 0 {
		return 2, errors.New("--ttl must be positive")
	}
	key := fl.Arg(0)
	if _, err := storage.ValidateKey(key); err != nil {
		return 1, storageErr(err, *e.diskFlag, key)
	}
	st, disk, err := e.open()
	if err != nil {
		return 1, err
	}
	out := map[string]any{"disk": disk, "key": key, "ttl_seconds": int64(*ttl / time.Second)}
	switch strings.ToUpper(*method) {
	case http.MethodGet:
		if *ct != "" || *maxSize != "" {
			return 2, errors.New("--content-type and --max-size apply to --method PUT")
		}
		if _, err := st.Stat(ctx, key); err != nil {
			return 1, storageErr(err, disk, key)
		}
		u, err := st.SignedURL(ctx, key, *ttl)
		if err != nil {
			return 1, signErr(disk, key, st, err)
		}
		out["method"], out["url"] = http.MethodGet, u
	case http.MethodPut:
		up, ok := st.(storage.UploadSigner)
		if !ok {
			return 1, fmt.Errorf("disk %q (%s) cannot sign uploads", disk, st.Describe().Provider)
		}
		var max int64
		if *maxSize != "" {
			b, err := config.ParseBytes(*maxSize)
			if err != nil || b < 0 {
				return 2, fmt.Errorf("--max-size %q: want a size such as 5MiB", *maxSize)
			}
			max = int64(b)
		}
		pu, err := up.PresignPut(ctx, key, storage.UploadSignOptions{Expires: *ttl, ContentType: *ct, MaxSize: max})
		if err != nil {
			return 1, signErr(disk, key, st, err)
		}
		out["method"], out["url"], out["expires"] = http.MethodPut, pu.URL, pu.Expires.UTC().Format(time.RFC3339)
		if len(pu.Headers) > 0 {
			out["headers"] = pu.Headers
		}
	default:
		return 2, errors.New("--method must be GET or PUT")
	}
	if *e.jsonFlag {
		return 0, e.printJSON(out)
	}
	fmt.Fprintln(e.stdout, out["url"])
	if h, ok := out["headers"].(map[string]string); ok {
		for _, k := range sortedKeys(h) {
			fmt.Fprintf(e.stderr, "send header %s: %s\n", k, h[k])
		}
	}
	return 0, nil
}

func signErr(disk, key string, st storage.Store, err error) error {
	if errors.Is(err, storage.ErrUnsupported) {
		return &ax.ToolError{Code: "unsupported", Message: fmt.Sprintf("disk %q (%s) cannot sign URLs", disk, st.Describe().Provider), Hint: "give a local disk a signing_secret, or use an s3 disk"}
	}
	return storageErr(err, disk, key)
}
