// Package builtin embeds the official skills: every skill kōjō ships lives in
// this directory, in the public repository, in the same .factory/ format a
// repository uses for its own. They are the last layer of skill resolution
// and are read-only at runtime; "customise" in the dashboard forks one into
// the org scope.
package builtin

import "embed"

// FS holds one directory per built-in skill.
//
//go:embed */SKILL.md */goals.yaml */kit.yaml
var FS embed.FS
