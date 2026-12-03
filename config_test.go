package fletch_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/config"
)

func TestWithConfigReportKeepsARedactedCopy(t *testing.T) {
	if fletch.New().ConfigReport() != nil {
		t.Fatal("no report without WithConfigReport")
	}
	r := &config.Report{Env: "production", Entries: []config.Entry{
		{Path: "db.password", Value: "hunter2", Secret: true},
		{Path: "port", Value: "8080"},
	}}
	got := fletch.New(fletch.WithConfigReport(r)).ConfigReport()
	if got == nil || got == r || got.Env != "production" {
		t.Fatalf("report %+v", got)
	}
	if got.Entries[0].Value != "[REDACTED]" || got.Entries[1].Value != "8080" {
		t.Errorf("entries %+v", got.Entries)
	}
	r.Entries[1].Value = "changed"
	if got.Entries[1].Value != "8080" {
		t.Error("the stored report must be a copy")
	}
}

func TestInspectIncludesRedactedConfig(t *testing.T) {
	if fletch.New().Inspect().Config != nil {
		t.Fatal("no config section without WithConfigReport")
	}
	r := &config.Report{Env: "production", LoadedFiles: []string{"config/app.yaml"}, Entries: []config.Entry{
		{Path: "db.password", Value: "hunter2", Secret: true, Source: "env:DB_PASSWORD", EnvVar: "DB_PASSWORD"},
		{Path: "port", Value: "8080", Source: "default", IsDefault: true},
	}}
	app := fletch.New(fletch.WithConfigReport(r))
	rep := app.Inspect()
	if rep.Config == nil || rep.Config.Env != "production" || len(rep.Config.Entries) != 2 || rep.Config.Entries[0].Value != "[REDACTED]" {
		t.Fatalf("config = %+v", rep.Config)
	}
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), "hunter2") {
		t.Fatalf("raw secret in inspect: %s", b)
	}

	var out bytes.Buffer
	if !app.HandleInspectFlag([]string{"--fletch-inspect", "config"}, &out) {
		t.Fatal("flag not handled")
	}
	var sec struct {
		Env     string
		Entries []struct{ Path, Value string }
	}
	if err := json.Unmarshal(out.Bytes(), &sec); err != nil || sec.Env != "production" || len(sec.Entries) != 2 || strings.Contains(out.String(), "hunter2") {
		t.Fatalf("config section = %v\n%s", err, out.String())
	}

	out.Reset()
	fletch.New().HandleInspectFlag([]string{"--fletch-inspect", "config"}, &out)
	if !strings.Contains(out.String(), `"entries": []`) {
		t.Fatalf("unconfigured section = %s", out.String())
	}
}
