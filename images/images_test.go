package images

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

var testPresets = []Preset{
	{Name: "avatar", Widths: []int{48, 96, 192}, Aspect: Ratio(1, 1), Fit: Cover, Formats: []Format{WebP, JPEG}},
	{Name: "hero", Widths: []int{640, 960, 1280}, Fit: Within, Formats: []Format{WebP, JPEG}, Placeholder: Blur},
}

func TestRef(t *testing.T) {
	tests := []struct {
		ref  Ref
		kind RefKind
		key  string
		str  string
	}{
		{Static("img/hero.jpg"), KindStatic, "img/hero.jpg", "static:img/hero.jpg"},
		{Stored("u/42/avatar.png"), KindStored, "u/42/avatar.png", "stored:u/42/avatar.png"},
		{Remote("https://example.com/a.png"), KindRemote, "https://example.com/a.png", "remote:https://example.com/a.png"},
	}
	for _, tt := range tests {
		if tt.ref.Kind() != tt.kind || tt.ref.Key() != tt.key || tt.ref.String() != tt.str || tt.ref.IsZero() {
			t.Errorf("%+v: kind=%s key=%s str=%s zero=%v", tt.ref, tt.ref.Kind(), tt.ref.Key(), tt.ref, tt.ref.IsZero())
		}
	}
	if !(Ref{}).IsZero() {
		t.Error("zero Ref must report IsZero")
	}
	a1, a2 := Static("a"), Static("a")
	if a1 != a2 || a1 == Stored("a") {
		t.Error("Ref equality is by kind and key")
	}
}

func TestPresetJSON(t *testing.T) {
	b, err := json.Marshal(testPresets)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"name":"avatar","widths":[48,96,192],"aspect":"1:1","fit":"cover","formats":["webp","jpeg"]},` +
		`{"name":"hero","widths":[640,960,1280],"fit":"within","formats":["webp","jpeg"],"placeholder":"blur"}]`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestNewDefaults(t *testing.T) {
	d := New().Describe()
	want := Description{
		Provider:  "images.local",
		Processor: "images.purego@0.1.0",
		Store:     "disk:data/variants",
		Formats:   []Format{JPEG, PNG},
		Sources:   []string{"static", "stored"},
		MaxPixels: 40_000_000,
	}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("got %+v\nwant %+v", d, want)
	}
	if New().Presets() != nil {
		t.Fatal("Presets() should be nil without WithPresets")
	}
}

func TestOptionsAndDescribe(t *testing.T) {
	svc := New(WithPresets(testPresets...), WithMaxPixels(1_000_000), WithSignedTransforms([]byte("k")))
	d := svc.Describe()
	if !d.SignedTransforms || d.MaxPixels != 1_000_000 || !reflect.DeepEqual(d.Presets, testPresets) {
		t.Fatalf("Describe() = %+v", d)
	}
	if got := New(WithMaxPixels(0)).Describe().MaxPixels; got != 40_000_000 {
		t.Fatalf("MaxPixels(0) = %d", got)
	}

	b, _ := json.Marshal(d)
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"provider", "processor", "store", "formats", "sources", "signed_transforms", "max_pixels", "presets"} {
		if _, ok := back[k]; !ok {
			t.Errorf("Describe JSON lacks %q: %s", k, b)
		}
	}
}

func TestWithPresetsAppendsAndCopies(t *testing.T) {
	input := []Preset{{Name: "a", Widths: []int{1, 2}}}
	svc := New(WithPresets(input...), WithPresets(Preset{Name: "b", Widths: []int{3}}))
	input[0].Widths[0] = 99
	got := svc.Presets()
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" || got[0].Widths[0] != 1 {
		t.Fatalf("Presets() = %+v", got)
	}
	got[0].Widths[1] = 77
	if svc.Presets()[0].Widths[1] != 2 {
		t.Fatal("Presets() must return a copy")
	}
}

func TestURLSigned(t *testing.T) {
	key := []byte("secret")
	svc := New(WithSignedTransforms(key))
	op := Op{Width: 640, Height: 480, Fit: Cover, Format: WebP, Quality: 80}
	got, err := svc.URL(context.Background(), Stored("u/a b.jpg"), op)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/_fletch/img/stored/u/a b.jpg" || u.EscapedPath() != "/_fletch/img/stored/u%2Fa%20b.jpg" {
		t.Fatalf("path = %q (%q)", u.Path, u.EscapedPath())
	}
	q := u.Query()
	if q.Get("w") != "640" || q.Get("h") != "480" || q.Get("fit") != "cover" || q.Get("fmt") != "webp" || q.Get("q") != "80" {
		t.Fatalf("query = %v", q)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("stored:u/a b.jpg?w=640&h=480&fit=cover&fmt=webp&q=80"))
	if q.Get("sig") != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("sig = %q", q.Get("sig"))
	}

	other, _ := New(WithSignedTransforms([]byte("different"))).URL(context.Background(), Stored("u/a b.jpg"), op)
	if other == got {
		t.Fatal("different keys must give different signatures")
	}
	resized, _ := svc.URL(context.Background(), Stored("u/a b.jpg"), Op{Width: 641, Height: 480, Fit: Cover, Format: WebP, Quality: 80})
	if resized == got {
		t.Fatal("different ops must give different URLs")
	}
}

func TestURLErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := New().URL(ctx, Static("a.jpg"), Op{Width: 10}); err != ErrUnsigned {
		t.Fatalf("unsigned err = %v", err)
	}
	svc := New(WithSignedTransforms([]byte("k")), WithMaxPixels(100))
	tests := []struct {
		name string
		ref  Ref
		op   Op
		want string
	}{
		{"zero ref", Ref{}, Op{Width: 10}, "empty ref"},
		{"no size", Static("a"), Op{}, "positive width or height"},
		{"negative", Static("a"), Op{Width: -1, Height: 5}, "positive width or height"},
		{"bad quality", Static("a"), Op{Width: 10, Quality: 101}, "quality"},
		{"too many pixels", Static("a"), Op{Width: 20, Height: 20}, "pixel limit"},
	}
	for _, tt := range tests {
		_, err := svc.URL(ctx, tt.ref, tt.op)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestVariantKey(t *testing.T) {
	op := Op{Width: 100, Format: JPEG, Quality: 75}
	a := NewVariantKey("hash1", op, "images.purego@0.1.0")
	if a != NewVariantKey("hash1", op, "images.purego@0.1.0") {
		t.Fatal("key must be deterministic")
	}
	for name, other := range map[string]VariantKey{
		"content":   NewVariantKey("hash2", op, "images.purego@0.1.0"),
		"op":        NewVariantKey("hash1", Op{Width: 101, Format: JPEG, Quality: 75}, "images.purego@0.1.0"),
		"processor": NewVariantKey("hash1", op, "images.purego@0.2.0"),
	} {
		if other == a {
			t.Errorf("changing %s must change the key", name)
		}
	}
	if len(a.String()) != 64 {
		t.Fatalf("String() = %q", a)
	}
}

var _ Service = (*local)(nil)
