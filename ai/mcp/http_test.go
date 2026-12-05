package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai/mcp"
)

type httpReply struct {
	status int
	header http.Header
	body   string
}

func post(t *testing.T, h http.Handler, body string, headers ...string) httpReply {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://api.example.com/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return httpReply{rec.Code, rec.Header(), rec.Body.String()}
}

const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

func TestHTTPLegacySession(t *testing.T) {
	h := fixture().Handler()
	init := post(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	sid := init.header.Get("Mcp-Session-Id")
	if init.status != 200 || len(sid) != 32 || !strings.Contains(init.body, `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize: %d %q %s", init.status, sid, init.body)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "Mcp-Session-Id", sid, "Mcp-Protocol-Version", "2025-06-18"); r.status != 202 || r.body != "" {
		t.Fatalf("notification: %d %s", r.status, r.body)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`, "Mcp-Session-Id", sid); r.status != 200 || !strings.Contains(r.body, `{\"a\":1}`) {
		t.Fatalf("call: %d %s", r.status, r.body)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, "Mcp-Session-Id", "nope"); r.status != 404 {
		t.Fatalf("unknown session: %d", r.status)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, "Mcp-Protocol-Version", "2024-01-01"); r.status != 400 || !strings.Contains(r.body, `-32022`) {
		t.Fatalf("bad version header: %d %s", r.status, r.body)
	}

	del := httptest.NewRequest(http.MethodDelete, "http://api.example.com/mcp", nil)
	del.Header.Set("Mcp-Session-Id", sid)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, del)
	if rec.Code != 204 {
		t.Fatalf("DELETE: %d", rec.Code)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":5,"method":"ping"}`, "Mcp-Session-Id", sid); r.status != 404 {
		t.Fatalf("deleted session still answers: %d", r.status)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.example.com/mcp", nil))
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST, DELETE" {
		t.Fatalf("GET: %d %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestHTTPModernHeaders(t *testing.T) {
	h := fixture().Handler()
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{},` + modernMeta + `}}`
	ok := post(t, h, call, "Mcp-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/call", "Mcp-Name", "echo")
	if ok.status != 200 || ok.header.Get("Mcp-Session-Id") != "" || !strings.Contains(ok.body, `"resultType":"complete"`) {
		t.Fatalf("modern call: %d %v %s", ok.status, ok.header, ok.body)
	}
	for name, headers := range map[string][]string{
		"no version header": {"Mcp-Method", "tools/call"},
		"version mismatch":  {"Mcp-Protocol-Version", "2025-11-25"},
		"method mismatch":   {"Mcp-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/list"},
		"name mismatch":     {"Mcp-Protocol-Version", "2026-07-28", "Mcp-Name", "weather"},
	} {
		if r := post(t, h, call, headers...); r.status != 400 || !strings.Contains(r.body, `"code":-32020`) {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}

func TestHTTPTransportDetails(t *testing.T) {
	h := fixture().Handler()
	sse := post(t, h, `{"jsonrpc":"2.0","id":7,"method":"ping"}`, "Accept", "text/event-stream")
	if sse.header.Get("Content-Type") != "text/event-stream" || sse.body != "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}\n\n" {
		t.Fatalf("SSE answer: %q %q", sse.header.Get("Content-Type"), sse.body)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "https://evil.example"); r.status != 403 {
		t.Fatalf("cross origin: %d", r.status)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "http://api.example.com"); r.status != 200 {
		t.Fatalf("same origin: %d", r.status)
	}
	allowed := fixture(mcp.WithAllowedOrigins("http://localhost:6274")).Handler()
	if r := post(t, allowed, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "http://localhost:6274"); r.status != 200 {
		t.Fatalf("allowed origin: %d", r.status)
	}
	if r := post(t, h, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Content-Type", "text/plain"); r.status != 415 {
		t.Fatalf("content type: %d", r.status)
	}
}

func TestHTTPProtectedResource(t *testing.T) {
	type principal struct{}
	srv := fixture(
		mcp.WithProtectedResource(mcp.ResourceMetadata{Resource: "https://api.example.com/mcp", AuthorizationServers: []string{"https://auth.example.com"}, ScopesSupported: []string{"mcp:use"}}),
		mcp.WithAuthenticator(func(ctx context.Context, token string) (context.Context, error) {
			switch token {
			case "good":
				return context.WithValue(ctx, principal{}, "ada"), nil
			case "reader":
				return nil, &mcp.InsufficientScopeError{Scope: "mcp:use"}
			}
			return nil, errors.New("unknown token")
		}),
		mcp.WithVisible(func(ctx context.Context, name string) bool {
			return ctx.Value(principal{}) == "ada" || name != "refund"
		}),
	)
	h := srv.Handler()
	const meta = `resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp"`
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	if r := post(t, h, body); r.status != 401 || r.header.Get("WWW-Authenticate") != "Bearer "+meta {
		t.Fatalf("no token: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	if r := post(t, h, body, "Authorization", "Bearer bad"); r.status != 401 || r.header.Get("WWW-Authenticate") != "Bearer "+meta+`, error="invalid_token"` {
		t.Fatalf("bad token: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	if r := post(t, h, body, "Authorization", "Bearer reader"); r.status != 403 || r.header.Get("WWW-Authenticate") != "Bearer "+meta+`, error="insufficient_scope", scope="mcp:use"` {
		t.Fatalf("scope: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	if r := post(t, h, body, "Authorization", "bearer good"); r.status != 200 || !strings.Contains(r.body, `"refund"`) {
		t.Fatalf("good token: %d %s", r.status, r.body)
	}

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		for _, hh := range []http.Handler{h, srv.ProtectedResourceHandler()} {
			rec := httptest.NewRecorder()
			hh.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.example.com"+path, nil))
			var md mcp.ResourceMetadata
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &md) != nil || md.Resource != "https://api.example.com/mcp" ||
				md.AuthorizationServers[0] != "https://auth.example.com" || md.BearerMethodsSupported[0] != "header" {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
		}
	}
}

func TestHTTPBodyLimit(t *testing.T) {
	h := fixture().Handler()
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"s":"` + strings.Repeat("x", 5<<20) + `"}}}`
	if r := post(t, h, big); r.status != 413 {
		t.Fatalf("oversized body: %d", r.status)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != `{"jsonrpc":"2.0","id":1,"result":{}}` {
		t.Fatalf("plain POST: %d %s", resp.StatusCode, b)
	}
}
