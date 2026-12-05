// Package api calls the JSON HTTP APIs of chat platforms for the
// connectors, mapping rate limits to converse.RateLimitError.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/ai/converse"
)

// DefaultRetryAfter is the wait when a rate-limited answer names none.
const DefaultRetryAfter = 30 * time.Second

const maxAnswer = 4 << 20

// StatusError is a non-2xx answer that is not a rate limit.
type StatusError struct {
	Platform string
	Status   int
	Body     string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("converse: %s answered %d: %s", e.Platform, e.Status, e.Body)
}

// Call sends body as JSON (nil sends none) with hdr and decodes a 2xx
// answer into out (nil skips it). A 429, or a 403 with
// X-RateLimit-Remaining 0, is a *converse.RateLimitError.
func Call(ctx context.Context, hc *http.Client, platform, method, url string, hdr http.Header, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return err
	}
	if wait, limited := rateLimit(res, b); limited {
		return &converse.RateLimitError{Platform: platform, RetryAfter: wait}
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		if len(b) > 512 {
			b = b[:512]
		}
		return &StatusError{Platform: platform, Status: res.StatusCode, Body: string(b)}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

func rateLimit(res *http.Response, body []byte) (time.Duration, bool) {
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
	case res.StatusCode == http.StatusForbidden && res.Header.Get("X-RateLimit-Remaining") == "0":
		if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Until(time.Unix(reset, 0)), time.Second), true
		}
	default:
		return 0, false
	}
	if res.Header.Get("Retry-After") != "" {
		return converse.RetryAfter(res.Header, DefaultRetryAfter), true
	}
	var tg struct {
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if json.Unmarshal(body, &tg) == nil && tg.Parameters.RetryAfter > 0 {
		return time.Duration(tg.Parameters.RetryAfter) * time.Second, true
	}
	return DefaultRetryAfter, true
}

// ErrTooLarge is returned by Get for an answer over its cap.
var ErrTooLarge = errors.New("converse: file too large")

// Get downloads url with hdr, failing past max bytes, and returns the body
// and its media type.
func Get(ctx context.Context, hc *http.Client, platform, url string, hdr http.Header, max int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", &StatusError{Platform: platform, Status: res.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(b)) > max {
		return nil, "", ErrTooLarge
	}
	mime := res.Header.Get("Content-Type")
	if mime == "" {
		mime = http.DetectContentType(b)
	}
	return b, mime, nil
}
