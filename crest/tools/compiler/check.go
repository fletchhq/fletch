package compiler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/fletchhq/fletch/crest/plugin"
)

// Check compiles the templates in dirs and, for each directory whose
// templates compile, builds the package with the generated code overlaid
// (go build -overlay), so nothing is written. Go compile errors in
// generated files are reported at their .crest positions with code "GO".
func (c *Compiler) Check(ctx context.Context, dirs ...string) ([]plugin.Diagnostic, error) {
	var diags []plugin.Diagnostic
	for _, dir := range dirs {
		outs, err := c.CompileDir(ctx, dir)
		if err != nil {
			return diags, err
		}
		var tmpl []plugin.Diagnostic
		for _, o := range outs {
			tmpl = append(tmpl, o.Diagnostics...)
		}
		diags = append(diags, tmpl...)
		if len(outs) == 0 || HasErrors(tmpl) {
			continue
		}
		gd, err := goBuild(ctx, dir, outs)
		if err != nil {
			return diags, err
		}
		diags = append(diags, gd...)
	}
	return diags, nil
}

var goErrRE = regexp.MustCompile(`^(.+?\.go):(\d+):(\d+): (.+)$`)

func goBuild(ctx context.Context, dir string, outs []*Output) ([]plugin.Diagnostic, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "crest-check-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	replace := map[string]string{}
	byFile := map[string]*Output{}
	for i, o := range outs {
		goFile, err := filepath.Abs(o.GoFile)
		if err != nil {
			return nil, err
		}
		p := filepath.Join(tmp, strconv.Itoa(i)+".go")
		if err := os.WriteFile(p, o.Code, 0o644); err != nil {
			return nil, err
		}
		replace[goFile] = p
		byFile[goFile] = o
		byFile[p] = o
	}
	overlay, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return nil, err
	}
	ovl := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(ovl, overlay, 0o644); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-overlay", ovl, "-o", filepath.Join(tmp, "out"), ".")
	cmd.Dir = absDir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil, nil
	}
	diags := goErrors(out, absDir, byFile)
	if len(diags) == 0 {
		return nil, fmt.Errorf("go build in %s: %v\n%s", dir, err, out)
	}
	return diags, nil
}

// goErrors parses go build output. Errors in generated files map to the
// template position of the nearest source-map entry at or before the line.
func goErrors(out []byte, dir string, byFile map[string]*Output) []plugin.Diagnostic {
	var diags []plugin.Diagnostic
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		m := goErrRE.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		file := m[1]
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		d := plugin.Diagnostic{Code: "GO", Severity: plugin.SeverityError, File: m[1], Line: line, Col: col, Message: m[4], Fix: &plugin.Fix{Kind: "none"}}
		if o := byFile[file]; o != nil {
			d.File = o.GoFile
			if o.Map != nil {
				if p, ok := o.Map.CrestPos(line); ok {
					d.File, d.Line, d.Col = p.File, p.Line, p.Col
				}
			}
		}
		key := fmt.Sprintf("%s:%d:%d:%s", d.File, d.Line, d.Col, d.Message)
		if !seen[key] {
			seen[key] = true
			diags = append(diags, d)
		}
	}
	return diags
}
