package httpengine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

func trailerHandlers(opts ...Option) []Option {
	mux := http.NewServeMux()
	mux.HandleFunc("/trailer", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, string(b)+"|"+r.Trailer.Get("X-Checksum")+"|"+r.Trailer.Get("X-Other"))
	})
	fast := func(x *Context) bool {
		if x.Path() != "/fast/trailer" {
			return false
		}
		b, err := x.Body()
		if err != nil {
			x.SetStatus(http.StatusBadRequest)
			return true
		}
		x.WriteString(string(b) + "|" + string(x.Trailer("x-checksum")) + "|" + string(x.Trailer("X-Other")))
		return true
	}
	return append([]Option{WithHandler(mux), WithFastHandler(FastHandlerFunc(fast))}, opts...)
}

func TestRequestTrailersHTTP1(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, trailerHandlers(d.opts...)...)
		c, br := ts.dial(t)
		_, _ = io.WriteString(c, "POST /trailer HTTP/1.1\r\nHost: x\r\nTrailer: X-Checksum\r\nTransfer-Encoding: chunked\r\n\r\n"+
			"4\r\ndata\r\n0\r\nX-Checksum: demo\r\nx-other:  two \r\n\r\n"+
			"POST /fast/trailer HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nfast\r\n0\r\nX-Checksum: f1\r\n\r\n"+
			"POST /trailer HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nno\r\n0\r\n\r\n")
		if _, body := readResp(t, br, "POST"); body != "data|demo|two" {
			t.Fatalf("adapter trailers: %q", body)
		}
		if _, body := readResp(t, br, "POST"); body != "fast|f1|" {
			t.Fatalf("fast trailers: %q", body)
		}
		if _, body := readResp(t, br, "POST"); body != "no||" {
			t.Fatalf("trailers leaked into the next request: %q", body)
		}
	})
}

func TestRequestTrailersHTTP1Client(t *testing.T) {
	ts := startServer(t, trailerHandlers()...)
	pr, pw := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, "http://"+ts.addr+"/trailer", pr)
	req.Trailer = http.Header{"X-Checksum": nil}
	go func() {
		_, _ = io.WriteString(pw, "streamed")
		req.Trailer.Set("X-Checksum", "demo")
		pw.Close()
	}()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "streamed|demo|" {
		t.Fatalf("net/http client trailers: %q", b)
	}
}

func TestRequestTrailersHTTP2(t *testing.T) {
	ts := startServer(t, trailerHandlers()...)
	pr, pw := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, "http://"+ts.addr+"/trailer", pr)
	req.Trailer = http.Header{"X-Checksum": nil, "X-Other": nil}
	go func() {
		_, _ = io.WriteString(pw, "h2body")
		req.Trailer.Set("X-Checksum", "demo")
		req.Trailer.Set("X-Other", "two")
		pw.Close()
	}()
	resp, err := h2cClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.ProtoMajor != 2 || string(b) != "h2body|demo|two" {
		t.Fatalf("h2 trailers: %s %q", resp.Proto, b)
	}
}

func TestRejectsInvalidTrailerNames(t *testing.T) {
	for _, trailer := range []string{"Bad Name: val", "Bad@Name: val", "Bad\x01Name: val", "Bad(Name): val", "Bad\"Name: val"} {
		forDrivers(t, func(t *testing.T, d driver) {
			t.Helper()

			ts := startServer(t, trailerHandlers(d.opts...)...)
			for _, path := range []string{"/trailer", "/fast/trailer"} {
				c, br := ts.dial(t)
				_, _ = io.WriteString(c, "POST "+path+" HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n"+trailer+"\r\n\r\n"+
					"GET /trailer?smuggled HTTP/1.1\r\nHost: x\r\n\r\n")
				resp, _ := readResp(t, br, "POST")
				if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("%s %q: status %d, want 400", path, trailer, resp.StatusCode)
				}
				if !resp.Close {
					t.Fatalf("%s %q: connection not closed", path, trailer)
				}
				if b, _ := io.ReadAll(br); len(b) != 0 {
					t.Fatalf("%s %q: bytes after the rejection: %q", path, trailer, b)
				}
			}
		})
	}
}

// TestFastHandlerSeesClientCancel: a FastHandler that waits on its request
// context is woken when the client closes the connection, on every driver.
func TestFastHandlerSeesClientCancel(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		started := make(chan struct{}, 1)
		got := make(chan error, 1)
		fast := func(x *Context) bool {
			started <- struct{}{}
			ctx := x.Context()
			select {
			case <-ctx.Done():
				got <- ctx.Err()
			case <-time.After(5 * time.Second):
				got <- errors.New("not canceled")
			}
			return true
		}
		ts := startServer(t, append([]Option{WithFastHandler(FastHandlerFunc(fast)), WithHandler(http.NotFoundHandler())}, d.opts...)...)
		c, _ := ts.dial(t)
		_, _ = io.WriteString(c, "GET /wait HTTP/1.1\r\nHost: x\r\n\r\n")
		<-started
		c.Close()
		select {
		case err := <-got:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("context error %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("fast handler not canceled within 2s of the client closing")
		}
	})
}
