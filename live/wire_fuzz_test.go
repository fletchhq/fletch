package live

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func FuzzDecodeFrame(f *testing.F) {
	seeds := []string{
		`{"t":"join","sid":"abc.def","fp":"f1","last":7,"url":"/boards/42","sig":{"2":"Fix login"},"form":{"title":"Fix login"}}`,
		`{"t":"join"}`,
		`{"t":"join","last":-1}`,
		`{"t":"join","last":9223372036854775807}`,
		`{"t":"join","last":99999999999999999999999}`,
		`{"t":"join","last":null,"sig":null,"form":null}`,
		`{"t":"evt","ref":4,"h":"3.k2.h0","c":"stream1"}`,
		`{"t":"evt","ref":5,"h":"h3","form":{"title":"Fix login"},"sig":{"1":true},"state":{"0":""}}`,
		`{"t":"evt","ref":-5,"h":"","c":"x"}`,
		`{"t":"evt","ref":1e400,"h":"h"}`,
		`{"t":"evt","ref":1.5,"h":"h"}`,
		`{"t":"evt","ref":"4","h":4}`,
		`{"t":"evt","h":"../../etc/passwd","c":"../x"}`,
		`{"t":"evt","h":"` + strings.Repeat("a", 40<<10) + `"}`,
		`{"t":"evt","form":{"a":["x","y"],"b":"z","c":1,"d":null,"e":{"k":[]},"f":[1,"a"]}}`,
		`{"t":"evt","sig":{"":null,"9999999999999999999":[]},"state":{"-1":{}}}`,
		`{"t":"ping"}`,
		`{"t":"pong"}`,
		`{"t":""}`,
		`{"t":null}`,
		`{"T":"EVT","REF":1}`,
		`{"t":"evt","t":"join"}`,
		`{`,
		`}`,
		`[`,
		`[]`,
		`null`,
		`"evt"`,
		`123`,
		``,
		"\x00\xff\xfe",
		`{"t":"evt","form":` + strings.Repeat(`[`, 5000) + strings.Repeat(`]`, 5000) + `}`,
		`{"t":"evt","sig":{"a":` + strings.Repeat(`{"a":`, 3000) + `1` + strings.Repeat(`}`, 3000) + `}}`,
		`{"t":"evt"}` + strings.Repeat(" ", 40<<10),
		`{"t":"evt","form":{"` + strings.Repeat("k", 1<<10) + `":"v"}}`,
		`{"t":"evt","h":"\ud800","c":"\udc00"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	h := New(func() Component { return nil })

	f.Fuzz(func(t *testing.T, data []byte) {
		var m clientMsg
		if json.Unmarshal(data, &m) == nil {
			formValues(m.Form)
			if m.Last != nil {
				_ = *m.Last
			}
		}

		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(data)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.servePost(rec, req)

		switch rec.Code {
		case http.StatusBadRequest, http.StatusGone:
		default:
			t.Fatalf("status %d for %q; no stream exists, so the frame must be rejected with 400 or 410", rec.Code, truncate(data))
		}
		if len(bytes.TrimSpace(data)) > 32<<10 && json.Valid(data) && rec.Code != http.StatusBadRequest {
			t.Fatalf("oversized valid frame (%d bytes) not rejected: %d", len(data), rec.Code)
		}
		if rec.Code == http.StatusGone && !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("410 body is not JSON: %q", rec.Body.String())
		}
	})
}

func truncate(b []byte) []byte {
	if len(b) > 200 {
		return b[:200]
	}
	return b
}
