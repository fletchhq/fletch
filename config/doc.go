// Package config loads layered, typed application configuration into a Go
// struct and records where every value came from.
//
// Layers, lowest to highest precedence:
//
//  1. default:"..." struct tags.
//  2. Base YAML in the config dir (default "config"): app.yaml is merged at
//     the root; every other <section>.yaml (or .yml) is mounted under
//     <section>, unless its only top-level key is already <section>.
//     app.yaml is read first, so a section file overrides the same keys.
//  3. The environment overlay: the <env> section of Rails-style files
//     (files whose top-level keys are all environment names, with at least
//     one of default, development, test, production; "default" is the
//     base and "<env>" is merged onto it) and environments/<env>.yaml.
//  4. Encrypted credentials: credentials.yaml.enc, then
//     credentials/<env>.yaml.enc. Every value from them is secret. The
//     key comes from WithMasterKey, else the ResolveKey order, where the
//     FLETCH_MASTER_KEY variables may also be set in dotenv.
//  5. Dotenv files: .env, .env.<env>, .env.local, .env.<env>.local, each
//     overriding the one before. They are read into memory only; the
//     process environment is never changed.
//  6. Providers (WithProviders), in the order given. They sit above dotenv
//     because a remote store such as SSM is the deployed source of truth,
//     and below the OS environment so an operator can still override one
//     value.
//  7. OS environment variables.
//
// Dotenv and OS environment values reach a field only through its env:"NAME"
// tag, or through PREFIX_<PATH> when WithEnvPrefix is set (APP_DATABASE_URL
// for database.url).
//
// YAML string values expand ${VAR}, ${VAR:-default} (used when VAR is
// unset or empty) and ${VAR:?message} (an error when VAR is unset or
// empty) against the OS environment, then dotenv. $$ is a literal $.
//
// The environment name is WithEnv, else FLETCH_ENV, else APP_ENV (OS
// environment first, then .env), else "development". It is used as given.
//
// Struct tags: yaml:"name" (default: the snake_case field name; matching
// is case-insensitive), env:"VAR", default:"value" (comma-separated for
// slices), required:"always|true|prod|nondev", secret:"true". A required
// field is missing when its final value is the zero value. Fields inside a
// nil pointer-to-struct are only filled, and only checked, when some
// source other than a default sets one of them.
//
// Load collects every problem (YAML, credentials, providers,
// interpolation, parsing, missing required fields, and Validate methods)
// into one *ValidationError.
package config
