// Command multisite serves brand sites, an admin host, tenant subdomains,
// and customer-owned domains from one Fletch app on http://127.0.0.1:8080.
//
// Every *.test host it serves resolves to nothing, so pick the site with
// the Host header:
//
//	curl -H 'Host: brand-a.test' http://127.0.0.1:8080/
//	curl -H 'Host: acme.platform.test' http://127.0.0.1:8080/
//	curl -H 'Host: custom.shop.test' http://127.0.0.1:8080/
//	curl -H 'Host: pending.shop.test' http://127.0.0.1:8080/   # 404: DNS not verified
//	curl -H 'X-Ship-Ask-Token: dev-ask-token' 'http://127.0.0.1:8080/_fletch/tls/ask?domain=custom.shop.test'
//
// or map them to 127.0.0.1 in /etc/hosts to click through the sign-in
// handoff in a browser. The demo secrets are for local use only.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/fletchhq/fletch/domains/memstore"
	"github.com/fletchhq/fletch/examples/multisite/platform"
)

func main() {
	p, err := platform.New(platform.Config{
		Domains:       memstore.New(platform.DemoDomains(time.Now())...),
		AskToken:      envOr("ASK_TOKEN", "dev-ask-token"),
		HandoffSecret: []byte(envOr("HANDOFF_SECRET", "demo-handoff-secret-change-me-0123456789")),
		SessionSecret: []byte(envOr("SESSION_SECRET", "demo-session-secret-change-me-0123456789")),
		CSRFSecret:    []byte(envOr("CSRF_SECRET", "demo-csrf-secret-change-me-012345678901")),
		Scheme:        envOr("URL_SCHEME", "http"),
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := p.App.ListenAndServe(context.Background(), envOr("FLETCH_ADDR", "127.0.0.1:8080")); err != nil {
		log.Fatal(err)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
