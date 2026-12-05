package router

import (
	"context"
	"net/http"
	"testing"
)

type benchMessage struct {
	Message string `json:"message"`
}

type benchRow struct {
	ID           int32 `json:"id"`
	RandomNumber int32 `json:"randomNumber"`
}

type benchScope struct{}

func (benchScope) Enter(FastExchange) context.Context      { return context.Background() }
func (benchScope) Exit(context.Context, FastExchange, any) {}
func (benchScope) ResponseWriter(_ context.Context, w http.ResponseWriter) http.ResponseWriter {
	return w
}

func benchServeFast(b *testing.B, r *Router, target string) {
	b.Helper()
	x := newFake("GET", target)
	if !r.ServeFast(x, benchScope{}) {
		b.Fatal("not served fast")
	}
	b.ReportAllocs()
	for b.Loop() {
		x.body.Reset()
		r.ServeFast(x, benchScope{})
	}
}

func BenchmarkServeFastText(b *testing.B) {
	r := New()
	GetText(r, "", "/plaintext", func(*Ctx, *bareIn) (string, error) { return "Hello, World!", nil })
	benchServeFast(b, r, "/plaintext")
}

func BenchmarkServeFastJSON(b *testing.B) {
	r := New()
	GetJSON(r, "", "/json", func(*Ctx, *bareIn) (benchMessage, error) { return benchMessage{"Hello, World!"}, nil })
	benchServeFast(b, r, "/json")
}

func BenchmarkServeFastJSONRows(b *testing.B) {
	rows := make([]benchRow, 100)
	for i := range rows {
		rows[i] = benchRow{int32(i + 1), int32(i * 97 % 10000)}
	}
	r := New()
	GetJSON(r, "", "/rows", func(*Ctx, *bareIn) ([]benchRow, error) { return rows, nil })
	benchServeFast(b, r, "/rows")
}
