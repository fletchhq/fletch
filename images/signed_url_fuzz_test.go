package images

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func FuzzVerifySignedURL(f *testing.F) {
	key := []byte("fuzz-signing-key")
	svc := New(WithSignedTransforms(key), WithPresets(testPresets...), WithMaxPixels(1_000_000)).(*local)

	type valid struct {
		ref Ref
		op  Op
	}
	valids := []valid{
		{Stored("u/a b.jpg"), Op{Width: 640, Height: 480, Fit: Cover, Format: WebP, Quality: 80}},
		{Static("img/hero.jpg"), Op{Width: 100}},
		{Remote("https://example.com/a.png?x=1&sig=2"), Op{Height: 50, Format: PNG}},
		{Stored("../../etc/passwd"), Op{Width: 10, Height: 10}},
		{Stored("é/日本.png"), Op{Width: 1, Height: 1, Quality: 100}},
	}
	for _, v := range valids {
		u, err := svc.URL(context.Background(), v.ref, v.op)
		if err != nil {
			f.Fatal(err)
		}
		rest, query, _ := strings.Cut(strings.TrimPrefix(u, urlPrefix), "?")
		f.Add(rest, query, uint(0))
		f.Add(rest, query, uint(1))
		f.Add(rest, query, uint(len(query)-1))
		f.Add(rest, query, uint(len(rest)+len(query)-3))
	}
	sig := strings.Repeat("0", 64)
	for _, s := range [][3]string{
		{"stored/x.png", "w=10&sig=" + sig, ""},
		{"stored/x.png", "w=10", ""},
		{"stored/x.png", "w=10&sig=", ""},
		{"stored/x.png", "w=10&sig=zz&sig=" + sig, ""},
		{"stored/x.png", "w=10&w=20&sig=" + sig, ""},
		{"stored/x.png", "w=-1&h=-1&sig=" + sig, ""},
		{"stored/x.png", "w=99999999999999999999&sig=" + sig, ""},
		{"stored/x.png", "w=1&h=1&q=101&sig=" + strings.ToUpper(sig), ""},
		{"stored/x.png", "w=1&fit=%00&fmt=%ff&sig=" + sig, ""},
		{"stored/x.png", "w=1;h=2&%zz&sig=" + sig, ""},
		{"stored/..%2F..%2Fx", "w=1&sig=" + sig, ""},
		{"stored/%2e%2e/%2e%2e/x", "w=1&sig=" + sig, ""},
		{"stored/", "w=1&sig=" + sig, ""},
		{"stored", "w=1&sig=" + sig, ""},
		{"", "", ""},
		{"nope/x", "w=1&sig=" + sig, ""},
		{"p/avatar/48/webp/stored/x.png", "", ""},
		{"p/avatar/48/webp/stored/%zz", "", ""},
		{"p/%zz/1/png/static/x", "", ""},
		{"p//////", "", ""},
		{"stored/" + strings.Repeat("a", 1<<16), "w=1&sig=" + sig, ""},
		{"stored/x", "w=1&sig=" + strings.Repeat("ab", 1<<15), ""},
		{"stored/x", strings.Repeat("a=b&", 1<<14), ""},
	} {
		f.Add(s[0], s[1], uint(0))
	}

	h := svc.Handler()

	f.Fuzz(func(t *testing.T, rest, rawQuery string, flip uint) {
		if len(rest)+len(rawQuery) > 256<<10 {
			t.Skip()
		}

		if q, err := url.ParseQuery(rawQuery); err == nil {
			ref, op, err := svc.parseSigned(rest, q)
			if err == nil {
				want, uerr := svc.URL(context.Background(), ref, op)
				if uerr != nil {
					t.Fatalf("accepted %q?%q but cannot re-sign it: %v", rest, rawQuery, uerr)
				}
				wantQ := want[strings.IndexByte(want, '?')+1:]
				wv, _ := url.ParseQuery(wantQ)
				if !macEqual(wv.Get("sig"), q.Get("sig")) {
					t.Fatalf("accepted %q?%q with signature %q, want %q", rest, rawQuery, q.Get("sig"), wv.Get("sig"))
				}
			}
		}

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL = &url.URL{Path: "/_fletch/img/" + rest, RawQuery: rawQuery}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("served 200 for %q?%q with no stored original", rest, rawQuery)
		}

		for _, v := range valids {
			u, err := svc.URL(context.Background(), v.ref, v.op)
			if err != nil {
				t.Fatal(err)
			}
			vrest, vquery, _ := strings.Cut(strings.TrimPrefix(u, urlPrefix), "?")
			vq, _ := url.ParseQuery(vquery)
			ref, op, err := svc.parseSigned(vrest, vq)
			if err != nil || ref != v.ref || op != v.op {
				t.Fatalf("valid URL rejected or altered: %v %v %v", ref, op, err)
			}

			full := vrest + "?" + vquery
			i := int(flip % uint(len(full)))
			b := []byte(full)
			b[i] ^= 0x01 << (flip / uint(len(full)) % 8)
			trest, tquery, _ := strings.Cut(string(b), "?")
			tq, err := url.ParseQuery(tquery)
			if err != nil {
				continue
			}
			tref, top, err := svc.parseSigned(trest, tq)
			if err == nil && (tref != v.ref || top != v.op) {
				t.Fatalf("tampered URL accepted as a different transform: %q -> %v %v", string(b), tref, top)
			}
		}
	})
}

func macEqual(a, b string) bool {
	return strings.EqualFold(a, b)
}
