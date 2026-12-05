package fletch

import (
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestDashboardPanelAction(t *testing.T) {
	clearDevEnv(t)
	var got string
	panel := DevPanel{ID: "ai", Title: "AI", Data: func(*http.Request) (any, error) { return map[string]string{"kind": "ai"}, nil },
		Action: func(r *http.Request) (any, error) {
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			if got == `{"op":"boom"}` {
				return nil, errors.New("unknown op")
			}
			return map[string]bool{"ok": true}, nil
		}}
	plain := DevPanel{ID: "plain", Title: "Plain", Data: func(*http.Request) (any, error) { return []int{}, nil }}
	s := newDashServer(t, dashApp(t, WithDevDashboard(DevDashboard{Panels: []DevPanel{panel, plain}})))

	var ok map[string]bool
	s.json(http.MethodPost, "/api/ai/action", map[string]string{"op": "approve", "id": "c1"}, 200, &ok)
	if !ok["ok"] || got != `{"id":"c1","op":"approve"}` {
		t.Errorf("action got %q, answered %v", got, ok)
	}
	s.json(http.MethodPost, "/api/ai/action", map[string]string{"op": "boom"}, 400, nil)
	s.json(http.MethodPost, "/api/plain/action", map[string]string{}, 404, nil)
	s.json(http.MethodPost, "/api/nope/action", map[string]string{}, 404, nil)
	if code, _, _ := s.do(http.MethodPost, "/api/ai/action", map[string]string{"op": "approve"}, http.Header{"Origin": {"https://evil.example"}}); code != 403 {
		t.Errorf("cross-origin action = %d, want 403", code)
	}
	if code, _, _ := s.do(http.MethodGet, "/api/ai/action", nil, nil); code != 405 {
		t.Errorf("GET action = %d, want 405", code)
	}
}
