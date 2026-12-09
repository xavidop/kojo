package secrets_test

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/secrets"
)

// Two keys of 64 characters, as `openssl rand -hex 32` writes one, and one
// a byte too short.
const (
	key1  = "3f6c0a9e5b1d7c2e8f4a0b6d1c9e3a7f5b2d8c4e0a6f1b9d3c7e5a2f8b4d0c6e"
	key2  = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	short = "0123456789abcdef0123456789abcde"
)

var plain = []byte("an access token")

func keyring(t *testing.T, key string, previous ...string) *secrets.Keyring {
	t.Helper()
	k, err := secrets.New(key, previous)
	require.NoError(t, err)
	require.NotNil(t, k)
	return k
}

func TestSealOpenRoundTrip(t *testing.T) {
	k := keyring(t, key1)
	aad := secrets.AAD("org", "tracker", "https://mcp.tracker.example/mcp")

	sealed, id, err := k.Seal(plain, aad)
	require.NoError(t, err)
	assert.Equal(t, k.KeyID(), id)
	assert.Len(t, sealed, 12+len(plain)+16, "a 12-byte nonce, the ciphertext and a 16-byte tag")
	assert.NotContains(t, string(sealed), string(plain))

	again, againID, err := k.Seal(plain, aad)
	require.NoError(t, err)
	assert.Equal(t, id, againID)
	assert.NotEqual(t, sealed, again, "every seal has a nonce of its own")

	for _, s := range [][]byte{sealed, again} {
		opened, err := k.Open(s, aad, id)
		require.NoError(t, err)
		assert.Equal(t, plain, opened)
	}
}

// The additional data names what a value belongs to: a value copied to
// another server's row does not open there.
func TestOpenRefusesOtherAAD(t *testing.T) {
	k := keyring(t, key1)
	sealed, id, err := k.Seal(plain, secrets.AAD("org", "tracker", "https://a"))
	require.NoError(t, err)

	_, err = k.Open(sealed, secrets.AAD("org", "crm", "https://a"), id)
	assert.ErrorIs(t, err, secrets.ErrOpen)
	_, err = k.Open(sealed, nil, id)
	assert.ErrorIs(t, err, secrets.ErrOpen)
}

// A value that was changed, cut, or sealed with another key than the one
// its key ID names does not open, and the error says nothing of it.
func TestOpenRefusesATamperedValue(t *testing.T) {
	k := keyring(t, key1)
	aad := secrets.AAD("org", "tracker", "https://a")
	sealed, id, err := k.Seal(plain, aad)
	require.NoError(t, err)

	for name, i := range map[string]int{"nonce": 0, "ciphertext": 12, "tag": len(sealed) - 1} {
		t.Run("a byte of the "+name+" flipped", func(t *testing.T) {
			changed := append([]byte(nil), sealed...)
			changed[i] ^= 1
			_, err := k.Open(changed, aad, id)
			assert.ErrorIs(t, err, secrets.ErrOpen)
		})
	}
	for name, s := range map[string][]byte{
		"cut":           sealed[:len(sealed)-1],
		"nonce and tag": sealed[:12+16-1],
		"empty":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := k.Open(s, aad, id)
			assert.ErrorIs(t, err, secrets.ErrOpen)
		})
	}
	t.Run("another key under this key's ID", func(t *testing.T) {
		other := keyring(t, key2)
		_, err := other.Open(sealed, aad, other.KeyID())
		assert.ErrorIs(t, err, secrets.ErrOpen)
		assert.NotContains(t, err.Error(), key1)
		assert.NotContains(t, err.Error(), key2)
	})
}

// After the key changes, what the old key sealed still opens; what is
// sealed now goes under the new key.
func TestOpenWithAPreviousKey(t *testing.T) {
	aad := secrets.AAD("org", "tracker", "https://a")
	old := keyring(t, key1)
	sealed, id1, err := old.Seal(plain, aad)
	require.NoError(t, err)

	k := keyring(t, key2, key1)
	opened, err := k.Open(sealed, aad, id1)
	require.NoError(t, err)
	assert.Equal(t, plain, opened)
	assert.False(t, k.IsCurrent(id1))
	assert.True(t, k.Knows(id1))
	assert.True(t, k.IsCurrent(k.KeyID()))
	assert.True(t, k.Knows(k.KeyID()))

	resealed, id2, err := k.Seal(opened, aad)
	require.NoError(t, err)
	assert.Equal(t, k.KeyID(), id2)
	assert.NotEqual(t, id1, id2)
	_, err = old.Open(resealed, aad, id2)
	assert.ErrorIs(t, err, secrets.ErrUnknownKey, "the old keyring does not know the new key")
}

func TestOpenUnknownKey(t *testing.T) {
	aad := secrets.AAD("org", "tracker", "https://a")
	other := keyring(t, key2)
	sealed, id2, err := other.Seal(plain, aad)
	require.NoError(t, err)

	k := keyring(t, key1)
	assert.False(t, k.Knows(id2))
	_, err = k.Open(sealed, aad, id2)
	assert.ErrorIs(t, err, secrets.ErrUnknownKey)
	_, err = k.Open(sealed, aad, "")
	assert.ErrorIs(t, err, secrets.ErrUnknownKey)
}

// Without secrets.key there is no keyring, and every method of the nil
// keyring answers as one that holds no key.
func TestNilKeyring(t *testing.T) {
	k, err := secrets.New("", nil)
	require.NoError(t, err)
	assert.Nil(t, k)

	var none *secrets.Keyring
	sealed, id, err := none.Seal(plain, nil)
	assert.ErrorIs(t, err, secrets.ErrNoKey)
	assert.Nil(t, sealed)
	assert.Empty(t, id)
	_, err = none.Open([]byte("anything sealed before"), nil, "0123456789abcdef")
	assert.ErrorIs(t, err, secrets.ErrNoKey)
	assert.Empty(t, none.KeyID())
	assert.False(t, none.IsCurrent(""))
	assert.False(t, none.Knows(""))
}

// One keyring serves every request of a server at once (run with -race).
func TestKeyringIsShared(t *testing.T) {
	k := keyring(t, key2, key1)
	aad := secrets.AAD("org", "tracker", "https://a")
	old, id1, err := keyring(t, key1).Seal(plain, aad)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				sealed, id, err := k.Seal(plain, aad)
				assert.NoError(t, err)
				opened, err := k.Open(sealed, aad, id)
				assert.NoError(t, err)
				assert.Equal(t, plain, opened)
				opened, err = k.Open(old, aad, id1)
				assert.NoError(t, err)
				assert.Equal(t, plain, opened)
			}
		})
	}
	wg.Wait()
}

func TestNewRefusesAShortKey(t *testing.T) {
	_, err := secrets.New(short, nil)
	require.ErrorContains(t, err, "at least 32 bytes")
	assert.ErrorContains(t, err, "31 bytes")
	assert.NotContains(t, err.Error(), short)

	_, err = secrets.New(key1, []string{short})
	require.ErrorContains(t, err, "at least 32 bytes")
	assert.NotContains(t, err.Error(), short)
	assert.NotContains(t, err.Error(), key1)

	_, err = secrets.New(short+"f", nil)
	assert.NoError(t, err, "32 bytes is enough")
}

func TestAADIsUnambiguous(t *testing.T) {
	assert.NotEqual(t, secrets.AAD("a", "bc"), secrets.AAD("ab", "c"))
	assert.NotEqual(t, secrets.AAD("a"), secrets.AAD("a", ""))
	assert.Equal(t, []byte{0, 0, 0, 1, 'a', 0, 0, 0, 2, 'b', 'c'}, secrets.AAD("a", "bc"),
		"each part is a 4-byte big-endian length and its bytes")
}

// The key ID is stored beside every sealed value: it names the key without
// giving anything of it away.
func TestKeyIDIsNotTheKey(t *testing.T) {
	id := keyring(t, key1).KeyID()
	assert.Regexp(t, `^[0-9a-f]{16}$`, id)
	assert.Equal(t, id, keyring(t, key1).KeyID(), "the same key has the same ID")
	assert.Equal(t, id, keyring(t, key1, key2).KeyID(), "previous keys do not change it")
	assert.NotEqual(t, id, keyring(t, key2).KeyID())
	assert.NotContains(t, hex.EncodeToString([]byte(key1)), id)
	assert.NotContains(t, key1, id)
}

// What is in Postgres was sealed under these derivations, so they never
// change: the AES-256 key is HKDF-SHA256 of the key with info
// "kojo/secrets/v1", the key ID the first 8 bytes of the same with info
// "kojo/secrets/v1/id".
func TestSealedValuesOpenWithTheDerivedKey(t *testing.T) {
	derive := func(info string) []byte {
		out, err := hkdf.Key(sha256.New, []byte(key1), nil, info, 32)
		require.NoError(t, err)
		return out
	}
	k := keyring(t, key1)
	assert.Equal(t, hex.EncodeToString(derive("kojo/secrets/v1/id")[:8]), k.KeyID())
	// Worked out apart from Go's HKDF, so a change of the derivation fails
	// here even if the test's own derivation changed with it.
	assert.Equal(t, "80d5c1efaed6e473", k.KeyID(), "key1's ID, as rows sealed under it carry it")

	aad := secrets.AAD("org", "tracker", "https://a")
	sealed, _, err := k.Seal(plain, aad)
	require.NoError(t, err)
	block, err := aes.NewCipher(derive("kojo/secrets/v1"))
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	opened, err := gcm.Open(nil, sealed[:12], sealed[12:], aad)
	require.NoError(t, err)
	assert.Equal(t, plain, opened)
}
