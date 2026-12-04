// Command loadgen is an HTTP/1.1 load generator with pipelining. Each of -c
// connections writes -p prebuilt GET requests in one write and reads the -p
// responses back, in a closed loop, for -w of warmup and then -d of
// measurement. It prints one JSON object.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	addr     string
	request  []byte
	conns    int
	pipeline int
	duration time.Duration
	warmup   time.Duration
	expect   []byte
}

// Result is the JSON output.
type Result struct {
	URL         string  `json:"url"`
	Connections int     `json:"connections"`
	Pipeline    int     `json:"pipeline"`
	DurationSec float64 `json:"duration_sec"`
	Requests    int64   `json:"requests"`
	RPS         float64 `json:"rps"`
	P50us       float64 `json:"p50_us"`
	P90us       float64 `json:"p90_us"`
	P99us       float64 `json:"p99_us"`
	MaxUs       float64 `json:"max_us"`
	Errors      int64   `json:"errors"`
	Non200      int64   `json:"non_200"`
	BadBody     int64   `json:"bad_body"`
	BytesRead   int64   `json:"bytes_read"`
	// LoadgenCPU is the generator's own CPU time over (duration x GOMAXPROCS)
	// while measuring: near 1.0 means the generator, not the server, may be
	// the bottleneck.
	LoadgenCPU float64 `json:"loadgen_cpu_util"`
}

func main() {
	rawURL := flag.String("url", "", "target URL, http only")
	conns := flag.Int("c", 128, "connections")
	pipeline := flag.Int("p", 1, "pipeline depth")
	duration := flag.Duration("d", 10*time.Second, "measured duration")
	warmup := flag.Duration("w", 3*time.Second, "warmup before measuring")
	expect := flag.String("expect", "", "every response body must contain this")
	flag.Parse()
	cfg, err := newConfig(*rawURL, *conns, *pipeline, *duration, *warmup, *expect)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(2)
	}
	res := run(cfg)
	res.URL = *rawURL
	json.NewEncoder(os.Stdout).Encode(res)
	if res.Requests == 0 {
		os.Exit(1)
	}
}

func newConfig(rawURL string, conns, pipeline int, d, w time.Duration, expect string) (config, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return config{}, fmt.Errorf("-url must be an http:// URL, got %q", rawURL)
	}
	if conns < 1 || pipeline < 1 {
		return config{}, errors.New("-c and -p must be at least 1")
	}
	host := u.Host
	if u.Port() == "" {
		host += ":80"
	}
	one := "GET " + u.RequestURI() + " HTTP/1.1\r\nHost: " + u.Host +
		"\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"
	return config{
		addr:     host,
		request:  bytes.Repeat([]byte(one), pipeline),
		conns:    conns,
		pipeline: pipeline,
		duration: d,
		warmup:   w,
		expect:   []byte(expect),
	}, nil
}

type counters struct {
	requests, errors, non200, badBody, bytes int64
	hist                                     histogram
}

func (c *counters) add(o *counters) {
	c.requests += o.requests
	c.errors += o.errors
	c.non200 += o.non200
	c.badBody += o.badBody
	c.bytes += o.bytes
	c.hist.merge(&o.hist)
}

// slot is one connection's counters, written only by its worker and read
// by run after the worker has exited. conn is guarded by mu so run can close
// it to unblock a read; mu is never held during I/O.
type slot struct {
	c    counters
	mu   sync.Mutex
	conn net.Conn
	done bool
}

func (s *slot) setConn(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return false
	}
	s.conn = c
	return true
}

func (s *slot) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if s.conn != nil {
		s.conn.Close()
	}
}

func run(cfg config) Result {
	var measuring atomic.Bool
	var wg sync.WaitGroup
	slots := make([]*slot, cfg.conns)
	for i := range slots {
		slots[i] = &slot{}
		wg.Add(1)
		go func(s *slot) {
			defer wg.Done()
			worker(cfg, s, &measuring)
		}(slots[i])
	}
	time.Sleep(cfg.warmup)
	cpu0 := cpuTime()
	start := time.Now()
	measuring.Store(true)
	time.Sleep(cfg.duration)
	measuring.Store(false)
	elapsed := time.Since(start)
	cpu := cpuTime() - cpu0
	for _, s := range slots {
		s.close()
	}
	wg.Wait()
	var total counters
	for _, s := range slots {
		total.add(&s.c)
	}
	return Result{
		Connections: cfg.conns,
		Pipeline:    cfg.pipeline,
		DurationSec: elapsed.Seconds(),
		Requests:    total.requests,
		RPS:         float64(total.requests) / elapsed.Seconds(),
		P50us:       total.hist.quantile(0.50),
		P90us:       total.hist.quantile(0.90),
		P99us:       total.hist.quantile(0.99),
		MaxUs:       total.hist.quantile(1),
		Errors:      total.errors,
		Non200:      total.non200,
		BadBody:     total.badBody,
		BytesRead:   total.bytes,
		LoadgenCPU:  cpu.Seconds() / (elapsed.Seconds() * float64(runtime.GOMAXPROCS(0))),
	}
}

// worker keeps a connection open and loads it until run closes the slot.
func worker(cfg config, s *slot, measuring *atomic.Bool) {
	for {
		conn, err := net.Dial("tcp", cfg.addr)
		if !s.setConn(conn) {
			if conn != nil {
				conn.Close()
			}
			return
		}
		if err != nil {
			if measuring.Load() {
				s.c.errors++
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err := load(cfg, conn, &s.c, measuring); err != nil && measuring.Load() {
			s.c.errors++
		}
		conn.Close()
	}
}

// load sends batches on conn until an I/O or framing error. It counts only
// responses that arrive while measuring is set, so warmup traffic and
// batches still in flight at the end are left out.
func load(cfg config, conn net.Conn, c *counters, measuring *atomic.Bool) error {
	r := bufio.NewReaderSize(conn, 64<<10)
	for {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		t0 := time.Now()
		if _, err := conn.Write(cfg.request); err != nil {
			return err
		}
		for range cfg.pipeline {
			status, n, ok, err := readResponse(r, cfg.expect)
			if err != nil {
				return err
			}
			if !measuring.Load() {
				continue
			}
			c.requests++
			c.bytes += int64(n)
			c.hist.record(time.Since(t0))
			if status != 200 {
				c.non200++
			} else if !ok {
				c.badBody++
			}
		}
	}
}

var errMalformed = errors.New("malformed response")

// readResponse reads one response: status line, headers, and a body framed
// by Content-Length or chunked encoding. ok reports whether the body holds
// expect.
func readResponse(r *bufio.Reader, expect []byte) (status, n int, ok bool, err error) {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return 0, 0, false, err
	}
	n += len(line)
	if len(line) < 12 || !bytes.HasPrefix(line, []byte("HTTP/1.")) {
		return 0, n, false, errMalformed
	}
	status = int(line[9]-'0')*100 + int(line[10]-'0')*10 + int(line[11]-'0')
	length, chunked := -1, false
	for {
		line, err = r.ReadSlice('\n')
		if err != nil {
			return status, n, false, err
		}
		n += len(line)
		h := bytes.TrimRight(line, "\r\n")
		if len(h) == 0 {
			break
		}
		name, value, found := bytes.Cut(h, []byte(":"))
		if !found {
			return status, n, false, errMalformed
		}
		value = bytes.TrimSpace(value)
		switch {
		case asciiEqualFold(name, "content-length"):
			length = atoi(value)
		case asciiEqualFold(name, "transfer-encoding"):
			chunked = asciiEqualFold(value, "chunked")
		}
	}
	keep := len(expect) > 0
	var body []byte
	switch {
	case chunked:
		for {
			line, err = r.ReadSlice('\n')
			if err != nil {
				return status, n, false, err
			}
			n += len(line)
			size := hexAtoi(bytes.TrimRight(line, "\r\n"))
			if size < 0 {
				return status, n, false, errMalformed
			}
			if size == 0 {
				if _, err := r.Discard(2); err != nil {
					return status, n, false, err
				}
				n += 2
				break
			}
			if body, err = readBody(r, size, keep, body); err != nil {
				return status, n, false, err
			}
			if _, err := r.Discard(2); err != nil {
				return status, n, false, err
			}
			n += size + 2
		}
	case length >= 0:
		if body, err = readBody(r, length, keep, nil); err != nil {
			return status, n, false, err
		}
		n += length
	default:
		return status, n, false, errMalformed
	}
	return status, n, !keep || bytes.Contains(body, expect), nil
}

func readBody(r *bufio.Reader, size int, keep bool, body []byte) ([]byte, error) {
	if !keep {
		_, err := r.Discard(size)
		return body, err
	}
	start := len(body)
	body = append(body, make([]byte, size)...)
	_, err := io.ReadFull(r, body[start:])
	return body, err
}

func asciiEqualFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range b {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != s[i] {
			return false
		}
	}
	return true
}

func atoi(b []byte) int {
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func hexAtoi(b []byte) int {
	if i := bytes.IndexByte(b, ';'); i >= 0 {
		b = b[:i]
	}
	if len(b) == 0 {
		return -1
	}
	n := 0
	for _, c := range b {
		switch {
		case '0' <= c && c <= '9':
			n = n*16 + int(c-'0')
		case 'a' <= c && c <= 'f':
			n = n*16 + int(c-'a'+10)
		case 'A' <= c && c <= 'F':
			n = n*16 + int(c-'A'+10)
		default:
			return -1
		}
	}
	return n
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
