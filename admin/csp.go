package admin

import (
	"context"
	"net/url"
	"slices"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/storage"
)

// CSPSources returns the sources a panel needs beyond 'self', by CSP
// directive: the bucket origin of presigned uploads under connect-src, and
// the image service's origin under img-src. Add them to the app's
// secure.Config.CSP when the app, not the panel, sends the policy.
func CSPSources(p *Panel) map[string][]string {
	out := map[string][]string{}
	ctx := context.Background()
	add := func(dir, raw string) {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return
		}
		origin := u.Scheme + "://" + u.Host
		if !slices.Contains(out[dir], origin) {
			out[dir] = append(out[dir], origin)
		}
	}
	if signer, ok := p.store.(storage.UploadSigner); ok {
		if pu, err := signer.PresignPut(ctx, "admin/csp-probe", storage.UploadSignOptions{MinSize: 1, MaxSize: 1}); err == nil {
			add("connect-src", pu.URL)
		}
	}
	if p.images != nil {
		if u, err := p.images.URL(ctx, images.Stored("admin/csp-probe"), images.Op{Width: 160, Height: 160, Fit: images.Cover}); err == nil {
			add("img-src", u)
		}
	}
	return out
}
