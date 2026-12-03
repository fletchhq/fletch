package fletch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/fletchhq/fletch/pubsub"
)

type eventsList struct {
	Provider      string                    `json:"provider"`
	Capabilities  []string                  `json:"capabilities"`
	Topics        []string                  `json:"topics"`
	Groups        []string                  `json:"groups"`
	Subscriptions []pubsub.SubscriptionInfo `json:"subscriptions"`
	Capacity      int                       `json:"capacity"`
	Total         int                       `json:"total"`
	Count         int                       `json:"count"`
	Events        []devPubSubEvent          `json:"events"`
}

type orderEvent struct {
	ID int `json:"id"`
}

func newEventsDash(t *testing.T, a *App) *dashServer {
	t.Helper()
	clearDevEnv(t)
	d := a.newDashboard(&requestRing{}, "http://localhost:3000")
	unobserve := d.observePubSub()
	release := devHub.activate()
	srv := httptest.NewServer(d)
	t.Cleanup(func() {
		srv.Close()
		unobserve()
		release()
	})
	return &dashServer{t: t, url: srv.URL, csrf: d.csrf}
}

func (s *dashServer) events(query string) eventsList {
	s.t.Helper()
	var l eventsList
	s.json(http.MethodGet, "/api/pubsub"+query, nil, 200, &l)
	return l
}

func waitEvents(t *testing.T, s *dashServer, query string, ok func(eventsList) bool) eventsList {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		l := s.events(query)
		if ok(l) {
			return l
		}
		if time.Now().After(deadline) {
			b, _ := json.Marshal(l)
			t.Fatalf("timed out waiting for events: %s", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasKind(l eventsList, kind string) bool {
	for _, e := range l.Events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func TestPubSubEventsCaptureEveryKind(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	ctx := context.Background()
	topic := pubsub.NewTopic[orderEvent]("orders.created")

	cancel, err := pubsub.Subscribe(ctx, a.PubSub(), topic, func(_ context.Context, m *pubsub.Message[orderEvent]) error {
		if m.Data.ID == 2 {
			return errors.New("handler boom")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pubsub.Publish(ctx, a.PubSub(), topic, orderEvent{ID: 1}, pubsub.WithMeta("tenant", "acme"), pubsub.WithTrace("trace-1")); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.Publish(ctx, a.PubSub(), topic, orderEvent{ID: 2}); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRaw(ctx, a.PubSub(), "orders.created", []byte(`"not an object"`)); err != nil {
		t.Fatal(err)
	}
	waitEvents(t, s, "", func(l eventsList) bool {
		return hasKind(l, "subscribe") && hasKind(l, "decode_error") && l.Total >= 7
	})
	cancel()
	l := waitEvents(t, s, "", func(l eventsList) bool { return hasKind(l, "unsubscribe") })

	byKind := map[string][]devPubSubEvent{}
	for _, e := range l.Events {
		byKind[e.Kind] = append(byKind[e.Kind], e)
	}
	for _, k := range []string{"publish", "deliver", "decode_error", "subscribe", "unsubscribe"} {
		if len(byKind[k]) == 0 {
			t.Errorf("no %s event captured: %+v", k, l.Events)
		}
	}
	var withErr int
	for _, e := range byKind["deliver"] {
		if e.Error == "handler boom" {
			withErr++
		}
		if e.Mode != "broadcast" {
			t.Errorf("deliver mode = %q", e.Mode)
		}
	}
	if withErr != 1 {
		t.Errorf("deliveries with the handler error = %d, want 1", withErr)
	}
	var meta *devPubSubEvent
	for i, e := range byKind["publish"] {
		if e.Meta["tenant"] == "acme" {
			meta = &byKind["publish"][i]
		}
	}
	if meta == nil || meta.Trace != "trace-1" || string(meta.Payload) != `{"id":1}` || !meta.PayloadJSON || meta.Topic != "orders.created" || meta.Subscribers != 1 || meta.MessageID == "" {
		t.Errorf("publish record = %+v", meta)
	}
	if e := byKind["decode_error"][0]; e.Error == "" || e.Topic != "orders.created" {
		t.Errorf("decode error record = %+v", e)
	}
	for i := 1; i < len(l.Events); i++ {
		if l.Events[i].ID >= l.Events[i-1].ID {
			t.Fatalf("events are not newest first: %d then %d", l.Events[i-1].ID, l.Events[i].ID)
		}
	}
}

func TestPubSubEventsGroupModeAndDescription(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	ctx := context.Background()
	topic := pubsub.NewTopic[orderEvent]("billing.charged")
	cancel, err := pubsub.Subscribe(ctx, a.PubSub(), topic, func(context.Context, *pubsub.Message[orderEvent]) error { return nil }, pubsub.WithGroup("billing"))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.Publish(ctx, a.PubSub(), topic, orderEvent{ID: 7}); err != nil {
		t.Fatal(err)
	}
	l := waitEvents(t, s, "?kind=deliver", func(l eventsList) bool { return l.Count == 1 })
	if l.Events[0].Mode != "group:billing" || l.Events[0].Group != "billing" {
		t.Errorf("deliver = %+v", l.Events[0])
	}
	if l.Provider == "" || l.Capacity != pubsubRingSize || len(l.Capabilities) == 0 {
		t.Errorf("description = %+v", l)
	}
	if len(l.Subscriptions) != 1 || l.Subscriptions[0].Group != "billing" || l.Subscriptions[0].Topic != "billing.charged" || l.Subscriptions[0].Count != 1 {
		t.Errorf("subscriptions = %+v", l.Subscriptions)
	}
	if len(l.Groups) != 1 || l.Groups[0] != "billing" || len(l.Topics) != 1 {
		t.Errorf("topics %v groups %v", l.Topics, l.Groups)
	}
}

func TestPubSubEventsFilters(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	ctx := context.Background()
	for _, topic := range []string{"orders.created", "orders.shipped", "billing.charged"} {
		if err := pubsub.PublishRaw(ctx, a.PubSub(), topic, []byte(`{"sku":"widget-`+topic+`"}`), pubsub.WithMeta("source", "test")); err != nil {
			t.Fatal(err)
		}
	}
	cancel, _ := pubsub.SubscribeRaw(ctx, a.PubSub(), "orders.created", func(context.Context, *pubsub.RawMessage) error { return errors.New("nope") })
	defer cancel()
	if err := pubsub.PublishRaw(ctx, a.PubSub(), "orders.created", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	waitEvents(t, s, "?kind=error", func(l eventsList) bool { return l.Count == 1 })

	cases := []struct {
		query string
		want  int
	}{
		{"?topic=orders", 5},
		{"?topic=ORDERS.SHIP", 1},
		{"?kind=publish", 4},
		{"?kind=publish&topic=billing", 1},
		{"?kind=subscribe", 1},
		{"?kind=error", 1},
		{"?kind=all", 6},
		{"?q=widget-orders.shipped", 1},
		{"?q=source", 3},
		{"?q=nope", 1},
		{"?topic=nothing", 0},
	}
	for _, c := range cases {
		if l := s.events(c.query); l.Count != c.want || len(l.Events) != c.want {
			t.Errorf("%s: count %d (%d events), want %d", c.query, l.Count, len(l.Events), c.want)
		}
	}
	if l := s.events("?topic=nothing"); l.Total != 6 || l.Events == nil {
		t.Errorf("total %d, events %v", l.Total, l.Events)
	}
	if code, body, _ := s.do(http.MethodGet, "/api/pubsub?kind=bogus", nil, http.Header{}); code != 400 || !strings.Contains(string(body), "kind must be") {
		t.Errorf("unknown kind = %d %s", code, body)
	}
}

func TestPubSubEventsRingIsBounded(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	for range pubsubRingSize + 25 {
		if err := pubsub.PublishRaw(context.Background(), a.PubSub(), "flood", []byte(`1`)); err != nil {
			t.Fatal(err)
		}
	}
	l := s.events("")
	if l.Total != pubsubRingSize || len(l.Events) != pubsubRingSize || l.Events[0].ID != pubsubRingSize+25 {
		t.Errorf("total %d, listed %d, newest id %d", l.Total, len(l.Events), l.Events[0].ID)
	}
}

func TestPubSubEventsCapRetainedFields(t *testing.T) {
	meta := map[string]string{}
	for i := range 100 {
		meta[fmt.Sprintf("%03d-%s", i, strings.Repeat("k", 300))] = strings.Repeat("v", 10<<10)
	}
	huge := strings.Repeat("é", 10<<10)
	e := pubsubEvent(1, pubsub.EventRecord{
		Kind: pubsub.EventDeliver, Topic: huge, Pattern: huge, Group: huge, ID: huge, Trace: huge,
		Meta: meta, Err: errors.New(strings.Repeat("x", 1<<20)),
	})
	for name, v := range map[string]string{"topic": e.Topic, "pattern": e.Pattern, "group": e.Group, "id": e.MessageID, "trace": e.Trace} {
		if len(v) > pubsubFieldLimit || !utf8.ValidString(v) || v == "" {
			t.Errorf("%s kept %d bytes (valid UTF-8 %v)", name, len(v), utf8.ValidString(v))
		}
	}
	if len(e.Error) != pubsubErrorLimit {
		t.Errorf("error kept %d bytes", len(e.Error))
	}
	if len(e.Meta) != pubsubMetaEntries {
		t.Errorf("meta kept %d entries", len(e.Meta))
	}
	for k, v := range e.Meta {
		if len(k) > pubsubMetaKeyLimit || len(v) > pubsubMetaValueLimit {
			t.Errorf("meta entry kept %d/%d bytes", len(k), len(v))
		}
	}
	if len(e.Mode) > len("group:")+pubsubFieldLimit {
		t.Errorf("mode kept %d bytes", len(e.Mode))
	}
	raw, _ := json.Marshal(e)
	if len(raw) > 64<<10 {
		t.Errorf("event is %d bytes of JSON", len(raw))
	}
	meta["000-x"] = "changed"
	if e.Meta["000-x"] == "changed" {
		t.Error("event shares the record's Meta map")
	}
}

func TestPubSubEventsLargeAndTextPayloads(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	ctx := context.Background()
	_ = pubsub.PublishRaw(ctx, a.PubSub(), "text", []byte("plain text"))
	_ = pubsub.PublishRaw(ctx, a.PubSub(), "big", []byte(`"`+strings.Repeat("x", pubsubPayloadLimit+10)+`"`))
	l := s.events("")
	by := map[string]devPubSubEvent{}
	for _, e := range l.Events {
		by[e.Topic] = e
	}
	if e := by["text"]; e.PayloadJSON || string(e.Payload) != `"plain text"` {
		t.Errorf("text payload = %+v", e)
	}
	if e := by["big"]; !e.Truncated || e.PayloadJSON || e.PayloadSize != pubsubPayloadLimit+12 {
		t.Errorf("big payload: truncated %v json %v size %d", e.Truncated, e.PayloadJSON, e.PayloadSize)
	}
}

func readSSEEvent(t *testing.T, sc *bufio.Scanner) (string, string) {
	t.Helper()
	var name, data string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "" && name != "":
			return name, data
		}
	}
	t.Fatalf("stream ended: %v", sc.Err())
	return "", ""
}

func TestPubSubEventsStreamDeliversLiveEvents(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/api/pubsub/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	if name, _ := readSSEEvent(t, sc); name != "hello" {
		t.Fatalf("first frame = %q", name)
	}
	if err := pubsub.PublishRaw(context.Background(), a.PubSub(), "live.topic", []byte(`{"n":1}`), pubsub.WithMeta("k", "v")); err != nil {
		t.Fatal(err)
	}
	name, data := readSSEEvent(t, sc)
	var e devPubSubEvent
	if name != "pubsub" || json.Unmarshal([]byte(data), &e) != nil || e.Kind != "publish" || e.Topic != "live.topic" || e.Meta["k"] != "v" || string(e.Payload) != `{"n":1}` {
		t.Fatalf("frame %q %s", name, data)
	}
	s.json(http.MethodPost, "/api/pubsub/clear", map[string]string{}, 200, nil)
	if name, _ := readSSEEvent(t, sc); name != "clear" {
		t.Fatalf("after clear: %q", name)
	}
}

func TestPubSubEventsPublish(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	got := make(chan *pubsub.RawMessage, 1)
	cancel, err := pubsub.SubscribeRaw(context.Background(), a.PubSub(), "test.ping", func(_ context.Context, m *pubsub.RawMessage) error { got <- m; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	var res struct {
		ID          string    `json:"id"`
		Topic       string    `json:"topic"`
		PublishedAt time.Time `json:"published_at"`
	}
	s.json(http.MethodPost, "/api/pubsub/publish", map[string]any{"topic": "test.ping", "payload": map[string]int{"n": 3}, "meta": map[string]string{"from": "dash"}}, 200, &res)
	if res.ID == "" || res.Topic != "test.ping" || res.PublishedAt.IsZero() {
		t.Fatalf("result = %+v", res)
	}
	select {
	case m := <-got:
		if m.ID != res.ID || string(m.Payload) != `{"n":3}` || m.Meta["from"] != "dash" {
			t.Fatalf("delivered %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the app's subscriber never saw the test event")
	}
	l := waitEvents(t, s, "?kind=publish", func(l eventsList) bool { return l.Count == 1 })
	if l.Events[0].MessageID != res.ID {
		t.Errorf("captured %+v", l.Events[0])
	}

	for _, c := range []struct {
		name string
		body any
		want string
	}{
		{"missing topic", map[string]any{"payload": 1}, "topic"},
		{"wildcard topic", map[string]any{"topic": "a.*", "payload": 1}, "wildcard"},
		{"spaces in topic", map[string]any{"topic": "a b", "payload": 1}, "whitespace"},
		{"missing payload", map[string]any{"topic": "t"}, "payload"},
		{"bad meta", map[string]any{"topic": "t", "payload": 1, "meta": map[string]string{"": "x"}}, "meta"},
	} {
		code, body, _ := s.do(http.MethodPost, "/api/pubsub/publish", c.body, nil)
		if code != 400 || !strings.Contains(string(body), c.want) {
			t.Errorf("%s = %d %s", c.name, code, body)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, s.url+"/api/pubsub/publish", strings.NewReader(`{"topic":"t","payload":{bad`))
	req.Header.Set(csrfHeader, s.csrf)
	req.Header.Set("Origin", s.url)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("invalid JSON body = %d, want 400", resp.StatusCode)
	}
	if l := s.events("?kind=publish"); l.Count != 1 {
		t.Errorf("rejected requests were published: %+v", l.Events)
	}
}

func TestPubSubEventsMutationsNeedSameOriginAndToken(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	for _, path := range []string{"/api/pubsub/publish", "/api/pubsub/clear"} {
		body := map[string]any{"topic": "t", "payload": 1}
		for name, hdr := range map[string]http.Header{
			"no token":       {"Origin": {s.url}},
			"wrong token":    {csrfHeader: {"nope"}, "Origin": {s.url}},
			"foreign":        {csrfHeader: {s.csrf}, "Origin": {"https://evil.example"}},
			"cross-site":     {csrfHeader: {s.csrf}, "Origin": {s.url}, "Sec-Fetch-Site": {"cross-site"}},
			"nothing at all": {},
		} {
			if code, b, _ := s.do(http.MethodPost, path, body, hdr); code != 403 || !strings.Contains(string(b), "csrf") {
				t.Errorf("POST %s (%s) = %d %s, want 403", path, name, code, b)
			}
		}
		if code, _, _ := s.do(http.MethodGet, path, nil, http.Header{}); code != 405 {
			t.Errorf("GET %s = %d, want 405", path, code)
		}
	}
	if l := s.events(""); l.Total != 0 {
		t.Errorf("a forbidden request changed the panel: %+v", l.Events)
	}
}

func TestPubSubEventsClear(t *testing.T) {
	a := cliApp()
	s := newEventsDash(t, a)
	for range 3 {
		_ = pubsub.PublishRaw(context.Background(), a.PubSub(), "x", []byte(`1`))
	}
	if l := s.events(""); l.Total != 3 {
		t.Fatalf("total = %d", l.Total)
	}
	s.json(http.MethodPost, "/api/pubsub/clear", map[string]string{}, 200, nil)
	if l := s.events(""); l.Total != 0 || len(l.Events) != 0 {
		t.Fatalf("after clear: %+v", l)
	}
	_ = pubsub.PublishRaw(context.Background(), a.PubSub(), "x", []byte(`1`))
	if l := s.events(""); l.Total != 1 || l.Events[0].ID <= 3 {
		t.Fatalf("ids restarted after clear: %+v", l.Events)
	}
}

func TestPubSubEventsStopCapturingOnceDashboardStops(t *testing.T) {
	a := cliApp()
	d := a.newDashboard(&requestRing{}, "")
	stop := d.observePubSub()
	_ = pubsub.PublishRaw(context.Background(), a.PubSub(), "x", nil)
	stop()
	_ = pubsub.PublishRaw(context.Background(), a.PubSub(), "x", nil)
	if n := d.pubsub.ring.len(); n != 1 {
		t.Fatalf("captured %d events, want 1", n)
	}
}

func TestDevDashAppJSNeverParsesHTML(t *testing.T) {
	b, err := devDashFiles.ReadFile("devdash/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "DOMParser"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("app.js uses %s", bad)
		}
	}
	if !strings.Contains(string(b), "VIEWS.events") {
		t.Error("app.js has no Events view")
	}
	idx, _ := devDashFiles.ReadFile("devdash/index.html")
	if !strings.Contains(string(idx), `id="i-events"`) {
		t.Error("index.html has no events icon")
	}
}

func TestCapStringDoesNotKeepTheInputAlive(t *testing.T) {
	in := strings.Repeat("é", 4<<10)
	out := capString(in, pubsubFieldLimit+1)
	if len(out) != pubsubFieldLimit || !utf8.ValidString(out) {
		t.Fatalf("cut to %d bytes, valid %v", len(out), utf8.ValidString(out))
	}
	if unsafe.StringData(out) == unsafe.StringData(in) {
		t.Fatal("cut string shares the input's backing array")
	}
	if short := "short"; capString(short, pubsubFieldLimit) != short {
		t.Fatal("short string changed")
	}
}
