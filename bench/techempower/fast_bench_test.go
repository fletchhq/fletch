package techempower_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"testing"

	"github.com/fletchhq/fletch/bench/techempower/fletchapp"
	"github.com/fletchhq/fletch/httpengine"
)

// serveFast serves the TFB app with httpengine on a loopback port, as
// cmd/fletchapp does, and returns its address.
func serveFast(b *testing.B, opts ...httpengine.Option) string {
	b.Helper()
	store := fletchapp.NewMemStore()
	app := fletchapp.New(store)
	if err := fletchapp.WarmCache(context.Background(), app, store); err != nil {
		b.Fatal(err)
	}
	opts = append([]httpengine.Option{httpengine.WithServerName("Fletch"), httpengine.WithHandler(app.Handler()), httpengine.WithFastHandler(app)}, opts...)
	srv := httpengine.New(opts...)
	ln, err := httpengine.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	b.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// wireClient sends batches of one request and reads the responses.
type wireClient struct {
	conn  net.Conn
	r     *bufio.Reader
	batch []byte
	n     int
}

func newWireClient(b *testing.B, addr, target string, depth int) *wireClient {
	b.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { conn.Close() })
	req := "GET " + target + " HTTP/1.1\r\nHost: localhost\r\nAccept: */*\r\n\r\n"
	return &wireClient{conn: conn, r: bufio.NewReaderSize(conn, 64<<10), batch: bytes.Repeat([]byte(req), depth), n: depth}
}

func (c *wireClient) roundTrip() error {
	if _, err := c.conn.Write(c.batch); err != nil {
		return err
	}
	for range c.n {
		if err := readResponse(c.r); err != nil {
			return err
		}
	}
	return nil
}

var contentLength = []byte("content-length:")

func readResponse(r *bufio.Reader) error {
	n := -1
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return err
		}
		if len(line) <= 2 {
			break
		}
		if len(line) > len(contentLength) && bytes.EqualFold(line[:len(contentLength)], contentLength) {
			n, err = strconv.Atoi(string(bytes.TrimSpace(line[len(contentLength):])))
			if err != nil {
				return err
			}
		}
	}
	if n < 0 {
		return io.ErrUnexpectedEOF
	}
	_, err := r.Discard(n)
	return err
}

// benchWire reports the cost of one request: pipelined batches of depth
// requests on one connection, as the Plaintext test sends them, or one
// request at a time on parallel connections, as the JSON test does.
func benchWire(b *testing.B, target string, depth int, opts ...httpengine.Option) {
	b.Helper()
	addr := serveFast(b, opts...)
	if depth > 1 {
		c := newWireClient(b, addr, target, depth)
		if err := c.roundTrip(); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i += depth {
			if err := c.roundTrip(); err != nil {
				b.Fatal(err)
			}
		}
		return
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		c := newWireClient(b, addr, target, 1)
		for pb.Next() {
			if err := c.roundTrip(); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// benchWireLoad is the throughput of many connections that each send
// pipelined batches of depth, as TFB's Plaintext load does.
func benchWireLoad(b *testing.B, target string, depth int) {
	b.Helper()
	addr := serveFast(b)
	b.ReportAllocs()
	b.SetParallelism(4)
	b.RunParallel(func(pb *testing.PB) {
		c := newWireClient(b, addr, target, depth)
		n := 0
		for pb.Next() {
			if n++; n < depth {
				continue
			}
			n = 0
			if err := c.roundTrip(); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkWireLoadPlaintext(b *testing.B)    { benchWireLoad(b, "/plaintext", 16) }
func BenchmarkWireLoadJSON(b *testing.B)         { benchWireLoad(b, "/json", 16) }
func BenchmarkWireLoadCachedWorlds(b *testing.B) { benchWireLoad(b, "/cached-worlds?count=100", 16) }

func BenchmarkWirePlaintextPipelined(b *testing.B)    { benchWire(b, "/plaintext", 16) }
func BenchmarkWireJSONPipelined(b *testing.B)         { benchWire(b, "/json", 16) }
func BenchmarkWireCachedWorldsPipelined(b *testing.B) { benchWire(b, "/cached-worlds?count=100", 16) }
func BenchmarkWirePlaintext(b *testing.B)             { benchWire(b, "/plaintext", 1) }
func BenchmarkWireJSON(b *testing.B)                  { benchWire(b, "/json", 1) }
func BenchmarkWireCachedWorlds(b *testing.B)          { benchWire(b, "/cached-worlds?count=100", 1) }
