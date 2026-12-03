package fletch

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
)

type inspectPing struct{}

func (inspectPing) Kind() string { return "ping" }

func inspectApp(t *testing.T) *App {
	t.Helper()
	a := New(WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/x", http.NotFoundHandler(), router.WithName("x"))
		MountLive(r, "board", "/board", func() live.Component { return &dbView{} })
	}))
	quiver.Handle(a.Quiver(), func(context.Context, *quiver.Job[inspectPing]) error { return nil })
	if err := quiver.Every(a.Quiver(), "tick", quiver.Interval(time.Minute), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	cancel, err := pubsub.Subscribe(t.Context(), a.PubSub(), pubsub.NewTopic[string]("orders.created"), func(context.Context, *pubsub.Message[string]) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel() })
	return a
}

func inspectFlag(t *testing.T, a *App, section string) []byte {
	t.Helper()
	var out bytes.Buffer
	if !a.HandleInspectFlag([]string{"--fletch-inspect", section}, &out) {
		t.Fatalf("%s not handled", section)
	}
	return out.Bytes()
}

func TestInspectFlagAnswersEverySection(t *testing.T) {
	a := inspectApp(t)

	var live []ax.ComponentInfo
	for _, section := range []string{"live", "components"} {
		if err := json.Unmarshal(inspectFlag(t, a, section), &live); err != nil || len(live) != 1 || live[0].Name != "board" || live[0].Path != "/board" || live[0].Kind != "live" {
			t.Errorf("%s = %+v %v", section, live, err)
		}
	}

	var jobs ax.JobsInspect
	if err := json.Unmarshal(inspectFlag(t, a, "jobs"), &jobs); err != nil || jobs.Provider != "quiver.memory" ||
		!slices.Equal(jobs.Kinds, []string{"ping"}) || len(jobs.Schedules) != 1 || jobs.Schedules[0].Name != "tick" {
		t.Errorf("jobs = %+v %v", jobs, err)
	}

	var ps ax.PubSubInspect
	if err := json.Unmarshal(inspectFlag(t, a, "pubsub"), &ps); err != nil || ps.Provider != "pubsub.memory" || !slices.Contains(ps.Topics, "orders.created") {
		t.Errorf("pubsub = %+v %v", ps, err)
	}

	var st ax.StorageInspect
	if err := json.Unmarshal(inspectFlag(t, a, "storage"), &st); err != nil || st.Source != "app" || st.Default == "" || len(st.Disks) == 0 {
		t.Errorf("storage = %+v %v", st, err)
	}

	var routes []ax.RouteInfo
	if err := json.Unmarshal(inspectFlag(t, a, "routes"), &routes); err != nil || !slices.ContainsFunc(routes, func(r ax.RouteInfo) bool { return r.Pattern == "/x" }) {
		t.Errorf("routes = %+v %v", routes, err)
	}

	var all map[string]json.RawMessage
	if err := json.Unmarshal(inspectFlag(t, a, ""), &all); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"subsystems", "routes", "live", "jobs", "pubsub", "storage", "elements"} {
		if _, ok := all[key]; !ok {
			t.Errorf("overview has no %s", key)
		}
	}

	out := inspectFlag(t, a, "nope")
	if !strings.Contains(string(out), "unknown section nope") || !strings.Contains(string(out), `"pubsub"`) {
		t.Errorf("unknown section = %s", out)
	}
}

func TestInspectOverviewIsDeterministic(t *testing.T) {
	a, b := inspectApp(t), inspectApp(t)
	if x, y := inspectFlag(t, a, ""), inspectFlag(t, b, ""); !bytes.Equal(x, y) {
		t.Fatalf("two identical apps rendered different overviews:\n%s\n---\n%s", x, y)
	}
}
