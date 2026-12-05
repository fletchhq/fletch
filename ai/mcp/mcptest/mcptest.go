// Package mcptest tests mcp servers: an in-memory client, one-call
// helpers with chained assertions, and golden JSON-RPC transcripts.
package mcptest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai/mcp"
)

// NewClient connects an mcp.Client to srv over an in-memory stdio pipe.
// The test's cleanup closes both ends.
func NewClient(t testing.TB, srv *mcp.Server, opts ...mcp.ClientOption) *mcp.Client {
	t.Helper()
	toServer, clientOut := io.Pipe()
	clientIn, fromServer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeStdio(ctx, toServer, fromServer)
		_ = fromServer.Close()
	}()
	c, err := mcp.Connect(ctx, clientIn, clientOut, opts...)
	if err != nil {
		cancel()
		_ = clientOut.Close()
		t.Fatalf("mcptest: connect: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		cancel()
		<-done
	})
	return c
}

// request sends one JSON-RPC request through srv.Handle.
func request(srv *mcp.Server, method string, params any) (json.RawMessage, error) {
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": json.RawMessage(p)})
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *mcp.RPCError   `json:"error"`
	}
	if err := json.Unmarshal(srv.Handle(context.Background(), msg), &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

// ToolResult is the outcome of Call.
type ToolResult struct {
	Result mcp.CallResult
	// Err is a protocol error, such as an unknown tool.
	Err error
}

// Call calls the tool name of srv with args (marshaled to JSON; nil sends
// {}) through the same dispatch every transport uses.
func Call(srv *mcp.Server, name string, args any) *ToolResult {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := request(srv, "tools/call", map[string]any{"name": name, "arguments": args})
	r := &ToolResult{Err: err}
	if err == nil {
		r.Err = json.Unmarshal(raw, &r.Result)
	}
	return r
}

// Text joins the text content of the result.
func (r *ToolResult) Text() string { return r.Result.Text() }

// AssertOK fails the test unless the call succeeded.
func (r *ToolResult) AssertOK(t testing.TB) *ToolResult {
	t.Helper()
	switch {
	case r.Err != nil:
		t.Fatalf("mcptest: call failed: %v", r.Err)
	case r.Result.IsError:
		t.Fatalf("mcptest: tool error: %s", r.Text())
	}
	return r
}

// AssertToolError fails the test unless the tool returned an error result.
func (r *ToolResult) AssertToolError(t testing.TB) *ToolResult {
	t.Helper()
	if r.Err != nil {
		t.Fatalf("mcptest: call failed: %v", r.Err)
	}
	if !r.Result.IsError {
		t.Fatalf("mcptest: want a tool error, got %s", r.Text())
	}
	return r
}

// AssertRPCError fails the test unless the call failed with a JSON-RPC
// error of code.
func (r *ToolResult) AssertRPCError(t testing.TB, code int) *ToolResult {
	t.Helper()
	assertCode(t, r.Err, code)
	return r
}

// AssertContains fails the test unless the text content contains want.
func (r *ToolResult) AssertContains(t testing.TB, want string) *ToolResult {
	t.Helper()
	if !strings.Contains(r.Text(), want) {
		t.Fatalf("mcptest: result %q does not contain %q", r.Text(), want)
	}
	return r
}

// AssertJSON fails the test unless the text content is JSON equal to want.
func (r *ToolResult) AssertJSON(t testing.TB, want string) *ToolResult {
	t.Helper()
	if !jsonEqual(r.Text(), want) {
		t.Fatalf("mcptest: result %s, want %s", r.Text(), want)
	}
	return r
}

func assertCode(t testing.TB, err error, code int) {
	t.Helper()
	var re *mcp.RPCError
	if !errors.As(err, &re) || re.Code != code {
		t.Fatalf("mcptest: want JSON-RPC error %d, got %v", code, err)
	}
}

// ResourceResult is the outcome of ReadResource.
type ResourceResult struct {
	Contents []struct {
		URI      string `json:"uri"`
		MIMEType string `json:"mimeType"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
	} `json:"contents"`
	Err error
}

// ReadResource reads uri from srv.
func ReadResource(srv *mcp.Server, uri string) *ResourceResult {
	raw, err := request(srv, "resources/read", map[string]any{"uri": uri})
	r := &ResourceResult{Err: err}
	if err == nil {
		r.Err = json.Unmarshal(raw, r)
	}
	return r
}

// Text is the text of the first content item.
func (r *ResourceResult) Text() string {
	if len(r.Contents) == 0 {
		return ""
	}
	return r.Contents[0].Text
}

// AssertOK fails the test unless the read succeeded with content.
func (r *ResourceResult) AssertOK(t testing.TB) *ResourceResult {
	t.Helper()
	if r.Err != nil || len(r.Contents) == 0 {
		t.Fatalf("mcptest: read failed: %v (%d contents)", r.Err, len(r.Contents))
	}
	return r
}

// AssertRPCError fails the test unless the read failed with code.
func (r *ResourceResult) AssertRPCError(t testing.TB, code int) *ResourceResult {
	t.Helper()
	assertCode(t, r.Err, code)
	return r
}

// AssertContains fails the test unless the text contains want.
func (r *ResourceResult) AssertContains(t testing.TB, want string) *ResourceResult {
	t.Helper()
	if !strings.Contains(r.Text(), want) {
		t.Fatalf("mcptest: resource %q does not contain %q", r.Text(), want)
	}
	return r
}

// PromptResult is the outcome of GetPrompt.
type PromptResult struct {
	Messages []struct {
		Role    string      `json:"role"`
		Content mcp.Content `json:"content"`
	} `json:"messages"`
	Err error
}

// GetPrompt renders the prompt name of srv.
func GetPrompt(srv *mcp.Server, name string, args map[string]string) *PromptResult {
	params := map[string]any{"name": name}
	if args != nil {
		params["arguments"] = args
	}
	raw, err := request(srv, "prompts/get", params)
	r := &PromptResult{Err: err}
	if err == nil {
		r.Err = json.Unmarshal(raw, r)
	}
	return r
}

// Text joins the text of every message.
func (r *PromptResult) Text() string {
	var parts []string
	for _, m := range r.Messages {
		parts = append(parts, m.Content.Text)
	}
	return strings.Join(parts, "\n")
}

// AssertOK fails the test unless the prompt rendered messages.
func (r *PromptResult) AssertOK(t testing.TB) *PromptResult {
	t.Helper()
	if r.Err != nil || len(r.Messages) == 0 {
		t.Fatalf("mcptest: prompt failed: %v (%d messages)", r.Err, len(r.Messages))
	}
	return r
}

// AssertRPCError fails the test unless the prompt failed with code.
func (r *PromptResult) AssertRPCError(t testing.TB, code int) *PromptResult {
	t.Helper()
	assertCode(t, r.Err, code)
	return r
}

// AssertContains fails the test unless the text contains want.
func (r *PromptResult) AssertContains(t testing.TB, want string) *PromptResult {
	t.Helper()
	if !strings.Contains(r.Text(), want) {
		t.Fatalf("mcptest: prompt %q does not contain %q", r.Text(), want)
	}
	return r
}

// Transcript replays the golden JSON-RPC transcript at path against srv.
// Each "-> " line is sent; the "<- " lines after it are the responses it
// must produce, compared as JSON. Other lines are comments. With
// MCPTEST_UPDATE=1 the file is rewritten with the actual responses.
func Transcript(t testing.TB, srv *mcp.Server, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("mcptest: %v", err)
	}
	var out bytes.Buffer
	var want []string
	var got []string
	flush := func() {
		for i := range max(len(want), len(got)) {
			w, g := "", ""
			if i < len(want) {
				w = want[i]
			}
			if i < len(got) {
				g = got[i]
			}
			if !jsonEqual(w, g) {
				t.Errorf("mcptest: %s: response %d:\n got %s\nwant %s", filepath.Base(path), i, g, w)
			}
		}
		for _, g := range got {
			fmt.Fprintf(&out, "<- %s\n", g)
		}
		want, got = nil, nil
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "-> "):
			flush()
			out.WriteString(line + "\n")
			if resp := srv.Handle(context.Background(), []byte(line[3:])); resp != nil {
				got = append(got, string(resp))
			}
		case strings.HasPrefix(line, "<- "):
			want = append(want, line[3:])
		default:
			flush()
			out.WriteString(line + "\n")
		}
	}
	flush()
	if os.Getenv("MCPTEST_UPDATE") == "1" {
		if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
			t.Fatalf("mcptest: %v", err)
		}
	}
}

func jsonEqual(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return a == b
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return bytes.Equal(xb, yb)
}
