package live_test

import (
	"html/template"
	"testing"

	"fletch.page/live"
	"fletch.page/live/client"
)

var _ func(string, string) template.HTML = live.EmbedHTML

func TestEmbedHTMLWithDefaults(t *testing.T) {
	const endpoint = `https://other.test/cart?a="&b=2`
	want := `<div data-f-live data-f-endpoint="https://other.test/cart?a=&#34;&amp;b=2"></div><script type="module" src="` + client.Path() + `"></script>`
	for _, got := range []template.HTML{
		live.EmbedHTML(endpoint, ""), live.EmbedHTMLWith(endpoint, ""),
		live.EmbedHTMLWith(endpoint, "", live.WithEmbedCSRF("token"), live.WithEmbedCSRF("")),
	} {
		if string(got) != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
}

func TestEmbedHTMLWithOptions(t *testing.T) {
	opts := []live.EmbedOption{
		live.WithEmbedHTML("old"), live.WithEmbedCSRF("old"),
		live.WithEmbedHTML(`<b>&lt;script&gt;</b>`), live.WithEmbedCSRF(`t" onclick="x&<>'`),
	}
	want := `<div data-f-live data-f-endpoint="/cart?a=&#34;&amp;b=2" data-f-csrf="t&#34; onclick=&#34;x&amp;&lt;&gt;&#39;"><b>&lt;script&gt;</b></div><script type="module" src="` + client.Path() + `" nonce="n&#34;&amp;"></script>`
	for range 4 {
		t.Run("shared options", func(t *testing.T) {
			t.Parallel()
			if got := live.EmbedHTMLWith(`/cart?a="&b=2`, `n"&`, opts...); string(got) != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestEmbedCSRFRequiresLocalEndpoint(t *testing.T) {
	for _, endpoint := range []string{
		"", "cart", "https://other.test", "javascript:alert(1)", "//other.test", "///other.test", `/\other.test`,
		"/\t/other.test", "/cart\x00", "/cart\x7f", "/%zz", "/?x=%zz", "/%2Fother.test", "/%5cother.test", "/%0a/other.test",
	} {
		if got := live.EmbedHTMLWith(endpoint, "", live.WithEmbedCSRF("secret")); got != "" {
			t.Errorf("endpoint %q produced %s", endpoint, got)
		}
	}
}
