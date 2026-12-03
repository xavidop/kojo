package sbx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"go.yaml.in/yaml/v3"
)

// sbx asks a person to approve each credential a kit requests and records the
// answer in a bindings file. Without a terminal there is nobody to ask and the
// credential is withheld, so the driver writes the approval itself before it
// creates a sandbox. The file holds service names and hosts, not secrets.

// DefaultBindingsFile is where sbx keeps credential approvals on Linux and
// macOS: ~/.config/sbx/credentials.yaml.
func DefaultBindingsFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("sbx: locate home directory: %w", err)
	}
	return filepath.Join(home, ".config", "sbx", "credentials.yaml"), nil
}

// ensureBindings approves, in the bindings file at path, the API-key use of
// each service on its host. Entries of other services and other fields are
// kept as they are.
func ensureBindings(path string, services []Service) error {
	if len(services) == 0 {
		return nil
	}
	doc := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("sbx: read credential bindings: %w", err)
	default:
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("sbx: credential bindings %s: %w", path, err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	bindings := mapAt(doc, "bindings")
	changed := false
	for _, s := range services {
		apiKey := mapAt(mapAt(bindings, s.Name), "apiKey")
		domains := stringsAt(apiKey, "domains")
		if slices.Contains(domains, s.Host) {
			continue
		}
		apiKey["domains"] = append(domains, s.Host)
		changed = true
	}
	if !changed {
		return nil
	}

	out, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("sbx: encode credential bindings: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("sbx: create bindings directory: %w", err)
	}
	if err := writeFileAtomic(path, out, 0o600); err != nil {
		return fmt.Errorf("sbx: write credential bindings: %w", err)
	}
	return nil
}

// mapAt returns m[key] as a map, creating it (or replacing a value of another
// type) when needed.
func mapAt(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	v := map[string]any{}
	m[key] = v
	return v
}

// stringsAt returns m[key] as a list of strings, dropping other entries.
func stringsAt(m map[string]any, key string) []string {
	list, _ := m[key].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
