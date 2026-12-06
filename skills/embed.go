// Package skills embeds the optional /skein agent skill (ADR 0037).
package skills

import _ "embed"

// SkeinSKILL is the Markdown content of skills/skein/SKILL.md.
//
//go:embed skein/SKILL.md
var SkeinSKILL string
