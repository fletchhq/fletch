package slot

import (
	"context"
	"net/url"
)

// FormCarrier is implemented by contexts that carry the submitted form of
// the event being handled. Live's *Ctx implements it.
type FormCarrier interface {
	FormValues() url.Values
}

type formKey struct{}

// WithForm returns a context that carries form for Form.
func WithForm(ctx context.Context, form url.Values) context.Context {
	return context.WithValue(ctx, formKey{}, form)
}

// Form returns the submitted form of the event being handled, or an empty
// set. Generated form actions bind their input structs from it.
func Form(ctx context.Context) url.Values {
	if fc, ok := ctx.(FormCarrier); ok {
		if f := fc.FormValues(); f != nil {
			return f
		}
	}
	if f, ok := ctx.Value(formKey{}).(url.Values); ok {
		return f
	}
	return url.Values{}
}

// FieldError reports an invalid form field of an action input.
type FieldError struct {
	Field string
	Msg   string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Msg }
