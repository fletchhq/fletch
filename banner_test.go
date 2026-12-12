package fletch

import (
	"bytes"
	"strings"
	"testing"

	"fletch.page/config"
)

func TestBannerEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, explicit, report, fletch, app string
		dev                                 bool
		want                                string
	}{
		{name: "default", want: "prod"},
		{name: "runtime", dev: true, want: "dev"},
		{name: "app", app: " staging ", want: "staging"},
		{name: "framework", fletch: "Development", app: "staging", want: "dev"},
		{name: "report", report: " Production ", fletch: "dev", dev: true, want: "prod (dev mode)"},
		{name: "explicit", explicit: " QA_2.us-west ", report: "prod", fletch: "dev", app: "staging", want: "QA_2.us-west"},
		{name: "blank", report: " ", fletch: " ", app: "DEV", dev: true, want: "dev"},
		{name: "invalid", report: "secret\x1b[0m", fletch: "prod\nsecret", app: "test", dev: true, want: "test (dev mode)"},
		{name: "fallback", fletch: strings.Repeat("a", 65), app: "x/secret", want: "prod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearDevEnv(t)
			t.Setenv("FLETCH_ENV", tc.fletch)
			t.Setenv("APP_ENV", tc.app)
			var opts []Option
			if tc.explicit != "" {
				opts = append(opts, WithEnvironment(tc.explicit))
			}
			if tc.report != "" {
				opts = append(opts, WithConfigReport(&config.Report{Env: tc.report, LoadedFiles: []string{"secret"}}))
			}
			var out bytes.Buffer
			New(opts...).writeBanner(&out, banner{dev: tc.dev, addr: "127.0.0.1:8080"}, nil)
			if text := out.String(); !strings.Contains(text, "  "+tc.want+"  ready in") || strings.Contains(text, "secret") || strings.Contains(text, "\x1b") {
				t.Fatalf("want %q, got %q", tc.want, text)
			}
		})
	}
}

func TestBannerRejectsInvalidEnvironment(t *testing.T) {
	for _, label := range []string{"", "  ", ".prod", "staging blue", "qa\r", "a\x1b[31m", "prod\nsecret", "développement", strings.Repeat("a", 65)} {
		t.Run(label, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted label %q", label)
				}
			}()
			New(WithEnvironment(label))
		})
	}
}

func TestBannerServeEnvironment(t *testing.T) {
	for _, tc := range []struct {
		label, dev, want string
		args             []string
		dashboard        bool
	}{
		{"development", "", "dev", nil, false},
		{"production", "", "prod (dev mode)", []string{"--dev"}, true},
		{"staging", "1", "staging (dev mode)", []string{"--no-dashboard"}, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			clearDevEnv(t)
			t.Setenv("FLETCH_DEV", tc.dev)
			t.Setenv("FLETCH_DASHBOARD_ADDR", "127.0.0.1:0")
			s := serveCLI(t, cliApp(WithEnvironment(tc.label)), tc.args...)
			if (s.dashURL != "") != tc.dashboard || !strings.Contains(strings.Join(s.banner, "\n"), "  "+tc.want+"  ready in") {
				t.Fatalf("dashboard %q, banner: %v", s.dashURL, s.banner)
			}
		})
	}
}
