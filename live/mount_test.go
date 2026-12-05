package live_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/live"
)

// eager emits to every subscriber during Subscribe, before Mount returns.
type eager struct{}

func (eager) Subscribe(ctx context.Context, fn func(string)) (func(), error) {
	fn("early")
	return func() {}, nil
}

type eagerBoard struct{ board }

func (b *eagerBoard) Mount(c *live.Ctx) error {
	b.mounts.Add(1)
	return live.Subscribe(c, eager{}, func(c *live.Ctx, note string) error {
		b.Notes = append(b.Notes, note)
		return nil
	})
}

// Run with -race: the dead render must not read the session's render while
// the session goroutine replaces it with the subscription's update.
func TestImmediateSubscriptionDoesNotRaceDeadRender(t *testing.T) {
	h := newBoardHarness(t)
	h.srv.Config.Handler.(*http.ServeMux).Handle("/eager", live.New(func() live.Component {
		return &eagerBoard{board{topic: h.topic, mounts: &h.mounts}}
	}))
	var body string
	for range 20 {
		res, err := http.Get(h.srv.URL + "/eager")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		body = string(b)
	}
	if !strings.Contains(body, "<p><!--f0-->") {
		t.Fatalf("dead render:\n%s", body)
	}
}

// An expired session remounts under a new id; the client must get that id
// so its next reconnect within the grace window resumes instead of
// mounting a third time.
func TestRemountHandsOutNewSid(t *testing.T) {
	h := newHarness(t, live.WithSecret([]byte("k")), live.WithPendingTTL(50*time.Millisecond), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()
	time.Sleep(200 * time.Millisecond)

	c := h.join(map[string]any{"sid": sid, "fp": fp})
	var mount struct {
		Rec, Sid string
		Seq      int
	}
	if err := json.Unmarshal([]byte(h.recv(c)), &mount); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if mount.Rec != "remount" || mount.Sid == "" || mount.Sid == sid {
		t.Fatalf("remount = %+v, old sid %s", mount, sid)
	}
	c.Close(websocket.StatusNormalClosure, "")

	c = h.join(map[string]any{"sid": mount.Sid, "fp": fp, "last": mount.Seq})
	h.expect(c, `{"frames":[],"rec":"replay","seq":`+strconv.Itoa(mount.Seq)+`,"t":"resume"}`)
	if n := h.mounts.Load(); n != 2 {
		t.Fatalf("mounts = %d, want 2", n)
	}
}
