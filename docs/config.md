# Configuration

`fletch.page/config` loads layered, typed settings into a Go struct and records where every value came from. It is a standalone module (stdlib plus `yaml.v3`) and works without Fletch. `fletch.WithConfigReport` hands its report to the dev dashboard, `fletch config show`, and `fletch ax inspect`, with every secret masked.

```go
type Config struct {
	App      struct {
		Name string `yaml:"name" env:"APP_NAME" default:"shop"`
	} `yaml:"app"`
	Database struct {
		URL string `yaml:"url" env:"DATABASE_URL" required:"prod" secret:"true"`
	} `yaml:"database"`
}

cfg, report, err := config.LoadWithReport[Config]() // err is a *config.ValidationError
app := fletch.New(fletch.WithConfigReport(report))
```

`fletch new` writes this for you: `config/config.go` holds the struct and `Load()`, and `bootstrap/app.go` passes the report to `fletch.New`.

## Precedence

Lowest to highest; a later layer overrides an earlier one, value by value:

1. `default:"..."` struct tags.
2. Base YAML in `config/`.
3. The environment overlay.
4. Encrypted credentials.
5. Dotenv files (`.env`, `.env.<env>`, `.env.local`, `.env.<env>.local`).
6. Providers (`config.WithProviders`), such as AWS SSM.
7. OS environment variables.

Dotenv and OS variables reach a field only through its `env:"NAME"` tag, or through `PREFIX_<PATH>` when you pass `config.WithEnvPrefix("APP")` (`APP_DATABASE_URL` sets `database.url`). Dotenv files are read into memory; the process environment is never changed. An empty variable counts as set, so an empty `DATABASE_URL=` overrides the YAML value: unset it instead.

The environment name is `config.WithEnv`, else `FLETCH_ENV`, else `APP_ENV` (OS, then `.env`), else `development`.

## Startup banner

`fletch.WithEnvironment("staging")` sets the `serve` banner label only. It doesn't select a config overlay or turn on dev tools. With `serve --dev`, the same label reads `staging (dev mode)`.

The first valid label wins: `WithEnvironment`, the config report's `Env` (`app.ConfigReport().Env` when present), `FLETCH_ENV`, `APP_ENV`, then runtime mode (`dev` or `prod`). Fletch shortens `development` and `production` to `dev` and `prod`.

After trimming surrounding spaces, a label must start with an ASCII letter or digit and contain at most 64 ASCII letters, digits, dots, underscores or hyphens. An invalid explicit label makes `fletch.New` panic. Invalid report and process values are skipped.

## YAML: single or split

`config/app.yaml` merges at the root. Any other `config/<section>.yaml` mounts under `<section>`, unless its only top-level key is already `<section>`. Both layouts load the same struct:

```yaml
# split: config/app.yaml, config/database.yaml, config/mail.yaml
app:
  name: shop
```
```yaml
# config/database.yaml, mounted under "database"
url: storage/app.db
```
```yaml
# single: config/app.yaml holds every section
app:
  name: shop
database:
  url: storage/app.db
```

`fletch new <name>` writes the split layout; `fletch new <name> --single-config` writes one `config/app.yaml` with `app:`, `database:`, and `mail:` sections. Both add `config/environments/production.yaml`.

## Environment overlays

`config/environments/<env>.yaml` is merged over the base files when the environment is `<env>`. Rails-style files also work: a file whose top-level keys are all environment names (`default`, `development`, `test`, `production`, ...) uses `default` as the base and merges the current environment's section onto it. Every base file and `default:` section merges first, then every environment section and `config/environments/<env>.yaml`, so a later base file never overrides an environment overlay. Only the `default:` and active sections are interpolated, so a `${VAR:?msg}` under `production:` does not fail in development.

## Interpolation

String values in YAML expand against the OS environment, then dotenv:

- `${VAR}`: the value, or empty.
- `${VAR:-default}`: `default` when `VAR` is unset or empty.
- `${VAR:?message}`: an error with `message` when `VAR` is unset or empty.
- `$$`: a literal `$`.

```yaml
app:
  url: ${APP_URL:?set APP_URL to the public https URL}   # config/environments/production.yaml
mail:
  from: ${MAIL_FROM:-hello@localhost}
```

## Encrypted credentials

`config/credentials.yaml.enc` (and `config/credentials/<env>.yaml.enc`) hold YAML encrypted with AES-256-GCM in a versioned one-line `FLETCHENC1:` envelope. They overlay the YAML, and every value in them is a secret: masked in reports and never printed.

The 32-byte key is 64 hex characters. `ResolveKey` looks, in order, at `FLETCH_MASTER_KEY_<ENV>` (per environment only), `FLETCH_MASTER_KEY`, `config/credentials/<env>.key` (per environment only), then `config/master.key`. Key files are written with mode 0600 and git-ignored; commit the `.enc` file, never the key. Give the deploy the key as `FLETCH_MASTER_KEY`.

```sh
fletch credentials init                    # config/master.key + config/credentials.yaml.enc, updates .gitignore
fletch credentials edit                    # opens $VISUAL or $EDITOR on a 0600 file in a private 0700 temp dir
fletch credentials edit --set stripe.secret_key=sk_live_x --set mail.password=hunter2
fletch credentials edit --from-file secrets.yaml
fletch credentials show --redacted         # keys only
fletch credentials show --get stripe.secret_key
fletch credentials init --env production   # config/credentials/production.{key,yaml.enc}
```

`init` refuses to replace an existing `.enc` file and keeps an existing key. `edit` checks that the YAML is one document whose top level is a mapping before it re-encrypts atomically; a rejected edit leaves the `.enc` file untouched. With an editor, the temporary plaintext is zeroed and deleted with its directory afterwards, and the command fails if that cleanup fails. Zeroing is best effort: copy-on-write filesystems (APFS, btrfs) and SSD wear-leveling can keep the old blocks, so use `--set` or `--from-file` to avoid an editor temp file. `--set` takes dotted paths, may be repeated, and keeps the comments of the rest of the file. `show` prints the decrypted file: it is the one command that shows secrets.

## Helper types

| Type | Use |
| --- | --- |
| `config.Secret` | A sensitive string. `String`, JSON, YAML, `%#v`, and `slog` all give `[REDACTED]` (empty when unset); `Expose()` returns the value. |
| `config.Duration` | `time.Duration` plus `d` and `w` units: `7d`, `1d12h`. |
| `config.Bytes` | A byte count: `10MB`, `512KiB`, or a plain number. |
| `config.URL` | An absolute URL. `String`, `%#v`, JSON, YAML, and `slog` all mask the password as `Redacted()` does; `Expose()` returns the full URL, such as a DSN to connect with. |

Fields are also treated as secret with `secret:"true"` or a name such as `password`, `token`, `api_key`, or `dsn`.

## Validation

`Load` collects every problem into one `*config.ValidationError`: bad YAML, failed interpolation, credentials that cannot be decrypted, values that do not parse, missing `required` fields, and the `Validate() error` method of any struct. `required` is `always` (or `true`), `prod`, or `nondev`; a required field is missing when its final value is zero. Fields inside a nil pointer-to-struct are filled and checked only when some source other than a default sets one of them.

A report value is masked when the field is a `config.Secret`, is tagged `secret:"true"`, has a sensitive name (`config.IsSensitiveName`: password, secret, token, apikey, dsn, a final `key` segment, ...), sits under a parent that is any of those, or came from credentials or a secret provider value. A parse error for such a field names the wanted type but never the value. In every other value, URL passwords show as `xxxxx` (`config.RedactURLPassword`), and `Report.Redacted` re-applies both rules to any report it is given.

## AWS

`fletch.page/config/aws` is a separate module with two providers, so the core stays free of the AWS SDK:

```go
cfg, rep, err := config.LoadWithReport[Config](config.WithProviders(
	aws.NewSSMProvider(ssm.NewFromConfig(awsCfg), "/shop/prod"),                       // /shop/prod/database/url sets database.url
	aws.NewSecretsManagerProvider(sm.NewFromConfig(awsCfg), []string{"shop/prod/db"}), // a JSON secret becomes nested keys
))
```

SSM `SecureString` values and every Secrets Manager value are marked secret. Providers sit above dotenv and below the OS environment.

## CLI

| Command | Does |
| --- | --- |
| `fletch config show [--env <name>] [--json]` | Every value with its source (`default`, `yaml:<file>`, `credentials:<file>`, `dotenv:<file>`, `env:<VAR>`, `provider:<name>`), env var, the environment, and the files read. Uses the app's own report when it passes one to `WithConfigReport`, so struct defaults, `env` tags, and `Secret` types are exact. Otherwise it loads `config/`, credentials, dotenv, and the OS environment itself and masks credential values, secret-looking keys, and URLs with a password. `--json` prints only JSON. |
| `fletch config check [--env <name>]` | Collects every problem: YAML syntax, `${VAR:?msg}`, credentials that do not decrypt, and, when the app has typed config, its validation. Exits 1 and lists them, or exits 0 with a summary. |
| `fletch config env-example [--write]` | Builds `.env.example` from the `env`, `default`, `required`, and `secret` tags in `config/*.go` and the `${VAR:-default}` and `${VAR:?msg}` placeholders in `config/**/*.yaml`, deduplicated and grouped by prefix. Secrets are always empty and marked `# secret`, using the same rules as the config report: the `secret` tag, a `config.Secret` (also inside a pointer, slice, or map), a sensitive name (`config.IsSensitiveName`), or a default holding a URL password. It never reads your environment. `--write` writes `.env.example` in the project root. |
| `fletch credentials init\|edit\|show` | See [Encrypted credentials](#encrypted-credentials). |

`fletch config show` and `check` build the app to ask it (cached in `.fletch/bin/app`, as for `fletch ax inspect`), which runs its config loading but never starts the server. If the app's config does not load, `show` falls back to the files and `check` reports the errors. `--env` sets `FLETCH_ENV` for that run.

`fletch ax inspect config` prints the same redacted section, and `fletch ax inspect` includes it as `config`.

## Dev dashboard

The Config panel of the [dev dashboard](dev-dashboard.md) lists the same entries, read-only, from `GET /api/config`. It is empty until the app passes its report to `fletch.WithConfigReport`.
