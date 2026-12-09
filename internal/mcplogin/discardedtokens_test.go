package mcplogin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// The tokens a sign-in got but could not store (the row was deleted, or
// its pending part cleared, while the code was exchanged) are revoked, as
// a Disconnect revokes a login's, and the revocation is audited by kojo:
// the grant does not stay live at the provider with nobody holding it. A
// login in use keeps its own tokens.
func TestTokensASignInCouldNotStoreAreRevoked(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		connected bool
		meanwhile func(e *connectEnv)
	}{
		{"the row is deleted", false, func(e *connectEnv) {
			_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
			require.NoError(t, err)
		}},
		{"the pending part is cleared", true, func(e *connectEnv) {
			_, err := e.st.Store.UpdateMCPLogin(ctx, store.ScopeOrg, "tracker", func(l *store.MCPLogin) error {
				l.Pending, l.PendingKeyID = nil, ""
				return nil
			})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			var inUse sealedLogin
			if tc.connected {
				e.connect(t)
				inUse = e.sealed(t, e.row(t))
			}
			s := e.begin(t)
			q := e.approve(t, s)
			from := len(e.fake.Seen())
			e.st.setUpdate(onCall(2, func() { tc.meanwhile(e) }))
			assert.Equal(t, ResultState, e.finish(s, q, ana).Result)

			got := e.revocations(from)
			require.Len(t, got, 2, "the refresh token, then the access token the exchange gave")
			assert.Equal(t, "refresh_token", got[0].Form.Get("token_type_hint"))
			assert.Equal(t, "access_token", got[1].Form.Get("token_type_hint"))
			for _, r := range got {
				assert.NotEmpty(t, r.Form.Get("token"))
				assert.NotEqual(t, inUse.AccessToken, r.Form.Get("token"))
				assert.NotEqual(t, inUse.RefreshToken, r.Form.Get("token"))
			}
			if tc.connected {
				e.works(t, "the login in use")
			}

			entries, err := e.st.ListAudit(ctx, store.AuditFilter{Action: "mcp.login.discard"})
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, "kojo", entries[0].Actor)
			assert.Equal(t, "org/tracker", entries[0].Target)
			var detail map[string]any
			require.NoError(t, json.Unmarshal(entries[0].Detail, &detail))
			assert.Equal(t, map[string]any{"scope": "org", "server": "tracker", "issuer": e.fake.Issuer, "revoked": true}, detail)
			e.noSecretIn(t, "the audit entry", entries[0].Detail)
		})
	}
}

// A sign-in that cannot be stored and whose provider has no revocation
// endpoint revokes nothing, and the audit entry says so.
func TestTokensASignInCouldNotStoreWithoutARevocationEndpoint(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{NoRevocation: true}, config.MCPOAuth{}, Deps{})
	s := e.begin(t)
	q := e.approve(t, s)
	from := len(e.fake.Seen())
	e.st.setUpdate(onCall(2, func() {
		_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
	}))
	assert.Equal(t, ResultState, e.finish(s, q, ana).Result)
	assert.Empty(t, e.revocations(from))
	entries, err := e.st.ListAudit(ctx, store.AuditFilter{Action: "mcp.login.discard"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Contains(t, string(entries[0].Detail), `"revoked":false`)
}
