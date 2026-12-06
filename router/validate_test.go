package router

import (
	"reflect"
	"testing"
)

type vBase struct {
	Slug string `json:"slug" validate:"required"`
}

type vInput struct {
	vBase
	Title string   `json:"title" validate:"required,min=3,max=10"`
	Kind  string   `json:"kind" validate:"omitempty,oneof=post page"`
	Age   int      `query:"age" validate:"min=1,max=120"`
	Tags  []string `json:"tags" validate:"required,max=2"`
	Plain string
}

type vEmbedPtr struct {
	*vBase
	N int `json:"n" validate:"required"`
}

func fields(errs []*BindError) map[string]string {
	m := map[string]string{}
	for _, e := range errs {
		m[e.Field] = e.Msg
	}
	return m
}

func TestValidateStructValid(t *testing.T) {
	in := vInput{vBase: vBase{Slug: "a"}, Title: "hello", Kind: "post", Age: 5, Tags: []string{"x"}}
	if errs := ValidateStruct(in); len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	if errs := ValidateStruct(&in); len(errs) != 0 {
		t.Fatalf("pointer errs = %v", errs)
	}
}

func TestValidateStructCollectsAll(t *testing.T) {
	in := &vInput{Title: "hi", Kind: "other", Age: 200, Tags: []string{"a", "b", "c"}}
	got := fields(ValidateStruct(in))
	want := map[string]string{
		"slug":  "is required",
		"title": "must be at least 3 characters",
		"kind":  "must be one of post, page",
		"age":   "must be at most 120",
		"tags":  "must be at most 2 values",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestValidateStructRules(t *testing.T) {
	tests := []struct {
		name string
		in   vInput
		want map[string]string
	}{
		{"required zero", vInput{vBase: vBase{Slug: "a"}, Title: "abc", Age: 1}, map[string]string{"tags": "is required"}},
		{"max title", vInput{vBase: vBase{Slug: "a"}, Title: "abcdefghijk", Age: 1, Tags: []string{"a"}}, map[string]string{"title": "must be at most 10 characters"}},
		{"min age", vInput{vBase: vBase{Slug: "a"}, Title: "abc", Age: 0, Tags: []string{"a"}}, map[string]string{"age": "must be at least 1"}},
		{"omitempty skips empty kind", vInput{vBase: vBase{Slug: "a"}, Title: "abc", Age: 1, Tags: []string{"a"}}, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fields(ValidateStruct(tt.in)); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateStructNilAndNonStruct(t *testing.T) {
	var np *vInput
	for _, v := range []any{nil, np, 5, "x", []int{1}, map[string]int{}} {
		if errs := ValidateStruct(v); errs != nil {
			t.Errorf("ValidateStruct(%#v) = %v, want nil", v, errs)
		}
	}
}

func TestValidateStructEmbeddedPointer(t *testing.T) {
	if got := fields(ValidateStruct(vEmbedPtr{})); !reflect.DeepEqual(got, map[string]string{"n": "is required"}) {
		t.Fatalf("nil embedded: %v", got)
	}
	got := fields(ValidateStruct(vEmbedPtr{vBase: &vBase{}, N: 1}))
	if !reflect.DeepEqual(got, map[string]string{"slug": "is required"}) {
		t.Fatalf("set embedded: %v", got)
	}
}

func TestValidateStructBadTag(t *testing.T) {
	type bad struct {
		A string `validate:"bogus"`
	}
	errs := ValidateStruct(bad{})
	if len(errs) != 1 || errs[0].Field != "A" {
		t.Fatalf("errs = %v", errs)
	}
}

func TestValidateStructMatchesCheck(t *testing.T) {
	type one struct {
		N int `validate:"oneof=1 2 3"`
	}
	if errs := ValidateStruct(one{N: 2}); len(errs) != 0 {
		t.Fatal(errs)
	}
	errs := ValidateStruct(one{N: 9})
	if len(errs) != 1 || errs[0].Msg != "must be one of 1, 2, 3" {
		t.Fatalf("errs = %v", errs)
	}
}
