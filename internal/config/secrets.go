package config

import (
	"fmt"

	"github.com/xavidop/kojo/internal/secrets"
)

// Secrets is the key kōjō seals stored secrets with: the tokens an OAuth
// sign-in to an MCP server gives. Only that sign-in needs it.
type Secrets struct {
	// Key is at least 32 bytes, such as the output of `openssl rand -hex 32`,
	// usually "${KOJO_SECRETS_KEY}". It is a key of its own, not derived from
	// server.auth.session_secret, so that changing the session secret signs
	// people out without disconnecting MCP servers.
	Key string `yaml:"key,omitempty" json:"key,omitempty"`
	// PreviousKeys are earlier values of key, still accepted for reading
	// what was sealed with them. Each is at least 32 bytes and differs from
	// key, which they need.
	PreviousKeys []string `yaml:"previous_keys,omitempty" json:"previous_keys,omitempty"`
}

// validateSecrets checks the secrets section. An error gives a key's length,
// never the key.
func (b *Boot) validateSecrets() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	s := b.Secrets
	if s.Key != "" && len(s.Key) < secrets.MinKeyBytes {
		bad("secrets.key is %d bytes: it must be at least %d bytes, such as the output of `openssl rand -hex 32`", len(s.Key), secrets.MinKeyBytes)
	}
	if s.Key == "" && len(s.PreviousKeys) > 0 {
		bad("secrets.previous_keys needs secrets.key: previous keys are only read beside a current one")
	}
	for i, p := range s.PreviousKeys {
		switch {
		case s.Key != "" && p == s.Key:
			bad("secrets.previous_keys[%d] is secrets.key itself", i)
		case len(p) < secrets.MinKeyBytes:
			bad("secrets.previous_keys[%d] is %d bytes: it must be at least %d bytes", i, len(p), secrets.MinKeyBytes)
		}
	}
	return errs
}
