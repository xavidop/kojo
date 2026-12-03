// Package evals embeds the eval fixtures: small repositories with a seeded
// problem, one directory per case under fixtures/<skill>/<case>/, with the
// issues and pull requests a skill reads in case.yaml when it reads the
// forge. `kojo eval <skill>` runs the skill against each in a throwaway
// sandbox and reports pass rate, attempts and cost.
//
// The fixtures are plain shell so they run in any sandbox image.
package evals

import "embed"

// FS holds fixtures/<skill>/<case>/{case.yaml, reference.patch, repo/...},
// and the diff files of the pull requests a case.yaml seeds.
//
//go:embed all:fixtures
var FS embed.FS
