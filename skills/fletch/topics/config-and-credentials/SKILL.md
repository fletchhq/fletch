---
name: config-and-credentials
description: "Use when adding a setting, reading config, handling a secret, or changing an environment."
---

# Config and credentials

Read when a change adds a setting or a secret, or reads config.

## Rules

- Settings live in a typed struct in `config/` loaded with `config.Load[T]`; values come from `config/*.yaml`, `config/environments/<env>.yaml`, encrypted credentials, `.env`, and the environment, each layer over the last.
- Secrets go in encrypted credentials (`fletch credentials init|edit|show`) or the environment, typed as `config.Secret`; never in YAML or code. Commit `config/credentials.yaml.enc`, never `config/master.key`.
- `fletch config show` prints each value with its source (secrets masked); `fletch config check --json` validates the YAML, interpolation, and credentials; `fletch check` reports W06xx for config it cannot load.
- `fletch config env-example --write` refreshes `.env.example` after adding a setting.

## Tools

- `fletch inspect ax_inspect --json`, or ax_inspect (MCP server "fletch")
- `fletch inspect check --json`, or check (MCP server "fletch")

## Docs

- `fletch docs show config`

## Done when

- [ ] Every secret is a `config.Secret` from credentials or the environment.
- [ ] `fletch config check --json` passes and `.env.example` is refreshed.
