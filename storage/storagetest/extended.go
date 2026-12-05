package storagetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
)

// RunExtendedSuite exercises the optional interfaces (Lister, Copier,
// BatchDeleter, RangeReader, OptionPutter, MetaStatter), which a store
// must implement natively. Each subtest gets a fresh store from newStore.
func RunExtendedSuite(t *testing.T, newStore func(*testing.T) storage.Store) {
	t.Helper()

	ctx := context.Background()
	put := func(t *testing.T, s storage.Store, key, body string) {
		t.Helper()
		if err := s.Put(ctx, key, strings.NewReader(body)); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	read := func(t *testing.T, rc io.ReadCloser) string {
		t.Helper()
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	listAll := func(t *testing.T, s storage.Store, prefix string, opts storage.ListOptions) (keys, prefixes []string, pages int) {
		t.Helper()
		for {
			page, err := storage.List(ctx, s, prefix, opts)
			if err != nil {
				t.Fatalf("List(%q): %v", prefix, err)
			}
			pages++
			for _, o := range page.Objects {
				keys = append(keys, o.Key)
			}
			prefixes = append(prefixes, page.Prefixes...)
			if page.NextCursor == "" {
				return keys, prefixes, pages
			}
			if pages > 100 {
				t.Fatal("List never ends")
			}
			opts.Cursor = page.NextCursor
		}
	}

	t.Run("NativeCapabilities", func(t *testing.T) {
		caps := storage.Capabilities(newStore(t))
		for _, c := range []string{storage.CapList, storage.CapCopy, storage.CapBatchDelete, storage.CapRange, storage.CapOptions, storage.CapMeta} {
			if !slices.Contains(caps, c) {
				t.Errorf("missing capability %q (have %v)", c, caps)
			}
		}
	})

	t.Run("PutWithOptionsAndStatMeta", func(t *testing.T) {
		s := newStore(t)
		body := "%PDF-1.4 fake"
		opts := storage.PutOptions{
			ContentType:        "application/pdf",
			CacheControl:       "private, max-age=60",
			ContentDisposition: `attachment; filename="report.pdf"`,
			Visibility:         storage.VisibilityPrivate,
			Metadata:           map[string]string{"owner": "u1", "kind": "report"},
		}
		got, err := storage.PutWithOptions(ctx, s, "docs/report.pdf", strings.NewReader(body), opts)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		for name, m := range map[string]storage.ObjectMeta{"put": got, "stat": mustStatMeta(t, s, "docs/report.pdf")} {
			if m.Key != "docs/report.pdf" || m.Size != int64(len(body)) {
				t.Errorf("%s: key/size = %q/%d", name, m.Key, m.Size)
			}
			if m.ContentType != opts.ContentType || m.CacheControl != opts.CacheControl || m.ContentDisposition != opts.ContentDisposition {
				t.Errorf("%s: headers = %+v", name, m)
			}
			if m.Metadata["owner"] != "u1" || m.Metadata["kind"] != "report" || len(m.Metadata) != 2 {
				t.Errorf("%s: metadata = %v", name, m.Metadata)
			}
			if m.ETag == "" || !strings.HasPrefix(m.ETag, `"`) {
				t.Errorf("%s: ETag = %q", name, m.ETag)
			}
			if m.SHA256 != "" && m.SHA256 != hex.EncodeToString(sum[:]) {
				t.Errorf("%s: SHA256 = %q", name, m.SHA256)
			}
		}
		if _, err := storage.StatMeta(ctx, s, "docs/missing"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("missing StatMeta err = %v", err)
		}
	})

	t.Run("ContentTypeDetection", func(t *testing.T) {
		s := newStore(t)
		png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 32)...)
		cases := map[string][]byte{"img/no-ext": png, "styles/site.css": []byte("body{color:red}")}
		for key, body := range cases {
			if _, err := storage.PutWithOptions(ctx, s, key, bytes.NewReader(body), storage.PutOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if ct := mustStatMeta(t, s, "img/no-ext").ContentType; ct != "image/png" {
			t.Errorf("sniffed type = %q", ct)
		}
		if ct := mustStatMeta(t, s, "styles/site.css").ContentType; !strings.HasPrefix(ct, "text/css") {
			t.Errorf("extension type = %q", ct)
		}
	})

	t.Run("ListPrefixAndDelimiter", func(t *testing.T) {
		s := newStore(t)
		for _, k := range []string{"a/1", "a/2", "a/b/3", "a/c/4", "b/5", "a.txt"} {
			put(t, s, k, "x")
		}
		keys, prefixes, _ := listAll(t, s, "a/", storage.ListOptions{})
		if strings.Join(keys, ",") != "a/1,a/2,a/b/3,a/c/4" || len(prefixes) != 0 {
			t.Errorf("flat = %v %v", keys, prefixes)
		}
		keys, prefixes, _ = listAll(t, s, "a/", storage.ListOptions{Delimiter: "/"})
		if strings.Join(keys, ",") != "a/1,a/2" || strings.Join(prefixes, ",") != "a/b/,a/c/" {
			t.Errorf("delimited = %v %v", keys, prefixes)
		}
		keys, prefixes, _ = listAll(t, s, "", storage.ListOptions{Delimiter: "/"})
		if strings.Join(keys, ",") != "a.txt" || strings.Join(prefixes, ",") != "a/,b/" {
			t.Errorf("root = %v %v", keys, prefixes)
		}
		keys, _, _ = listAll(t, s, "zzz/", storage.ListOptions{})
		if len(keys) != 0 {
			t.Errorf("empty prefix listed %v", keys)
		}
		page, err := storage.List(ctx, s, "a/1", storage.ListOptions{})
		if err != nil || len(page.Objects) != 1 || page.Objects[0].Size != 1 {
			t.Errorf("exact = %+v %v", page, err)
		}
	})

	t.Run("ListPagination", func(t *testing.T) {
		s := newStore(t)
		var want []string
		for i := range 5 {
			k := fmt.Sprintf("p/%d", i)
			want = append(want, k)
			put(t, s, k, "x")
		}
		put(t, s, "p/sub/a", "x")
		put(t, s, "p/sub/b", "x")
		keys, _, pages := listAll(t, s, "p/", storage.ListOptions{Limit: 2})
		if strings.Join(keys, ",") != strings.Join(append(want, "p/sub/a", "p/sub/b"), ",") || pages != 4 {
			t.Errorf("paged = %v in %d pages", keys, pages)
		}
		keys, prefixes, pages := listAll(t, s, "p/", storage.ListOptions{Limit: 2, Delimiter: "/"})
		if strings.Join(keys, ",") != strings.Join(want, ",") || strings.Join(prefixes, ",") != "p/sub/" || pages != 3 {
			t.Errorf("paged delimited = %v %v in %d pages", keys, prefixes, pages)
		}
	})

	t.Run("CopyAndMove", func(t *testing.T) {
		s := newStore(t)
		if _, err := storage.PutWithOptions(ctx, s, "src/a.bin", strings.NewReader("payload"), storage.PutOptions{ContentType: "application/x-test", Metadata: map[string]string{"owner": "u1"}}); err != nil {
			t.Fatal(err)
		}
		if err := storage.Copy(ctx, s, "src/a.bin", "dst/b.bin"); err != nil {
			t.Fatal(err)
		}
		rc, err := s.Open(ctx, "dst/b.bin")
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, rc); got != "payload" {
			t.Errorf("copy = %q", got)
		}
		m := mustStatMeta(t, s, "dst/b.bin")
		if m.ContentType != "application/x-test" || m.Metadata["owner"] != "u1" {
			t.Errorf("copy lost metadata: %+v", m)
		}
		mustStatMeta(t, s, "src/a.bin")
		if err := storage.Move(ctx, s, "dst/b.bin", "moved/c.bin"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Stat(ctx, "dst/b.bin"); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("move left source: %v", err)
		}
		mustStatMeta(t, s, "moved/c.bin")
		if err := storage.Copy(ctx, s, "src/missing", "x"); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("copy of missing err = %v", err)
		}
		if err := storage.Copy(ctx, s, "src/a.bin", "../escape"); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("copy to bad key err = %v", err)
		}
	})

	t.Run("DeleteManyAndPrefix", func(t *testing.T) {
		s := newStore(t)
		for _, k := range []string{"d/1", "d/2", "d/3", "d/x/4", "keep/5"} {
			put(t, s, k, "x")
		}
		if err := storage.DeleteMany(ctx, s, []string{"d/1", "d/2", "d/never"}); err != nil {
			t.Fatal(err)
		}
		keys, _, _ := listAll(t, s, "", storage.ListOptions{})
		if strings.Join(keys, ",") != "d/3,d/x/4,keep/5" {
			t.Errorf("after DeleteMany = %v", keys)
		}
		n, err := storage.DeletePrefix(ctx, s, "d/")
		if err != nil || n != 2 {
			t.Errorf("DeletePrefix = %d, %v", n, err)
		}
		keys, _, _ = listAll(t, s, "", storage.ListOptions{})
		if strings.Join(keys, ",") != "keep/5" {
			t.Errorf("after DeletePrefix = %v", keys)
		}
		if _, err := storage.DeletePrefix(ctx, s, ""); err == nil {
			t.Error("DeletePrefix of the whole store accepted")
		}
		if err := storage.DeleteMany(ctx, s, []string{"keep/5", "../x"}); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("bad key err = %v", err)
		}
	})

	t.Run("OpenRange", func(t *testing.T) {
		s := newStore(t)
		put(t, s, "r/digits", "0123456789")
		cases := []struct {
			off, n int64
			want   string
		}{{2, 3, "234"}, {7, 0, "789"}, {0, 0, "0123456789"}, {9, 100, "9"}, {0, 1, "0"}}
		for _, c := range cases {
			rc, meta, err := storage.OpenRange(ctx, s, "r/digits", c.off, c.n)
			if err != nil {
				t.Fatalf("OpenRange(%d,%d): %v", c.off, c.n, err)
			}
			if got := read(t, rc); got != c.want {
				t.Errorf("OpenRange(%d,%d) = %q want %q", c.off, c.n, got, c.want)
			}
			if meta.Size != 10 {
				t.Errorf("OpenRange meta size = %d", meta.Size)
			}
		}
		if _, _, err := storage.OpenRange(ctx, s, "r/digits", 20, 1); !errors.Is(err, storage.ErrInvalidRange) {
			t.Errorf("past end err = %v", err)
		}
		if _, _, err := storage.OpenRange(ctx, s, "r/missing", 0, 1); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("missing err = %v", err)
		}
		put(t, s, "r/empty", "")
		rc, _, err := storage.OpenRange(ctx, s, "r/empty", 0, 0)
		if err != nil {
			t.Fatalf("empty object: %v", err)
		}
		if got := read(t, rc); got != "" {
			t.Errorf("empty = %q", got)
		}
	})
}

func mustStatMeta(t *testing.T, s storage.Store, key string) storage.ObjectMeta {
	t.Helper()
	m, err := storage.StatMeta(context.Background(), s, key)
	if err != nil {
		t.Fatalf("StatMeta(%q): %v", key, err)
	}
	return m
}
