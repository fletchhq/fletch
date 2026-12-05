package admin

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

// Getter reads a field's value from a row; ok=false means NULL.
type Getter[T, V any] func(*T) (V, bool)

// Get wraps a getter for a NOT NULL value.
func Get[T, V any](fn func(*T) V) Getter[T, V] {
	return func(row *T) (V, bool) { return fn(row), true }
}

// GetNull wraps a getter for a nullable value; nil is NULL.
func GetNull[T, V any](fn func(*T) *V) Getter[T, V] {
	return func(row *T) (V, bool) {
		if p := fn(row); p != nil {
			return *p, true
		}
		var zero V
		return zero, false
	}
}

// Tone colors badges, statuses, and option chips.
type Tone string

// The tones a badge or chip can have.
const (
	Neutral Tone = "neutral"
	Info    Tone = "info"
	Success Tone = "success"
	Warning Tone = "warning"
	Danger  Tone = "danger"
)

func (t Tone) valid() bool {
	switch t {
	case Neutral, Info, Success, Warning, Danger:
		return true
	}
	return false
}

// Option is one choice of a Select, MultiSelect, or Status field.
type Option struct {
	Value, Label string
	tone         Tone
	disabled     bool
}

// Opt returns an option with a stored value and a display label.
func Opt(value, label string) Option { return Option{Value: value, Label: label, tone: Neutral} }

// Tone sets the badge color of the option.
func (o Option) Tone(t Tone) Option { o.tone = t; return o }

// Disabled keeps the option visible but not selectable.
func (o Option) Disabled() Option { o.disabled = true; return o }

func findOption(opts []Option, v string) (Option, bool) {
	for _, o := range opts {
		if o.Value == v {
			return o, true
		}
	}
	return Option{}, false
}

// Values is the in-progress state of a form, for DependsOn callbacks.
type Values struct {
	m map[string]formValue
}

type formValue struct {
	v    any
	null bool
}

// ValueOf returns the current value of field name. ok is false when the
// field is unknown, NULL, or of another type.
func ValueOf[V any](vals Values, name string) (V, bool) {
	fv, ok := vals.m[name]
	if !ok || fv.null {
		var zero V
		return zero, false
	}
	v, ok := fv.v.(V)
	return v, ok
}

// FieldDef is a field of a resource over rows of type T. Build one with a
// kind constructor such as Text or Money.
type FieldDef[T any] interface {
	meta() *fieldMeta
	rowValue(row *T) (any, bool)
	cell(ctx context.Context, env *renderEnv, row *T) cellData
	formRaw(env *renderEnv, row *T) []string
	formOf(env *renderEnv, v any, null bool) []string
	defaultRaw(ctx context.Context, env *renderEnv, vals Values) ([]string, bool)
	decode(env *renderEnv, raw []string) (v any, null bool, err error)
	check(ctx context.Context, v any, null bool, vals Values) error
	equal(a any, aNull bool, b any, bNull bool) bool
	assignment(v any, null bool) (nock.Assignment, bool)
	hasAssign() bool
	searchExpr(term string) nock.Expr
	sortExpr() nock.Expr
	visibleWhen(ctx context.Context, vals Values) bool
	readOnlyFor(ctx context.Context, row *T) bool
	options(ctx context.Context, vals Values) ([]Option, error)
	auditValue(v any, null bool) any
	verifyChoice(ctx context.Context, v any, null bool) error
}

type fieldMeta struct {
	name, kind             string
	label, help, ph        string
	onIndex, onDetail      bool
	onForms, createOnly    bool
	readOnly               bool
	editable               bool
	required, nullable     bool
	unique                 bool
	sortable, searchable   bool
	sensitive, auditValues bool
	can, canEdit           rbac.Permission
	dependsOn              []string
	opts                   []Option
	rows                   int
	step, suffix, currency string
	hasCurrencyFrom        bool
	hasVisibleWhen         bool
	hasOptionsFunc         bool
	hasDefault             bool
	computed               bool
	float                  bool
	colName, colTable      string
	valueType              string
	target                 func(p *Panel) (resourceRT, error)
	upload                 *Upload
	errs                   []error
}

func (m *fieldMeta) displayLabel() string {
	if m.label != "" {
		return m.label
	}
	return humanize(m.name)
}

// codec is how a kind moves values of type V between rows, forms, and text.
type codec[V any] struct {
	parse  func(env *renderEnv, raw []string) (v V, empty bool, err error)
	form   func(env *renderEnv, v V) []string
	show   func(env *renderEnv, v V) string
	equal  func(a, b V) bool
	cmp    func(a, b V) int
	length func(v V) int
	toJSON bool
}

// Field is one typed field of a resource over rows of type T with values of
// type V. Its modifiers return the field, so definitions chain.
type Field[T, V any] struct {
	fieldMeta
	get        Getter[T, V]
	c          codec[V]
	col        nock.Column
	set        func(V) nock.Assignment
	setNull    func() nock.Assignment
	search     func(string) nock.Expr
	min, max   *V
	minLen     int
	maxLen     int
	pattern    *regexp.Regexp
	email, url bool
	validators []func(context.Context, V, Values) error
	visibleFn  func(context.Context, Values) bool
	optionsFn  func(context.Context, Values) ([]Option, error)
	defaultFn  func(context.Context, Values) V
	readOnlyFn func(context.Context, *T) bool
	format     func(V) string
	link       func(*T) string
	currencyFn func(*T) string
	badge      func(*T) (string, Tone)
}

func newField[T, V any](kind, name string, get Getter[T, V], c codec[V]) *Field[T, V] {
	f := &Field[T, V]{fieldMeta: fieldMeta{name: name, kind: kind, onIndex: true, onDetail: true, onForms: true, valueType: reflect.TypeFor[V]().String()}, get: get, c: c, maxLen: -1}
	if !validName(name) {
		f.errs = append(f.errs, fmt.Errorf("field name %q must be lower snake case", name))
	}
	if get == nil && kind != kindBadge {
		f.errs = append(f.errs, fmt.Errorf("field %q has no getter", name))
	}
	return f
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func validName(s string) bool { return nameRE.MatchString(s) }

// Col binds the field to a column: sorting, searching, and writes use it.
func (f *Field[T, V]) Col(c nock.Col[V]) *Field[T, V] {
	f.col, f.colName, f.colTable = c, c.ColumnName(), c.TableName()
	f.set = func(v V) nock.Assignment { return c.Set(v) }
	f.setNull = c.SetNull
	f.search = c.ContainsFold
	return f
}

// ColJSON binds a list or object field to a column that stores JSON.
func (f *Field[T, V]) ColJSON(c nock.Col[[]byte]) *Field[T, V] {
	f.col, f.colName, f.colTable = c, c.ColumnName(), c.TableName()
	f.set = func(v V) nock.Assignment {
		b, err := jsonOf(any(v))
		if err != nil {
			return c.SetNull()
		}
		return c.Set(b)
	}
	f.setNull = c.SetNull
	return f
}

// Label sets the field's display label.
func (f *Field[T, V]) Label(s string) *Field[T, V] { f.label = s; return f }

// Help sets the hint shown under the input.
func (f *Field[T, V]) Help(s string) *Field[T, V] { f.help = s; return f }

// Placeholder sets the input's placeholder text.
func (f *Field[T, V]) Placeholder(s string) *Field[T, V] { f.ph = s; return f }

// HideFromIndex leaves the field out of the index table.
func (f *Field[T, V]) HideFromIndex() *Field[T, V] { f.onIndex = false; return f }

// HideFromDetail leaves the field out of the detail page.
func (f *Field[T, V]) HideFromDetail() *Field[T, V] { f.onDetail = false; return f }

// OnlyOnIndex shows the field on the index table only.
func (f *Field[T, V]) OnlyOnIndex() *Field[T, V] {
	f.onIndex, f.onDetail, f.onForms = true, false, false
	return f
}

// OnlyOnDetail shows the field on the detail page only.
func (f *Field[T, V]) OnlyOnDetail() *Field[T, V] {
	f.onIndex, f.onDetail, f.onForms = false, true, false
	return f
}

// OnlyOnForms shows the field on the create and edit forms only.
func (f *Field[T, V]) OnlyOnForms() *Field[T, V] {
	f.onIndex, f.onDetail, f.onForms = false, false, true
	return f
}

// ExceptOnForms leaves the field off the create and edit forms.
func (f *Field[T, V]) ExceptOnForms() *Field[T, V] { f.onForms = false; return f }

// CreateOnly makes the field editable on the create form only.
func (f *Field[T, V]) CreateOnly() *Field[T, V] { f.createOnly = true; return f }

// ReadOnly shows the field on forms without letting anyone change it.
func (f *Field[T, V]) ReadOnly() *Field[T, V] { f.readOnly = true; return f }

// ReadOnlyWhen makes the field read-only for rows where fn is true.
func (f *Field[T, V]) ReadOnlyWhen(fn func(ctx context.Context, row *T) bool) *Field[T, V] {
	f.readOnlyFn = fn
	return f
}

// Editable lets a Status field be changed on forms.
func (f *Field[T, V]) Editable() *Field[T, V] { f.editable = true; return f }

// Required rejects an empty value.
func (f *Field[T, V]) Required() *Field[T, V] { f.required = true; return f }

// Nullable stores empty input as NULL.
func (f *Field[T, V]) Nullable() *Field[T, V] { f.nullable = true; return f }

// Unique shows a unique-constraint violation as an error on this field.
func (f *Field[T, V]) Unique() *Field[T, V] { f.unique = true; return f }

// MinLen sets the shortest allowed text length.
func (f *Field[T, V]) MinLen(n int) *Field[T, V] { f.minLen = n; return f }

// MaxLen sets the longest allowed text length.
func (f *Field[T, V]) MaxLen(n int) *Field[T, V] { f.maxLen = n; return f }

// Min sets the smallest allowed value: minor units for Money.
func (f *Field[T, V]) Min(v V) *Field[T, V] { f.min = &v; return f }

// Max sets the largest allowed value: minor units for Money.
func (f *Field[T, V]) Max(v V) *Field[T, V] { f.max = &v; return f }

// Pattern requires text values to match the regular expression re.
func (f *Field[T, V]) Pattern(re string) *Field[T, V] {
	c, err := regexp.Compile(re)
	if err != nil {
		f.errs = append(f.errs, fmt.Errorf("field %q: pattern: %w", f.name, err))
		return f
	}
	f.pattern = c
	return f
}

// Email requires the value to be an email address.
func (f *Field[T, V]) Email() *Field[T, V] { f.email = true; return f }

// URL requires the value to be a URL.
func (f *Field[T, V]) URL() *Field[T, V] { f.url = true; return f }

// Validate adds a check that runs after the built-in ones.
func (f *Field[T, V]) Validate(fn func(ctx context.Context, v V, vals Values) error) *Field[T, V] {
	f.validators = append(f.validators, fn)
	return f
}

// Sortable lets the index table sort by this field.
func (f *Field[T, V]) Sortable() *Field[T, V] { f.sortable = true; return f }

// Searchable includes the field in the index search.
func (f *Field[T, V]) Searchable() *Field[T, V] { f.searchable = true; return f }

// DependsOn re-evaluates this field's VisibleWhen, OptionsFunc,
// DefaultFunc, and ReadOnlyWhen on the server when the named fields change.
func (f *Field[T, V]) DependsOn(names ...string) *Field[T, V] {
	f.dependsOn = append(f.dependsOn, names...)
	return f
}

// VisibleWhen shows the field on forms only while fn returns true for the
// form's current values.
func (f *Field[T, V]) VisibleWhen(fn func(ctx context.Context, vals Values) bool) *Field[T, V] {
	f.visibleFn, f.hasVisibleWhen = fn, true
	return f
}

// OptionsFunc computes the field's options from the form's current values.
func (f *Field[T, V]) OptionsFunc(fn func(ctx context.Context, vals Values) ([]Option, error)) *Field[T, V] {
	f.optionsFn, f.hasOptionsFunc = fn, true
	return f
}

// DefaultFunc computes the field's initial value on the create form from the
// form's current values.
func (f *Field[T, V]) DefaultFunc(fn func(ctx context.Context, vals Values) V) *Field[T, V] {
	f.defaultFn, f.hasDefault = fn, true
	return f
}

// Can hides the field from subjects without perm everywhere: pages, Live
// frames, exports, search, form submissions, and audit metadata.
func (f *Field[T, V]) Can(perm rbac.Permission) *Field[T, V] { f.can = perm; return f }

// CanEdit makes the field read-only for subjects without perm.
func (f *Field[T, V]) CanEdit(perm rbac.Permission) *Field[T, V] { f.canEdit = perm; return f }

// Sensitive keeps the value out of audit metadata, exports, and search.
func (f *Field[T, V]) Sensitive() *Field[T, V] { f.sensitive = true; return f }

// AuditValues records the before and after values in audit metadata.
func (f *Field[T, V]) AuditValues() *Field[T, V] { f.auditValues = true; return f }

// Format replaces the display text of a value.
func (f *Field[T, V]) Format(fn func(V) string) *Field[T, V] { f.format = fn; return f }

// Link makes the displayed value a link to fn(row).
func (f *Field[T, V]) Link(fn func(row *T) string) *Field[T, V] { f.link = fn; return f }

// CurrencyFrom reads a Money field's ISO 4217 code from the row.
func (f *Field[T, V]) CurrencyFrom(fn func(*T) string) *Field[T, V] {
	if f.kind != kindMoney {
		f.errs = append(f.errs, fmt.Errorf("field %q: CurrencyFrom is for Money fields", f.name))
		return f
	}
	f.currencyFn, f.hasCurrencyFrom = fn, true
	return f
}

// Rows sets the height of a Textarea or Markdown input.
func (f *Field[T, V]) Rows(n int) *Field[T, V] { f.rows = n; return f }

// Step sets the input step of a Number field.
func (f *Field[T, V]) Step(s string) *Field[T, V] { f.step = s; return f }

// Suffix is shown after a Number value, such as a unit.
func (f *Field[T, V]) Suffix(s string) *Field[T, V] { f.suffix = s; return f }

func (f *Field[T, V]) meta() *fieldMeta { return &f.fieldMeta }

func (f *Field[T, V]) rowValue(row *T) (any, bool) {
	if f.get == nil {
		return nil, false
	}
	v, ok := f.get(row)
	return v, ok
}

func (f *Field[T, V]) formRaw(env *renderEnv, row *T) []string {
	if row == nil || f.get == nil {
		return nil
	}
	v, ok := f.get(row)
	if !ok {
		return nil
	}
	return f.c.form(env, v)
}

func (f *Field[T, V]) formOf(env *renderEnv, a any, null bool) []string {
	if null {
		return nil
	}
	v, _ := a.(V)
	return f.c.form(env, v)
}

func (f *Field[T, V]) defaultRaw(ctx context.Context, env *renderEnv, vals Values) ([]string, bool) {
	if f.defaultFn == nil {
		return nil, false
	}
	return f.c.form(env, f.defaultFn(ctx, vals)), true
}

func (f *Field[T, V]) decode(env *renderEnv, raw []string) (any, bool, error) {
	v, empty, err := f.c.parse(env, raw)
	if err != nil {
		return nil, false, err
	}
	if empty && f.nullable {
		return nil, true, nil
	}
	return v, false, nil
}

func (f *Field[T, V]) check(ctx context.Context, a any, null bool, vals Values) error {
	if null {
		if f.required {
			return errors.New("is required")
		}
		return nil
	}
	v, _ := a.(V)
	if f.required && f.isEmpty(v) {
		return errors.New("is required")
	}
	switch f.kind {
	case kindSelect, kindStatus, kindMultiSelect:
		opts, err := f.options(ctx, vals)
		if err != nil {
			return err
		}
		var picked []string
		switch x := any(v).(type) {
		case string:
			if x != "" {
				picked = []string{x}
			}
		case []string:
			picked = x
		}
		for _, s := range picked {
			if o, ok := findOption(opts, s); !ok || o.disabled {
				return errors.New("is not one of the choices")
			}
		}
	}
	if f.c.length != nil {
		n := f.c.length(v)
		if f.minLen > 0 && n < f.minLen && n > 0 {
			return fmt.Errorf("must be at least %d characters", f.minLen)
		}
		if f.maxLen >= 0 && n > f.maxLen {
			return fmt.Errorf("must be at most %d characters", f.maxLen)
		}
	}
	if f.c.cmp != nil {
		if f.min != nil && f.c.cmp(v, *f.min) < 0 {
			return fmt.Errorf("must be at least %s", f.c.show(nil, *f.min))
		}
		if f.max != nil && f.c.cmp(v, *f.max) > 0 {
			return fmt.Errorf("must be at most %s", f.c.show(nil, *f.max))
		}
	}
	if s, ok := any(v).(string); ok && s != "" {
		if f.pattern != nil && !f.pattern.MatchString(s) {
			return errors.New("is not in the expected format")
		}
		if f.email {
			if a, err := mail.ParseAddress(s); err != nil || a.Address != s {
				return errors.New("must be an email address")
			}
		}
		if f.url {
			if u, err := url.Parse(s); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return errors.New("must be an http or https URL")
			}
		}
	}
	for _, fn := range f.validators {
		if err := fn(ctx, v, vals); err != nil {
			return err
		}
	}
	return nil
}

func (f *Field[T, V]) isEmpty(v V) bool {
	switch x := any(v).(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []string:
		return len(x) == 0
	case []byte:
		return len(x) == 0
	}
	return false
}

func (f *Field[T, V]) equal(a any, aNull bool, b any, bNull bool) bool {
	if aNull || bNull {
		return aNull == bNull
	}
	av, _ := a.(V)
	bv, _ := b.(V)
	return f.c.equal(av, bv)
}

func (f *Field[T, V]) hasAssign() bool { return f.set != nil }

func (f *Field[T, V]) assignment(a any, null bool) (nock.Assignment, bool) {
	if f.set == nil {
		return nock.Assignment{}, false
	}
	if null {
		return f.setNull(), true
	}
	v, _ := a.(V)
	return f.set(v), true
}

func (f *Field[T, V]) searchExpr(term string) nock.Expr {
	if f.search == nil {
		return nil
	}
	return f.search(term)
}

func (f *Field[T, V]) sortExpr() nock.Expr {
	if f.col == nil {
		return nil
	}
	return f.col
}

func (f *Field[T, V]) visibleWhen(ctx context.Context, vals Values) bool {
	return f.visibleFn == nil || f.visibleFn(ctx, vals)
}

func (f *Field[T, V]) readOnlyFor(ctx context.Context, row *T) bool {
	if f.readOnly || f.computed {
		return true
	}
	return row != nil && f.readOnlyFn != nil && f.readOnlyFn(ctx, row)
}

func (f *Field[T, V]) options(ctx context.Context, vals Values) ([]Option, error) {
	if f.optionsFn != nil {
		return f.optionsFn(ctx, vals)
	}
	return f.opts, nil
}

func (f *Field[T, V]) auditValue(a any, null bool) any {
	if null {
		return nil
	}
	v, _ := a.(V)
	if b, ok := any(v).([]byte); ok {
		return string(b)
	}
	return v
}

// verifyChoice checks a changed BelongsTo value against the target as the
// subject in ctx, so a form cannot point at a row outside the subject's
// scope.
func (f *Field[T, V]) verifyChoice(ctx context.Context, a any, null bool) error {
	if f.target == nil || null {
		return nil
	}
	p := panelFrom(ctx)
	if p == nil {
		return errors.New("is not a record you can choose")
	}
	trt, err := f.target(p)
	if err != nil {
		return err
	}
	v, _ := a.(V)
	if _, _, err := trt.titleOf(ctx, first(f.c.form(nil, v))); err != nil {
		return errors.New("is not a record you can choose")
	}
	return nil
}

func humanize(name string) string {
	s := strings.ReplaceAll(name, "_", " ")
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r)) + s[size:]
}
