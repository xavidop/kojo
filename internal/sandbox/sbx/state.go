package sbx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// state is what the driver remembers about one sandbox between calls and
// between processes. sbx has no place for it, so it lives in a JSON file under
// <KitsDir>/.state. It never holds a secret.
type state struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	Skill     string `json:"skill,omitempty"`
	// Kit is the name of the kit directory the sandbox was created from.
	Kit       string            `json:"kit,omitempty"`
	Workspace string            `json:"workspace"`
	Env       map[string]string `json:"env,omitempty"`
	// KitAllow is the allowlist baked into the kit. It cannot change.
	KitAllow []string `json:"kit_allow,omitempty"`
	// ExtraAllow and Denied are the sandbox-scoped rules ApplyPolicy added
	// on top of the kit: hosts allowed beyond it, and kit hosts taken away.
	ExtraAllow []string `json:"extra_allow,omitempty"`
	Denied     []string `json:"denied,omitempty"`
	// Services are the credential routes baked into the kit.
	Services []Service `json:"services,omitempty"`
	// Secrets are the services that currently have a stored value.
	Secrets []string `json:"secrets,omitempty"`
	// ReadOnly holds, per host of a read-only credential, the IDs of the
	// sandbox-scoped deny rules that keep the credential off writes
	// (readOnlyRules), in the order of those rules. A host with fewer IDs
	// than there are rules was interrupted after that many.
	ReadOnly map[string][]string `json:"read_only,omitempty"`
	// ReadOnlyRules names, per host, the rule set the IDs in ReadOnly come
	// from (rulesFingerprint). When the current set differs (a release
	// changed the rules, or the host changed kind), the host's IDs move to
	// ReadOnlyRetired and the current rules are added.
	ReadOnlyRules map[string]string `json:"read_only_rules,omitempty"`
	// ReadOnlyRetired holds the IDs of rules from an earlier set, removed
	// once the current set is complete.
	ReadOnlyRetired map[string][]string `json:"read_only_retired,omitempty"`
	// Credentials are the names the sandbox has placeholders for.
	Credentials []string  `json:"credentials,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	// ExpiresAt is zero for a sandbox without a TTL.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// stateStore reads and writes state files.
type stateStore struct {
	dir string
}

func (s stateStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

// load returns the state of id, or false when there is none.
func (s stateStore) load(id string) (state, bool, error) {
	data, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, false, nil
	}
	if err != nil {
		return state{}, false, fmt.Errorf("sbx: read sandbox state: %w", err)
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return state{}, false, fmt.Errorf("sbx: sandbox state %s: %w", s.path(id), err)
	}
	return st, true, nil
}

func (s stateStore) save(st state) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("sbx: create state directory: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("sbx: encode sandbox state: %w", err)
	}
	if err := writeFileAtomic(s.path(st.ID), data, 0o600); err != nil {
		return fmt.Errorf("sbx: write sandbox state: %w", err)
	}
	return nil
}

func (s stateStore) remove(id string) error {
	err := os.Remove(s.path(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sbx: remove sandbox state: %w", err)
	}
	return nil
}

// list returns every stored state.
func (s stateStore) list() ([]state, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sbx: list sandbox state: %w", err)
	}
	var out []state
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		st, found, err := s.load(id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, st)
		}
	}
	return out, nil
}
