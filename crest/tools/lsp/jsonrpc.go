package lsp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
)

// message is one JSON-RPC 2.0 message: a request (ID and Method), a
// notification (Method only), or a response (ID only).
type message struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result json.RawMessage
	Error  *rpcError
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (m *message) isResponse() bool { return m.Method == "" && m.ID != nil }

type wireMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  *json.RawMessage `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

func (m *message) MarshalJSON() ([]byte, error) {
	w := wireMessage{JSONRPC: "2.0", ID: m.ID, Method: m.Method, Params: m.Params, Error: m.Error}
	if m.Method == "" && m.Error == nil {
		res := m.Result
		if res == nil {
			res = json.RawMessage("null")
		}
		w.Result = &res
	}
	return json.Marshal(w)
}

func (m *message) UnmarshalJSON(b []byte) error {
	var w struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	if bytes.Equal(w.ID, []byte("null")) {
		w.ID = nil
	}
	*m = message{ID: w.ID, Method: w.Method, Params: w.Params, Result: w.Result, Error: w.Error}
	return nil
}

// stream reads and writes Content-Length framed messages.
type stream struct {
	r  *bufio.Reader
	mu sync.Mutex
	w  io.Writer
}

func newStream(r io.Reader, w io.Writer) *stream {
	return &stream{r: bufio.NewReader(r), w: w}
}

func (s *stream) read() (*message, error) {
	hdr, err := textproto.NewReader(s.r).ReadMIMEHeader()
	if err != nil {
		if errors.Is(err, io.EOF) && len(hdr) == 0 {
			return nil, io.EOF
		}
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(hdr.Get("Content-Length")))
	if err != nil || n < 0 {
		return nil, fmt.Errorf("bad Content-Length %q", hdr.Get("Content-Length"))
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(s.r, body); err != nil {
		return nil, err
	}
	m := &message{}
	if err := json.Unmarshal(body, m); err != nil {
		return nil, fmt.Errorf("bad message: %w", err)
	}
	return m, nil
}

func (s *stream) write(m *message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := fmt.Fprintf(s.w, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = s.w.Write(body)
	return err
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
