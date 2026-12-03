// Package report makes shareable session reports: a read-only, redacted
// page of one session that anyone with its link can open without signing in
// to the dashboard. Pull request descriptions link it so that reviewers
// without a dashboard account (outside contributors, readers of a public
// repository) can follow which step wrote each changed line.
//
// A link is a token the server signs; kōjō stores no token. Which sessions
// may have one is the day-2 object settings/reports, read when a link is
// made and again each time one is opened. What the page leaves out is
// listed in build.go.
package report

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

// Errors of Parse.
var (
	// ErrInvalid is a token that is malformed or was not signed with the
	// server's key.
	ErrInvalid = errors.New("report: the link is not valid")
	// ErrExpired is a token whose expiry has passed. Its claims are
	// returned with it.
	ErrExpired = errors.New("report: the link has expired")
)

const (
	// tokenVersion is the first byte of every token, so the format can
	// change without reading old tokens as new ones.
	tokenVersion = 1
	// macLen is the length of the token's HMAC-SHA256, truncated to 128
	// bits: forging one means guessing 128 bits online.
	macLen = 16
	// maxTokenLen bounds what Parse decodes.
	maxTokenLen = 200
	// maxSessionID bounds the session ID a token carries.
	maxSessionID = 64
	// MaxRevocations bounds how often one session's links can be revoked,
	// so the count a token carries is always read exactly.
	MaxRevocations = 1000
	// keyLabel separates the report key from the cookie key both are
	// derived from.
	keyLabel = "kojo/report-link/v1"
)

// Claims are what a token says.
type Claims struct {
	// Session is the session the report is of.
	Session string
	// Revocations is how many times the session's links had been revoked
	// when the token was made. A token is valid while that number has not
	// changed.
	Revocations int
	// Expires is when the token stops working, to the second.
	Expires time.Time
}

// Signer makes and checks tokens with a key derived from the server's
// session secret. Every replica with the same secret reads every token.
type Signer struct {
	key []byte
}

// NewSigner derives the token key from secret
// (server.auth.session_secret). It returns nil for an empty secret: a key
// that changed at every restart would break every link in every pull
// request.
func NewSigner(secret string) *Signer {
	if secret == "" {
		return nil
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(keyLabel))
	return &Signer{key: mac.Sum(nil)}
}

func (s *Signer) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write(payload)
	return m.Sum(nil)[:macLen]
}

// Mint makes a token: the version, the revocation count, the expiry and
// the session ID, followed by their MAC, in URL-safe base64.
func (s *Signer) Mint(c Claims) string {
	payload := []byte{tokenVersion}
	payload = binary.AppendUvarint(payload, uint64(max(c.Revocations, 0)))
	payload = binary.AppendUvarint(payload, uint64(max(c.Expires.Unix(), 0)))
	payload = append(payload, c.Session...)
	return base64.RawURLEncoding.EncodeToString(append(payload, s.mac(payload)...))
}

// Parse checks a token's MAC and reads its claims. An expired token returns
// its claims with ErrExpired; anything else that does not verify is
// ErrInvalid, with no claims.
func (s *Signer) Parse(token string, now time.Time) (Claims, error) {
	if s == nil || len(token) > maxTokenLen {
		return Claims{}, ErrInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) < 1+1+1+1+macLen {
		return Claims{}, ErrInvalid
	}
	payload, sig := raw[:len(raw)-macLen], raw[len(raw)-macLen:]
	if !hmac.Equal(sig, s.mac(payload)) || payload[0] != tokenVersion {
		return Claims{}, ErrInvalid
	}
	rest := payload[1:]
	revs, n := binary.Uvarint(rest)
	if n <= 0 || revs > MaxRevocations {
		return Claims{}, ErrInvalid
	}
	rest = rest[n:]
	exp, n := binary.Uvarint(rest)
	if n <= 0 || exp > 1<<40 {
		return Claims{}, ErrInvalid
	}
	session := string(rest[n:])
	if !validSessionID(session) {
		return Claims{}, ErrInvalid
	}
	c := Claims{Session: session, Revocations: int(revs), Expires: time.Unix(int64(exp), 0)}
	if !now.Before(c.Expires) {
		return c, ErrExpired
	}
	return c, nil
}

// validSessionID accepts what store.NewID makes, and nothing that would
// need escaping anywhere.
func validSessionID(id string) bool {
	if id == "" || len(id) > maxSessionID {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}
