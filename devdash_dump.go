package fletch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"
)

// dumpRingSize is how many dumps the dashboard keeps.
const dumpRingSize = 200

// devDump is one Dump call in the dashboard.
type devDump struct {
	ID        int64       `json:"id"`
	Time      time.Time   `json:"time"`
	File      string      `json:"file"`
	Line      int         `json:"line"`
	Function  string      `json:"function,omitempty"`
	RequestID string      `json:"request_id,omitempty"`
	Values    []dumpValue `json:"values"`
}

// dumpValue is one dumped value: its Go type, its JSON form when it has
// one, and its %+v text.
type dumpValue struct {
	Type string          `json:"type"`
	JSON json.RawMessage `json:"json,omitempty"`
	Text string          `json:"text"`
}

// Dump shows values in the dev dashboard's Dumps panel with the file and
// line of the call. It does nothing unless a dev dashboard is running, so
// a stray call costs nothing in production.
func Dump(values ...any) { dump(context.Background(), values) }

// DumpCtx is Dump that also records the request ID of ctx.
func DumpCtx(ctx context.Context, values ...any) { dump(ctx, values) }

func dump(ctx context.Context, values []any) {
	if !devHub.isActive() {
		return
	}
	pc, file, line, _ := runtime.Caller(2)
	fn := ""
	if f := runtime.FuncForPC(pc); f != nil {
		fn = strings.ReplaceAll(f.Name(), "%2e", ".")
	}
	reqID := ""
	if ctx != nil {
		reqID = RequestIDFrom(ctx)
	}
	vals := make([]dumpValue, len(values))
	for i, v := range values {
		vals[i] = dumpValue{Type: fmt.Sprintf("%T", v), Text: fmt.Sprintf("%+v", v)}
		if b, err := json.MarshalIndent(v, "", "  "); err == nil {
			vals[i].JSON = b
		}
	}
	e := devHub.dumps.add(func(id int64) devDump {
		return devDump{ID: id, Time: time.Now(), File: file, Line: line, Function: fn, RequestID: reqID, Values: vals}
	})
	devHub.events.publish("dump", e)
}

func (d *dashboard) dumps(w http.ResponseWriter, _ *http.Request) {
	writeDashJSON(w, http.StatusOK, map[string]any{"entries": devHub.dumps.list(), "capacity": dumpRingSize})
}
