package ai_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
)

func TestStatusError(t *testing.T) {
	for _, c := range []struct {
		status   int
		want     error
		failover bool
	}{
		{429, ai.ErrRateLimited, true},
		{402, ai.ErrInsufficientCredits, true},
		{500, ai.ErrOverloaded, true},
		{529, ai.ErrOverloaded, true},
		{400, ai.ErrInvalidRequest, false},
		{401, ai.ErrInvalidRequest, false},
		{413, ai.ErrContextLength, false},
	} {
		err := ai.StatusError("p", "m", c.status, nil, "", "")
		if !errors.Is(err, c.want) || ai.Failoverable(err) != c.failover {
			t.Errorf("%d: %v (failoverable %v)", c.status, err, ai.Failoverable(err))
		}
	}
	h := http.Header{"Retry-After": {"7"}}
	if e := ai.StatusError("p", "m", 429, h, "rate_limit", "slow down"); e.RetryAfter != 7*time.Second || e.Error() != "p/m: rate limited (HTTP 429, rate_limit): slow down" {
		t.Errorf("got %v, retry %v", e, e.RetryAfter)
	}
	h = http.Header{"Retry-After-Ms": {"1500"}}
	if e := ai.StatusError("p", "m", 429, h, "", ""); e.RetryAfter != 1500*time.Millisecond {
		t.Errorf("retry-after-ms: %v", e.RetryAfter)
	}
	for _, err := range []error{&ai.SchemaError{Err: errors.New("x")}, &ai.GuardrailError{}, ai.Stop("x"), ai.ErrContextLength} {
		if ai.Failoverable(err) {
			t.Errorf("%v is failoverable", err)
		}
	}
	if !errors.Is(ai.Stop("budget"), ai.ErrStopped) {
		t.Error("Stop does not match ErrStopped")
	}
}
