package config_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/config"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func entry(t *testing.T, r *config.Report, path string) config.Entry {
	t.Helper()
	e, ok := r.Lookup(path)
	if !ok {
		t.Fatalf("no report entry for %s", path)
	}
	return e
}

type layered struct {
	Name     string `default:"fallback"`
	FromYAML string `yaml:"from_yaml" default:"d"`
	EnvYAML  string `yaml:"env_yaml"`
	Cred     string `yaml:"cred"`
	Dot      string `yaml:"dot" env:"LAYER_DOT"`
	Prov     string `yaml:"prov" env:"LAYER_PROV"`
	OS       string `yaml:"os" env:"LAYER_OS"`
}

type staticProvider struct {
	name string
	data map[string]any
	err  error
}

func (p staticProvider) Name() string { return p.name }
func (p staticProvider) Load(context.Context) (map[string]any, error) {
	return p.data, p.err
}

func TestPrecedenceAcrossEveryLayer(t *testing.T) {
	root := t.TempDir()
	key, err := config.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{
		"config/app.yaml":                     "from_yaml: base\nenv_yaml: base\ncred: base\ndot: base\nprov: base\nos: base\n",
		"config/environments/production.yaml": "env_yaml: prod\ncred: prod\ndot: prod\nprov: prod\nos: prod\n",
		".env":                                "LAYER_DOT=dotenv\nLAYER_PROV=dotenv\nLAYER_OS=dotenv\n",
		".env.local":                          "LAYER_PROV=dotlocal\n",
	})
	if err := config.WriteEncryptedFile(filepath.Join(root, "config/credentials.yaml.enc"), []byte("cred: creds\ndot: creds\nprov: creds\nos: creds\n"), key); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYER_OS", "osenv")
	prov := staticProvider{name: "fake", data: map[string]any{"prov": "provider", "os": "provider"}}

	cfg, rep, err := config.LoadWithReport[layered](
		config.WithDir(filepath.Join(root, "config")), config.WithDotEnvDir(root),
		config.WithEnv("production"), config.WithMasterKey(key), config.WithProviders(prov),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := layered{Name: "fallback", FromYAML: "base", EnvYAML: "prod", Cred: "creds", Dot: "dotenv", Prov: "provider", OS: "osenv"}
	if cfg != want {
		t.Fatalf("got %+v\nwant %+v", cfg, want)
	}
	cfgDir := filepath.ToSlash(filepath.Join(root, "config"))
	dot := filepath.ToSlash(filepath.Join(root, ".env"))
	for path, src := range map[string]string{
		"name":      "default",
		"from_yaml": "yaml:" + cfgDir + "/app.yaml",
		"env_yaml":  "yaml:" + cfgDir + "/environments/production.yaml",
		"cred":      "credentials:" + cfgDir + "/credentials.yaml.enc",
		"dot":       "dotenv:" + dot,
		"prov":      "provider:fake",
		"os":        "env:LAYER_OS",
	} {
		if e := entry(t, rep, path); e.Source != src {
			t.Errorf("%s: source %q, want %q", path, e.Source, src)
		}
	}
	if e := entry(t, rep, "cred"); !e.Secret || e.Value != "[REDACTED]" {
		t.Errorf("credentials value not redacted: %+v", e)
	}
	if !entry(t, rep, "name").IsDefault {
		t.Error("name should be marked IsDefault")
	}
	if rep.Env != "production" {
		t.Errorf("env %q", rep.Env)
	}
}

type splitCfg struct {
	App struct {
		Name string
	}
	Debug    bool
	Database struct {
		URL      config.URL `yaml:"url"`
		MaxConns int        `yaml:"max_conns"`
	}
	Mail struct {
		From string
	}
	Quiver struct {
		Workers int
	}
}

func TestSplitFilesMountUnderTheirSection(t *testing.T) {
	fsys := fstest.MapFS{
		"app.yaml":      {Data: []byte("app:\n  name: shop\ndebug: true\nquiver:\n  workers: 2\n")},
		"database.yaml": {Data: []byte("url: postgres://u:pw@db/shop\nmax_conns: 5\n")},
		"mail.yml":      {Data: []byte("mail:\n  from: hi@shop.test\n")},
		"quiver.yaml":   {Data: []byte("workers: 8\n")},
	}
	cfg, rep, err := config.LoadWithReport[splitCfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("development"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.App.Name != "shop" || !cfg.Debug || cfg.Database.MaxConns != 5 || cfg.Mail.From != "hi@shop.test" {
		t.Fatalf("got %+v", cfg)
	}
	if cfg.Quiver.Workers != 8 {
		t.Errorf("quiver.yaml should override app.yaml: got %d", cfg.Quiver.Workers)
	}
	if cfg.Database.URL.Host != "db" {
		t.Errorf("database.url host %q", cfg.Database.URL.Host)
	}
	if e := entry(t, rep, "database.url"); e.Value != "postgres://u:xxxxx@db/shop" {
		t.Errorf("URL password not masked in report: %q", e.Value)
	}
	if got := rep.LoadedFiles; strings.Join(got, ",") != "app.yaml,database.yaml,mail.yml,quiver.yaml" {
		t.Errorf("loaded files %v", got)
	}
}

func TestRailsEnvSections(t *testing.T) {
	type cfg struct {
		Database struct {
			Host string
			Pool int
		}
	}
	fsys := fstest.MapFS{"database.yaml": {Data: []byte(`
default: &default
  host: localhost
  pool: 5
development:
  <<: *default
test:
  <<: *default
  host: testdb
production:
  pool: 20
`)}}
	for env, want := range map[string]struct {
		host string
		pool int
	}{"development": {"localhost", 5}, "test": {"testdb", 5}, "production": {"localhost", 20}, "staging": {"localhost", 5}} {
		c, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv(env))
		if err != nil {
			t.Fatal(err)
		}
		if c.Database.Host != want.host || c.Database.Pool != want.pool {
			t.Errorf("%s: got %+v", env, c.Database)
		}
		if env == "production" {
			if src := entry(t, rep, "database.pool").Source; src != "yaml:database.yaml#production" {
				t.Errorf("pool source %q", src)
			}
		}
	}
}

func TestFileNotEnvSectionedWithOtherKeys(t *testing.T) {
	type cfg struct {
		Pubsub struct {
			Default string
			Test    string
			Driver  string
		}
	}
	fsys := fstest.MapFS{"pubsub.yaml": {Data: []byte("default: memory\ntest: x\ndriver: nats\n")}}
	c, err := config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("test"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Pubsub.Default != "memory" || c.Pubsub.Driver != "nats" {
		t.Fatalf("got %+v", c.Pubsub)
	}
}

func TestInterpolation(t *testing.T) {
	type cfg struct {
		Host  string
		Port  int
		Price string
		Pass  string
	}
	t.Setenv("CFG_TEST_HOST", "example.com")
	fsys := fstest.MapFS{"app.yaml": {Data: []byte("host: ${CFG_TEST_HOST}\nport: ${CFG_TEST_PORT:-8080}\nprice: $$5 $HOME\npass: ${CFG_TEST_MISSING:?set it in .env}\n")}}
	c, err := config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	if c.Host != "example.com" || c.Port != 8080 || c.Price != "$5 $HOME" {
		t.Errorf("got %+v", c)
	}
	var ve *config.ValidationError
	if !errors.As(err, &ve) || len(ve.Errors) != 1 || !errors.Is(err, config.ErrInterpolation) {
		t.Fatalf("want one interpolation error, got %v", err)
	}
	if fe := ve.Errors[0]; fe.Path != "pass" || fe.Source != "yaml:app.yaml" || !strings.Contains(fe.Error(), "CFG_TEST_MISSING: set it in .env") {
		t.Errorf("error %+v: %v", fe, fe)
	}
}

func TestInterpolationReadsDotEnv(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".env":            "CFG_DOT_HOST=fromdotenv\n",
		"config/app.yaml": "host: ${CFG_DOT_HOST}\n",
	})
	c, err := config.Load[struct{ Host string }](config.WithDir(filepath.Join(root, "config")), config.WithDotEnvDir(root))
	if err != nil || c.Host != "fromdotenv" {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestDotEnvOrderAndOSEnvWins(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".env":               "A=env\nB=env\nC=env\nD=env\nE=env\nAPP_ENV=staging\n",
		".env.staging":       "B=staging\nC=staging\nD=staging\n",
		".env.local":         "C=local\nD=local\n",
		".env.staging.local": "D=staginglocal\n",
		".env.development":   "B=wrong\n",
		"config/.keep":       "",
	})
	type tagged struct {
		A string `env:"A"`
		B string `env:"B"`
		C string `env:"C"`
		D string `env:"D"`
		E string `env:"E"`
	}
	t.Setenv("E", "os")
	got, rep, err := config.LoadWithReport[tagged](config.WithDir(filepath.Join(root, "config")), config.WithDotEnvDir(root))
	if err != nil {
		t.Fatal(err)
	}
	if want := (tagged{"env", "staging", "local", "staginglocal", "os"}); got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if rep.Env != "staging" {
		t.Errorf(".env APP_ENV should select the env, got %q", rep.Env)
	}
	if os.Getenv("A") != "" {
		t.Error("dotenv must not change the process environment")
	}
}

func TestDotEnvParsing(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{".env": `# comment
export PLAIN=hello world   # trailing comment
HASH=a#b
EMPTY=
EMPTY_COMMENT= # nothing
SINGLE='it''s $raw \n'
DOUBLE="line1\nline2\t\"q\" \\ end" # c
MULTI="first
second"
  SPACED = value
`})
	type cfg struct {
		Plain        string `env:"PLAIN"`
		Hash         string `env:"HASH"`
		Empty        string `env:"EMPTY"`
		EmptyComment string `env:"EMPTY_COMMENT"`
		Single       string `env:"SINGLE"`
		Double       string `env:"DOUBLE"`
		Multi        string `env:"MULTI"`
		Spaced       string `env:"SPACED"`
	}
	_, err := config.Load[cfg](config.WithDir(filepath.Join(root, "none")), config.WithDotEnvDir(root))
	if err == nil || !strings.Contains(err.Error(), "line 6") {
		t.Fatalf("SINGLE='it''s ...' has text after the quote; want a line 6 error, got %v", err)
	}
	writeFiles(t, root, map[string]string{".env": strings.Replace(mustRead(t, filepath.Join(root, ".env")), "SINGLE='it''s $raw \\n'", "SINGLE='its $raw \\n'", 1)})
	c, err := config.Load[cfg](config.WithDir(filepath.Join(root, "none")), config.WithDotEnvDir(root))
	if err != nil {
		t.Fatal(err)
	}
	want := cfg{"hello world", "a#b", "", "", `its $raw \n`, "line1\nline2\t\"q\" \\ end", "first\nsecond", "value"}
	if c != want {
		t.Fatalf("got  %#v\nwant %#v", c, want)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEnvPrefixMapping(t *testing.T) {
	type cfg struct {
		Database struct {
			URL     string `yaml:"url"`
			MaxIdle int
		}
		Hosts []string
		Port  int `env:"PORT"`
	}
	t.Setenv("APP_DATABASE_URL", "sqlite://app.db")
	t.Setenv("APP_DATABASE_MAX_IDLE", "3")
	t.Setenv("APP_HOSTS", "a.test, b.test")
	t.Setenv("PORT", "9000")
	t.Setenv("APP_PORT", "1")
	c, rep, err := config.LoadWithReport[cfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv(), config.WithEnvPrefix("APP"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.URL != "sqlite://app.db" || c.Database.MaxIdle != 3 || len(c.Hosts) != 2 || c.Hosts[1] != "b.test" || c.Port != 9000 {
		t.Fatalf("got %+v", c)
	}
	if e := entry(t, rep, "database.max_idle"); e.EnvVar != "APP_DATABASE_MAX_IDLE" || e.Source != "env:APP_DATABASE_MAX_IDLE" {
		t.Errorf("entry %+v", e)
	}
}

type dbCfg struct {
	URL  string `env:"CFG_DB_URL" required:"prod"`
	Pool int    `env:"CFG_DB_POOL" default:"x"`
}

func (d dbCfg) Validate() error {
	if d.Pool > 100 {
		return errors.New("pool too large")
	}
	return nil
}

type rootCfg struct {
	Secret   config.Secret `env:"CFG_SECRET" required:"always"`
	Region   string        `required:"nondev"`
	Timeout  config.Duration
	Database dbCfg
	Optional *struct {
		Key string `required:"true"`
	}
}

func (r *rootCfg) Validate() error { return errors.New("root says no") }

func TestValidationCollectsEverything(t *testing.T) {
	fsys := fstest.MapFS{"app.yaml": {Data: []byte("timeout: soon\n")}}
	_, rep, err := config.LoadWithReport[rootCfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("production"))
	var ve *config.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want *ValidationError, got %v", err)
	}
	if rep == nil {
		t.Fatal("report should be returned with the error")
	}
	got := map[string]bool{}
	for _, fe := range ve.Errors {
		got[fe.Path] = true
	}
	for _, p := range []string{"secret", "region", "timeout", "database.url", "database.pool", ""} {
		if !got[p] {
			t.Errorf("missing problem for %q in:\n%v", p, err)
		}
	}
	if got["optional.key"] {
		t.Error("required fields under an unset pointer struct must not be checked")
	}
	if !errors.Is(err, config.ErrRequired) {
		t.Error("errors.Is(err, ErrRequired) should hold")
	}
	msg := err.Error()
	for _, s := range []string{"secret (env CFG_SECRET)", "database.url (env CFG_DB_URL)", "root says no", "timeout from yaml:app.yaml"} {
		if !strings.Contains(msg, s) {
			t.Errorf("message lacks %q:\n%s", s, msg)
		}
	}

	t.Setenv("CFG_SECRET", "s3cr3t")
	t.Setenv("CFG_DB_POOL", "500")
	_, err = config.Load[rootCfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv(), config.WithEnv("development"))
	if !errors.As(err, &ve) || len(ve.Errors) != 2 || !strings.Contains(err.Error(), "database from validate: pool too large") {
		t.Fatalf("development: want only the two Validate errors, got %v", err)
	}
}

func TestPointerStructAllocatedOnlyWhenConfigured(t *testing.T) {
	type tls struct {
		Cert string `default:"cert.pem"`
		Key  string `env:"CFG_TLS_KEY"`
	}
	type cfg struct{ TLS *tls }
	c, rep, err := config.LoadWithReport[cfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv())
	if err != nil || c.TLS != nil {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, ok := rep.Lookup("tls.cert"); ok {
		t.Error("an unset pointer struct should leave no entries")
	}
	t.Setenv("CFG_TLS_KEY", "k")
	c, err = config.Load[cfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv())
	if err != nil || c.TLS == nil || c.TLS.Cert != "cert.pem" || c.TLS.Key != "k" {
		t.Fatalf("got %+v, %v", c.TLS, err)
	}
}

func TestReportNeverLeaksSecrets(t *testing.T) {
	type cfg struct {
		DBPassword string
		APIKey     string `yaml:"api_key"`
		Tagged     string `secret:"true"`
		Typed      config.Secret
		DSN        string `yaml:"dsn"`
		Plain      string
		Nested     map[string]any
		Clients    []struct {
			Name         string
			ClientSecret string `yaml:"client_secret"`
		}
		Provided string
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte(`db_password: hunter2
api_key: k-123456
tagged: tag-secret
typed: typed-secret
dsn: postgres://x
plain: visible
nested:
  token: tok-999
  host: h
clients:
  - name: web
    client_secret: cs-777
`)}}
	prov := staticProvider{name: "vault", data: map[string]any{"provided": config.NewSecret("prov-555")}}
	c, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithProviders(prov))
	if err != nil {
		t.Fatal(err)
	}
	if c.Typed.Expose() != "typed-secret" || c.Provided != "prov-555" || c.Clients[0].ClientSecret != "cs-777" {
		t.Fatalf("values not loaded: %+v", c)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"hunter2", "k-123456", "tag-secret", "typed-secret", "postgres://x", "tok-999", "cs-777", "prov-555"} {
		if bytes.Contains(b, []byte(raw)) {
			t.Errorf("report JSON leaks %q: %s", raw, b)
		}
	}
	if !bytes.Contains(b, []byte("visible")) {
		t.Error("plain value should be shown")
	}
	if e := entry(t, rep, "nested"); e.Value != "{host=h,token=[REDACTED]}" {
		t.Errorf("nested map display %q", e.Value)
	}
	if !entry(t, rep, "provided").Secret {
		t.Error("a Secret from a provider must be marked secret")
	}
	if got := rep.Redacted(); got == rep || len(got.Entries) != len(rep.Entries) {
		t.Error("Redacted should return a copy")
	}
}

func TestSecretNeverPrints(t *testing.T) {
	s := config.NewSecret("hunter2")
	var holder = struct {
		Pub  config.Secret
		priv config.Secret
	}{s, s}
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "s", s)
	j, _ := json.Marshal(holder)
	txt, _ := s.MarshalText()
	y, _ := s.MarshalYAML()
	outs := []string{
		s.String(), s.GoString(), fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q", s, s, s, s, s),
		fmt.Sprintf("%v %+v %#v", holder, holder, holder), string(j), logs.String(), string(txt), fmt.Sprint(y),
	}
	for _, o := range outs {
		if strings.Contains(o, "hunter2") || strings.Contains(o, "hunt") {
			t.Errorf("leak: %s", o)
		}
	}
	if s.String() != "[REDACTED]" || s.Expose() != "hunter2" || s.IsEmpty() {
		t.Error("Secret basics")
	}
	var empty config.Secret
	if empty.String() != "" || !empty.IsEmpty() || config.NewSecret("") != empty {
		t.Error("empty Secret should print as empty")
	}
}

func TestDurationBytesURL(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"7d": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "2w": 14 * 24 * time.Hour,
		"1.5h": 90 * time.Minute, "-1d": -24 * time.Hour, "250ms": 250 * time.Millisecond, "1w2d3h4m": (9*24+3)*time.Hour + 4*time.Minute,
	} {
		if got, err := config.ParseDuration(in); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "d", "5x", "1dd", "10", "abc"} {
		if _, err := config.ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
	for in, want := range map[string]config.Bytes{
		"10MB": 10_000_000, "512KiB": 512 << 10, "1.5GB": 1_500_000_000, "1gib": 1 << 30, "42": 42, "3 b": 3, "2TiB": 2 << 40,
	} {
		if got, err := config.ParseBytes(in); err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "MB", "10XB", "-5MB", "1e30TB"} {
		if _, err := config.ParseBytes(bad); err == nil {
			t.Errorf("ParseBytes(%q) should fail", bad)
		}
	}
	if s := config.Bytes(10 << 20).String(); s != "10MiB" {
		t.Errorf("Bytes string %q", s)
	}
	if _, err := config.ParseURL("not a url"); err == nil {
		t.Error("URL without scheme should fail")
	}
	if _, err := config.ParseURL("http://[::1"); err == nil {
		t.Error("bad URL should fail")
	}

	type cfg struct {
		TTL     config.Duration
		Std     time.Duration
		Max     config.Bytes
		Webhook config.URL
		Ptr     *config.Duration
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte("ttl: 1w\nstd: 1d\nmax: 5MiB\nwebhook: https://h.test/x\nptr: 2d\n")}}
	c, err := config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.TTL.Duration() != 7*24*time.Hour || c.Std != 24*time.Hour || c.Max != 5<<20 || c.Webhook.Host != "h.test" || c.Ptr.Duration() != 48*time.Hour {
		t.Fatalf("got %+v", c)
	}
}

func TestCredentials(t *testing.T) {
	type cfg struct {
		Stripe struct{ Key string }
		Shared string
	}
	baseKey, _ := config.GenerateKey()
	prodKey, _ := config.GenerateKey()
	dir := t.TempDir()
	if err := config.WriteEncryptedFile(filepath.Join(dir, "credentials.yaml.enc"), []byte("shared: base\nstripe:\n  key: sk_base\n"), baseKey); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteEncryptedFile(filepath.Join(dir, "credentials/production.yaml.enc"), []byte("stripe:\n  key: sk_prod\n"), prodKey); err != nil {
		t.Fatal(err)
	}
	load := func(opts ...config.Option) (cfg, error) {
		return config.Load[cfg](append([]config.Option{config.WithDir(dir), config.WithNoDotEnv()}, opts...)...)
	}
	for _, k := range []string{"FLETCH_MASTER_KEY", "FLETCH_MASTER_KEY_PRODUCTION"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	_, err := load(config.WithEnv("development"))
	if err == nil || !strings.Contains(err.Error(), "credentials.yaml.enc") || !strings.Contains(err.Error(), "FLETCH_MASTER_KEY") || !strings.Contains(err.Error(), "master.key") || !errors.Is(err, config.ErrNoKey) {
		t.Fatalf("missing key error should name the file, env var, and key path: %v", err)
	}

	if err := config.WriteKeyFile(filepath.Join(dir, "master.key"), baseKey); err != nil {
		t.Fatal(err)
	}
	c, err := load(config.WithEnv("development"))
	if err != nil || c.Stripe.Key != "sk_base" {
		t.Fatalf("got %+v, %v", c, err)
	}

	_, err = load(config.WithEnv("production"))
	if !errors.Is(err, config.ErrDecrypt) || !strings.Contains(err.Error(), "credentials/production.yaml.enc") || !strings.Contains(err.Error(), "master.key") {
		t.Fatalf("wrong key for the env file should fail clearly: %v", err)
	}

	t.Setenv("FLETCH_MASTER_KEY_PRODUCTION", prodKey)
	c, err = load(config.WithEnv("production"))
	if err != nil || c.Stripe.Key != "sk_prod" || c.Shared != "base" {
		t.Fatalf("FLETCH_MASTER_KEY_PRODUCTION opens only the production file: %+v, %v", c, err)
	}
	os.Unsetenv("FLETCH_MASTER_KEY_PRODUCTION")
	if err := config.WriteKeyFile(filepath.Join(dir, "credentials/production.key"), prodKey); err != nil {
		t.Fatal(err)
	}
	c, err = load(config.WithEnv("production"))
	if err != nil || c.Stripe.Key != "sk_prod" || c.Shared != "base" {
		t.Fatalf("got %+v, %v", c, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "credentials.yaml.enc"), []byte("FLETCHENC1:!!!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = load(config.WithEnv("development")); !errors.Is(err, config.ErrBadEnvelope) {
		t.Fatalf("corrupt envelope: %v", err)
	}
}

func TestResolveKeyOrder(t *testing.T) {
	dir := t.TempDir()
	k1, _ := config.GenerateKey()
	k2, _ := config.GenerateKey()
	k3, _ := config.GenerateKey()
	k4, _ := config.GenerateKey()
	if err := config.WriteKeyFile(filepath.Join(dir, "master.key"), k1); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteKeyFile(filepath.Join(dir, "credentials/staging.key"), k2); err != nil {
		t.Fatal(err)
	}
	os.Unsetenv("FLETCH_MASTER_KEY")
	check := func(env, wantKey, wantSrc string) {
		t.Helper()
		k, src, err := config.ResolveKey(dir, env)
		if err != nil || k != wantKey || src != wantSrc {
			t.Errorf("ResolveKey(%q) = %s, %s, %v; want source %s", env, k, src, err, wantSrc)
		}
	}
	check("", k1, "file:"+filepath.ToSlash(dir)+"/master.key")
	check("staging", k2, "file:"+filepath.ToSlash(dir)+"/credentials/staging.key")
	t.Setenv("FLETCH_MASTER_KEY", k3)
	check("staging", k3, "env:FLETCH_MASTER_KEY")
	t.Setenv("FLETCH_MASTER_KEY_STAGING", k4)
	check("staging", k4, "env:FLETCH_MASTER_KEY_STAGING")
	check("", k3, "env:FLETCH_MASTER_KEY")
}

func TestEncryptEnvelope(t *testing.T) {
	key, _ := config.GenerateKey()
	other, _ := config.GenerateKey()
	a, err := config.Encrypt([]byte("hello"), key)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := config.Encrypt([]byte("hello"), key)
	if bytes.Equal(a, b) {
		t.Error("each encryption needs a fresh nonce")
	}
	if !bytes.HasPrefix(a, []byte("FLETCHENC1:")) || bytes.Contains(a, []byte("hello")) {
		t.Errorf("envelope %q", a)
	}
	if p, err := config.Decrypt(a, key); err != nil || string(p) != "hello" {
		t.Fatalf("round trip: %q %v", p, err)
	}
	if _, err := config.Decrypt(a, other); !errors.Is(err, config.ErrDecrypt) {
		t.Errorf("wrong key: %v", err)
	}
	tampered := bytes.Clone(a)
	tampered[20] ^= 1
	if _, err := config.Decrypt(tampered, key); err == nil {
		t.Error("tampered ciphertext must fail")
	}
	for _, bad := range []string{"", "hello", "FLETCHENC2:" + string(a[11:]), "FLETCHENC1:AAAA\n", string(a) + "x", string(a) + "\n"} {
		if _, err := config.Decrypt([]byte(bad), key); err == nil {
			t.Errorf("Decrypt(%q) should fail", bad)
		}
	}
	for _, badKey := range []string{"", "abcd", strings.Repeat("z", 64), key + "00"} {
		if _, err := config.Encrypt([]byte("x"), badKey); !errors.Is(err, config.ErrBadKey) {
			t.Errorf("Encrypt with key %q: %v", badKey, err)
		}
	}
}

func TestKeyAndEncryptedFiles(t *testing.T) {
	dir := t.TempDir()
	key, _ := config.GenerateKey()
	kp := filepath.Join(dir, "sub", "master.key")
	if err := config.WriteKeyFile(kp, key); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(kp)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v, %v", fi.Mode(), err)
	}
	if err := config.WriteKeyFile(kp, key); !errors.Is(err, os.ErrExist) {
		t.Errorf("overwriting a key file must be refused: %v", err)
	}
	if err := config.WriteKeyFile(filepath.Join(dir, "bad.key"), "nothex"); !errors.Is(err, config.ErrBadKey) {
		t.Errorf("bad key: %v", err)
	}
	ep := filepath.Join(dir, "credentials.yaml.enc")
	if err := config.WriteEncryptedFile(ep, []byte("a: 1\n"), key); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteEncryptedFile(ep, []byte("a: 2\n"), key); err != nil {
		t.Fatal(err)
	}
	if p, err := config.ReadEncryptedFile(ep, key); err != nil || string(p) != "a: 2\n" {
		t.Fatalf("read back %q %v", p, err)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestProviderErrorIsCollected(t *testing.T) {
	type cfg struct {
		A string `required:"true"`
	}
	_, err := config.Load[cfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv(), config.WithProviders(staticProvider{name: "ssm", err: errors.New("denied")}))
	var ve *config.ValidationError
	if !errors.As(err, &ve) || len(ve.Errors) != 2 || !strings.Contains(err.Error(), "from provider:ssm: denied") {
		t.Fatalf("got %v", err)
	}
}

func TestWithFileAndBadYAML(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"settings.yaml":          "database:\n  url: x\nname: one\n",
		"environments/test.yaml": "name: two\n",
		"broken/app.yaml":        "a: [1,\n",
	})
	type cfg struct {
		Name     string
		Database struct{ URL string }
	}
	c, err := config.Load[cfg](config.WithFile(filepath.Join(root, "settings.yaml")), config.WithNoDotEnv(), config.WithEnv("test"))
	if err != nil || c.Name != "two" || c.Database.URL != "x" {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, err := config.Load[cfg](config.WithFile(filepath.Join(root, "missing.yaml")), config.WithNoDotEnv()); err == nil {
		t.Error("an explicit missing file should fail")
	}
	if _, err := config.Load[cfg](config.WithDir(filepath.Join(root, "broken")), config.WithNoDotEnv()); err == nil || !strings.Contains(err.Error(), "broken/app.yaml") {
		t.Errorf("bad YAML should name the file: %v", err)
	}
	if _, err := config.Load[cfg](config.WithDir(filepath.Join(root, "nope")), config.WithNoDotEnv()); err != nil {
		t.Errorf("a missing config dir is not an error: %v", err)
	}
	if _, err := config.Load[int](); err == nil {
		t.Error("non-struct T should fail")
	}
}

func TestDescribe(t *testing.T) {
	type cfg struct {
		Port     int `env:"PORT" default:"8080"`
		Database struct {
			URL      config.URL `yaml:"url" required:"prod"`
			Password string
		}
		Token config.Secret
		TLS   *struct{ Cert string }
	}
	specs := config.Describe[cfg](config.WithEnvPrefix("APP"))
	got := map[string]config.FieldSpec{}
	for _, s := range specs {
		got[s.Path] = s
	}
	if len(specs) != 5 || specs[0].Path != "database.password" {
		t.Fatalf("specs %+v", specs)
	}
	if s := got["port"]; s.EnvVar != "PORT" || s.Default != "8080" || s.Type != "int" {
		t.Errorf("port %+v", s)
	}
	if s := got["database.url"]; s.EnvVar != "APP_DATABASE_URL" || s.Required != "prod" || s.Type != "config.URL" {
		t.Errorf("database.url %+v", s)
	}
	if !got["database.password"].Secret || !got["token"].Secret || got["tls.cert"].Secret {
		t.Errorf("secret flags wrong: %+v", specs)
	}
}

func TestSecretParentsMaskNestedFields(t *testing.T) {
	type cfg struct {
		Vault struct {
			Addr  string
			Opts  map[string]string
			Hosts []string
			Inner struct{ Value string }
		} `secret:"true"`
		Credentials struct{ Host string }
		Tokens      *struct{ Primary string }
		Upstream    struct{ Name string }
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte(`vault:
  addr: RAW_ADDR
  opts: {region: RAW_OPT}
  hosts: [RAW_HOST]
  inner: {value: RAW_INNER}
credentials:
  host: RAW_CRED_HOST
tokens:
  primary: RAW_TOKEN
upstream:
  name: visible
`)}}
	c, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.Vault.Inner.Value != "RAW_INNER" || c.Tokens.Primary != "RAW_TOKEN" {
		t.Fatalf("values not loaded: %+v", c)
	}
	b, _ := json.Marshal(rep)
	if bytes.Contains(b, []byte("RAW_")) {
		t.Fatalf("report leaks a value under a secret parent: %s", b)
	}
	for _, p := range []string{"vault.addr", "vault.opts", "vault.hosts", "vault.inner.value", "credentials.host", "tokens.primary"} {
		if e := entry(t, rep, p); !e.Secret || e.Value != "[REDACTED]" {
			t.Errorf("%s = %+v", p, e)
		}
	}
	if e := entry(t, rep, "upstream.name"); e.Secret || e.Value != "visible" {
		t.Errorf("upstream.name = %+v", e)
	}
	specs := config.Describe[cfg]()
	for _, s := range specs {
		if strings.HasPrefix(s.Path, "upstream.") == s.Secret {
			t.Errorf("Describe %s secret = %v", s.Path, s.Secret)
		}
	}
}

func TestSecretParseErrorsHideTheValue(t *testing.T) {
	type cfg struct {
		Vault struct {
			Port int
		} `secret:"true"`
		APIToken int   `yaml:"api_token" env:"T_API_TOKEN"`
		Typed    []int `yaml:"typed"`
		Mirror   config.URL
		Retries  int
	}
	key, _ := config.GenerateKey()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"app.yaml": "vault:\n  port: RAW_VAULT_PORT\nmirror: \"postgres://u:RAW_URL_PW@[::1\"\n",
	})
	if err := config.WriteEncryptedFile(filepath.Join(dir, "credentials.yaml.enc"), []byte("retries: RAW_CRED_RETRIES\n"), key); err != nil {
		t.Fatal(err)
	}
	t.Setenv("T_API_TOKEN", "RAW_ENV_TOKEN")
	_, rep, err := config.LoadWithReport[cfg](config.WithDir(dir), config.WithNoDotEnv(), config.WithMasterKey(key))
	var verr *config.ValidationError
	if !errors.As(err, &verr) || len(verr.Errors) != 4 {
		t.Fatalf("want 4 field errors, got %v", err)
	}
	if strings.Contains(err.Error(), "RAW_") {
		t.Fatalf("error leaks a secret: %v", err)
	}
	for _, p := range []string{"vault.port", "api_token", "retries"} {
		if !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "value hidden") {
			t.Errorf("error should name %s and say the value is hidden: %v", p, err)
		}
	}
	if b, _ := json.Marshal(rep); bytes.Contains(b, []byte("RAW_")) {
		t.Fatalf("report leaks: %s", b)
	}
}

func TestSecretParseErrorsInCollectionsHideTheValue(t *testing.T) {
	type node struct {
		Port   int `secret:"true"`
		Weight int
	}
	type vaultNode struct{ Port int }
	type cfg struct {
		Nodes  []node
		ByName map[string]*node
		Vaults []vaultNode `secret:"true"`
		Tokens []struct{ APIToken int }
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte(`nodes:
  - port: SECRET_BAD_INT
    weight: PLAIN_BAD_INT
by_name:
  a: {port: SECRET_BAD_INT}
vaults:
  - port: SECRET_BAD_INT
tokens:
  - api_token: SECRET_BAD_INT
`)}}
	_, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	var verr *config.ValidationError
	if !errors.As(err, &verr) || len(verr.Errors) != 4 {
		t.Fatalf("want 4 field errors, got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET_BAD_INT") {
		t.Fatalf("error leaks a secret: %v", err)
	}
	for _, fe := range verr.Errors {
		if strings.Contains(fe.Error(), "SECRET_BAD_INT") {
			t.Fatalf("field error leaks a secret: %v", fe)
		}
	}
	if !strings.Contains(err.Error(), "PLAIN_BAD_INT") {
		t.Errorf("a neutral field should keep its value in the error: %v", err)
	}
	if b, _ := json.Marshal(rep); bytes.Contains(b, []byte("SECRET_BAD_INT")) {
		t.Fatalf("report leaks: %s", b)
	}
}

func TestNeutralNamedURLPasswordsAreMasked(t *testing.T) {
	type cfg struct {
		Upstream string
		Mirrors  []string
		Extra    map[string]string
		Wrapped  struct{ Target string }
	}
	fsys := fstest.MapFS{"app.yaml": {Data: []byte(`upstream: postgres://app:RAW_PW1@db/x
mirrors: ["https://m:RAW_PW2@m.test/", "https://plain.test/"]
extra: {target: "redis://:RAW_PW3@cache:6379/0"}
wrapped: {target: "amqp://u:RAW_PW4@mq/"}
`)}}
	_, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(rep); bytes.Contains(b, []byte("RAW_")) {
		t.Fatalf("report leaks a URL password: %s", b)
	}
	if e := entry(t, rep, "upstream"); e.Value != "postgres://app:xxxxx@db/x" {
		t.Errorf("upstream = %q", e.Value)
	}
	if e := entry(t, rep, "mirrors"); e.Value != "https://m:xxxxx@m.test/,https://plain.test/" {
		t.Errorf("mirrors = %q", e.Value)
	}

	hand := &config.Report{Entries: []config.Entry{
		{Path: "proxy.target", Value: "http://u:RAW_HAND@p.test"},
		{Path: "app.session_token", Value: "RAW_TOKEN"},
		{Path: "app.name", Value: "demo"},
	}}
	got := hand.Redacted()
	if got.Entries[0].Value != "http://u:xxxxx@p.test" || got.Entries[0].Secret {
		t.Errorf("proxy.target = %+v", got.Entries[0])
	}
	if e := got.Entries[1]; e.Value != "[REDACTED]" || !e.Secret {
		t.Errorf("a sensitive path must be masked even unflagged: %+v", e)
	}
	if got.Entries[2].Value != "demo" || hand.Entries[1].Value != "RAW_TOKEN" {
		t.Error("Redacted must leave plain values and the original alone")
	}
}

func TestSensitivityHelpers(t *testing.T) {
	for name, want := range map[string]bool{
		"STRIPE_API_KEY": true, "db_password": true, "SessionToken": true, "APP_KEY": true, "stripe.key": true,
		"DATABASE_DSN": true, "host": false, "key_prefix": false, "MONKEY": false, "DATABASE_URL": false,
	} {
		if got := config.IsSensitiveName(name); got != want {
			t.Errorf("IsSensitiveName(%q) = %v", name, got)
		}
	}
	for in, want := range map[string]string{
		"postgres://u:pw@h/db":           "postgres://u:xxxxx@h/db",
		"a=redis://:p/w@c:1 b=http://x/": "a=redis://:xxxxx@c:1 b=http://x/",
		"https://example.com/a":          "https://example.com/a",
		"postgres://u@h/db":              "postgres://u@h/db",
	} {
		got, changed := config.RedactURLPassword(in)
		if got != want || changed != (in != want) || config.HasURLPassword(in) != changed {
			t.Errorf("RedactURLPassword(%q) = %q, %v", in, got, changed)
		}
	}
	if config.HasURLPassword("postgres://u:xxxxx@h/db") {
		t.Error("an already masked URL has no password")
	}
}

func TestEnvOverlaysApplyAfterEveryBaseFile(t *testing.T) {
	type cfg struct {
		Database struct{ Pool int }
	}
	fsys := fstest.MapFS{
		"app.yaml":      {Data: []byte("default:\n  database: {pool: 5}\nproduction:\n  database: {pool: 20}\n")},
		"database.yaml": {Data: []byte("database:\n  pool: 1\n")},
	}
	c, rep, err := config.LoadWithReport[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("production"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.Pool != 20 || entry(t, rep, "database.pool").Source != "yaml:app.yaml#production" {
		t.Fatalf("the production overlay must beat a later base file: pool %d from %s", c.Database.Pool, entry(t, rep, "database.pool").Source)
	}
	c, _ = config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("development"))
	if c.Database.Pool != 1 {
		t.Fatalf("development: base files merge in order, got %d", c.Database.Pool)
	}
}

func TestInactiveEnvSectionsAreNotInterpolated(t *testing.T) {
	type cfg struct {
		Database struct{ Host, Password string }
	}
	os.Unsetenv("PROD_SECRET_UNSET_FOR_TEST")
	fsys := fstest.MapFS{"database.yaml": {Data: []byte(`default:
  host: ${DB_HOST_UNSET_FOR_TEST:-localhost}
development:
  password: dev
production:
  password: ${PROD_SECRET_UNSET_FOR_TEST:?missing}
`)}}
	c, err := config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("development"))
	if err != nil || c.Database.Host != "localhost" || c.Database.Password != "dev" {
		t.Fatalf("development must ignore the production section: %+v, %v", c, err)
	}
	if _, err := config.Inspect(config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("development")); err != nil {
		t.Fatalf("Inspect development: %v", err)
	}
	_, err = config.Load[cfg](config.WithFS(fsys), config.WithNoDotEnv(), config.WithEnv("production"))
	if !errors.Is(err, config.ErrInterpolation) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("production must still fail: %v", err)
	}
}

func TestInspectMatchesLoadPrecedence(t *testing.T) {
	type cfg struct{ Prov, Dot string }
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"config/app.yaml": "prov: yaml\ndot: yaml\n",
		".env":            "PREC_PROV=dotenv\nPREC_DOT=dotenv\n",
	})
	prov := staticProvider{name: "fake", data: map[string]any{"prov": "provider"}}
	opts := []config.Option{config.WithDir(filepath.Join(root, "config")), config.WithDotEnvDir(root), config.WithEnvPrefix("PREC"), config.WithProviders(prov)}
	_, loaded, err := config.LoadWithReport[cfg](opts...)
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := config.Inspect(opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"prov", "dot"} {
		l, i := entry(t, loaded, p), entry(t, inspected, p)
		if l.Value != i.Value || l.Source != i.Source {
			t.Errorf("%s: Load %q from %s, Inspect %q from %s", p, l.Value, l.Source, i.Value, i.Source)
		}
	}
	if e := entry(t, inspected, "prov"); e.Value != "provider" || e.Source != "provider:fake" {
		t.Errorf("a provider must beat dotenv: %+v", e)
	}
}

func TestValidateCredentialsYAML(t *testing.T) {
	for in, ok := range map[string]bool{
		"":                                   true,
		"# only a comment\n":                 true,
		"~\n":                                false,
		"null\n":                             false,
		"---\nnull\n":                        false,
		"a: 1\na: 2\n":                       false,
		"a: {b: 1, b: 2}\n":                  false,
		"a:\n  - {x: 1, x: 2}\n":             false,
		"db: {<<: {user: one, user: two}}\n": false,
		"a: {b: 1}\nc: {b: 2}\n":             true,
		"a: 1\nb: {c: 2}\n":                  true,
		"---\na: 1\n":                        true,
		"a: 1\n---\nb: 2\n":                  false,
		"a: 1\n---\n":                        false,
		"just a string\n":                    false,
		"- a\n- b\n":                         false,
		"a: [1\n":                            false,
	} {
		err := config.ValidateCredentialsYAML([]byte(in))
		if (err == nil) != ok {
			t.Errorf("ValidateCredentialsYAML(%q) = %v", in, err)
		}
	}
	if err := config.ValidateCredentialsYAML([]byte("db:\n  password: a\n  password: b\n")); err == nil || !strings.Contains(err.Error(), `duplicate key "db.password"`) {
		t.Errorf("duplicate-key error should name the key: %v", err)
	}
	if err := config.ValidateCredentialsYAML([]byte("a: 1\n---\nb: 2\n")); err == nil || !strings.Contains(err.Error(), "more than one document") {
		t.Errorf("multi-document error should say so: %v", err)
	}

	dir := t.TempDir()
	key, _ := config.GenerateKey()
	for body, want := range map[string]string{"a: 1\n---\nb: 2\n": "more than one document", "- a\n": "must be a mapping"} {
		if err := config.WriteEncryptedFile(filepath.Join(dir, "credentials.yaml.enc"), []byte(body), key); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load[struct{ A int }](config.WithDir(dir), config.WithNoDotEnv(), config.WithMasterKey(key))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load with credentials %q: %v", body, err)
		}
	}
}
