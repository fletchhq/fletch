package testkit

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

// memURL is the base URL of a MemServer. The host is never resolved: the
// client's transport dials the server's listener directly.
const memURL = "http://testkit.invalid"

// MemServer serves a handler over net.Pipe connections: no OS socket is
// opened and no port is bound, so it works where all networking, loopback
// included, is denied.
type MemServer struct {
	// URL is the base URL to request. Use Client to reach it.
	URL string

	ln     *memListener
	srv    *http.Server
	client *http.Client
	tr     *http.Transport
	done   chan struct{}
	once   sync.Once
}

func newMemServer(h http.Handler) *MemServer {
	ln := &memListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	m := &MemServer{URL: memURL, ln: ln, done: make(chan struct{})}
	m.srv = &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	m.tr = &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return ln.dial(ctx) },
		DisableKeepAlives: true,
	}
	m.client = &http.Client{Transport: m.tr}
	go func() {
		defer close(m.done)
		_ = m.srv.Serve(ln)
	}()
	return m
}

// Client is an http.Client whose connections go to this server.
func (m *MemServer) Client() *http.Client { return m.client }

// Close stops the server and drops every connection.
func (m *MemServer) Close() {
	m.once.Do(func() {
		m.tr.CloseIdleConnections()
		m.srv.Close()
		m.ln.Close()
		<-m.done
	})
}

type memAddr struct{}

func (memAddr) Network() string { return "mem" }
func (memAddr) String() string  { return "testkit.invalid" }

type memListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memListener) Addr() net.Addr { return memAddr{} }

func (l *memListener) dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		client.Close()
		server.Close()
		return nil, errors.New("testkit: server closed")
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, ctx.Err()
	}
}
