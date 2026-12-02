package quick_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/fletchhq/fletch/examples/taskflow/app/quick"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want quick.Task
	}{
		{"Fix login @chris #bug due:fri", quick.Task{Title: "Fix login", Assignee: "chris", Tags: []string{"bug"}, Due: "fri"}},
		{"  plain   title ", quick.Task{Title: "plain title"}},
		{"#a Ship #B it #a @ann @bob DUE:Tomorrow due:mon", quick.Task{Title: "Ship it", Assignee: "ann", Tags: []string{"a", "b"}, Due: "tomorrow"}},
		{"mail ada@example.com # @ due:", quick.Task{Title: "mail ada@example.com # @ due:"}},
		{"@chris", quick.Task{Assignee: "chris"}},
		{"", quick.Task{}},
	} {
		if got := quick.Parse(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Parse(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestDueOn(t *testing.T) {
	thu := time.Date(2026, 12, 3, 15, 4, 0, 0, time.UTC)
	for due, want := range map[string]string{
		"today": "2026-12-03", "tomorrow": "2026-12-04", "fri": "2026-12-04", "thu": "2026-12-10",
		"monday": "2026-12-07", "2027-01-05": "2027-01-05",
	} {
		if got, ok := (quick.Task{Due: due}).DueOn(thu); !ok || got != want {
			t.Errorf("DueOn(%q) = %q, %v; want %q", due, got, ok, want)
		}
	}
	for _, due := range []string{"", "someday", "2026-13-40"} {
		if got, ok := (quick.Task{Due: due}).DueOn(thu); ok {
			t.Errorf("DueOn(%q) = %q, want no date", due, got)
		}
	}
}
