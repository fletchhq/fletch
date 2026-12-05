package admin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fletchhq/fletch/admin/internal/views"
)

// Input is one typed input of an action's dialog. Its pointer accessor both
// reads and writes the field of the input struct In, with no reflection.
type Input[In any] struct {
	name, label, help, kind string
	required, auditValue    bool
	opts                    []Option
	min, max                *float64
	maxLen                  int
	def                     string
	currency                string
	target                  func(p *Panel) (resourceRT, error)
	parse                   func(env *renderEnv, raw string) (v any, empty bool, err error)
	assign                  func(in *In, v any)
	show                    func(env *renderEnv, in *In) string
	num                     func(v any) float64
	validators              []func(ctx context.Context, in *In) error
	errs                    []error
}

func newInput[In any](kind, name string) *Input[In] {
	in := &Input[In]{name: name, kind: kind, maxLen: -1}
	if !validName(name) {
		in.errs = append(in.errs, fmt.Errorf("input name %q must be lower snake case", name))
	}
	return in
}

func stringInput[In any](kind, name string, ptr func(*In) *string) *Input[In] {
	in := newInput[In](kind, name)
	in.parse = func(_ *renderEnv, raw string) (any, bool, error) {
		s := strings.ReplaceAll(raw, "\r\n", "\n")
		if !utf8.ValidString(s) {
			return nil, false, errors.New("is not valid text")
		}
		return s, strings.TrimSpace(s) == "", nil
	}
	in.assign = func(x *In, v any) { *ptr(x) = v.(string) }
	in.show = func(_ *renderEnv, x *In) string { return *ptr(x) }
	return in
}

// InText is a single-line text input.
func InText[In any](name string, ptr func(*In) *string) *Input[In] {
	return stringInput(kindText, name, ptr)
}

// InTextarea is a multi-line text input.
func InTextarea[In any](name string, ptr func(*In) *string) *Input[In] {
	return stringInput(kindTextarea, name, ptr)
}

// InSelect picks one of opts.
func InSelect[In any](name string, ptr func(*In) *string, opts ...Option) *Input[In] {
	in := stringInput(kindSelect, name, ptr)
	in.opts = opts
	return in
}

// InNumber is a whole or decimal number input.
func InNumber[In any, N Numeric](name string, ptr func(*In) *N) *Input[In] {
	in := newInput[In](kindNumber, name)
	c := numberCodec[N]()
	in.parse = func(env *renderEnv, raw string) (any, bool, error) {
		v, empty, err := c.parse(env, []string{raw})
		return v, empty, err
	}
	in.assign = func(x *In, v any) { *ptr(x) = v.(N) }
	in.show = func(_ *renderEnv, x *In) string { return numberText(*ptr(x)) }
	in.num = func(v any) float64 { return float64(v.(N)) }
	return in
}

// InMoney is an amount in minor units of currency, entered as a decimal.
func InMoney[In any](name string, ptr func(*In) *int64, currency string) *Input[In] {
	in := newInput[In](kindMoney, name)
	in.currency = currency
	if !knownCurrency(currency) {
		in.errs = append(in.errs, fmt.Errorf("input %q: unknown currency %q", name, currency))
	}
	in.parse = func(_ *renderEnv, raw string) (any, bool, error) {
		if strings.TrimSpace(raw) == "" {
			return int64(0), true, nil
		}
		v, err := parseMoney(raw, currency)
		return v, false, err
	}
	in.assign = func(x *In, v any) { *ptr(x) = v.(int64) }
	in.show = func(_ *renderEnv, x *In) string { return moneyDecimal(*ptr(x), currency, false) }
	in.num = func(v any) float64 { return float64(v.(int64)) }
	return in
}

// InToggle is an on/off switch.
func InToggle[In any](name string, ptr func(*In) *bool) *Input[In] {
	in := newInput[In](kindToggle, name)
	in.parse = func(_ *renderEnv, raw string) (any, bool, error) { return raw == "true", false, nil }
	in.assign = func(x *In, v any) { *ptr(x) = v.(bool) }
	in.show = func(_ *renderEnv, x *In) string { return strconv.FormatBool(*ptr(x)) }
	return in
}

// InDate is a date input in the panel's time zone.
func InDate[In any](name string, ptr func(*In) *time.Time) *Input[In] {
	in := newInput[In](kindDate, name)
	c := timeCodec(true)
	in.parse = func(env *renderEnv, raw string) (any, bool, error) {
		v, empty, err := c.parse(env, []string{raw})
		return v, empty, err
	}
	in.assign = func(x *In, v any) { *ptr(x) = v.(time.Time) }
	in.show = func(env *renderEnv, x *In) string {
		if ptr(x).IsZero() {
			return ""
		}
		return first(c.form(env, *ptr(x)))
	}
	return in
}

// InBelongsTo picks a row of target with a search box. The search and the
// chosen row are checked as the current subject, under target's scope.
func InBelongsTo[In any, R any, RID comparable](name string, ptr func(*In) *RID, target *Resource[R, RID]) *Input[In] {
	in := newInput[In](kindBelongsTo, name)
	in.target = targetOf(target)
	codec := defaultIDCodec[RID]()
	if target != nil {
		if c, err := codecFor[RID](&target.meta); err == nil {
			codec = c
		}
	}
	in.parse = func(_ *renderEnv, raw string) (any, bool, error) {
		if strings.TrimSpace(raw) == "" {
			var zero RID
			return zero, true, nil
		}
		v, err := codec.parse(raw)
		if err != nil {
			return nil, false, errors.New("is not a valid choice")
		}
		return v, false, nil
	}
	in.assign = func(x *In, v any) { *ptr(x) = v.(RID) }
	in.show = func(_ *renderEnv, x *In) string {
		var zero RID
		if *ptr(x) == zero {
			return ""
		}
		return codec.format(*ptr(x))
	}
	return in
}

// Label sets the input's display label.
func (in *Input[In]) Label(s string) *Input[In] { in.label = s; return in }

// Help sets the hint shown under the input.
func (in *Input[In]) Help(s string) *Input[In] { in.help = s; return in }

// Required rejects an empty value.
func (in *Input[In]) Required() *Input[In] { in.required = true; return in }

// Min is the smallest allowed number: minor units for InMoney.
func (in *Input[In]) Min(v float64) *Input[In] { in.min = &v; return in }

// Max is the largest allowed number: minor units for InMoney.
func (in *Input[In]) Max(v float64) *Input[In] { in.max = &v; return in }

// MaxLen sets the longest allowed text length.
func (in *Input[In]) MaxLen(n int) *Input[In] { in.maxLen = n; return in }

// Default is the input's initial value, as it would be typed.
func (in *Input[In]) Default(raw string) *Input[In] { in.def = raw; return in }

// Validate adds a check on the decoded input.
func (in *Input[In]) Validate(fn func(ctx context.Context, x *In) error) *Input[In] {
	in.validators = append(in.validators, fn)
	return in
}

// AuditValue records the input's value in the action's audit event; other
// inputs are recorded by name only.
func (in *Input[In]) AuditValue() *Input[In] { in.auditValue = true; return in }

func (in *Input[In]) displayLabel() string {
	if in.label != "" {
		return in.label
	}
	return humanize(in.name)
}

// decode reads raw into x and checks it. p checks BelongsTo choices.
func (in *Input[In]) decode(ctx context.Context, p *Panel, env *renderEnv, raw string, x *In) (any, error) {
	v, empty, err := in.parse(env, raw)
	if err != nil {
		return nil, err
	}
	if empty {
		if in.required {
			return nil, errors.New("is required")
		}
		return nil, nil
	}
	if in.kind == kindSelect {
		if o, ok := findOption(in.opts, v.(string)); !ok || o.disabled {
			return nil, errors.New("is not one of the choices")
		}
	}
	if s, ok := v.(string); ok && in.maxLen >= 0 && utf8.RuneCountInString(s) > in.maxLen {
		return nil, fmt.Errorf("must be at most %d characters", in.maxLen)
	}
	if in.num != nil {
		n := in.num(v)
		if in.min != nil && n < *in.min {
			return nil, fmt.Errorf("must be at least %s", in.bound(*in.min))
		}
		if in.max != nil && n > *in.max {
			return nil, fmt.Errorf("must be at most %s", in.bound(*in.max))
		}
	}
	if in.target != nil {
		trt, err := in.target(p)
		if err != nil {
			return nil, err
		}
		if _, _, err := trt.titleOf(ctx, raw); err != nil {
			return nil, errors.New("is not a record you can choose")
		}
	}
	in.assign(x, v)
	return v, nil
}

func (in *Input[In]) bound(n float64) string {
	if in.kind == kindMoney {
		return formatMoney(int64(n), in.currency)
	}
	return strconv.FormatFloat(n, 'f', -1, 64)
}

func (in *Input[In]) formField(env *renderEnv, raw []string, msg string) views.FormField {
	ff := views.FormField{
		Name: in.name, ID: "a-" + in.name, Label: in.displayLabel(), Help: in.help,
		Kind: in.kind, Required: in.required, Error: msg, Value: first(raw), Values: raw,
	}
	switch in.kind {
	case kindSelect:
		for _, o := range in.opts {
			ff.Options = append(ff.Options, views.FormOption{Value: o.Value, Label: o.Label, Selected: first(raw) == o.Value, Disabled: o.disabled})
		}
	case kindToggle:
		ff.Checked = first(raw) == "true"
	case kindMoney:
		ff.Prefix, ff.Suffix = strings.TrimSpace(currencySymbol[in.currency]), in.currency
		if ff.Prefix == "" {
			ff.Prefix, ff.Suffix = in.currency, ""
		}
	case kindNumber:
		ff.InputMode = "decimal"
	case kindBelongsTo:
		ff.Combo = views.Combo{Search: "action.search", Pick: "action.pick", Field: in.name, Label: ff.Label, Value: first(raw)}
	}
	return ff
}
