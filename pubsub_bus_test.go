package fletch

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/pubsub"
)

type pingBroker struct {
	pubsub.Broker
	pings  atomic.Int32
	closed atomic.Bool
}

func (p *pingBroker) Ping(context.Context) error { p.pings.Add(1); return nil }
func (p *pingBroker) Close() error               { p.closed.Store(true); return nil }

func TestAppWrapsThePubSubBrokerInABus(t *testing.T) {
	a := New(WithAllowMemoryQueue())
	bus := a.PubSubBus()
	if bus == nil || a.PubSub() != pubsub.Broker(bus) {
		t.Fatalf("PubSub() = %T, PubSubBus() = %v", a.PubSub(), bus)
	}
	info := a.Inspect().Subsystems["pubsub"]
	if info.Provider != "pubsub.memory" || !slices.Equal(info.Capabilities, []string{pubsub.CapGroups, pubsub.CapPatterns}) {
		t.Fatalf("inspect pubsub = %+v", info)
	}
	var seen atomic.Int32
	remove := bus.Observe(func(r pubsub.EventRecord) {
		if r.Kind == pubsub.EventPublish && r.Topic == "app.events" {
			seen.Add(1)
		}
	})
	defer remove()
	if err := pubsub.Publish(context.Background(), a.PubSub(), pubsub.NewTopic[int]("app.events"), 1); err != nil {
		t.Fatal(err)
	}
	if seen.Load() != 1 {
		t.Fatal("the Bus observer did not see a publish through App.PubSub")
	}

	own := pubsub.NewBus(pubsub.Memory())
	if got := New(WithAllowMemoryQueue(), WithPubSub(own)).PubSubBus(); got != own {
		t.Fatal("a Bus passed to WithPubSub was wrapped again")
	}
}

func TestPubSubHealthAndCloseReachTheBrokerUnderTheBus(t *testing.T) {
	pb := &pingBroker{Broker: pubsub.Memory()}
	a := New(WithAllowMemoryQueue(), WithPubSub(pb))
	if rec := get(a, "/readyz"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"pubsub":"ok"`) || pb.pings.Load() != 1 {
		t.Fatalf("/readyz = %d %s, pings %d", rec.Code, rec.Body, pb.pings.Load())
	}
	a.closeProviders()
	if !pb.closed.Load() {
		t.Fatal("closeProviders did not close the broker under the Bus")
	}
}

func TestInspectReportsPubSubTopicsAndGroups(t *testing.T) {
	a := New(WithAllowMemoryQueue())
	ctx := context.Background()
	for _, s := range []struct{ topic, group string }{{"orders.created", ""}, {"billing.charged", "billing"}} {
		var opts []pubsub.SubscribeOption
		if s.group != "" {
			opts = append(opts, pubsub.WithGroup(s.group))
		}
		cancel, err := pubsub.SubscribeRaw(ctx, a.PubSub(), s.topic, func(context.Context, *pubsub.RawMessage) error { return nil }, opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
	}
	cancel, err := pubsub.SubscribePatternRaw(ctx, a.PubSub(), "audit.>", func(context.Context, *pubsub.RawMessage) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	info := a.Inspect().Subsystems["pubsub"]
	if !slices.Equal(info.Topics, []string{"audit.>", "billing.charged", "orders.created"}) || !slices.Equal(info.Groups, []string{"billing"}) {
		t.Fatalf("inspect pubsub = %+v", info)
	}
	b, _ := json.Marshal(info)
	for _, want := range []string{`"provider":"pubsub.memory"`, `"capabilities":["groups","patterns"]`, `"topics":["audit.`, `"groups":["billing"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("inspect JSON lacks %s: %s", want, b)
		}
	}
}
