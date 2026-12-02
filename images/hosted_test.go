package images_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/images"
)

type hostedCase struct {
	name     string
	secrets  [][]byte
	new      func(signed bool, opts ...images.Option) images.Service
	ref      images.Ref
	formats  bool
	remote   bool
	provider string
}

var hostedCases = []hostedCase{
	{
		name:    "imgproxy",
		secrets: [][]byte{[]byte("imgproxy-key-0123456789"), []byte("imgproxy-salt-0123456789")},
		new: func(signed bool, opts ...images.Option) images.Service {
			opts = append([]images.Option{images.WithOriginURL(images.KindStatic, "https://app.example.com/assets"), images.WithOriginURL(images.KindStored, "s3://uploads")}, opts...)
			if !signed {
				return images.Imgproxy("https://imgproxy.example.com", nil, nil, opts...)
			}
			return images.Imgproxy("https://imgproxy.example.com", []byte("imgproxy-key-0123456789"), []byte("imgproxy-salt-0123456789"), opts...)
		},
		ref: images.Static("img/photo.png"), formats: true, remote: true, provider: "images.imgproxy",
	},
	{
		name:    "cloudinary",
		secrets: [][]byte{[]byte("cloudinary-api-secret-0123456789")},
		new: func(signed bool, opts ...images.Option) images.Service {
			opts = append([]images.Option{images.WithOriginURL(images.KindStatic, "https://app.example.com/assets")}, opts...)
			if !signed {
				return images.Cloudinary("demo", nil, opts...)
			}
			return images.Cloudinary("demo", []byte("cloudinary-api-secret-0123456789"), opts...)
		},
		ref: images.Static("img/photo.png"), formats: true, remote: true, provider: "images.cloudinary",
	},
	{
		name:    "cloudflare",
		secrets: [][]byte{[]byte("cloudflare-signing-key-0123456789")},
		new: func(signed bool, opts ...images.Option) images.Service {
			if !signed {
				return images.CloudflareImages("acct-hash", nil, opts...)
			}
			return images.CloudflareImages("acct-hash", []byte("cloudflare-signing-key-0123456789"), opts...)
		},
		ref: images.Static("img/photo.png"), provider: "images.cloudflare",
	},
}

type failTransport struct{ t *testing.T }

func (f failTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.t.Errorf("hosted service made a request to %s", r.URL)
	return nil, errors.New("no network in this test")
}

var hostedPresets = []images.Preset{
	{Name: "card", Widths: []int{100, 200}, Aspect: images.Ratio(4, 3), Formats: []images.Format{images.WebP, images.JPEG}, Placeholder: images.Blur},
	{Name: "plain", Widths: []int{320, 640}},
}

func TestHostedContract(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = failTransport{t}
	defer func() { http.DefaultTransport = old }()
	ctx := context.Background()

	for _, hc := range hostedCases {
		t.Run(hc.name, func(t *testing.T) {
			allow := true
			authz := images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error {
				if !allow {
					return errors.New("denied")
				}
				return nil
			}))
			svc := hc.new(true, images.WithPresets(hostedPresets...), authz)

			t.Run("Picture", func(t *testing.T) {
				pic, err := svc.Picture(ctx, hc.ref, "card")
				if err != nil {
					t.Fatal(err)
				}
				if pic.Width != 200 || pic.Height != 150 {
					t.Errorf("size = %dx%d, want 200x150", pic.Width, pic.Height)
				}
				srcsets := []string{pic.Srcset}
				if hc.formats {
					if len(pic.Sources) != 1 || pic.Sources[0].Type != "image/webp" || pic.Type != "image/jpeg" {
						t.Fatalf("formats: sources %+v, type %q", pic.Sources, pic.Type)
					}
					srcsets = append(srcsets, pic.Sources[0].Srcset)
				} else if len(pic.Sources) != 0 || pic.Type != "" {
					t.Fatalf("negotiating provider: sources %+v, type %q", pic.Sources, pic.Type)
				}
				seen := map[string]bool{}
				for _, set := range srcsets {
					entries := strings.Split(set, ", ")
					if len(entries) != 2 || !strings.HasSuffix(entries[0], " 100w") || !strings.HasSuffix(entries[1], " 200w") {
						t.Fatalf("srcset = %q", set)
					}
					for _, e := range entries {
						u, _, _ := strings.Cut(e, " ")
						if !strings.HasPrefix(u, "https://") || seen[u] {
							t.Errorf("srcset URL %q is not a new https URL", u)
						}
						seen[u] = true
					}
				}
				if !strings.Contains(pic.Srcset, pic.Src) {
					t.Errorf("Src %q is not in the fallback srcset", pic.Src)
				}
				if !strings.HasPrefix(pic.Placeholder, "https://") || seen[pic.Placeholder] {
					t.Errorf("Placeholder = %q", pic.Placeholder)
				}
				again, _ := svc.Picture(ctx, hc.ref, "card")
				if again.Srcset != pic.Srcset || again.Placeholder != pic.Placeholder {
					t.Error("Picture is not deterministic")
				}
				plain, err := svc.Picture(ctx, hc.ref, "plain")
				if err != nil {
					t.Fatal(err)
				}
				if len(plain.Sources) != 0 || plain.Type != "" || plain.Width != 640 || plain.Height != 0 || plain.Placeholder != "" {
					t.Errorf("preset without formats or aspect = %+v", plain)
				}
				if _, err := svc.Picture(ctx, hc.ref, "nope"); !errors.Is(err, images.ErrUnknownPreset) {
					t.Errorf("unknown preset: err = %v", err)
				}
				if _, err := svc.Picture(ctx, images.Static("../etc/passwd"), "card"); err == nil {
					t.Error("a key with .. was accepted")
				}
			})

			t.Run("Stored", func(t *testing.T) {
				ref := images.Stored("u/1.png")
				noAuth := hc.new(true, images.WithPresets(hostedPresets...))
				if _, err := noAuth.Picture(ctx, ref, "card"); !errors.Is(err, images.ErrNoAuthorizer) {
					t.Errorf("Picture without Authorizer: err = %v", err)
				}
				if _, err := noAuth.URL(ctx, ref, images.Op{Width: 10}); !errors.Is(err, images.ErrNoAuthorizer) {
					t.Errorf("URL without Authorizer: err = %v", err)
				}
				allow = false
				_, perr := svc.Picture(ctx, ref, "card")
				_, uerr := svc.URL(ctx, ref, images.Op{Width: 10})
				allow = true
				if perr == nil || uerr == nil {
					t.Errorf("denied stored ref: Picture err = %v, URL err = %v", perr, uerr)
				}
				if _, err := svc.Picture(ctx, ref, "card"); err != nil {
					t.Errorf("allowed stored ref: %v", err)
				}
			})

			t.Run("URL", func(t *testing.T) {
				op := images.Op{Width: 120, Height: 90, Fit: images.Cover}
				u, err := svc.URL(ctx, hc.ref, op)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(u, "https://") {
					t.Errorf("URL = %q", u)
				}
				op.Width = 121
				if other, _ := svc.URL(ctx, hc.ref, op); other == u {
					t.Error("different ops gave the same URL")
				}
				for name, bad := range map[string]images.Op{
					"empty":   {},
					"quality": {Width: 10, Quality: 101},
					"pixels":  {Width: 100_000, Height: 100_000},
					"format":  {Width: 10, Format: "bmp"},
				} {
					if _, err := svc.URL(ctx, hc.ref, bad); err == nil {
						t.Errorf("%s op was accepted", name)
					}
				}
				if _, err := svc.URL(ctx, images.Ref{}, images.Op{Width: 10}); err == nil {
					t.Error("empty ref was accepted")
				}
				unsigned := hc.new(false, images.WithPresets(hostedPresets...))
				if _, err := unsigned.URL(ctx, hc.ref, images.Op{Width: 10}); !errors.Is(err, images.ErrUnsigned) {
					t.Errorf("unsigned URL: err = %v", err)
				}
				if _, err := unsigned.Picture(ctx, hc.ref, "card"); err != nil {
					t.Errorf("unsigned Picture: %v", err)
				}
				if unsigned.Describe().SignedTransforms {
					t.Error("unsigned service describes itself as signed")
				}
			})

			t.Run("Remote", func(t *testing.T) {
				ref := images.Remote("https://images.example.com/a.png")
				if _, err := svc.Picture(ctx, ref, "card"); !errors.Is(err, images.ErrNotFound) {
					t.Errorf("remote without WithHostedRemote: err = %v", err)
				}
				local := hc.new(true, images.WithPresets(hostedPresets...), images.WithRemote("https://images.example.com"))
				if _, err := local.Picture(ctx, ref, "card"); !errors.Is(err, images.ErrNotFound) {
					t.Errorf("remote with only WithRemote: Picture err = %v, want ErrNotFound", err)
				}
				if _, err := local.URL(ctx, ref, images.Op{Width: 10}); !errors.Is(err, images.ErrNotFound) {
					t.Errorf("remote with only WithRemote: URL err = %v, want ErrNotFound", err)
				}
				if got := local.Describe().Sources; strings.Contains(strings.Join(got, ","), "remote") {
					t.Errorf("Sources with only WithRemote = %v", got)
				}
				on := hc.new(true, images.WithPresets(hostedPresets...), images.WithHostedRemote("https://images.example.com", "http://plain.example.com"))
				_, err := on.Picture(ctx, ref, "card")
				if !hc.remote {
					if !errors.Is(err, images.ErrNotFound) {
						t.Errorf("remote on a provider without remote: err = %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("allowed remote: %v", err)
				}
				for _, bad := range []string{"https://evil.example.com/a.png", "http://images.example.com/a.png", "https://u:p@images.example.com/a.png", "http://plain.example.com/a.png"} {
					if _, err := on.Picture(ctx, images.Remote(bad), "card"); !errors.Is(err, images.ErrForbiddenOrigin) {
						t.Errorf("%s: err = %v, want ErrForbiddenOrigin", bad, err)
					}
				}
				if got := on.Describe().Sources; !strings.Contains(strings.Join(got, ","), "remote") {
					t.Errorf("Sources with WithHostedRemote = %v", got)
				}
			})

			t.Run("HandlerAndDescribe", func(t *testing.T) {
				rec := httptest.NewRecorder()
				svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_fletch/img/p/card/100/jpeg/static/img/photo.png", nil))
				if rec.Code != http.StatusNotFound {
					t.Errorf("Handler = %d, want 404", rec.Code)
				}
				d := svc.Describe()
				if d.Provider != hc.provider || !d.SignedTransforms || len(d.Presets) != len(hostedPresets) || d.Store == "" || len(d.Sources) == 0 {
					t.Errorf("Describe() = %+v", d)
				}
				b, _ := json.Marshal(d)
				for _, s := range hc.secrets {
					for _, leak := range []string{string(s), hex.EncodeToString(s), base64.StdEncoding.EncodeToString(s), base64.RawURLEncoding.EncodeToString(s)} {
						if strings.Contains(string(b), leak) {
							t.Fatalf("Describe leaks a secret: %s", b)
						}
					}
				}
			})
		})
	}
}

func TestHostedDescribeRedactsEndpoint(t *testing.T) {
	d := images.Imgproxy("https://user:hunter2@imgproxy.example.com/?token=abc", []byte("k"), []byte("s")).Describe()
	if strings.Contains(d.Store, "hunter2") || strings.Contains(d.Store, "abc") || !strings.Contains(d.Store, "imgproxy.example.com") {
		t.Errorf("Store = %q", d.Store)
	}
}
