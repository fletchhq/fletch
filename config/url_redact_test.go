package config_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/config"
	"gopkg.in/yaml.v3"
)

func TestURLNeverPrintsItsPassword(t *testing.T) {
	const raw = "postgres://app:hunter2@db.internal:5432/app?sslmode=require"
	u, err := config.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	type wrap struct{ DB config.URL }
	j, _ := json.Marshal(wrap{u})
	y, _ := yaml.Marshal(wrap{u})
	txt, _ := u.MarshalText()
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "db", u)
	for name, out := range map[string]string{
		"String": u.String(), "%v": fmt.Sprintf("%v", u), "%+v": fmt.Sprintf("%+v", wrap{u}), "%#v": fmt.Sprintf("%#v", u),
		"MarshalText": string(txt), "json": string(j), "yaml": string(y), "slog": logged.String(),
	} {
		if strings.Contains(out, "hunter2") {
			t.Errorf("%s leaks the password: %s", name, out)
		}
	}
	if u.String() != "postgres://app:xxxxx@db.internal:5432/app?sslmode=require" {
		t.Errorf("String = %q", u.String())
	}
	if u.Expose() != raw {
		t.Errorf("Expose = %q, want the DSN", u.Expose())
	}
	var back wrap
	if err := json.Unmarshal(j, &back); err != nil || back.DB.Hostname() != "db.internal" {
		t.Errorf("round trip: %+v %v", back, err)
	}
	if (config.URL{}).Expose() != "" || (config.URL{}).String() != "" {
		t.Error("zero URL")
	}
}
