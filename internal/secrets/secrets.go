// Package secrets seals values kōjō keeps that a reader of the database or
// of a browser's cookies must not be able to use: the tokens an OAuth
// sign-in to an MCP server gives, and the state of a sign-in that a cookie
// carries. The key is kojo.yaml's secrets.key; secrets.previous_keys are
// keys still accepted for reading, so the key can change without losing
// what was sealed under an earlier one.
//
// A sealed value is a random 12-byte nonce followed by AES-256-GCM's
// output, under a key derived from secrets.key with HKDF-SHA256 (info
// "kojo/secrets/v1"). The caller passes additional data that names what the
// value belongs to (AAD), so a value copied to another row does not open
// there, and keeps the key ID Seal returns beside the value, so Open knows
// which key to use.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

// MinKeyBytes is the length New requires of every key.
const MinKeyBytes = 32

const (
	// keyInfo is the HKDF info of the AES-256 key.
	keyInfo = "kojo/secrets/v1"
	// idInfo is the HKDF info of the key ID.
	idInfo = "kojo/secrets/v1/id"
	// idBytes is how much of idInfo's derivation the key ID is.
	idBytes    = 8
	nonceBytes = 12
)

// Errors of Seal and Open. Their texts name no key and no value.
var (
	// ErrNoKey is a keyring without a key: secrets.key is not set.
	ErrNoKey = errors.New("secrets: secrets.key is not set")
	// ErrUnknownKey is a value sealed with a key the keyring does not hold:
	// neither secrets.key nor one of secrets.previous_keys.
	ErrUnknownKey = errors.New("secrets: the value was sealed with a key that is neither secrets.key nor one of secrets.previous_keys")
	// ErrOpen is a value that does not open with its key and additional
	// data: it was changed, cut, or belongs to something else.
	ErrOpen = errors.New("secrets: the sealed value does not open")
)

// Keyring seals with the current key and opens with it or a previous one.
// A nil *Keyring is the keyring of a deployment without secrets.key: Seal
// and Open return ErrNoKey, KeyID is "", and it knows no key. A Keyring
// does not change after New, so goroutines may share one.
type Keyring struct {
	current string
	keys    map[string]cipher.AEAD
}

// New derives the keyring of key and the previous keys. An empty key gives
// nil and no error. A key shorter than MinKeyBytes is an error that gives
// its length, never the key.
func New(key string, previous []string) (*Keyring, error) {
	if key == "" {
		return nil, nil
	}
	id, aead, err := derive(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: the key %w", err)
	}
	k := &Keyring{current: id, keys: map[string]cipher.AEAD{id: aead}}
	for i, p := range previous {
		id, aead, err := derive(p)
		if err != nil {
			return nil, fmt.Errorf("secrets: previous key %d %w", i, err)
		}
		k.keys[id] = aead
	}
	return k, nil
}

// derive returns the key ID and the cipher of key.
func derive(key string) (string, cipher.AEAD, error) {
	if len(key) < MinKeyBytes {
		return "", nil, fmt.Errorf("is %d bytes: it must be at least %d bytes", len(key), MinKeyBytes)
	}
	aesKey, err := hkdf.Key(sha256.New, []byte(key), nil, keyInfo, 32)
	if err != nil {
		return "", nil, fmt.Errorf("cannot be derived: %w", err)
	}
	id, err := hkdf.Key(sha256.New, []byte(key), nil, idInfo, 32)
	if err != nil {
		return "", nil, fmt.Errorf("cannot be derived: %w", err)
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", nil, fmt.Errorf("cannot be used: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", nil, fmt.Errorf("cannot be used: %w", err)
	}
	return hex.EncodeToString(id[:idBytes]), aead, nil
}

// KeyID is the ID of the current key: 16 hex characters, derived from the
// key and giving nothing of it away.
func (k *Keyring) KeyID() string {
	if k == nil {
		return ""
	}
	return k.current
}

// IsCurrent reports whether keyID is the current key's: a value sealed
// under another key the keyring knows is to be sealed again.
func (k *Keyring) IsCurrent(keyID string) bool {
	return k != nil && keyID == k.current
}

// Knows reports whether the keyring can open a value sealed under keyID.
func (k *Keyring) Knows(keyID string) bool {
	if k == nil {
		return false
	}
	_, ok := k.keys[keyID]
	return ok
}

// Seal encrypts plain under the current key with aad as additional data.
// It returns the sealed value (the nonce, then the ciphertext and its tag:
// 12+len(plain)+16 bytes) and the key ID to keep beside it.
func (k *Keyring) Seal(plain, aad []byte) (sealed []byte, keyID string, err error) {
	if k == nil {
		return nil, "", ErrNoKey
	}
	aead := k.keys[k.current]
	nonce := make([]byte, nonceBytes, nonceBytes+len(plain)+aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", fmt.Errorf("secrets: reading a nonce: %w", err)
	}
	return aead.Seal(nonce, nonce, plain, aad), k.current, nil
}

// Open decrypts what Seal returned under keyID, with the same aad.
// ErrUnknownKey is a keyID the keyring does not know; ErrOpen a value that
// does not open with it.
func (k *Keyring) Open(sealed, aad []byte, keyID string) ([]byte, error) {
	if k == nil {
		return nil, ErrNoKey
	}
	aead, ok := k.keys[keyID]
	if !ok {
		return nil, ErrUnknownKey
	}
	if len(sealed) < nonceBytes+aead.Overhead() {
		return nil, ErrOpen
	}
	plain, err := aead.Open(nil, sealed[:nonceBytes], sealed[nonceBytes:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

// AAD joins parts into additional data for Seal and Open: each part as a
// 4-byte big-endian length and its bytes, so no two lists of parts give the
// same bytes ("a", "bc" is not "ab", "c").
func AAD(parts ...string) []byte {
	n := 0
	for _, p := range parts {
		n += 4 + len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = binary.BigEndian.AppendUint32(out, uint32(len(p)))
		out = append(out, p...)
	}
	return out
}
