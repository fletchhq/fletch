package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/lsp"
	"github.com/fletchhq/fletch/elements/icon"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/elements/markdown"
)

// builtinSpecs are the specs of Fletch's built-in elements. With a
// fletch.plugins.go, the app's compiler's specs replace them by tag.
func builtinSpecs() []plugin.ElementSpec {
	return []plugin.ElementSpec{img.Element().Spec(), icon.Element().Spec(), markdown.Element().Spec()}
}

func lspCmd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts := []lsp.Option{lsp.WithElements(builtinSpecs()...)}
	if _, err := os.Stat(pluginsFile); err == nil {
		bin, err := ensureCompiler(ctx, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "fletch lsp:", err)
		} else {
			opts = append(opts, lsp.WithCompilerBinary(bin))
		}
	}
	return lsp.Run(ctx, args, stdin, stdout, stderr, opts...)
}
