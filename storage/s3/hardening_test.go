package s3

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
)

func TestCopyRequiresCopyObjectResult(t *testing.T) {
	for name, c := range map[string]struct {
		body   string
		length int
		ok     bool
	}{
		"valid":              {body: `<CopyObjectResult><ETag>"abc"</ETag><LastModified>2026-01-02T03:04:05Z</LastModified></CopyObjectResult>`, ok: true},
		"truncated":          {body: `<CopyObjectResult><ETag>"ab`, length: 500},
		"malformed":          {body: `<CopyObjectResult><ETag>"abc"</ETag>`},
		"embedded error":     {body: `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>late failure</Message></Error>`},
		"empty body":         {body: ``},
		"no etag":            {body: `<CopyObjectResult></CopyObjectResult>`},
		"other document":     {body: `<Something><ETag>"abc"</ETag></Something>`},
		"trailing broken":    {body: `<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult><broken`},
		"trailing element":   {body: `<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult><Error/>`},
		"last modified only": {body: `<CopyObjectResult><LastModified>not-a-date</LastModified></CopyObjectResult>`},
		"empty etag":         {body: `<CopyObjectResult><ETag>""</ETag></CopyObjectResult>`},
		"leading text":       {body: `garbage<CopyObjectResult><ETag>"abc"</ETag></CopyObjectResult>`},
		"trailing space":     {body: "<?xml version=\"1.0\"?>\n<CopyObjectResult><ETag>\"abc\"</ETag></CopyObjectResult>\n", ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			var deletes int
			s := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodHead:
					w.Header().Set("Content-Length", "2")
				case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
					if c.length > 0 {
						w.Header().Set("Content-Length", fmt.Sprint(c.length))
					}
					fmt.Fprint(w, c.body)
				case r.Method == http.MethodDelete:
					deletes++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
			})
			err := storage.Move(context.Background(), s, "src.txt", "dst.txt")
			if c.ok {
				if err != nil || deletes != 1 {
					t.Fatalf("Move = %v, deletes %d", err, deletes)
				}
				return
			}
			if err == nil {
				t.Fatal("unconfirmed copy accepted")
			}
			if deletes != 0 {
				t.Fatalf("source deleted after an unconfirmed copy: %v", err)
			}
		})
	}
}

func TestListDecodesURLEncodedKeys(t *testing.T) {
	_, s := newV2(t, Prefix("t"))
	ctx := context.Background()
	keys := []string{"a&b.txt", "dir <x>/f.txt", "100% sure+plus.txt", "sp ace/é.txt"}
	for _, k := range keys {
		if err := s.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	walk := func(opts storage.ListOptions) (objs, prefixes []string) {
		for {
			page, err := s.List(ctx, "", opts)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range page.Objects {
				objs = append(objs, o.Key)
			}
			prefixes = append(prefixes, page.Prefixes...)
			if page.NextCursor == "" {
				return objs, prefixes
			}
			opts.Cursor = page.NextCursor
		}
	}
	got, _ := walk(storage.ListOptions{})
	want := slices.Clone(keys)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("List = %q, want %q", got, want)
	}
	if _, prefixes := walk(storage.ListOptions{Delimiter: "/"}); !slices.Equal(prefixes, []string{"dir <x>/", "sp ace/"}) {
		t.Fatalf("prefixes = %q", prefixes)
	}
	all, err := s.ListAll(ctx, "")
	if err != nil || len(all) != len(keys) || !slices.ContainsFunc(all, func(o storage.ObjectInfo) bool { return o.Key == "dir <x>/f.txt" }) {
		t.Fatalf("ListAll = %+v %v", all, err)
	}
}

func TestListRequestsURLEncoding(t *testing.T) {
	var query string
	s := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>tok%2B</NextContinuationToken><Contents><Key>a%26b%3Cc+d%25</Key><Size>1</Size></Contents><CommonPrefixes><Prefix>p%2Bq/</Prefix></CommonPrefixes></ListBucketResult>`)
	})
	page, err := s.List(context.Background(), "", storage.ListOptions{Delimiter: "/"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, "encoding-type=url") {
		t.Errorf("query %q lacks encoding-type=url", query)
	}
	if len(page.Objects) != 1 || page.Objects[0].Key != "a&b<c d%" || !slices.Equal(page.Prefixes, []string{"p+q/"}) {
		t.Fatalf("page = %+v", page)
	}
	if page.NextCursor != "tok%2B" {
		t.Fatalf("continuation token was decoded: %q", page.NextCursor)
	}
}
