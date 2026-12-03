package tracker

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// ValidHMAC reports whether sig is the lowercase or uppercase hex HMAC-SHA256
// of body under secret: how Linear, Jira and Asana sign their webhooks. The
// comparison takes the same time whatever sig holds.
func ValidHMAC(secret string, body []byte, sig string) bool {
	if secret == "" {
		return false
	}
	got, err := hex.DecodeString(strings.TrimSpace(sig))
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hmac.Equal(m.Sum(nil), got)
}

// SignHMAC is the hex HMAC-SHA256 of body under secret. Tests sign the
// deliveries they send with it.
func SignHMAC(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}
