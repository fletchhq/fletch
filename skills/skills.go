// Package skills holds Fletch's agent skills as Markdown. They ship with the
// module, so the copy in the module cache always matches the version an app
// pins, and the fletch CLI embeds the same files for `fletch ax sync`.
//
// fletch/ is one installable skill: fletch/SKILL.md routes to the topic
// skills under fletch/topics/<name>/SKILL.md, which `fletch ax sync` also
// writes into an app as .agents/skills/<name>/SKILL.md.
package skills

import "embed"

// FS holds the fletch skill directory.
//
//go:embed fletch
var FS embed.FS
