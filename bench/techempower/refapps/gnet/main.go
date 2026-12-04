// Command gnet is the panjf2000/gnet/v2 reference ceiling: an event-loop
// server with a minimal HTTP/1.1 parser that answers /plaintext (pipelined)
// and /json.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/fletchhq/fletch/bench/techempower/internal/serve"
	"github.com/fletchhq/fletch/bench/techempower/tfb"
	"github.com/panjf2000/gnet/v2"
)

var date atomic.Pointer[[]byte]

func refreshDate() {
	b := []byte(time.Now().UTC().Format(http.TimeFormat))
	date.Store(&b)
}

type server struct {
	gnet.BuiltinEventEngine
}

type conn struct{ out []byte }

func (s *server) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	c.SetContext(&conn{out: make([]byte, 0, 4096)})
	return nil, gnet.None
}

var (
	endOfHead  = []byte("\r\n\r\n")
	notFound   = []byte("HTTP/1.1 404 Not Found\r\nServer: gnet\r\nContent-Length: 0\r\nDate: ")
	badRequest = []byte("HTTP/1.1 400 Bad Request\r\nServer: gnet\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
)

func (s *server) OnTraffic(c gnet.Conn) gnet.Action {
	st := c.Context().(*conn)
	in, _ := c.Peek(-1)
	consumed := 0
	out := st.out[:0]
	for {
		end := bytes.Index(in[consumed:], endOfHead)
		if end < 0 {
			break
		}
		req := in[consumed : consumed+end]
		consumed += end + len(endOfHead)
		var path []byte
		if sp := bytes.IndexByte(req, ' '); sp >= 0 {
			rest := req[sp+1:]
			if sp2 := bytes.IndexByte(rest, ' '); sp2 >= 0 {
				path = rest[:sp2]
			}
		}
		switch string(path) {
		case "/plaintext":
			out = respond(out, "text/plain", []byte(tfb.HelloWorld))
		case "/json":
			b, _ := json.Marshal(tfb.Message{Message: tfb.HelloWorld})
			out = respond(out, "application/json", b)
		case "":
			c.Write(append(out, badRequest...))
			return gnet.Close
		default:
			out = append(out, notFound...)
			out = append(out, *date.Load()...)
			out = append(out, "\r\n\r\n"...)
		}
	}
	c.Discard(consumed)
	if len(out) > 0 {
		c.Write(out)
	}
	st.out = out
	return gnet.None
}

func respond(out []byte, contentType string, body []byte) []byte {
	out = append(out, "HTTP/1.1 200 OK\r\nServer: gnet\r\nContent-Type: "...)
	out = append(out, contentType...)
	out = append(out, "\r\nDate: "...)
	out = append(out, *date.Load()...)
	out = append(out, "\r\nContent-Length: "...)
	out = strconv.AppendInt(out, int64(len(body)), 10)
	out = append(out, "\r\n\r\n"...)
	return append(out, body...)
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	pprofAddr := flag.String("pprof", "", "serve net/http/pprof on this address")
	flag.Parse()
	serve.Pprof(*pprofAddr)
	refreshDate()
	go func() {
		for range time.Tick(time.Second) {
			refreshDate()
		}
	}()
	log.Fatal(gnet.Run(&server{}, "tcp://"+*addr, gnet.WithMulticore(true)))
}
