// Package schemas embeds the JSON Schemas of kōjō's files: kojo.yaml and the
// .factory/ files of a repository. They are generated from the Go structs
// (`make schema`), so they cannot drift from what the loader accepts, and
// they are what editors and the dashboard's Skills studio validate against.
package schemas

import (
	"embed"
	"encoding/json"
	"strings"
)

//go:embed *.json
var files embed.FS

// All returns every schema by name: kojo, skill, goals, kit, factory,
// schedules, config-export.
func All() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	entries, _ := files.ReadDir(".")
	for _, e := range entries {
		if b, err := files.ReadFile(e.Name()); err == nil {
			out[strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".json"), ".schema")] = b
		}
	}
	return out
}
