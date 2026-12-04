package main

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHistogramBuckets(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 129, 1000, 123456, 1 << 40} {
		i := bucketOf(v)
		lo := lowerBound(i)
		if lo > v || (v >= 128 && float64(v-lo)/float64(v) > 0.016) {
			t.Errorf("v=%d bucket %d lower bound %d", v, i, lo)
		}
		if i+1 < len(histogram{}.counts) && lowerBound(i+1) <= v {
			t.Errorf("v=%d belongs past bucket %d", v, i)
		}
	}
	var h histogram
	for i := 1; i <= 1000; i++ {
		h.record(time.Duration(i) * time.Microsecond)
	}
	if p50 := h.quantile(0.5); p50 < 490 || p50 > 510 {
		t.Errorf("p50 = %vµs, want ~500", p50)
	}
	if p99 := h.quantile(0.99); p99 < 975 || p99 > 1000 {
		t.Errorf("p99 = %vµs, want ~990", p99)
	}
}

func TestReadResponseFraming(t *testing.T) {
	raw := "HTTP/1.1 200 OK\r\nContent-Length: 13\r\n\r\nHello, World!" +
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nHello\r\n8\r\n, World!\r\n0\r\n\r\n" +
		"HTTP/1.1 404 Not Found\r\ncontent-length: 0\r\n\r\n"
	r := bufio.NewReader(strings.NewReader(raw))
	for i, want := range []int{200, 200, 404} {
		status, _, ok, err := readResponse(r, []byte("Hello, World!"))
		if err != nil || status != want {
			t.Fatalf("response %d: status %d err %v", i, status, err)
		}
		if want == 200 && !ok {
			t.Errorf("response %d: body check failed", i)
		}
	}
}

// TestPipelinedAgainstNetHTTP drives a real net/http server with depth-16
// pipelining and checks every response is counted and verified.
func TestPipelinedAgainstNetHTTP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var served atomic.Int64
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Write([]byte("Hello, World!"))
	})}
	go srv.Serve(ln)
	defer srv.Close()
	cfg, err := newConfig("http://"+ln.Addr().String()+"/plaintext", 4, 16, 300*time.Millisecond, 100*time.Millisecond, "Hello, World!")
	if err != nil {
		t.Fatal(err)
	}
	res := run(cfg)
	if res.Requests == 0 || res.Errors != 0 || res.Non200 != 0 || res.BadBody != 0 {
		t.Fatalf("result %+v", res)
	}
	if n := served.Load(); res.Requests > n {
		t.Errorf("counted %d responses, the server answered %d", res.Requests, n)
	}
}

// TestSilentServerDoesNotStall: a server that accepts and never answers
// must not hold run past its duration.
func TestSilentServerDoesNotStall(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	cfg, err := newConfig("http://"+ln.Addr().String()+"/", 32, 1, 200*time.Millisecond, 100*time.Millisecond, "")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := run(cfg)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("run took %v against a silent server", d)
	}
	if res.Requests != 0 {
		t.Errorf("requests = %d from a silent server", res.Requests)
	}
}
