package report

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokens(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	s := NewSigner("a-session-secret")
	require.NotNil(t, s)
	c := Claims{Session: "ses_01jx3k9q2b7c5d8e0f1g2h3j4k", Revocations: 2, Expires: now.Add(30 * 24 * time.Hour)}
	tok := s.Mint(c)

	t.Run("a token reads back what was put in it", func(t *testing.T) {
		t.Parallel()
		got, err := s.Parse(tok, now)
		require.NoError(t, err)
		assert.Equal(t, c.Session, got.Session)
		assert.Equal(t, 2, got.Revocations)
		assert.True(t, c.Expires.Equal(got.Expires))
		assert.Less(t, len(tok), 100, "short enough for many links in one description")
		assert.NotContains(t, tok, "=", "URL-safe, unpadded")
		assert.Equal(t, base64.RawURLEncoding.EncodeToString(mustDecode(t, tok)), tok)
	})

	t.Run("another server with the same secret reads it", func(t *testing.T) {
		t.Parallel()
		_, err := NewSigner("a-session-secret").Parse(tok, now)
		assert.NoError(t, err)
	})

	t.Run("another secret does not", func(t *testing.T) {
		t.Parallel()
		_, err := NewSigner("another-secret").Parse(tok, now)
		assert.ErrorIs(t, err, ErrInvalid)
	})

	t.Run("every changed byte is refused", func(t *testing.T) {
		t.Parallel()
		raw := mustDecode(t, tok)
		for i := range raw {
			changed := append([]byte(nil), raw...)
			changed[i] ^= 0x01
			_, err := s.Parse(base64.RawURLEncoding.EncodeToString(changed), now)
			assert.ErrorIs(t, err, ErrInvalid, "byte %d", i)
		}
	})

	t.Run("a token for another session cannot be made from this one", func(t *testing.T) {
		t.Parallel()
		raw := mustDecode(t, tok)
		// The session ID sits between the expiry and the MAC.
		forged := strings.Replace(string(raw), "ses_01jx", "ses_02jx", 1)
		_, err := s.Parse(base64.RawURLEncoding.EncodeToString([]byte(forged)), now)
		assert.ErrorIs(t, err, ErrInvalid)
	})

	t.Run("expiry", func(t *testing.T) {
		t.Parallel()
		got, err := s.Parse(tok, c.Expires.Add(-time.Second))
		assert.NoError(t, err, "valid until its last second")
		assert.Equal(t, c.Session, got.Session)
		got, err = s.Parse(tok, c.Expires)
		assert.ErrorIs(t, err, ErrExpired)
		assert.Equal(t, c.Session, got.Session, "an expired token still says whose it was")
	})

	t.Run("malformed tokens", func(t *testing.T) {
		t.Parallel()
		for name, bad := range map[string]string{
			"empty":       "",
			"not base64":  "not a token!",
			"too short":   base64.RawURLEncoding.EncodeToString([]byte("abc")),
			"too long":    strings.Repeat("A", maxTokenLen+1),
			"padded":      tok + "==",
			"with a path": tok + "/x",
		} {
			_, err := s.Parse(bad, now)
			assert.ErrorIs(t, err, ErrInvalid, name)
		}
		// Correctly signed, but not what Mint makes.
		for name, cl := range map[string]Claims{
			"a session ID that needs escaping": {Session: `ses_1"><script>`, Expires: c.Expires},
			"no session":                       {Session: "", Expires: c.Expires},
			"too many revocations":             {Session: "ses_1", Revocations: MaxRevocations + 1, Expires: c.Expires},
		} {
			_, err := s.Parse(s.Mint(cl), now)
			assert.ErrorIs(t, err, ErrInvalid, name)
		}
	})

	t.Run("no secret, no signer", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, NewSigner(""))
		var none *Signer
		_, err := none.Parse(tok, now)
		assert.ErrorIs(t, err, ErrInvalid)
	})

	t.Run("the key is derived, not the secret itself", func(t *testing.T) {
		t.Parallel()
		assert.NotEqual(t, []byte("a-session-secret"), s.key)
		assert.Len(t, s.key, 32)
	})
}

func mustDecode(t *testing.T, tok string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	require.NoError(t, err)
	return raw
}
