package images

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Vectors from docs.imgproxy.net/usage/signing_url and
// cloudinary.com/documentation/delivery_url_signatures.
func TestHostedSignatureVectors(t *testing.T) {
	const docPath = "/rs:fill:300:400:0/g:sm/aHR0cDovL2V4YW1w/bGUuY29tL2ltYWdl/cy9jdXJpb3NpdHku/anBn.png"
	if got := imgproxySign([]byte("secret"), []byte("hello"), docPath); got != "oKfUtW34Dvo2BGQehJFR4Nr0_rIjOtdtzJ3QFsUcXH8" {
		t.Errorf("imgproxy signature = %s", got)
	}
	c := &cloudinary{secret: []byte("abcd")}
	if got := c.signature("c_fill,w_300,h_250/e_grayscale/sample-authenticated.png"); got != "s--iDy_JeBq--" {
		t.Errorf("cloudinary signature = %s", got)
	}
}

func TestImgproxyURL(t *testing.T) {
	svc := Imgproxy("https://imgproxy.test/", []byte("secret"), []byte("hello"), WithHostedRemote("https://example.com"))
	got, err := svc.URL(context.Background(), Remote("https://example.com/images/curiosity.jpg"), Op{Width: 300, Height: 400, Fit: Cover, Format: PNG})
	if err != nil {
		t.Fatal(err)
	}
	want := "https://imgproxy.test/6tH3CcLIIm1j5xPy0xpw3zHseV46nFfbIN7VZaxUcRc/rs:fill:300:400:1/aHR0cHM6Ly9leGFtcGxlLmNvbS9pbWFnZXMvY3VyaW9zaXR5LmpwZw.png"
	if got != want {
		t.Errorf("URL =\n %s\nwant\n %s", got, want)
	}
	p := svc.(*hosted).provider.(*imgproxy)
	for _, tt := range []struct {
		tr   transform
		want string
	}{
		{transform{op: Op{Width: 100, Fit: Within}}, "/rs:fit:100:0:0/"},
		{transform{op: Op{Width: 100, Height: 50, Fit: Contain, Quality: 80}}, "/rs:fit:100:50:1/q:80/"},
		{transform{op: Op{Width: 100, Fit: Cover}}, "/rs:fit:100:0:0/"},
		{transform{op: Op{Width: 16, Fit: Within}, blur: true, named: "card"}, "/pr:card/rs:fit:16:0:0/bl:2/"},
	} {
		if u := p.url("s3://b/k", tt.tr); !strings.Contains(u, tt.want) {
			t.Errorf("%+v: %s, want %s in it", tt.tr, u, tt.want)
		}
	}
	unsigned := Imgproxy("https://imgproxy.test", nil, nil).(*hosted).provider.(*imgproxy)
	if u := unsigned.url("s3://b/k", transform{op: Op{Width: 10}}); !strings.Contains(u, "https://imgproxy.test/insecure/rs:") {
		t.Errorf("unsigned URL = %s", u)
	}
}

func TestCloudinaryURL(t *testing.T) {
	op := Op{Width: 300, Height: 250, Fit: Cover, Format: JPEG}
	ref := Stored("folder/sample image.jpg")
	allow := WithAuthorizer(AuthorizerFunc(func(context.Context, Ref) error { return nil }))
	for name, tt := range map[string]struct {
		svc  Service
		want string
	}{
		"sha1":   {Cloudinary("demo", []byte("abcd"), allow), "https://res.cloudinary.com/demo/image/upload/s--_GOowO-Z--/c_fill,f_jpg,h_250,q_auto,w_300/folder/sample%20image.jpg"},
		"sha256": {Cloudinary("demo", []byte("abcd"), allow, WithSHA256Signatures()), "https://res.cloudinary.com/demo/image/upload/s--uk-tGAGy--/c_fill,f_jpg,h_250,q_auto,w_300/folder/sample%20image.jpg"},
	} {
		got, err := tt.svc.URL(context.Background(), ref, op)
		if err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("%s: URL =\n %s\nwant\n %s", name, got, tt.want)
		}
	}
	fetch := Cloudinary("demo", nil, WithOriginURL(KindStatic, "https://app.example.com/assets/"), WithDeliveryURL("https://img.example.com/"))
	pic, err := fetch.Picture(context.Background(), Static("img/a b.png"), "p")
	if err == nil {
		t.Fatalf("unknown preset: %+v", pic)
	}
	p := fetch.(*hosted).provider.(*cloudinary)
	src, err := p.source(Static("img/a b.png"))
	if err != nil {
		t.Fatal(err)
	}
	if u := p.url(src, transform{op: Op{Width: 64, Fit: Within}}); u != "https://img.example.com/demo/image/fetch/c_limit,f_auto,q_auto,w_64/https://app.example.com/assets/img/a%2520b.png" {
		t.Errorf("fetch URL = %s", u)
	}
}

func TestCloudflareURL(t *testing.T) {
	now := time.Unix(1_000_000_000, 0)
	svc := CloudflareImages("hash123", []byte("cfkey"), WithURLExpiry(time.Hour), WithAuthorizer(AuthorizerFunc(func(context.Context, Ref) error { return nil })))
	svc.(*hosted).provider.(*cloudflareImages).cfg.hosted.now = func() time.Time { return now }
	op := Op{Width: 400, Height: 300, Fit: Cover, Quality: 75}
	got, err := svc.URL(context.Background(), Stored("folder/img 1"), op)
	if err != nil {
		t.Fatal(err)
	}
	want := "https://imagedelivery.net/hash123/folder/img%201/w=400,h=300,fit=cover,q=75?exp=1000004400&sig=3eedae0999d24d18bb4a146d9796b111298d1b1346e79d15004cc68a1ddd01f6"
	if got != want {
		t.Errorf("URL =\n %s\nwant\n %s", got, want)
	}

	for _, d := range []time.Duration{0, 10 * time.Minute, 59 * time.Minute} {
		exp := cloudflareExpiry(now.Add(d), time.Hour)
		if left := time.Unix(exp, 0).Sub(now.Add(d)); left < time.Hour || left >= 2*time.Hour {
			t.Errorf("at +%v the URL is valid for %v, want [1h, 2h)", d, left)
		}
	}
	start := now.Truncate(time.Hour)
	if cloudflareExpiry(start, time.Hour) != cloudflareExpiry(start.Add(59*time.Minute), time.Hour) {
		t.Error("URLs built 30 minutes apart in one window differ")
	}
	if got := cloudflareExpiry(now, 0); got-now.Unix() < int64(defaultURLExpiry/time.Second) {
		t.Errorf("default expiry is %ds away", got-now.Unix())
	}
	named := svc.(*hosted).provider.(*cloudflareImages).url("id", transform{named: "thumb200"})
	if !strings.Contains(named, "/hash123/id/thumb200?exp=") {
		t.Errorf("named variant URL = %s", named)
	}
}
