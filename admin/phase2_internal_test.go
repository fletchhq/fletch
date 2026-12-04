package admin

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/nock"
)

func TestCSVCellNeutralizesFormulas(t *testing.T) {
	for in, want := range map[string]string{
		"=SUM(A1:A9)":         "'=SUM(A1:A9)",
		"+1":                  "'+1",
		"-2":                  "'-2",
		"@cmd":                "'@cmd",
		"\tTAB":               "'\tTAB",
		"\rCR":                "'\rCR",
		"Anchor bolt":         "Anchor bolt",
		"":                    "",
		"a=b":                 "a=b",
		"$1,250.00":           "$1,250.00",
		`=HYPERLINK("x","y")`: `'=HYPERLINK("x","y")`,
	} {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSniffRequiresTheDeclaredSignature(t *testing.T) {
	img := &Upload{Accept: defaultImageTypes}
	pdf := &Upload{Accept: []string{"application/pdf"}}
	txt := &Upload{Accept: []string{"text/plain"}}
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for _, c := range []struct {
		name     string
		u        *Upload
		declared string
		head     []byte
		ok       bool
	}{
		{"png", img, "image/png", png, true},
		{"png declared as jpeg", img, "image/jpeg", png, false},
		{"html as png", img, "image/png", []byte("<html><script>x</script>"), false},
		{"svg not allowed", img, "image/svg+xml", []byte("<svg/>"), false},
		{"pdf", pdf, "application/pdf", []byte("%PDF-1.7\n"), true},
		{"executable as pdf", pdf, "application/pdf", []byte("MZ\x90\x00\x03\x00\x00\x00"), false},
		{"text as pdf", pdf, "application/pdf", []byte("just words"), false},
		{"text", txt, "text/plain", []byte("just words"), true},
		{"html as text", txt, "text/plain", []byte("<!DOCTYPE html><p>"), false},
	} {
		if got := sniffOK(c.u, c.declared, c.head); got != c.ok {
			t.Errorf("%s: sniffOK = %v, want %v", c.name, got, c.ok)
		}
	}
}

func TestUploadTokenBindsPanelSubjectAndExpiry(t *testing.T) {
	p := &Panel{id: "admin", uploadKey: []byte("0123456789abcdef0123456789abcdef")}
	as := func(id string) context.Context { return rbac.WithSubject(context.Background(), rbac.Subject{ID: id}) }
	c := uploadClaims{Panel: "admin", Resource: "products", Field: "image", Subject: "max", Key: "products/2026/12/x.png", Type: "image/png", Exp: time.Now().Add(time.Minute).Unix()}
	tok := p.signUpload(c)
	if got, err := p.verifyUpload(as("max"), tok); err != nil || got != c {
		t.Fatalf("verify own token: %+v, %v", got, err)
	}
	if _, err := p.verifyUpload(as("olive"), tok); err == nil {
		t.Error("another subject used the token")
	}
	other := &Panel{id: "ops", uploadKey: p.uploadKey}
	if _, err := other.verifyUpload(as("max"), tok); err == nil {
		t.Error("another panel accepted the token")
	}
	payload, sig, _ := strings.Cut(tok, ".")
	forged := c
	forged.Key = "products/2026/12/someone-elses.png"
	forgedPayload, _, _ := strings.Cut(p.signUpload(forged), ".")
	if _, err := p.verifyUpload(as("max"), forgedPayload+"."+sig); err == nil {
		t.Error("a payload with a reused signature was accepted")
	}
	if _, err := p.verifyUpload(as("max"), payload+"."+sig[:len(sig)-2]+"AA"); err == nil {
		t.Error("a tampered signature was accepted")
	}
	c.Exp = time.Now().Add(-time.Second).Unix()
	if _, err := p.verifyUpload(as("max"), p.signUpload(c)); err == nil {
		t.Error("an expired token was accepted")
	}
}

func TestMintedKeysStayUnderThePrefix(t *testing.T) {
	u := &Upload{Prefix: "/products/"}
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	a, b := mintKey(u, "image/jpeg", now), mintKey(u, "image/jpeg", now)
	if !strings.HasPrefix(a, "products/2026/12/") || !strings.HasSuffix(a, ".jpg") || a == b {
		t.Fatalf("minted keys %q, %q", a, b)
	}
}

func TestImageAuthorizerGrantsOnlyTheServedKey(t *testing.T) {
	a := ImageAuthorizer(nil)
	ctx := context.WithValue(context.Background(), imageGrantKey{}, "products/a.png")
	if err := a.Authorize(ctx, images.Stored("products/a.png")); err != nil {
		t.Fatalf("granted key refused: %v", err)
	}
	if a.Authorize(ctx, images.Stored("products/b.png")) == nil {
		t.Error("a grant for one key opened another")
	}
	if a.Authorize(context.Background(), images.Stored("products/a.png")) == nil {
		t.Error("a request without a grant was allowed")
	}
	next := images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })
	if ImageAuthorizer(next).Authorize(context.Background(), images.Stored("avatars/u.png")) != nil {
		t.Error("the app's own authorizer was not consulted")
	}
}

func TestIndexQueryURLRoundTrip(t *testing.T) {
	v, _ := url.ParseQuery("q=bolt&sort=-total,number&f.status=paid,shipped&f.placed=2026-12-01..2026-12-31&lens=refunded&page=3&per=25")
	q := parseIndexQuery(v)
	again := parseIndexQueryString(q.values(10))
	if !reflect.DeepEqual(q, again) {
		t.Fatalf("round trip changed the query:\n%+v\n%+v", q, again)
	}
	if q.search != "bolt" || q.lens != "refunded" || q.page != 3 || q.per != 25 || q.filters["status"] != "paid,shipped" || len(q.sort) != 2 || !q.sort[0].Desc {
		t.Fatalf("parsed %+v", q)
	}
}

func TestFilterParsing(t *testing.T) {
	status := FilterSelect("status", "Status", Opt("paid", "Paid"), Opt("shipped", "Shipped")).Multiple().filterDef()
	if v, ok := status.parse("paid, bogus,shipped,paid"); !ok || !reflect.DeepEqual(v.Values, []string{"paid", "shipped"}) {
		t.Errorf("select filter parsed %+v, %v", v, ok)
	}
	if _, ok := status.parse("bogus"); ok {
		t.Error("a select filter took a value outside its options")
	}
	dates := FilterDateRange("placed", "Placed").filterDef()
	if v, ok := dates.parse("2026-12-01.."); !ok || v.Values[0] != "2026-12-01" || v.Values[1] != "" {
		t.Errorf("open date range parsed %+v, %v", v, ok)
	}
	if _, ok := dates.parse("2026-13-01..2026-12-31"); ok {
		t.Error("an invalid date was accepted")
	}
	from, to := DateRange(context.Background(), FilterValue{Values: []string{"2026-12-01", "2026-12-31"}})
	if !from.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !to.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("DateRange = %v .. %v", from, to)
	}
	if _, ok := FilterBool(nock.NewCol[bool]("products", "active"), "Active").filterDef().parse("maybe"); ok {
		t.Error("a bool filter took a non-boolean")
	}
}

func TestRunTrayFinishesOnce(t *testing.T) {
	var tray runTray
	tray.add(RunRecord{ID: "r1", State: RunQueued}, "Refund")
	if done, _ := tray.apply(RunEvent{ID: "r1", State: RunRunning, Done: 1, Total: 2}); done {
		t.Fatal("a running run finished")
	}
	if done, r := tray.apply(RunEvent{ID: "r1", State: RunSucceeded, Done: 2, Total: 2}); !done || r.Done != 2 {
		t.Fatal("the succeeded event did not finish the run")
	}
	if done, _ := tray.apply(RunEvent{ID: "r1", State: RunSucceeded}); done {
		t.Fatal("a redelivered event finished the run twice")
	}
	if len(tray.active()) != 0 {
		t.Fatal("a finished run is still polled")
	}
}
