package config

import (
	"context"
	"io/fs"
)

// Option configures Load, LoadWithReport, and Describe.
type Option func(*options)

type options struct {
	dir       string
	file      string
	fsys      fs.FS
	env       string
	masterKey string
	dotenvDir string
	noDotEnv  bool
	envPrefix string
	providers []Provider
	ctx       context.Context
}

// Provider supplies configuration from an outside store, such as AWS SSM.
// Load returns nested maps (map[string]any); keys are not split on dots.
// A leaf of type Secret is unwrapped and marked secret. Providers merge
// above dotenv and below the OS environment, in the order given.
type Provider interface {
	Name() string
	Load(ctx context.Context) (map[string]any, error)
}

// WithDir reads YAML and credentials from dir instead of "config".
func WithDir(dir string) Option { return func(o *options) { o.dir, o.file, o.fsys = dir, "", nil } }

// WithFile reads base YAML from the one file path only. environments/,
// credentials, and key files are looked up next to it.
func WithFile(path string) Option { return func(o *options) { o.file, o.fsys = path, nil } }

// WithFS reads the config dir from fsys, whose root is the config dir.
func WithFS(fsys fs.FS) Option { return func(o *options) { o.fsys, o.file = fsys, "" } }

// WithEnv sets the environment name, overriding FLETCH_ENV and APP_ENV.
func WithEnv(env string) Option { return func(o *options) { o.env = env } }

// WithMasterKey sets the key for every credentials file, overriding the
// environment and key files.
func WithMasterKey(hexKey string) Option { return func(o *options) { o.masterKey = hexKey } }

// WithDotEnvDir reads dotenv files from dir instead of ".".
func WithDotEnvDir(dir string) Option { return func(o *options) { o.dotenvDir = dir } }

// WithNoDotEnv skips dotenv files.
func WithNoDotEnv() Option { return func(o *options) { o.noDotEnv = true } }

// WithEnvPrefix maps PREFIX_<PATH> environment variables onto fields:
// with "APP", APP_DATABASE_URL sets database.url. An env:"..." tag is
// looked up first.
func WithEnvPrefix(prefix string) Option { return func(o *options) { o.envPrefix = prefix } }

// WithProviders adds providers, merged in the order given.
func WithProviders(p ...Provider) Option {
	return func(o *options) { o.providers = append(o.providers, p...) }
}

// WithContext is the context passed to providers.
func WithContext(ctx context.Context) Option { return func(o *options) { o.ctx = ctx } }

func buildOptions(opts []Option) *options {
	o := &options{dir: "config", dotenvDir: ".", ctx: context.Background()}
	for _, opt := range opts {
		opt(o)
	}
	return o
}
