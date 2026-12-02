package compilerhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
)

// coldPlugins compiles dirs twice, each time with an empty build cache and
// a scratch asset directory, and reports W0343 where plugin output differs
// between the two runs or from the artifacts committed in assetsDir.
func coldPlugins(ctx context.Context, plugins []plugin.ElementPlugin, dirs []string, assetsDir, prefix string) ([]plugin.Diagnostic, error) {
	first, err := coldRun(ctx, plugins, dirs, prefix)
	if err != nil {
		return nil, err
	}
	second, err := coldRun(ctx, plugins, dirs, prefix)
	if err != nil {
		return nil, err
	}
	var diags []plugin.Diagnostic
	report := func(pos ast.Pos, msg string) {
		d := plugin.DiagnosticAt("W0343", plugin.SeverityError, pos, msg)
		d.Fix = &plugin.Fix{Kind: "command", Command: "crest gen"}
		diags = append(diags, d)
	}
	for i, a := range first {
		b := second[i]
		if compiler.HasErrors(a.Diagnostics) {
			continue
		}
		before := len(diags)
		for j, ref := range a.Assets {
			pos := a.AssetPos[j]
			if j >= len(b.Assets) || b.Assets[j].Hash != ref.Hash {
				report(pos, fmt.Sprintf("plugin emitted different bytes for %s on two cold builds; plugins must be deterministic", ref.Logical))
				continue
			}
			name, ok := strings.CutPrefix(ref.Logical, "gen/")
			if !ok {
				continue
			}
			committed, err := os.ReadFile(filepath.Join(assetsDir, name))
			if err != nil {
				report(pos, fmt.Sprintf("artifact %s is not committed in %s", ref.Logical, assetsDir))
				continue
			}
			if sum := sha256.Sum256(committed); hex.EncodeToString(sum[:]) != ref.Hash {
				report(pos, fmt.Sprintf("committed artifact %s differs from a cold build", ref.Logical))
			}
		}
		if len(diags) == before && !bytes.Equal(a.Code, b.Code) {
			report(ast.Pos{File: a.Source, Line: 1, Col: 1}, "generated code differs between two cold plugin builds; plugins must be deterministic")
		}
	}
	return diags, nil
}

func coldRun(ctx context.Context, plugins []plugin.ElementPlugin, dirs []string, prefix string) ([]*compiler.Output, error) {
	tmp, err := os.MkdirTemp("", "crest-cold-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	c := compiler.New(
		compiler.WithPlugins(plugins...),
		compiler.WithSink(plugin.DirSink(filepath.Join(tmp, "assets"), prefix)),
		compiler.WithCache(plugin.FileCache(filepath.Join(tmp, "cache"))),
	)
	var all []*compiler.Output
	for _, d := range dirs {
		outs, err := c.CompileDir(ctx, d)
		if err != nil {
			return nil, err
		}
		all = append(all, outs...)
	}
	return all, nil
}
