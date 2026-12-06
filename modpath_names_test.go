package fletch

import (
	"net/http"
	"testing"

	"fletch.page/router"
)

// TestRootFuncNamesUnescaped: the linker names this package's functions
// "fletch%2epage.F" because its import path ends in a dotted element. The
// route table and stack frames show the import path as written.
func TestRootFuncNamesUnescaped(t *testing.T) {
	rt := router.New()
	rt.Use(Recover)
	rt.Handle("GET", "/", http.HandlerFunc(http.NotFound))
	table := rt.RouteTable()
	if len(table) != 1 || len(table[0].Middleware) != 1 {
		t.Fatalf("route table = %+v", table)
	}
	if got := table[0].Middleware[0]; got != "fletch.page.Recover" {
		t.Errorf("middleware name = %q, want fletch.page.Recover", got)
	}
	if got := funcPackage("fletch%2epage.Recover.func1.1"); got != "fletch.page" {
		t.Errorf("funcPackage = %q, want fletch.page", got)
	}
	if appFrame("fletch%2epage.Recover.func1.1", "") {
		t.Error("a fletch.page frame counted as app code")
	}
}
