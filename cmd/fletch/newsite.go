package main

import "embed"

// siteTemplate is the scaffold variant of fletch new --site.
const siteTemplate = "site"

// scaffoldSiteModules are the modules the site scaffold imports.
var scaffoldSiteModules = []string{
	"github.com/fletchhq/fletch",
	"github.com/fletchhq/fletch/crest",
	"github.com/fletchhq/fletch/router",
	staticModule,
	staticModule + "/content",
}

//go:embed all:scaffoldsite
var scaffoldSiteFS embed.FS

// scaffoldSite are the files fletch new --site writes: every file under
// scaffoldsite/, minus its .tmpl suffix.
var scaffoldSite = loadTemplates(scaffoldSiteFS, "scaffoldsite")
