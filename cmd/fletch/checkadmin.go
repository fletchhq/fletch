package main

import (
	"context"
	"errors"
	"fmt"
	goast "go/ast"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

const adminModule = fletchModule + "/admin"

// The W07xx diagnostics of fletch check, about admin panels.
const (
	codeAdminColumn     = "W0700"
	codeAdminMoney      = "W0701"
	codeAdminJobKind    = "W0702"
	codeAdminTarget     = "W0703"
	codeAdminSensitive  = "W0704"
	codeAdminSortIndex  = "W0705"
	codeAdminKeyTitle   = "W0706"
	codeAdminTxAudit    = "W0707"
	codeAdminScope      = "W0708"
	codeAdminRecordPage = "W0709"
)

// fieldConstructors are the admin functions that build a field.
var fieldConstructors = []string{"Text", "Textarea", "Markdown", "Number", "Money", "Boolean", "Toggle", "Select", "Status", "Badge",
	"MultiSelect", "Tags", "Date", "DateTime", "JSON", "KeyValue", "BelongsTo", "BelongsToMany", "File", "Image"}

// requiresAdmin reports whether go.mod requires the admin module, in a
// require line or block; replace directives do not count.
func requiresAdmin(gomod []byte) bool {
	inRequire := false
	for line := range strings.Lines(string(gomod)) {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case inRequire:
			if f[0] == ")" {
				inRequire = false
			} else if strings.Trim(f[0], `"`) == adminModule {
				return true
			}
		case f[0] == "require" && len(f) >= 2:
			if f[1] == "(" {
				inRequire = true
			} else if strings.Trim(f[1], `"`) == adminModule {
				return true
			}
		}
	}
	return false
}

// checkAdmin reports W0700–W0709 for an app that requires the admin
// module. It builds the app and reads its panels with --fletch-inspect,
// so it judges the panels as they are actually registered; a panel that
// fails to register is judged by the error the app printed.
func checkAdmin(ctx context.Context, stderr io.Writer, t *sourceTree) ([]ax.Diagnostic, error) {
	gomod, err := os.ReadFile("go.mod")
	if err != nil || !requiresAdmin(gomod) {
		return nil, nil
	}
	src, pkg, err := detectApp()
	if err != nil || !src.answersInspect() {
		return nil, err
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err != nil {
		var gf *goBuildFailure
		if errors.As(err, &gf) {
			return nil, nil
		}
		return nil, err
	}
	idx := indexAdminCalls(t)
	var rep ax.InspectReport
	if err := runInspect(ctx, bin, "", &rep); err != nil {
		var ie *inspectError
		if errors.As(err, &ie) {
			return registrationDiagnostics(ie.Stderr, idx), nil
		}
		return nil, err
	}
	snap, err := diff.LoadSnapshot(filepath.Join(".", migrationsDir))
	if err != nil {
		snap = &diff.Schema{}
	}
	var kinds []string
	if rep.Jobs != nil {
		kinds = rep.Jobs.Kinds
	}
	var out []ax.Diagnostic
	for _, p := range rep.Admin {
		out = append(out, panelDiagnostics(p, snap, kinds, idx)...)
	}
	return out, nil
}

// adminCall is one admin.F("name", ...) call in the source.
type adminCall struct {
	fn, name, file string
	line, col      int
}

type adminIndex []adminCall

// indexAdminCalls lists the calls of admin functions whose first argument
// is a string literal: resources, pages, fields, and actions by name.
func indexAdminCalls(t *sourceTree) adminIndex {
	var idx adminIndex
	for i, f := range t.files {
		name := importName(f, adminModule, "admin")
		if name == "" || name == "_" || name == "." {
			continue
		}
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			fun := call.Fun
			switch x := fun.(type) {
			case *goast.IndexExpr:
				fun = x.X
			case *goast.IndexListExpr:
				fun = x.X
			}
			sel, ok := fun.(*goast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*goast.Ident); !ok || id.Name != name {
				return true
			}
			lit, ok := stringLit(call.Args[0])
			if !ok {
				return true
			}
			_, line, col := t.pos(call.Pos())
			idx = append(idx, adminCall{fn: sel.Sel.Name, name: lit, file: t.paths[i], line: line, col: col})
			return true
		})
	}
	return idx
}

// find returns the first call of one of fns named name.
func (idx adminIndex) find(name string, fns ...string) (adminCall, bool) {
	for _, c := range idx {
		if c.name == name && slices.Contains(fns, c.fn) {
			return c, true
		}
	}
	return adminCall{}, false
}

// near returns the call of one of fns named name closest after at in the
// same file, else the first anywhere, else at itself.
func (idx adminIndex) near(at adminCall, name string, fns ...string) adminCall {
	best, found := adminCall{}, false
	for _, c := range idx {
		if c.name != name || !slices.Contains(fns, c.fn) || c.file != at.file || c.line < at.line {
			continue
		}
		if !found || c.line < best.line {
			best, found = c, true
		}
	}
	if found {
		return best
	}
	if c, ok := idx.find(name, fns...); ok {
		return c
	}
	return at
}

// resource locates a resource's NewResource call, or "" when the slug is
// not a literal in the source.
func (idx adminIndex) resource(slug string) adminCall {
	if c, ok := idx.find(slug, "NewResource"); ok {
		return c
	}
	return adminCall{file: "go.mod"}
}

func adminDiag(code string, sev ax.Severity, at adminCall, msg, hint string) ax.Diagnostic {
	return ax.Diagnostic{Code: code, Severity: sev, File: at.file, Line: at.line, Col: at.col, Message: msg, Hint: hint, Doc: "admin"}
}

func panelDiagnostics(p ax.AdminPanelInspect, snap *diff.Schema, kinds []string, idx adminIndex) []ax.Diagnostic {
	var out []ax.Diagnostic
	for _, r := range p.Resources {
		at := idx.resource(r.Slug)
		if p.Access != "*" && strings.HasPrefix(r.Repo, "nock:") && !r.Scoped && !r.Unscoped {
			out = append(out, adminDiag(codeAdminScope, ax.SeverityWarning, at,
				fmt.Sprintf("panel %q is open to %q, and resource %q lists every row of %s: its NockRepo has no Scope", p.ID, p.Access, r.Slug, strings.TrimPrefix(r.Repo, "nock:")),
				"add admin.Scope(...) to the NockRepo, or admin.Unscoped() when every subject of the panel may see every row"))
		}
		for _, f := range r.Fields {
			fat := idx.near(at, f.Name, fieldConstructors...)
			if f.Sensitive && f.Can == "" {
				out = append(out, adminDiag(codeAdminSensitive, ax.SeverityWarning, fat,
					fmt.Sprintf("Sensitive field %q of %q has no Can, so everyone who may view the resource sees it", f.Name, r.Slug),
					fmt.Sprintf(`add .Can("%s:see-%s") to the field`, r.Kind, strings.ReplaceAll(f.Name, "_", "-"))))
			}
			out = append(out, columnDiagnostics(r, f, fat, snap)...)
		}
		for _, a := range r.Actions {
			if a.Mode != "queued" || a.JobKind == "" || slices.Contains(kinds, a.JobKind) {
				continue
			}
			out = append(out, adminDiag(codeAdminJobKind, ax.SeverityError, idx.near(at, a.Key, "Action"),
				fmt.Sprintf("queued action %q of %q enqueues %q jobs, but no quiver.Handle handles %q", a.Key, r.Slug, a.JobKind, a.JobKind),
				fmt.Sprintf("register a handler with quiver.Handle for the job type whose Kind() is %q", a.JobKind)))
		}
		for _, pg := range r.Pages {
			if pg.Can == "" {
				out = append(out, adminDiag(codeAdminRecordPage, ax.SeverityWarning, idx.near(at, pg.Slug, "RecordPage"),
					fmt.Sprintf("record page %q of %q has no Can, so anyone who may view the record may open it", pg.Slug, r.Slug),
					fmt.Sprintf(`add admin.Can("%s:%s") to the RecordPage`, r.Kind, pg.Slug)))
			}
		}
	}
	return out
}

// columnDiagnostics compares a column-bound field with the schema
// snapshot: W0700, W0701, and W0705. A snapshot without tables skips them.
func columnDiagnostics(r ax.AdminResourceInspect, f ax.AdminFieldInspect, at adminCall, snap *diff.Schema) []ax.Diagnostic {
	if f.Column == "" || len(snap.Tables) == 0 {
		return nil
	}
	table, col, _ := strings.Cut(f.Column, ".")
	snapFile := filepath.ToSlash(filepath.Join(migrationsDir, diff.SnapshotFile))
	ts, ok := snap.Table(table)
	var cs *schema.ColumnSpec
	if ok {
		cs, ok = ts.Column(col)
	}
	if !ok {
		return []ax.Diagnostic{adminDiag(codeAdminColumn, ax.SeverityError, at,
			fmt.Sprintf("field %q of %q is bound to %s, which %s does not have", f.Name, r.Slug, f.Column, snapFile),
			"declare the column in the module's schema.go and run fletch db generate, or bind the field to an existing column")}
	}
	var out []ax.Diagnostic
	if f.Kind == "money" && !cs.Type.IsInteger() {
		out = append(out, adminDiag(codeAdminMoney, ax.SeverityWarning, at,
			fmt.Sprintf("Money field %q of %q is bound to %s of type %s, not an integer of minor units", f.Name, r.Slug, f.Column, cs.Type.Kind),
			"store money as BIGINT cents, such as price_cents"))
	}
	if f.Sortable && !indexed(ts, col) {
		out = append(out, adminDiag(codeAdminSortIndex, ax.SeverityInfo, at,
			fmt.Sprintf("Sortable field %q of %q sorts on %s, which has no index", f.Name, r.Slug, f.Column),
			fmt.Sprintf("add an index on %s in the module's schema.go if the table grows", col)))
	}
	return out
}

// indexed reports whether col leads an index, is the primary key, or is
// unique.
func indexed(t *schema.TableSpec, col string) bool {
	if c, ok := t.Column(col); ok && (c.PrimaryKey || c.Unique) {
		return true
	}
	for _, ix := range t.Indexes {
		if len(ix.Columns) > 0 && ix.Columns[0] == col {
			return true
		}
	}
	return false
}

var (
	panelErrRE    = regexp.MustCompile(`panel "([a-z][a-z0-9-]*)"`)
	resourceErrRE = regexp.MustCompile(`resource "([a-z][a-z0-9_]*)": (.+)$`)
	targetErrRE   = regexp.MustCompile(`target resource "([a-z][a-z0-9_]*)" is not registered`)
	fieldErrRE    = regexp.MustCompile(`(?:field|filter|relation) "([a-z][a-z0-9_]*)"`)
)

// registrationDiagnostics turns the registration errors an app printed
// when its panels failed to register into W0703, W0706, and W0707.
func registrationDiagnostics(stderr string, idx adminIndex) []ax.Diagnostic {
	var out []ax.Diagnostic
	panel := ""
	for line := range strings.Lines(stderr) {
		if m := panelErrRE.FindStringSubmatch(line); m != nil {
			panel = m[1]
		}
		m := resourceErrRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		slug, msg := m[1], m[2]
		at := idx.resource(slug)
		switch {
		case strings.Contains(msg, "Key is required"), strings.Contains(msg, "Title is required"):
			what := "Key"
			if strings.Contains(msg, "Title") {
				what = "Title"
			}
			out = append(out, adminDiag(codeAdminKeyTitle, ax.SeverityError, at,
				fmt.Sprintf("resource %q has no %s, so panel %q cannot register it", slug, what, panel),
				fmt.Sprintf("add .%s(func(row *T) ...) to the resource", what)))
		case strings.Contains(msg, "RequireTxAudit needs a panel WithTxAudit"):
			out = append(out, adminDiag(codeAdminTxAudit, ax.SeverityError, at,
				fmt.Sprintf("resource %q uses RequireTxAudit, but panel %q has no WithTxAudit", slug, panel),
				"add admin.WithTxAudit(admin.SQLAudit) to the panel, or drop RequireTxAudit"))
		case targetErrRE.MatchString(msg):
			target := targetErrRE.FindStringSubmatch(msg)[1]
			fat := at
			if fm := fieldErrRE.FindStringSubmatch(msg); fm != nil {
				fat = idx.near(at, fm[1], append(slices.Clone(fieldConstructors), "HasMany", "HasManyVia", "BelongsToMany", "FilterBelongsTo")...)
			}
			out = append(out, adminDiag(codeAdminTarget, ax.SeverityError, fat,
				fmt.Sprintf("resource %q points at %q, which is not registered on panel %q", slug, target, panel),
				fmt.Sprintf("register %q on panel %q too", target, panel)))
		}
	}
	return out
}
