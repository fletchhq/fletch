package httpengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func h2Mux() *http.ServeMux {
	mux := testMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, "slow")
	})
	return mux
}

func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "httpengine test"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func h2cClient() *http.Client {
	return &http.Client{Transport: &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}, Timeout: 30 * time.Second}
}

func get(t *testing.T, c *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func TestTLSALPN(t *testing.T) {
	cert, pool := testCert(t)
	ts := startServer(t, WithHandler(h2Mux()), WithTLSConfig(&tls.Config{Certificates: []tls.Certificate{cert}}))
	url := "https://" + ts.addr + "/echo"

	h2 := &http.Client{Transport: &http2.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := h2.Post(url, "text/plain", strings.NewReader("over h2"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.TLS.NegotiatedProtocol != "h2" || string(b) != "over h2" || resp.Header.Get("X-Proto") != "HTTP/2.0" {
		t.Fatalf("h2 over TLS: %s %q %q %v", resp.Proto, resp.TLS.NegotiatedProtocol, b, resp.Header)
	}

	h1 := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, NextProtos: []string{"http/1.1"}},
		TLSNextProto:    map[string]func(string, *tls.Conn) http.RoundTripper{},
	}}
	resp, err = h1.Post(url, "text/plain", strings.NewReader("over h1"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 1 || resp.TLS.NegotiatedProtocol != "http/1.1" || string(b) != "over h1" {
		t.Fatalf("http/1.1 over TLS: %s %q %q", resp.Proto, resp.TLS.NegotiatedProtocol, b)
	}
}

func TestH2CPriorKnowledge(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, append([]Option{WithHandler(h2Mux()), WithFastHandler(FastHandlerFunc(testFast))}, d.opts...)...)
		c := h2cClient()
		resp, body := get(t, c, "http://"+ts.addr+"/hello?n=h2c")
		if resp.ProtoMajor != 2 || body != "hello h2c" || resp.Header.Get("Date") == "" {
			t.Fatalf("h2c: %s %q %v", resp.Proto, body, resp.Header)
		}
		if _, body = get(t, c, "http://"+ts.addr+"/stream"); body != "chunk0\nchunk1\nchunk2\n" {
			t.Fatalf("h2c stream: %q", body)
		}
	})
}

func TestH2CUpgrade(t *testing.T) {
	forDrivers(t, func(t *testing.T, d driver) {
		t.Helper()

		ts := startServer(t, append([]Option{WithHandler(h2Mux()), WithFastHandler(FastHandlerFunc(testFast))}, d.opts...)...)
		c, br := ts.dial(t)
		settings := base64.RawURLEncoding.EncodeToString([]byte{0, 3, 0, 0, 0, 100})
		_, _ = io.WriteString(c, "GET /hello?n=upgraded HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: "+settings+"\r\n\r\n")
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != "h2c" {
			t.Fatalf("upgrade response: %v %v", resp, err)
		}
		_, _ = io.WriteString(c, http2.ClientPreface)
		fr := http2.NewFramer(c, br)
		_ = fr.WriteSettings()
		status, body := readStream(t, fr, 1)
		if status != "200" || body != "hello upgraded" {
			t.Fatalf("stream 1 after Upgrade: %s %q", status, body)
		}
	})
}

// readStream reads frames until stream id ends and returns its :status and
// body, acknowledging SETTINGS on the way.
func readStream(t *testing.T, fr *http2.Framer, id uint32) (string, string) {
	t.Helper()
	dec := hpack.NewDecoder(4096, nil)
	var status string
	var body bytes.Buffer
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("reading frames: %v", err)
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.HeadersFrame:
			if f.StreamID != id {
				continue
			}
			fields, err := dec.DecodeFull(f.HeaderBlockFragment())
			if err != nil {
				t.Fatal(err)
			}
			for _, hf := range fields {
				if hf.Name == ":status" {
					status = hf.Value
				}
			}
			if f.StreamEnded() {
				return status, body.String()
			}
		case *http2.DataFrame:
			if f.StreamID != id {
				continue
			}
			body.Write(f.Data())
			if f.StreamEnded() {
				return status, body.String()
			}
		case *http2.GoAwayFrame:
			t.Fatalf("GOAWAY %v", f.ErrCode)
		case *http2.RSTStreamFrame:
			t.Fatalf("RST_STREAM %v", f.ErrCode)
		}
	}
}

func TestH2ConcurrentStreams(t *testing.T) {
	ts := startServer(t, WithHandler(h2Mux()))
	c := h2cClient()
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Get("http://" + ts.addr + "/slow")
			if err != nil {
				errs <- err
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) != "slow" {
				errs <- io.ErrUnexpectedEOF
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("100 multiplexed 100ms requests took %v; streams did not run concurrently", el)
	}
	ts.srv.mu.Lock()
	n := len(ts.srv.h2conns)
	ts.srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d HTTP/2 connections, want 1 multiplexed", n)
	}
}

func TestH2FlowControlLargeBodies(t *testing.T) {
	ts := startServer(t, WithHandler(h2Mux()))
	c := h2cClient()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 8<<20/16)
	resp, err := c.Post("http://"+ts.addr+"/echo", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("8 MiB echo: %d bytes, %v", len(got), err)
	}
	if _, body := get(t, c, "http://"+ts.addr+"/big?n=5000000"); len(body) != 5000000 {
		t.Fatalf("5 MB response: %d bytes", len(body))
	}
}

func TestH2PingSettingsRST(t *testing.T) {
	canceled := make(chan struct{})
	mux := h2Mux()
	mux.HandleFunc("/wait", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	})
	ts := startServer(t, WithHandler(mux))
	nc, err := net.Dial("tcp", ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	cc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cc.Ping(ctx); err != nil {
		t.Fatalf("PING: %v", err)
	}
	rctx, rcancel := context.WithCancel(ctx)
	req, _ := http.NewRequestWithContext(rctx, "GET", "http://"+ts.addr+"/wait", nil)
	resp, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	rcancel()
	resp.Body.Close()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("RST_STREAM from the client did not cancel the handler's context")
	}
	if !cc.CanTakeNewRequest() {
		t.Fatal("connection unusable after a stream reset")
	}
}

func TestH2GoAwayOnShutdown(t *testing.T) {
	ln, err := Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(WithHandler(h2Mux()))
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	cc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(nc)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/slow", nil)
	result := make(chan string, 1)
	go func() {
		resp, err := cc.RoundTrip(req)
		if err != nil {
			result <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		result <- string(b)
	}()
	time.Sleep(30 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := <-result; got != "slow" {
		t.Fatalf("in-flight stream across GOAWAY: %q", got)
	}
	if cc.CanTakeNewRequest() {
		t.Fatal("client still takes requests after GOAWAY")
	}
	<-served
}

// rawH2 opens a prior-knowledge h2c connection and does the SETTINGS
// exchange, for tests that send frames Go's client never would.
func rawH2(t *testing.T, addr string) (*http2.Framer, net.Conn) {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(nc, http2.ClientPreface)
	fr := http2.NewFramer(nc, bufio.NewReader(nc))
	fr.AllowIllegalWrites = true
	_ = fr.WriteSettings()
	return fr, nc
}

func expectGoAway(t *testing.T, fr *http2.Framer, code http2.ErrCode) {
	t.Helper()
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("no GOAWAY %v: %v", code, err)
		}
		if g, ok := f.(*http2.GoAwayFrame); ok {
			if g.ErrCode != code {
				t.Fatalf("GOAWAY %v, want %v", g.ErrCode, code)
			}
			return
		}
	}
}

func expectRST(t *testing.T, fr *http2.Framer, id uint32, code http2.ErrCode) {
	t.Helper()
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("no RST_STREAM %v: %v", code, err)
		}
		if r, ok := f.(*http2.RSTStreamFrame); ok && r.StreamID == id {
			if r.ErrCode != code {
				t.Fatalf("RST_STREAM %v, want %v", r.ErrCode, code)
			}
			return
		}
	}
}

func headerBlock(fields ...string) []byte {
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for i := 0; i < len(fields); i += 2 {
		_ = enc.WriteField(hpack.HeaderField{Name: fields[i], Value: fields[i+1]})
	}
	return buf.Bytes()
}

func TestH2ProtocolErrors(t *testing.T) {
	ts := startServer(t, WithHandler(h2Mux()))
	get := []string{":method", "GET", ":scheme", "http", ":path", "/hello", ":authority", "x"}

	t.Run("DATA on stream 0", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteData(0, true, []byte("x"))
		expectGoAway(t, fr, http2.ErrCodeProtocol)
	})
	t.Run("connection window overflow", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteWindowUpdate(0, 1<<31-1)
		expectGoAway(t, fr, http2.ErrCodeFlowControl)
	})
	t.Run("bad PING", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteRawFrame(http2.FramePing, 0, 0, []byte{1, 2, 3})
		expectGoAway(t, fr, http2.ErrCodeFrameSize)
	})
	t.Run("uppercase header", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headerBlock(append(get, "X-Upper", "v")...), EndStream: true, EndHeaders: true})
		expectRST(t, fr, 1, http2.ErrCodeProtocol)
	})
	t.Run("connection header", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headerBlock(append(get, "connection", "close")...), EndStream: true, EndHeaders: true})
		expectRST(t, fr, 1, http2.ErrCodeProtocol)
	})
	t.Run("missing :path", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headerBlock(":method", "GET", ":scheme", "http"), EndStream: true, EndHeaders: true})
		expectRST(t, fr, 1, http2.ErrCodeProtocol)
	})
	t.Run("interleaved CONTINUATION", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headerBlock(get...), EndStream: true, EndHeaders: false})
		_ = fr.WritePing(false, [8]byte{})
		expectGoAway(t, fr, http2.ErrCodeProtocol)
	})
	t.Run("CONTINUATION", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		block := headerBlock(append(get, "x-long", strings.Repeat("v", 300))...)
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block[:10], EndStream: true, EndHeaders: false})
		_ = fr.WriteContinuation(1, false, block[10:100])
		_ = fr.WriteContinuation(1, true, block[100:])
		if status, body := readStream(t, fr, 1); status != "200" || body != "hello " {
			t.Fatalf("headers split over CONTINUATION: %s %q", status, body)
		}
	})
	t.Run("stream window exceeded", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		post := []string{":method", "POST", ":scheme", "http", ":path", "/slow", ":authority", "x"}
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headerBlock(post...), EndHeaders: true})
		chunk := make([]byte, 16384)
		for range h2StreamWindow/len(chunk) + 1 {
			_ = fr.WriteData(1, false, chunk)
		}
		expectRST(t, fr, 1, http2.ErrCodeFlowControl)
	})
	t.Run("PRIORITY self-dependency", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WritePriority(3, http2.PriorityParam{StreamDep: 3})
		expectRST(t, fr, 3, http2.ErrCodeProtocol)
	})
	t.Run("SETTINGS ack and PING ack", func(t *testing.T) {
		fr, _ := rawH2(t, ts.addr)
		_ = fr.WritePing(false, [8]byte{1, 2, 3, 4, 5, 6, 7, 8})
		var gotAck, gotPong bool
		for !gotAck || !gotPong {
			f, err := fr.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			switch f := f.(type) {
			case *http2.SettingsFrame:
				if f.IsAck() {
					gotAck = true
				} else {
					_ = fr.WriteSettingsAck()
				}
			case *http2.PingFrame:
				if !f.IsAck() || binary.BigEndian.Uint64(f.Data[:]) != 0x0102030405060708 {
					t.Fatalf("PING reply: %+v", f)
				}
				gotPong = true
			}
		}
	})
}
