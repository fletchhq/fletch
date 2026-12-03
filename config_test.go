package fletch_test

import (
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
