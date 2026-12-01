package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/live"
)

var (
	sidRE = regexp.MustCompile(`data-f-sid="([^"]+)"`)
	fpRE  = regexp.MustCompile(`data-f-fp="([^"]+)"`)
)

func recv(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func send(t *testing.T, c *websocket.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatal(err)
	}
}

func TestLiveEndToEnd(t *testing.T) {
	srv := httptest.NewServer(newMux(live.WithSecret([]byte("example secret"))))
	t.Cleanup(srv.Close)

	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	body := string(b)
	sid, fp := sidRE.FindStringSubmatch(body), fpRE.FindStringSubmatch(body)
	if res.StatusCode != 200 || sid == nil || fp == nil {
		t.Fatalf("dead render %d:\n%s", res.StatusCode, body)
	}
	for _, want := range []string{
		"<h1>Count: <!--f0-->0<!--/f0--></h1>",
		"Write ADR",
		"Ship runtime",
		`<script type="module" src="`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("dead render missing %q:\n%s", want, body)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })

	send(t, c, `{"t":"join","sid":"`+sid[1]+`","fp":"`+fp[1]+`"}`)
	if got, want := recv(t, c), `{"d":{"fp":"`+fp[1]+`"},"seq":1,"t":"mount"}`; got != want {
		t.Fatalf("mount frame\n got: %s\nwant: %s", got, want)
	}

	send(t, c, `{"t":"evt","ref":1,"h":"h0"}`)
	if got, want := recv(t, c), `{"d":{"0":"1"},"ref":1,"seq":2,"t":"diff"}`; got != want {
		t.Fatalf("inc diff\n got: %s\nwant: %s", got, want)
	}

	send(t, c, `{"t":"evt","ref":2,"h":"3.k2.h0"}`)
	if got, want := recv(t, c), `{"d":{"3":{"k":{"1":{"0":"done"}},"kc":2}},"ref":2,"seq":3,"t":"diff"}`; got != want {
		t.Fatalf("toggle diff\n got: %s\nwant: %s", got, want)
	}
}
