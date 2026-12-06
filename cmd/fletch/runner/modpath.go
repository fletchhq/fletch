package runner

import (
	"fmt"
	"strings"
)

// fletchModule is the module path of Fletch. Its submodules and the
// standalone ecosystem modules (fletch.page/sight, fletch.page/aikit, ...)
// both sit under it; coreModuleRoots tells them apart.
const fletchModule = "fletch.page"

// legacyFletchModule is Fletch's module path before v0.5.0, and
// legacyEcosystemPrefix the prefix of its ecosystem modules then.
const (
	legacyFletchModule    = "github.com/fletchhq/fletch"
	legacyEcosystemPrefix = "github.com/fletchhq/"
)

// coreModuleRoots are the first path elements under fletch.page of the
// modules in the Fletch repository. TestCoreModuleRootsMatchRepo keeps the
// list in step with the go.mod files.
var coreModuleRoots = map[string]bool{
	"alpine": true, "assets": true, "audit": true, "auth": true, "ax": true,
	"bench": true, "cache": true, "cli": true, "config": true, "crest": true,
	"data": true, "examples": true, "fletch": true, "httpengine": true,
	"images": true, "live": true, "mail": true, "nock": true, "obs": true,
	"pdf": true, "pubsub": true, "quiver": true, "router": true,
	"storage": true, "testkit": true,
}

// isFletchModule reports whether path is fletch.page or one of the
// modules of the Fletch repository under it.
func isFletchModule(path string) bool {
	if path == fletchModule {
		return true
	}
	rest, ok := strings.CutPrefix(path, fletchModule+"/")
	if !ok {
		return false
	}
	first, _, _ := strings.Cut(rest, "/")
	return coreModuleRoots[first]
}

// isLegacyFletchModule reports whether path is a Fletch module under its
// module path before v0.5.0.
func isLegacyFletchModule(path string) bool {
	return path == legacyFletchModule || strings.HasPrefix(path, legacyFletchModule+"/")
}

// isEcosystemModule reports whether path is a standalone ecosystem module,
// under fletch.page or, before v0.5.0, github.com/fletchhq.
func isEcosystemModule(path string) bool {
	if strings.HasPrefix(path, fletchModule+"/") {
		return !isFletchModule(path)
	}
	return strings.HasPrefix(path, legacyEcosystemPrefix) && !isLegacyFletchModule(path)
}

// legacyFletchError is the error for an app whose go.mod still requires
// Fletch under github.com/fletchhq/fletch, which this fletch cannot merge
// with or replace from a fletch.page checkout.
func legacyFletchError(gomod string) error {
	requires, replaces := goModDirectives(gomod)
	for _, d := range append(requires, replaces...) {
		if f := strings.Fields(d); len(f) > 0 && isLegacyFletchModule(f[0]) {
			return fmt.Errorf("go.mod requires %s: Fletch moved to %s in v0.5.0; rewrite %s to %s in go.mod and in every import, then run this again", f[0], fletchModule, legacyFletchModule, fletchModule)
		}
	}
	return nil
}
