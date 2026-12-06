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
	sidRE    = regexp.MustCompile(`data-f-sid="([^"]+)"`)
	fpRE     = regexp.MustCompile(`data-f-fp="([^"]+)"`)
	rowRefRE = regexp.MustCompile(`data-f-click="(\d+)\.k2\.h0"`)
	submitRE = regexp.MustCompile(`data-f-submit="([^"]+)"`)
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

	row := rowRefRE.FindStringSubmatch(body)
	if row == nil {
		t.Fatalf("no handler ref for todo 2 in:\n%s", body)
	}
	send(t, c, `{"t":"evt","ref":2,"h":"`+row[1]+`.k2.h0"}`)
	if got, want := recv(t, c), `{"d":{"`+row[1]+`":{"k":{"1":{"0":"done"}},"kc":2}},"ref":2,"seq":3,"t":"diff"}`; got != want {
		t.Fatalf("toggle diff\n got: %s\nwant: %s", got, want)
	}

	// Optimistic submit: the client set $saving and typed a draft; the
	// diff appends the row and resets both.
	submit := submitRE.FindStringSubmatch(body)
	if submit == nil {
		t.Fatalf("no submit ref in:\n%s", body)
	}
	send(t, c, `{"t":"evt","ref":3,"h":"`+submit[1]+`","form":{"title":"Write docs"},"sig":{"2":"Write docs","3":true}}`)
	got := recv(t, c)
	for _, want := range []string{`"kn":1`, `"Write docs"`, `"sig":{"2":"","3":false}`, `"ref":3`} {
		if !strings.Contains(got, want) {
			t.Fatalf("submit diff missing %s: %s", want, got)
		}
	}

	send(t, c, `{"t":"evt","ref":4,"h":"`+submit[1]+`","form":{"title":""},"sig":{"3":true}}`)
	if got, want := recv(t, c), `"err":{"code":"W6010","field":"title","msg":"is required"},"ref":4,`; !strings.Contains(got, want) {
		t.Fatalf("validation error\n got: %s\nwant: %s", got, want)
	}
}

func TestRemountRecoversDraft(t *testing.T) {
	srv := httptest.NewServer(newMux())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	fp := fpRE.FindStringSubmatch(string(page))
	if fp == nil {
		t.Fatalf("no data-f-fp in the dead render:\n%s", page)
	}
	send(t, c, `{"t":"join","sid":"from-a-restart.sig","fp":"`+fp[1]+`","sig":{"2":"half typed","0":true}}`)
	got := recv(t, c)
	if !strings.Contains(got, `"rec":"remount"`) || !strings.Contains(got, `"2":"half typed"`) || strings.Contains(got, `"0":true`) {
		t.Fatalf("remount should restore only the draft: %s", got)
	}
}
