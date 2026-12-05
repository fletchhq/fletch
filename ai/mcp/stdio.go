package mcp

import (
	"bufio"
	"bytes"
	"context"
	"io"
)

// maxLine bounds one newline-delimited JSON-RPC message on stdio.
const maxLine = 16 << 20

// ServeStdio reads newline-delimited JSON-RPC 2.0 messages from r and writes
// the responses to w, in order, until r ends or ctx is done.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		out := s.Handle(ctx, line)
		if out == nil {
			continue
		}
		if _, err := w.Write(append(out, '\n')); err != nil {
			return err
		}
	}
	return sc.Err()
}
