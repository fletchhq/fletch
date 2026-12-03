package bootstrap

import (
	"io/fs"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/fletchhq/fletch/assets"
)

// assetResolver serves the fingerprinted files that fletch assets build
// wrote to public/dist. Before the first build it serves the sources in
// resources/ under their own names, so asset("css/app.css") works in
// development. It returns nil when the app has neither.
func assetResolver() assets.Resolver {
	dist := os.DirFS("public/dist")
	if m, err := assets.ReadManifest(dist); err == nil {
		return assets.NewFSResolver(dist, m)
	}
	src := os.DirFS("resources")
	m := assets.Manifest{Entries: map[string]assets.Asset{}}
	fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(path.Base(p), ".") {
			return nil
		}
		m.Entries[p] = assets.Asset{Logical: p, URL: "/assets/" + (&url.URL{Path: p}).EscapedPath()}
		return nil
	})
	if len(m.Entries) == 0 {
		return nil
	}
	return assets.NewFSResolver(src, m)
}
