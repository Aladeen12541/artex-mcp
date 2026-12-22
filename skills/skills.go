// Package skills embeds the agent skills that ship with artex-mcp. Each
// subdirectory is one skill in the Agent Skills layout (a SKILL.md with YAML
// frontmatter plus optional references/). internal/skillpack installs and
// exports them; the Markdown is the source of truth and is read by agents.
package skills

import "embed"

// Files holds the skill directories. Only artex exists today. Files whose
// names start with "." or "_" are not embedded (go:embed's default), so an
// editor's swap file cannot ship by accident.
//
//go:embed artex
var Files embed.FS
