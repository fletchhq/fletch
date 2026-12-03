package fletch

import (
	"encoding/json"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/quiver/sqlite"
)

func TestJobsJSONErrors(t *testing.T) {
	jsonErr := func(t *testing.T, a *App, wantExit int, wantCode string, args ...string) {
		t.Helper()
		out, errOut, err := runApp(t, a, args...)
		var e struct{ Error *ax.ToolError }
		if cli.ExitCode(err) != wantExit || errOut != "" || json.Unmarshal([]byte(out), &e) != nil || e.Error == nil || e.Error.Code != wantCode {
			t.Errorf("%v: exit %d stdout %q stderr %q", args, cli.ExitCode(err), out, errOut)
		}
	}
	jsonErr(t, cliApp(), 1, "queue_in_process", "jobs", "stats", "--json")

	db := openMemoryDB(t).DB
	a := cliApp(WithDB(db), WithoutQueueWorker(), WithQuiver(sqlite.New(db)))
	jsonErr(t, a, 1, "not_found", "jobs", "retry", "missing", "--json")
	jsonErr(t, a, 2, "bad_arguments", "jobs", "bogus", "--json")
}
