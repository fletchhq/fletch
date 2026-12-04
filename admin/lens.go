package admin

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

var keyRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// LensDef is a named preset of an index: conditions, filter values, a sort,
// and columns, shown as a tab above the table.
type LensDef struct {
	key, label string
	where      []nock.Expr
	presets    map[string]string
	sort       string
	cols       []string
	can        rbac.Permission
	errs       []error
}

// LensPart configures a lens.
type LensPart interface{ applyLens(*LensDef) }

type lensPartFunc func(*LensDef)

func (f lensPartFunc) applyLens(l *LensDef) { f(l) }

// Lens defines a preset of the index, such as "Low stock".
func Lens(key, label string, parts ...LensPart) LensDef {
	l := LensDef{key: key, label: label, presets: map[string]string{}}
	if !keyRE.MatchString(key) {
		l.errs = append(l.errs, fmt.Errorf("lens key %q must be lower case letters, digits, - and _", key))
	}
	for _, p := range parts {
		p.applyLens(&l)
	}
	return l
}

// Where adds conditions to a lens. They need a NockRepo.
func Where(exprs ...nock.Expr) LensPart {
	return lensPartFunc(func(l *LensDef) { l.where = append(l.where, exprs...) })
}

// FilterPreset sets a filter's value while the lens is on, as if the user
// had chosen values.
func FilterPreset(key string, values ...string) LensPart {
	return lensPartFunc(func(l *LensDef) { l.presets[key] = strings.Join(values, ",") })
}

// SortBy sorts the lens by a Sortable field; a leading "-" sorts
// descending.
func SortBy(spec string) LensPart { return lensPartFunc(func(l *LensDef) { l.sort = spec }) }

// Columns shows only these fields while the lens is on.
func Columns(names ...string) LensPart {
	return lensPartFunc(func(l *LensDef) { l.cols = append(l.cols, names...) })
}

// CanOption limits a lens or a relation to subjects with a permission.
type CanOption struct{ perm rbac.Permission }

// Can limits a lens to subjects with perm.
func Can(perm rbac.Permission) CanOption { return CanOption{perm} }

func (c CanOption) applyLens(l *LensDef)  { l.can = c.perm }
func (c CanOption) applyPage(m *pageMeta) { m.can = c.perm }
