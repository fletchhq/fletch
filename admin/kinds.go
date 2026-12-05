package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fletchhq/fletch/admin/internal/views"
)

type cellData = views.Cell

const (
	kindText        = "text"
	kindTextarea    = "textarea"
	kindMarkdown    = "markdown"
	kindNumber      = "number"
	kindMoney       = "money"
	kindBoolean     = "boolean"
	kindToggle      = "toggle"
	kindSelect      = "select"
	kindMultiSelect = "multiselect"
	kindTags        = "tags"
	kindStatus      = "status"
	kindBadge       = "badge"
	kindDate        = "date"
	kindDateTime    = "datetime"
	kindJSON        = "json"
	kindKeyValue    = "keyvalue"
	kindBelongsTo   = "belongsto"
	kindFile        = "file"
	kindImage       = "image"
)

func first(raw []string) string {
	if len(raw) == 0 {
		return ""
	}
	return raw[0]
}

var stringCodec = codec[string]{
	parse: func(_ *renderEnv, raw []string) (string, bool, error) {
		s := strings.ReplaceAll(first(raw), "\r\n", "\n")
		if !utf8.ValidString(s) {
			return "", false, errors.New("is not valid text")
		}
		return s, strings.TrimSpace(s) == "", nil
	},
	form:   func(_ *renderEnv, v string) []string { return []string{v} },
	show:   func(_ *renderEnv, v string) string { return v },
	equal:  func(a, b string) bool { return a == b },
	length: utf8.RuneCountInString,
}

// Text is a single-line string field.
func Text[T any](name string, get Getter[T, string]) *Field[T, string] {
	return newField(kindText, name, get, stringCodec)
}

// Textarea is a multi-line string field.
func Textarea[T any](name string, get Getter[T, string]) *Field[T, string] {
	f := newField(kindTextarea, name, get, stringCodec)
	f.rows = 4
	return f
}

// Markdown is a string field shown through the panel's WithMarkdown
// renderer, or as escaped text without one.
func Markdown[T any](name string, get Getter[T, string]) *Field[T, string] {
	f := newField(kindMarkdown, name, get, stringCodec)
	f.rows = 8
	return f
}

// Numeric constrains the value types of Number fields.
type Numeric interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~float32 | ~float64
}

func isFloat[N Numeric]() bool {
	half := 0.5
	return N(half) != 0
}

func numberCodec[N Numeric]() codec[N] {
	return codec[N]{
		parse: func(_ *renderEnv, raw []string) (N, bool, error) {
			s := strings.ReplaceAll(strings.TrimSpace(first(raw)), ",", "")
			if s == "" {
				return 0, true, nil
			}
			if isFloat[N]() {
				f, err := strconv.ParseFloat(s, 64)
				if err != nil {
					return 0, false, errors.New("must be a number")
				}
				return N(f), false, nil
			}
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				if _, ferr := strconv.ParseFloat(s, 64); ferr == nil {
					return 0, false, errors.New("must be a whole number")
				}
				return 0, false, errors.New("must be a number")
			}
			if int64(N(n)) != n || (n < 0 && N(n) > 0) {
				return 0, false, errors.New("is out of range")
			}
			return N(n), false, nil
		},
		form:  func(_ *renderEnv, v N) []string { return []string{numberText(v)} },
		show:  func(_ *renderEnv, v N) string { return numberText(v) },
		equal: func(a, b N) bool { return a == b },
		cmp: func(a, b N) int {
			switch {
			case a < b:
				return -1
			case a > b:
				return 1
			}
			return 0
		},
	}
}

func numberText[N Numeric](v N) string {
	if isFloat[N]() {
		return strconv.FormatFloat(float64(v), 'f', -1, 64)
	}
	if v < 0 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatUint(uint64(v), 10)
}

// Number is an integer or float field.
func Number[T any, N Numeric](name string, get Getter[T, N]) *Field[T, N] {
	f := newField(kindNumber, name, get, numberCodec[N]())
	f.float = isFloat[N]()
	return f
}

// Money is an amount in integer minor units (cents for USD) of the ISO 4217
// currency code. Input is parsed exactly; there are no floats.
func Money[T any](name string, get Getter[T, int64], currency string) *Field[T, int64] {
	c := codec[int64]{
		parse: func(_ *renderEnv, raw []string) (int64, bool, error) {
			s := strings.TrimSpace(first(raw))
			if s == "" {
				return 0, true, nil
			}
			n, err := parseMoney(s, currency)
			return n, false, err
		},
		form:  func(_ *renderEnv, v int64) []string { return []string{moneyDecimal(v, currency, false)} },
		show:  func(env *renderEnv, v int64) string { return env.money(v, currency) },
		equal: func(a, b int64) bool { return a == b },
		cmp: func(a, b int64) int {
			switch {
			case a < b:
				return -1
			case a > b:
				return 1
			}
			return 0
		},
	}
	f := newField(kindMoney, name, get, c)
	f.currency = currency
	if !knownCurrency(currency) {
		f.errs = append(f.errs, fmt.Errorf("field %q: %q is not an ISO 4217 currency code", name, currency))
	}
	return f
}

var boolCodec = codec[bool]{
	parse: func(_ *renderEnv, raw []string) (bool, bool, error) {
		switch first(raw) {
		case "", "false", "0", "off":
			return false, false, nil
		case "true", "1", "on":
			return true, false, nil
		}
		return false, false, errors.New("must be true or false")
	},
	form: func(_ *renderEnv, v bool) []string {
		if v {
			return []string{"true"}
		}
		return nil
	},
	show: func(_ *renderEnv, v bool) string {
		if v {
			return "Yes"
		}
		return "No"
	},
	equal: func(a, b bool) bool { return a == b },
}

// Boolean is a checkbox field.
func Boolean[T any](name string, get Getter[T, bool]) *Field[T, bool] {
	return newField(kindBoolean, name, get, boolCodec)
}

// Toggle is a switch field.
func Toggle[T any](name string, get Getter[T, bool]) *Field[T, bool] {
	return newField(kindToggle, name, get, boolCodec)
}

func optionCodec(opts *[]Option) codec[string] {
	c := stringCodec
	c.length = nil
	c.show = func(_ *renderEnv, v string) string {
		if o, ok := findOption(*opts, v); ok {
			return o.Label
		}
		return v
	}
	return c
}

// Select is a string field with a fixed or computed list of options.
func Select[T any](name string, get Getter[T, string], opts ...Option) *Field[T, string] {
	f := newField[T, string](kindSelect, name, get, codec[string]{})
	f.opts = opts
	f.c = optionCodec(&f.opts)
	return f
}

// Status is a Select shown as a toned badge. It is read-only on forms
// unless Editable.
func Status[T any](name string, get Getter[T, string], opts ...Option) *Field[T, string] {
	f := Select(name, get, opts...)
	f.kind = kindStatus
	return f
}

// Badge is a computed, read-only badge.
func Badge[T any](name string, fn func(*T) (string, Tone)) *Field[T, string] {
	f := newField[T, string](kindBadge, name, func(row *T) (string, bool) {
		s, _ := fn(row)
		return s, true
	}, stringCodec)
	f.badge = fn
	f.computed, f.onForms = true, false
	return f
}

var listCodec = codec[[]string]{
	parse: func(_ *renderEnv, raw []string) ([]string, bool, error) {
		var out []string
		for _, s := range raw {
			if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
				if !utf8.ValidString(s) {
					return nil, false, errors.New("is not valid text")
				}
				out = append(out, s)
			}
		}
		return out, len(out) == 0, nil
	},
	form:   func(_ *renderEnv, v []string) []string { return slices.Clone(v) },
	show:   func(_ *renderEnv, v []string) string { return strings.Join(v, ", ") },
	equal:  func(a, b []string) bool { return slices.Equal(a, b) },
	length: func(v []string) int { return len(v) },
	toJSON: true,
}

// MultiSelect is a list of option values, usually stored with ColJSON.
func MultiSelect[T any](name string, get Getter[T, []string], opts ...Option) *Field[T, []string] {
	f := newField(kindMultiSelect, name, get, listCodec)
	f.opts = opts
	return f
}

// Tags is a free-form list of strings, usually stored with ColJSON.
func Tags[T any](name string, get Getter[T, []string]) *Field[T, []string] {
	return newField(kindTags, name, get, listCodec)
}

func timeCodec(date bool) codec[time.Time] {
	layout := "2006-01-02T15:04"
	if date {
		layout = "2006-01-02"
	}
	return codec[time.Time]{
		parse: func(env *renderEnv, raw []string) (time.Time, bool, error) {
			s := strings.TrimSpace(first(raw))
			if s == "" {
				return time.Time{}, true, nil
			}
			if date {
				t, err := time.ParseInLocation(layout, s, time.UTC)
				if err != nil {
					return time.Time{}, false, errors.New("must be a date such as 2026-12-04")
				}
				return t, false, nil
			}
			t, err := time.ParseInLocation(layout, s, env.loc())
			if err != nil {
				return time.Time{}, false, errors.New("must be a date and time")
			}
			return t.UTC(), false, nil
		},
		form: func(env *renderEnv, v time.Time) []string {
			if v.IsZero() {
				return nil
			}
			if date {
				return []string{v.Format(layout)}
			}
			return []string{v.In(env.loc()).Format(layout)}
		},
		show: func(env *renderEnv, v time.Time) string {
			if date {
				return v.Format("Jan 2, 2006")
			}
			return v.In(env.loc()).Format("Jan 2, 2006, 3:04 PM")
		},
		equal: func(a, b time.Time) bool {
			if date {
				return a.Format(layout) == b.Format(layout)
			}
			return a.Truncate(time.Minute).Equal(b.Truncate(time.Minute))
		},
		cmp: func(a, b time.Time) int { return a.Compare(b) },
	}
}

// Date is a calendar date. It is stored and shown without a time zone.
func Date[T any](name string, get Getter[T, time.Time]) *Field[T, time.Time] {
	return newField(kindDate, name, get, timeCodec(true))
}

// DateTime is an instant, stored in UTC and shown in the panel's zone.
func DateTime[T any](name string, get Getter[T, time.Time]) *Field[T, time.Time] {
	return newField(kindDateTime, name, get, timeCodec(false))
}

var jsonCodec = codec[[]byte]{
	parse: func(_ *renderEnv, raw []string) ([]byte, bool, error) {
		s := strings.TrimSpace(first(raw))
		if s == "" {
			return nil, true, nil
		}
		if !json.Valid([]byte(s)) {
			return nil, false, errors.New("must be valid JSON")
		}
		var buf bytes.Buffer
		_ = json.Compact(&buf, []byte(s))
		return buf.Bytes(), false, nil
	},
	form: func(_ *renderEnv, v []byte) []string {
		if len(v) == 0 {
			return nil
		}
		var buf bytes.Buffer
		if json.Indent(&buf, v, "", "  ") != nil {
			return []string{string(v)}
		}
		return []string{buf.String()}
	},
	show: func(_ *renderEnv, v []byte) string { return string(v) },
	equal: func(a, b []byte) bool {
		var x, y bytes.Buffer
		if json.Compact(&x, a) != nil || json.Compact(&y, b) != nil {
			return bytes.Equal(a, b)
		}
		return bytes.Equal(x.Bytes(), y.Bytes())
	},
}

// JSON is a JSON document field.
func JSON[T any](name string, get Getter[T, []byte]) *Field[T, []byte] {
	f := newField(kindJSON, name, get, jsonCodec)
	f.rows = 8
	return f
}

// KeyValue is a JSON object of string values, edited as rows.
func KeyValue[T any](name string, get Getter[T, []byte]) *Field[T, []byte] {
	c := jsonCodec
	c.parse = func(env *renderEnv, raw []string) ([]byte, bool, error) {
		b, empty, err := jsonCodec.parse(env, raw)
		if err != nil || empty {
			return b, empty, err
		}
		var m map[string]string
		if json.Unmarshal(b, &m) != nil {
			return nil, false, errors.New("must be an object of text values")
		}
		delete(m, "")
		if len(m) == 0 {
			return nil, true, nil
		}
		out, _ := json.Marshal(m)
		return out, false, nil
	}
	c.form = func(_ *renderEnv, v []byte) []string {
		if len(v) == 0 {
			return nil
		}
		return []string{string(v)}
	}
	return newField(kindKeyValue, name, get, c)
}

func kvPairs(b []byte) []views.Pair {
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]views.Pair, len(keys))
	for i, k := range keys {
		out[i] = views.Pair{Key: k, Value: m[k]}
	}
	return out
}

func jsonOf(v any) ([]byte, error) {
	if l, ok := v.([]string); ok && l == nil {
		v = []string{}
	}
	return json.Marshal(v)
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}

// cell renders the field's value of row for the index (env.detail false)
// or the detail view.
func (f *Field[T, V]) cell(ctx context.Context, env *renderEnv, row *T) cellData {
	var c cellData
	if f.link != nil {
		c.Href = f.link(row)
	}
	if f.badge != nil {
		text, tone := f.badge(row)
		c.Kind, c.Text, c.Tone = "badge", text, string(tone)
		return c
	}
	v, ok := f.get(row)
	if !ok {
		c.Kind, c.Text = "null", "—"
		return c
	}
	if f.target != nil {
		return f.belongsCell(ctx, env, c, v)
	}
	if f.upload != nil {
		return f.fileCell(ctx, env, c, row, v)
	}
	if f.format != nil {
		c.Kind, c.Text = "text", f.format(v)
		return c
	}
	switch x := any(v).(type) {
	case string:
		switch f.kind {
		case kindStatus:
			c.Kind, c.Text, c.Tone = "badge", x, string(Neutral)
			if o, ok := findOption(f.opts, x); ok {
				c.Text, c.Tone = o.Label, string(o.tone)
			}
		case kindSelect:
			c.Kind, c.Text = "text", f.c.show(env, v)
		case kindMarkdown:
			if !env.detail {
				c.Kind, c.Text = "text", truncate(x, 80)
				break
			}
			c.Kind, c.Text = "pre", x
			if env.markdown != nil {
				if comp, err := env.markdown(ctx, x); err == nil && comp != nil {
					c.Kind, c.HTML = "html", comp
				}
			}
		case kindTextarea:
			c.Kind, c.Text = "text", x
			if !env.detail {
				c.Text = truncate(x, 80)
			} else {
				c.Kind = "pre"
			}
		default:
			c.Kind, c.Text = "text", x
		}
	case int64:
		if f.kind == kindMoney {
			code := f.currency
			if f.currencyFn != nil {
				code = f.currencyFn(row)
			}
			c.Kind, c.Text = "money", env.money(x, code)
			return c
		}
		c.Kind, c.Text = "num", f.c.show(env, v)+f.suffix
	case bool:
		c.Kind, c.True, c.Text = "bool", x, f.c.show(env, v)
	case []string:
		c.Kind = "chips"
		for _, s := range x {
			if o, ok := findOption(f.opts, s); ok {
				s = o.Label
			}
			c.Items = append(c.Items, s)
		}
		if len(c.Items) == 0 {
			c.Kind, c.Text = "null", "—"
		}
	case time.Time:
		c.Kind, c.Text = "date", f.c.show(env, v)
		if f.kind == kindDateTime {
			c.Title = x.UTC().Format(time.RFC3339)
		}
	case []byte:
		switch {
		case f.kind == kindKeyValue:
			c.Kind, c.Pairs = "kv", kvPairs(x)
			if !env.detail {
				c.Kind, c.Text = "mono", truncate(string(x), 60)
			}
		case env.detail:
			c.Kind, c.Text = "json", first(f.c.form(env, v))
		default:
			c.Kind, c.Text = "mono", truncate(string(x), 60)
		}
	default:
		if f.kind == kindNumber {
			c.Kind, c.Text = "num", f.c.show(env, v)+f.suffix
		} else {
			c.Kind, c.Text = "text", f.c.show(env, v)
		}
	}
	return c
}

func (f *Field[T, V]) belongsCell(ctx context.Context, env *renderEnv, c cellData, v V) cellData {
	raw := first(f.c.form(env, v))
	c.Kind, c.Text = "text", raw
	p := panelFrom(ctx)
	if p == nil {
		return c
	}
	trt, err := f.target(p)
	if err != nil {
		return c
	}
	if title, href, err := trt.titleOf(ctx, raw); err == nil {
		c.Text = title
		if c.Href == "" {
			c.Href = href
		}
	}
	return c
}
