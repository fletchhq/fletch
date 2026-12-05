package schema_test

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai/schema"
)

var update = flag.Bool("update", false, "rewrite testdata/validate.golden.json")

const goldenFile = "testdata/validate.golden.json"

// TestValidateGolden: the non-strict schema of Golden is the one in the
// golden file; cmd/fletch's TestOpenAPIMatchesAISchemaGolden checks that
// fletch gen openapi derives the same from the same struct (RFC D10).
func TestValidateGolden(t *testing.T) {
	m, err := schema.Generate(reflect.TypeFor[Golden](), schema.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.WriteFile(goldenFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("schema of Golden differs from %s:\n%s", goldenFile, got)
	}
}

type Address struct {
	Street string `json:"street"`
	City   string `json:"city" desc:"City name"`
}

type Person struct {
	Name     string    `json:"name" validate:"required,min=2"`
	Age      int       `json:"age" validate:"min=0,max=150"`
	Email    *string   `json:"email"`
	Role     string    `json:"role,omitempty" validate:"oneof=admin user"`
	Home     Address   `json:"home"`
	Tags     []string  `json:"tags"`
	Born     time.Time `json:"born"`
	Internal string    `json:"-"`
	secret   string
}

func TestStrictProfile(t *testing.T) {
	_ = Person{secret: "unexported fields never reach the schema"}
	s, err := schema.For[Person]()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(s.JSON, &m); err != nil {
		t.Fatal(err)
	}
	if m["additionalProperties"] != false {
		t.Errorf("additionalProperties = %v, want false", m["additionalProperties"])
	}
	req := m["required"].([]any)
	if len(req) != 7 {
		t.Errorf("required = %v, want all 7 properties", req)
	}
	props := m["properties"].(map[string]any)
	if _, ok := props["Internal"]; ok {
		t.Error("json:\"-\" field is in the schema")
	}
	email := props["email"].(map[string]any)
	if !reflect.DeepEqual(email["type"], []any{"string", "null"}) {
		t.Errorf("email type = %v, want [string null]", email["type"])
	}
	role := props["role"].(map[string]any)
	if !reflect.DeepEqual(role["enum"], []any{"admin", "user", nil}) {
		t.Errorf("role enum = %v, want admin, user, null", role["enum"])
	}
	name := props["name"].(map[string]any)
	if name["minLength"] != 2.0 || name["type"] != "string" {
		t.Errorf("name = %v", name)
	}
	home := props["home"].(map[string]any)
	if home["additionalProperties"] != false || home["properties"].(map[string]any)["city"].(map[string]any)["description"] != "City name" {
		t.Errorf("home = %v", home)
	}
	if s.Name != "Person" {
		t.Errorf("name = %q", s.Name)
	}
	if again, _ := schema.For[Person](); again != s {
		t.Error("For did not cache the schema")
	}
}

func TestValidate(t *testing.T) {
	s, err := schema.For[Person]()
	if err != nil {
		t.Fatal(err)
	}
	ok := `{"name":"Ann","age":30,"email":null,"role":null,"home":{"street":"1 Main","city":"Oslo"},"tags":[],"born":"2000-01-01T00:00:00Z"}`
	if err := s.Validate([]byte(ok)); err != nil {
		t.Fatalf("valid value: %v", err)
	}
	bad := `{"name":"A","age":200.5,"role":"root","home":{"street":"x","city":"y","zip":"z"},"tags":"x","born":"b"}`
	err = s.Validate([]byte(bad))
	var ve *schema.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *ValidationError", err)
	}
	for _, want := range []string{"/name: length 1 is under the minimum 2", `/age: want ["integer","null"], got number`, "/email: is required", "/role: must be one of", "/home/zip: is not an allowed property", "/tags: want array"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if err := s.Validate([]byte(`{"name":`)); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("truncated JSON: err = %v", err)
	}
}

func TestDecodeStripsFence(t *testing.T) {
	type Out struct {
		N int `json:"n"`
	}
	s, _ := schema.For[Out]()
	v, err := schema.Decode[Out](s, "```json\n{\"n\": 3}\n```")
	if err != nil || v.N != 3 {
		t.Fatalf("Decode = %+v, %v", v, err)
	}
}

type Node struct {
	Value    string  `json:"value"`
	Children []*Node `json:"children"`
}

func TestRecursiveTypes(t *testing.T) {
	s, err := schema.For[Node]()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(s.JSON), `"$ref":"#/$defs/Node"`) || !strings.Contains(string(s.JSON), `"$defs"`) {
		t.Fatalf("schema = %s, want a $ref to $defs/Node", s.JSON)
	}
	if err := s.Validate([]byte(`{"value":"a","children":[{"value":"b","children":[]}]}`)); err != nil {
		t.Errorf("valid tree: %v", err)
	}
	if err := s.Validate([]byte(`{"value":"a","children":[{"value":1,"children":[]}]}`)); err == nil {
		t.Error("invalid nested node passed")
	}
	if _, err := schema.Transform(s.JSON, "gemini"); err == nil {
		t.Error("gemini transform of a recursive schema succeeded")
	}
}

func TestTransformOpenAI(t *testing.T) {
	s, _ := schema.For[Person]()
	out, err := schema.Transform(s.JSON, "openai")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"format"`, `"minLength"`} {
		if strings.Contains(string(out), k) {
			t.Errorf("openai schema keeps %s: %s", k, out)
		}
	}
	if !strings.Contains(string(out), `"additionalProperties":false`) || !strings.Contains(string(out), `"maximum":150`) {
		t.Errorf("openai schema lost strict keywords: %s", out)
	}
}

type WithRef struct {
	Main  Address  `json:"main"`
	Other *Address `json:"other"`
}

func TestTransformGemini(t *testing.T) {
	s, _ := schema.For[Person]()
	out, err := schema.Transform(s.JSON, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if m["type"] != "OBJECT" || m["additionalProperties"] != nil {
		t.Errorf("gemini root = %v", m)
	}
	email := m["properties"].(map[string]any)["email"].(map[string]any)
	if email["type"] != "STRING" || email["nullable"] != true {
		t.Errorf("email = %v, want nullable STRING", email)
	}
	role := m["properties"].(map[string]any)["role"].(map[string]any)
	if !reflect.DeepEqual(role["enum"], []any{"admin", "user"}) {
		t.Errorf("role enum = %v", role["enum"])
	}
	raw := json.RawMessage(`{"type":"object","properties":{"a":{"$ref":"#/$defs/A"},"b":{"anyOf":[{"$ref":"#/$defs/A"},{"type":"null"}]}},"$defs":{"A":{"type":"object","properties":{"x":{"type":"integer"}}}}}`)
	out, err = schema.Transform(raw, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "$ref") || strings.Contains(string(out), "$defs") || !strings.Contains(string(out), `"nullable":true`) {
		t.Errorf("gemini kept refs or lost nullability: %s", out)
	}
}

func TestTransformAnthropic(t *testing.T) {
	s, _ := schema.For[Person]()
	out, err := schema.Transform(s.JSON, "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"minLength"`, `"maximum"`, `"int64"`} {
		if strings.Contains(string(out), k) {
			t.Errorf("anthropic schema keeps %s: %s", k, out)
		}
	}
	if !strings.Contains(string(out), `"format":"date-time"`) || !strings.Contains(string(out), `"additionalProperties":false`) {
		t.Errorf("anthropic schema lost a supported keyword: %s", out)
	}
}
