package httpengine

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"testing"
)

var benchBody = []byte("Hello, World!")

func benchHandler(x *Context) bool {
	x.SetContentType("text/plain")
	x.WriteBytes(benchBody)
	return true
}

func benchServer(b *testing.B, opts ...Option) string {
	b.Helper()
	opts = append([]Option{WithServerName("bench"), WithFastHandler(FastHandlerFunc(benchHandler))}, opts...)
	srv := New(opts...)
	ln, err := Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	b.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return ln.Addr().String()
}

func benchDial(b *testing.B, addr string, depth int) (net.Conn, *bufio.Reader, []byte) {
	b.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { conn.Close() })
	return conn, bufio.NewReaderSize(conn, 64<<10), bytes.Repeat([]byte("GET /plaintext HTTP/1.1\r\nHost: b\r\n\r\n"), depth)
}

func benchRead(r *bufio.Reader) error {
	n := -1
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return err
		}
		if len(line) <= 2 {
			break
		}
		if v, ok := bytes.CutPrefix(line, []byte("Content-Length: ")); ok {
			if n, err = strconv.Atoi(string(bytes.TrimSpace(v))); err != nil {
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

// benchEngine reports the cost of one request through the engine alone:
// pipelined batches of depth on one connection, or one request at a time on
// parallel connections.
func benchEngine(b *testing.B, depth int, opts ...Option) {
	b.Helper()
	addr := benchServer(b, opts...)
	b.ReportAllocs()
	if depth > 1 {
		conn, r, batch := benchDial(b, addr, depth)
		for i := 0; i < b.N; i += depth {
			if _, err := conn.Write(batch); err != nil {
				b.Fatal(err)
			}
			for range depth {
				if err := benchRead(r); err != nil {
					b.Fatal(err)
				}
			}
		}
		return
	}
	b.RunParallel(func(pb *testing.PB) {
		conn, r, req := benchDial(b, addr, 1)
		for pb.Next() {
			if _, err := conn.Write(req); err != nil {
				b.Error(err)
				return
			}
			if err := benchRead(r); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkEnginePipelined(b *testing.B)       { benchEngine(b, 16) }
func BenchmarkEnginePipelinedInline(b *testing.B) { benchEngine(b, 16, WithInlineDispatch(true)) }
func BenchmarkEngineClosedLoop(b *testing.B)      { benchEngine(b, 1) }
func BenchmarkEngineClosedLoopInline(b *testing.B) {
	benchEngine(b, 1, WithInlineDispatch(true))
}
