package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/config"
)

func writeProject(t *testing.T, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.FromSlash(name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const rawSecrets = "RAWSECRET"

// secretsProject has a secret in every layer a value can come from.
func secretsProject(t *testing.T) (key string) {
	t.Helper()
	credentialsDir(t)
	writeProject(t, map[string]string{
		"config/app.yaml":                     "app:\n  name: demo\ndatabase:\n  url: postgres://u:" + rawSecrets + "yaml@h/db\n  pool: 4\n",
		"config/environments/production.yaml": "app:\n  name: prod-demo\n",
		".env":                                "STRIPE_API_TOKEN=" + rawSecrets + "dotenv\nOTHER=1\n",
	})
	key, _ = config.GenerateKey()
	if err := config.WriteEncryptedFile("config/credentials.yaml.enc", []byte("stripe:\n  account: "+rawSecrets+"cred\n"), key); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLETCH_MASTER_KEY", key)
	t.Setenv("APP_ENV", "")
	t.Setenv("FLETCH_ENV", "")
	return key
}

func TestConfigShowFilesRedactsEverySecret(t *testing.T) {
	key := secretsProject(t)
	t.Setenv("APP_DATABASE_URL", "postgres://u:"+rawSecrets+"osenv@h/db")
	out := mustCLI(t, "config", "show", "--env", "production")
	if strings.Contains(out, rawSecrets) || strings.Contains(out, key) {
		t.Fatalf("config show leaked a secret:\n%s", out)
	}
	for _, want := range []string{"env: production", "config/app.yaml", "config/environments/production.yaml", "config/credentials.yaml.enc", "PATH", "VALUE", "SOURCE", "ENV VAR", "app.name", "prod-demo", "yaml:config/environments/production.yaml", "[REDACTED]", "credentials:config/credentials.yaml.enc"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Error("ANSI escapes in piped output")
	}

	js := mustCLI(t, "config", "show", "--json", "--env", "production")
	if strings.Contains(js, rawSecrets) || strings.Contains(js, key) {
		t.Fatalf("config show --json leaked a secret:\n%s", js)
	}
	var v struct {
		Env         string
		Via         string
		LoadedFiles []string       `json:"loaded_files"`
		Entries     []config.Entry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatalf("--json is not clean JSON: %v\n%s", err, js)
	}
	if v.Env != "production" || v.Via != "files" || len(v.LoadedFiles) < 3 {
		t.Fatalf("view = %+v", v)
	}
	by := map[string]config.Entry{}
	for _, e := range v.Entries {
		by[e.Path] = e
	}
	if e := by["database.url"]; !e.Secret || e.Value != "[REDACTED]" {
		t.Errorf("database.url = %+v", e)
	}
	if e := by["stripe.account"]; !e.Secret || e.Value != "[REDACTED]" || !strings.HasPrefix(e.Source, "credentials:") {
		t.Errorf("stripe.account = %+v", e)
	}
	if e := by["database.pool"]; e.Secret || e.Value != "4" {
		t.Errorf("database.pool = %+v", e)
	}
}

func TestConfigShowWithoutAConfigDir(t *testing.T) {
	credentialsDir(t)
	if _, errOut, code := runCLI(t, "config", "show"); code != 1 || !strings.Contains(errOut, "no config/ directory") {
		t.Fatalf("exit %d %s", code, errOut)
	}
}

func TestConfigCheckListsEveryProblem(t *testing.T) {
	credentialsDir(t)
	other, _ := config.GenerateKey()
	writeProject(t, map[string]string{
		"config/app.yaml":             "app:\n  url: ${NEEDED_URL_VAR:?set NEEDED_URL_VAR}\n  token: ${NEEDED_TOKEN_VAR:?set NEEDED_TOKEN_VAR}\n",
		"config/broken.yaml":          "a: [unclosed\n",
		"config/credentials.yaml.enc": "",
	})
	if err := config.WriteEncryptedFile("config/credentials.yaml.enc", []byte("a: b\n"), other); err != nil {
		t.Fatal(err)
	}
	right, _ := config.GenerateKey()
	t.Setenv("FLETCH_MASTER_KEY", right)
	out, errOut, code := runCLI(t, "config", "check")
	if code != 1 || out != "" {
		t.Fatalf("exit %d out %q", code, out)
	}
	for _, want := range []string{"4 problems", "NEEDED_URL_VAR", "NEEDED_TOKEN_VAR", "config/broken.yaml", "cannot decrypt config/credentials.yaml.enc"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}

	t.Setenv("NEEDED_URL_VAR", "https://x")
	t.Setenv("NEEDED_TOKEN_VAR", "t")
	os.Remove("config/broken.yaml")
	t.Setenv("FLETCH_MASTER_KEY", other)
	out, errOut, code = runCLI(t, "config", "check")
	if code != 0 || !strings.Contains(out, "config OK") || !strings.Contains(out, "config files only") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
}

func TestConfigCheckNeedsAConfigDir(t *testing.T) {
	credentialsDir(t)
	if _, errOut, code := runCLI(t, "config", "check"); code != 1 || !strings.Contains(errOut, "no config/ directory") {
		t.Fatalf("exit %d %s", code, errOut)
	}
}

func TestConfigEnvExample(t *testing.T) {
	credentialsDir(t)
	t.Setenv("DATABASE_URL", "postgres://u:"+rawSecrets+"@h/db")
	t.Setenv("MAIL_FROM", "leak@"+rawSecrets)
	writeProject(t, map[string]string{
		"config/config.go": `package config

import fconfig "github.com/fletchhq/fletch/config"

type Config struct {
	Port     int            ` + "`env:\"APP_PORT\" default:\"3000\"`" + `
	DBURL    string         ` + "`env:\"DATABASE_URL\" default:\"storage/app.db\" secret:\"true\"`" + `
	Region   string         ` + "`env:\"AWS_REGION\" required:\"prod\"`" + `
	Key      fconfig.Secret ` + "`env:\"SIGNING_KEY\" default:\"nope\"`" + `
	Greeting string         ` + "`env:\"APP_GREETING\" default:\"hello world\"`" + `
	NoEnv    string         ` + "`yaml:\"no_env\"`" + `
}
`,
		"config/app.yaml":                     "mail:\n  from: ${MAIL_FROM:-hello@localhost}\n  host: ${MAIL_HOST:?set MAIL_HOST}\n  # ${COMMENTED_OUT:-x}\n  lit: $${NOT_A_VAR:-x}\n",
		"config/mail.yaml":                    "from: ${MAIL_FROM:-other@localhost}\npass: ${MAIL_PASSWORD}\n",
		"config/environments/production.yaml": "app:\n  url: ${APP_URL:?set APP_URL}\n",
		"config/credentials.yaml.enc":         "FLETCHENC1:x\n",
	})
	out := mustCLI(t, "config", "env-example")
	if strings.Contains(out, rawSecrets) {
		t.Fatalf("env-example leaked the OS environment:\n%s", out)
	}
	for _, line := range []string{
		"APP_PORT=3000\n",
		"APP_GREETING='hello world'\n",
		"# required in production\nAPP_URL=\n",
		"# required in production\nAWS_REGION=\n",
		"# secret\nDATABASE_URL=\n",
		"# secret\nFLETCH_MASTER_KEY=\n",
		"# secret\nSIGNING_KEY=\n",
		"MAIL_FROM=hello@localhost\n",
		"# required\nMAIL_HOST=\n",
		"# secret\nMAIL_PASSWORD=\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q:\n%s", line, out)
		}
	}
	for _, absent := range []string{"COMMENTED_OUT", "NOT_A_VAR", "nope", "storage/app.db", "no_env"} {
		if strings.Contains(out, absent) {
			t.Errorf("output must not contain %q:\n%s", absent, out)
		}
	}
	if n := strings.Count(out, "MAIL_FROM="); n != 1 {
		t.Errorf("MAIL_FROM appears %d times, want 1 (deduplicated):\n%s", n, out)
	}
	if again := mustCLI(t, "config", "env-example"); again != out {
		t.Error("output is not deterministic")
	}
	if iAPP, iAWS, iDB := strings.Index(out, "\n# APP\n"), strings.Index(out, "\n# AWS\n"), strings.Index(out, "\n# DATABASE\n"); !(iAPP < iAWS && iAWS < iDB) {
		t.Errorf("groups are not sorted:\n%s", out)
	}

	if w := mustCLI(t, "config", "env-example", "--write"); !strings.Contains(w, "wrote .env.example") {
		t.Fatalf("--write = %q", w)
	}
	if got := readText(t, ".env.example"); got != out {
		t.Errorf(".env.example differs from stdout:\n%s", got)
	}
}

func TestConfigUsageErrors(t *testing.T) {
	credentialsDir(t)
	for _, args := range [][]string{{"config"}, {"config", "nope"}, {"config", "show", "extra"}, {"credentials"}, {"credentials", "nope"}} {
		if _, _, code := runCLI(t, args...); code != 2 {
			t.Errorf("fletch %s: exit %d, want 2", strings.Join(args, " "), code)
		}
	}
}

const typedConfigMain = `package main

import (
	"fmt"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/config"
)

type Config struct {
	Name   string        ` + "`yaml:\"name\" env:\"APP_NAME\" default:\"demo\"`" + `
	APIKey config.Secret ` + "`yaml:\"api_key\" env:\"API_KEY\" required:\"always\"`" + `
	Port   int           ` + "`yaml:\"port\" env:\"APP_PORT\" default:\"8080\"`" + `
}

func main() {
	_, rep, err := config.LoadWithReport[Config]()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	app := fletch.New(fletch.WithConfigReport(rep))
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
}
`

func TestConfigWithATypedApp(t *testing.T) {
	fletchApp(t, map[string]string{
		"main.go":         typedConfigMain,
		"config/app.yaml": "name: from-yaml\n",
	})
	t.Setenv("API_KEY", "")
	t.Setenv("FLETCH_ENV", "")
	t.Setenv("APP_ENV", "")

	_, errOut, code := runCLI(t, "config", "check")
	if code != 1 || !strings.Contains(errOut, "api_key") || !strings.Contains(errOut, "required value is not set") {
		t.Fatalf("check without the key: exit %d %s", code, errOut)
	}

	t.Setenv("API_KEY", rawSecrets+"key")
	out, errOut, code := runCLI(t, "config", "check")
	if code != 0 || !strings.Contains(out, "typed config validated by the app") {
		t.Fatalf("check with the key: exit %d out %q err %q", code, out, errOut)
	}

	js, errOut, code := runCLI(t, "config", "show", "--json")
	if code != 0 || strings.Contains(js, rawSecrets) {
		t.Fatalf("show --json: exit %d err %s\n%s", code, errOut, js)
	}
	var v struct {
		Via     string
		Entries []config.Entry
	}
	if err := json.Unmarshal([]byte(js), &v); err != nil || v.Via != "app" || len(v.Entries) != 3 {
		t.Fatalf("show --json: %v %+v\n%s", err, v, js)
	}
	by := map[string]config.Entry{}
	for _, e := range v.Entries {
		by[e.Path] = e
	}
	if e := by["port"]; !e.IsDefault || e.Source != "default" || e.Value != "8080" || e.EnvVar != "APP_PORT" {
		t.Errorf("port = %+v", e)
	}
	if e := by["api_key"]; !e.Secret || e.Value != "[REDACTED]" || e.Source != "env:API_KEY" {
		t.Errorf("api_key = %+v", e)
	}

	t.Setenv("APP_PORT", "9090")
	if out := mustCLI(t, "config", "show"); !strings.Contains(out, "9090") || !strings.Contains(out, "env:APP_PORT") {
		t.Errorf("env override not shown:\n%s", out)
	}

	sec, errOut, code := runCLI(t, "ax", "inspect", "config", "--json")
	if code != 0 || strings.Contains(sec, rawSecrets) || !strings.Contains(sec, `"api_key"`) || !strings.Contains(sec, `"[REDACTED]"`) {
		t.Fatalf("ax inspect config --json: exit %d err %s\n%s", code, errOut, sec)
	}
	var section struct {
		Env     string
		Entries []config.Entry
	}
	if err := json.Unmarshal([]byte(sec), &section); err != nil || len(section.Entries) != 3 || section.Env != "development" {
		t.Fatalf("ax inspect config JSON: %v %+v", err, section)
	}
	all, _, code := runCLI(t, "ax", "inspect", "--json")
	if code != 0 || strings.Contains(all, rawSecrets) || !strings.Contains(all, `"config"`) {
		t.Fatalf("ax inspect --json: exit %d\n%s", code, all)
	}
}

func TestConfigShowFailsWhenTheAppCannotLoadItsConfig(t *testing.T) {
	fletchApp(t, map[string]string{
		"main.go":         typedConfigMain,
		"config/app.yaml": "name: from-yaml\n",
	})
	t.Setenv("API_KEY", "")
	t.Setenv("FLETCH_ENV", "")
	t.Setenv("APP_ENV", "")

	out, errOut, code := runCLI(t, "config", "show")
	if code == 0 {
		t.Fatalf("show: exit 0 although the app failed to load its config\n%s%s", out, errOut)
	}
	if !strings.Contains(out, "from: the config files") || !strings.Contains(out, "name") || !strings.Contains(errOut, "did not report its config") {
		t.Errorf("show should print the file report and the app error: out %q err %q", out, errOut)
	}

	js, errOut, code := runCLI(t, "config", "show", "--json")
	if code == 0 {
		t.Fatalf("show --json: exit 0 although the app failed to load its config\n%s%s", js, errOut)
	}
	var v struct{ Via string }
	if err := json.Unmarshal([]byte(js), &v); err != nil || v.Via != "files" {
		t.Errorf("show --json should still print the file report: %v %+v\n%s", err, v, js)
	}
	if !strings.Contains(errOut, "did not report its config") {
		t.Errorf("show --json should name the app error: %s", errOut)
	}
}

func TestAxInspectConfigFallsBackToTheFiles(t *testing.T) {
	credentialsDir(t)
	t.Setenv("FLETCH_ENV", "")
	t.Setenv("APP_ENV", "")
	writeProject(t, map[string]string{"config/app.yaml": "app:\n  name: demo\n  api_key: " + rawSecrets + "\n"})
	out := mustCLI(t, "ax", "inspect", "config", "--json")
	if strings.Contains(out, rawSecrets) || !strings.Contains(out, `"app.name"`) || !strings.Contains(out, `"[REDACTED]"`) {
		t.Fatalf("fallback section:\n%s", out)
	}
	t.Chdir(t.TempDir())
	out = mustCLI(t, "ax", "inspect", "config", "--json")
	if !strings.Contains(out, `"entries": []`) {
		t.Fatalf("no config at all:\n%s", out)
	}
}

func TestConfigEnvExampleSecretCompositesAndURLDefaults(t *testing.T) {
	credentialsDir(t)
	writeProject(t, map[string]string{
		"config/config.go": `package config

import fconfig "github.com/fletchhq/fletch/config"

type Config struct {
	Upstreams []fconfig.Secret          ` + "`env:\"UPSTREAMS\" default:\"RAWSECRETa\"`" + `
	Backup    *fconfig.Secret           ` + "`env:\"BACKUP_TARGET\" default:\"RAWSECRETb\"`" + `
	Shards    map[string]fconfig.Secret ` + "`env:\"SHARDS\"`" + `
	Cache     string                    ` + "`env:\"CACHE_URL\" default:\"redis://:RAWSECRETpw@cache:6379/0\"`" + `
	ClientSecret string                 ` + "`env:\"OAUTH_C\" default:\"RAWSECRETc\"`" + `
	AppKey    string                    ` + "`env:\"APP_KEY\" default:\"RAWSECRETk\"`" + `
	Plain     string                    ` + "`env:\"PLAIN_URL\" default:\"https://example.com/x\"`" + `
}
`,
		"config/app.yaml": "queue:\n  url: ${QUEUE_URL:-amqp://u:RAWSECRETq@mq/}\n",
	})
	out := mustCLI(t, "config", "env-example")
	if strings.Contains(out, rawSecrets) {
		t.Fatalf("env-example wrote a secret default:\n%s", out)
	}
	for _, line := range []string{
		"# secret\nUPSTREAMS=\n", "# secret\nBACKUP_TARGET=\n", "# secret\nSHARDS=\n", "# secret\nCACHE_URL=\n",
		"# secret\nOAUTH_C=\n", "# secret\nAPP_KEY=\n", "# secret\nQUEUE_URL=\n", "PLAIN_URL=https://example.com/x\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q:\n%s", line, out)
		}
	}
}

func TestConfigEnvExampleSecretStructsCoverNestedFields(t *testing.T) {
	credentialsDir(t)
	writeProject(t, map[string]string{
		"config/config.go": `package config

type Config struct {
	Vault   Vault   ` + "`secret:\"true\"`" + `
	Auth    *Auth
	Plain   Plain
	Inline  struct {
		Deep struct {
			Leaf string ` + "`env:\"INLINE_LEAF\" default:\"should-not-leak-3\"`" + `
		}
	} ` + "`secret:\"true\"`" + `
	Tree    Node
}

type Vault struct {
	Neutral string ` + "`env:\"NEUTRAL_VAR\" default:\"should-not-leak\"`" + `
	Embedded
	Inner   []Inner
}

type Embedded struct {
	Region string ` + "`env:\"EMBEDDED_VAR\" default:\"should-not-leak-1\"`" + `
}

type Inner struct {
	Host string ` + "`env:\"INNER_VAR\" default:\"should-not-leak-2\"`" + `
}

type Auth = AuthSettings

type AuthSettings struct {
	Credentials Creds
}

type Creds struct {
	User string ` + "`env:\"CREDS_USER\" default:\"should-not-leak-4\"`" + `
}

type Plain struct {
	Host string ` + "`env:\"PLAIN_HOST\" default:\"localhost\"`" + `
}

type Node struct {
	Name     string ` + "`env:\"NODE_NAME\" default:\"root\"`" + `
	Children []Node
	Next     *Node
}
`,
	})
	out := mustCLI(t, "config", "env-example")
	if strings.Contains(out, "should-not-leak") {
		t.Fatalf("env-example wrote a default from inside a secret struct:\n%s", out)
	}
	for _, line := range []string{
		"# secret\nNEUTRAL_VAR=\n", "# secret\nEMBEDDED_VAR=\n", "# secret\nINNER_VAR=\n",
		"# secret\nINLINE_LEAF=\n", "# secret\nCREDS_USER=\n",
		"PLAIN_HOST=localhost\n", "NODE_NAME=root\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q:\n%s", line, out)
		}
	}
	for _, name := range []string{"PLAIN_HOST", "NODE_NAME"} {
		if strings.Contains(out, "# secret\n"+name+"=") {
			t.Errorf("%s should not be secret:\n%s", name, out)
		}
	}
}

func TestConfigShowFailsOnAFatalLoadError(t *testing.T) {
	credentialsDir(t)
	writeProject(t, map[string]string{"config/app.yaml": "app:\n  name: demo\n"})
	key, _ := config.GenerateKey()
	if err := config.WriteEncryptedFile("config/credentials.yaml.enc", []byte("a: 1\n"), key); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"config", "show"}, {"config", "show", "--json"}} {
		out, errOut, code := runCLI(t, args...)
		if code == 0 || !strings.Contains(errOut, "master key") {
			t.Errorf("fletch %s with no master key: exit %d\n%s%s", strings.Join(args, " "), code, out, errOut)
		}
	}
}
