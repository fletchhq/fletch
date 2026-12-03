package fletch

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fletchhq/fletch/pubsub"
)

// pubsubRingSize is how many pub/sub events the Events panel keeps.
const pubsubRingSize = 500

// pubsubPayloadLimit is how much of a payload the panel keeps.
const pubsubPayloadLimit = 64 << 10

// Limits on the other fields an event keeps, so the ring's size stays
// bounded whatever the app publishes.
const (
	pubsubFieldLimit     = 512
	pubsubErrorLimit     = 4 << 10
	pubsubMetaEntries    = 32
	pubsubMetaKeyLimit   = 128
	pubsubMetaValueLimit = 512
)

// capString cuts s to at most n bytes without splitting a UTF-8 sequence.
// A cut string is a copy, so the ring does not keep s's memory alive.
func capString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// capMeta copies at most pubsubMetaEntries entries of meta, the first in
// key order, with keys and values cut to their limits.
func capMeta(meta map[string]string) map[string]string {
	if len(meta) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(meta))
	if len(keys) > pubsubMetaEntries {
		keys = keys[:pubsubMetaEntries]
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[capString(k, pubsubMetaKeyLimit)] = capString(meta[k], pubsubMetaValueLimit)
	}
	return out
}

// devPubSubEvent is one record of the pub/sub Bus in the Events panel.
// Payload is the message's JSON, or a JSON string of its text when it is
// not JSON (PayloadJSON false) or was cut at the limit (Truncated).
type devPubSubEvent struct {
	ID          int64             `json:"id"`
	Kind        string            `json:"kind"`
	Time        time.Time         `json:"time"`
	Topic       string            `json:"topic,omitempty"`
	Pattern     string            `json:"pattern,omitempty"`
	Group       string            `json:"group,omitempty"`
	Mode        string            `json:"mode,omitempty"`
	MessageID   string            `json:"message_id,omitempty"`
	Payload     json.RawMessage   `json:"payload,omitempty"`
	PayloadJSON bool              `json:"payload_json"`
	PayloadSize int               `json:"payload_size"`
	Truncated   bool              `json:"truncated,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
	Trace       string            `json:"trace,omitempty"`
	DurationMS  float64           `json:"duration_ms"`
	Error       string            `json:"error,omitempty"`
	Subscribers int               `json:"subscribers"`
	Tx          bool              `json:"tx,omitempty"`
}

// pubsubLog keeps the latest events of the app's Bus and streams new ones
// to open dashboards.
type pubsubLog struct {
	ring ring[devPubSubEvent]
	hub  eventHub
}

func newPubSubLog() *pubsubLog {
	return &pubsubLog{ring: ring[devPubSubEvent]{size: pubsubRingSize}}
}

// record is a pubsub.Bus observer, so it never blocks.
func (l *pubsubLog) record(rec pubsub.EventRecord) {
	e := l.ring.add(func(id int64) devPubSubEvent { return pubsubEvent(id, rec) })
	l.hub.publish("pubsub", e)
}

func pubsubEvent(id int64, rec pubsub.EventRecord) devPubSubEvent {
	e := devPubSubEvent{
		ID: id, Kind: string(rec.Kind), Time: rec.Time,
		Topic: capString(rec.Topic, pubsubFieldLimit), Pattern: capString(rec.Pattern, pubsubFieldLimit), Group: capString(rec.Group, pubsubFieldLimit),
		MessageID: capString(rec.ID, pubsubFieldLimit), Meta: capMeta(rec.Meta), Trace: capString(rec.Trace, pubsubFieldLimit),
		DurationMS:  float64(rec.Duration) / float64(time.Millisecond),
		Subscribers: rec.Subscribers, Tx: rec.Tx, PayloadSize: len(rec.Payload),
	}
	if rec.Kind != pubsub.EventPublish {
		e.Mode = "broadcast"
		if e.Group != "" {
			e.Mode = "group:" + e.Group
		}
	}
	if rec.Err != nil {
		e.Error = capString(rec.Err.Error(), pubsubErrorLimit)
	}
	if len(rec.Payload) > 0 {
		p := rec.Payload
		if len(p) > pubsubPayloadLimit {
			p, e.Truncated = p[:pubsubPayloadLimit], true
		}
		if !e.Truncated && json.Valid(p) {
			e.Payload, e.PayloadJSON = json.RawMessage(slices.Clone(p)), true
		} else {
			e.Payload, _ = json.Marshal(strings.ToValidUTF8(string(p), "�"))
		}
	}
	return e
}

// observePubSub starts capturing the Bus's events and returns the func
// that stops it.
func (d *dashboard) observePubSub() func() {
	bus := d.app.PubSubBus()
	if bus == nil {
		return func() {}
	}
	return bus.Observe(d.pubsub.record)
}

var pubsubKinds = []string{
	string(pubsub.EventPublish), string(pubsub.EventDeliver), string(pubsub.EventDecodeError),
	string(pubsub.EventSubscribe), string(pubsub.EventUnsubscribe),
}

// pubsubEvents describes the Bus and lists its captured events, newest
// first: ?topic= keeps topics and patterns containing the text, ?kind= one
// kind or "error" for every failed record, and ?q= a case-folded substring
// of any field.
func (d *dashboard) pubsubEvents(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	topic, q := strings.ToLower(qs.Get("topic")), strings.ToLower(qs.Get("q"))
	kind := qs.Get("kind")
	if kind == "all" {
		kind = ""
	}
	if kind != "" && kind != "error" && !slices.Contains(pubsubKinds, kind) {
		dashError(w, http.StatusBadRequest, "kind must be all, error, or one of "+strings.Join(pubsubKinds, ", "))
		return
	}
	all := d.pubsub.ring.list()
	events := make([]devPubSubEvent, 0, len(all))
	for _, e := range all {
		switch {
		case kind == "error" && e.Error == "":
		case kind != "" && kind != "error" && e.Kind != kind:
		case topic != "" && !strings.Contains(strings.ToLower(e.Topic+" "+e.Pattern), topic):
		case q != "" && !pubsubMatches(e, q):
		default:
			events = append(events, e)
		}
	}
	desc := d.app.PubSub().Describe()
	subs := []pubsub.SubscriptionInfo{}
	if bus := d.app.PubSubBus(); bus != nil {
		if s := bus.Subscriptions(); s != nil {
			subs = s
		}
	}
	writeDashJSON(w, http.StatusOK, map[string]any{
		"provider":      desc.Provider,
		"settings":      desc.Settings,
		"capabilities":  nonNil(desc.Capabilities),
		"topics":        nonNil(desc.Topics),
		"groups":        nonNil(desc.Groups),
		"subscriptions": subs,
		"capacity":      pubsubRingSize,
		"total":         len(all),
		"count":         len(events),
		"events":        events,
	})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func pubsubMatches(e devPubSubEvent, q string) bool {
	parts := []string{e.Kind, e.Topic, e.Pattern, e.Group, e.Mode, e.MessageID, e.Trace, e.Error, string(e.Payload)}
	for k, v := range e.Meta {
		parts = append(parts, k, v)
	}
	return strings.Contains(strings.ToLower(strings.Join(parts, "\n")), q)
}

// pubsubStream streams a "pubsub" event per Bus record and a "clear" event
// when the panel is cleared, with a comment every dashPing.
func (d *dashboard) pubsubStream(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	ch, unsubscribe := d.pubsub.hub.subscribe()
	defer unsubscribe()
	fmt.Fprint(w, "event: hello\ndata: {}\n\n")
	if rc.Flush() != nil {
		return
	}
	tick := time.NewTicker(dashPing)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-ch:
			writeSSE(w, e.name, e.data)
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		if rc.Flush() != nil {
			return
		}
	}
}

type pubsubPublishRequest struct {
	Topic   string            `json:"topic"`
	Payload json.RawMessage   `json:"payload"`
	Meta    map[string]string `json:"meta"`
}

const (
	pubsubMaxTopic   = 256
	pubsubMaxMeta    = 32
	pubsubMaxMetaLen = 1024
)

// pubsubPublish publishes a test message through the app's Bus, so the
// app's own subscribers see it.
func (d *dashboard) pubsubPublish(w http.ResponseWriter, r *http.Request) {
	var req pubsubPublishRequest
	if !readDashJSON(w, r, &req) {
		return
	}
	if msg := validatePubSubRequest(&req); msg != "" {
		dashError(w, http.StatusBadRequest, msg)
		return
	}
	opts := make([]pubsub.PublishOption, 0, len(req.Meta))
	for k, v := range req.Meta {
		opts = append(opts, pubsub.WithMeta(k, v))
	}
	msg := pubsub.NewRawMessage(r.Context(), req.Topic, req.Payload, opts...)
	if err := d.app.PubSub().Publish(r.Context(), msg); err != nil {
		dashError(w, http.StatusBadGateway, "publish failed: "+err.Error())
		return
	}
	writeDashJSON(w, http.StatusOK, map[string]any{"id": msg.ID, "topic": msg.Topic, "published_at": msg.PublishedAt})
}

func validatePubSubRequest(req *pubsubPublishRequest) string {
	if req.Topic == "" {
		return `publish needs {"topic": "<topic>"}`
	}
	if len(req.Topic) > pubsubMaxTopic {
		return fmt.Sprintf("topic is longer than %d bytes", pubsubMaxTopic)
	}
	if strings.IndexFunc(req.Topic, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "topic must not contain whitespace or control characters"
	}
	for _, seg := range strings.Split(req.Topic, ".") {
		if seg == "*" || seg == ">" {
			return "topic must not contain a wildcard segment: publish to a concrete topic"
		}
	}
	if len(req.Payload) == 0 || !json.Valid(req.Payload) {
		return `publish needs {"payload": <valid JSON>}`
	}
	if len(req.Meta) > pubsubMaxMeta {
		return fmt.Sprintf("meta has more than %d entries", pubsubMaxMeta)
	}
	for k, v := range req.Meta {
		if k == "" || len(k) > pubsubMaxMetaLen || len(v) > pubsubMaxMetaLen {
			return "meta keys must be non-empty, and keys and values at most 1024 bytes"
		}
	}
	return ""
}

func (d *dashboard) pubsubClear(w http.ResponseWriter, _ *http.Request) {
	d.pubsub.ring.clear()
	d.pubsub.hub.publish("clear", map[string]bool{"ok": true})
	writeDashJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
