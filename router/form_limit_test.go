package router

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFormLimitNonPositiveIsDefault(t *testing.T) {
	for _, limit := range []int64{0, -1} {
		for _, tc := range []struct {
			size int
			ok   bool
		}{{10, true}, {maxBodyBytes + 1, false}} {
			req := httptest.NewRequest("POST", "/", strings.NewReader("a="+strings.Repeat("x", tc.size)))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			c := detachedCtx(req)
			c.w = httptest.NewRecorder()
			if err := c.ParseFormLimit(limit); (err == nil) != tc.ok {
				t.Errorf("ParseFormLimit(%d) on %d bytes: err = %v, want ok=%v", limit, tc.size, err, tc.ok)
			}
		}
	}
}
