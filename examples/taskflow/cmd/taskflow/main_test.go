package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestListenAddrOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, ":8080"},
		{"TASKFLOW_ADDR", map[string]string{"TASKFLOW_ADDR": ":9000"}, ":9000"},
		{"PORT beats TASKFLOW_ADDR", map[string]string{"PORT": "4100", "TASKFLOW_ADDR": ":9000"}, ":4100"},
		{"PORT with host", map[string]string{"PORT": "127.0.0.1:4100"}, "127.0.0.1:4100"},
		{"FLETCH_ADDR beats all", map[string]string{"FLETCH_ADDR": "127.0.0.1:0", "PORT": "4100", "TASKFLOW_ADDR": ":9000"}, "127.0.0.1:0"},
	} {
		got := listenAddr(func(k string) string { return c.env[k] })
		if got != c.want {
			t.Errorf("%s: listenAddr = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestInspectTouchesNoDiskAndReportsTheApp(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TASKFLOW_DB", "")
	var out bytes.Buffer
	if err := run([]string{"--fletch-inspect"}, &out); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		t.Errorf("--fletch-inspect left %s behind", e.Name())
	}
	for _, want := range []string{"taskflow.policy", "avatar", "card", "hero"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not mention %q:\n%s", want, out.String())
		}
	}
}
