package mcplogin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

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

// stuckAudit is a store whose AppendAudit of mcp.login.discard answers
// only when its context ends, or when the test lets it go.
type stuckAudit struct {
	*hookStore
	release chan struct{}
}

func (s *stuckAudit) AppendAudit(ctx context.Context, a store.AuditEntry) error {
	if a.Action != "mcp.login.discard" {
		return s.hookStore.AppendAudit(ctx, a)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.release:
		return s.hookStore.AppendAudit(ctx, a)
	}
}

// The audit entry of discarded tokens is written on a bounded context: a
// store that does not answer it holds the callback for the flow's timeout
// and no longer.
func TestADiscardsAuditEntryIsBounded(t *testing.T) {
	ctx := context.Background()
	e := newConnect(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
	s := e.begin(t)
	q := e.approve(t, s)
	e.st.setUpdate(onCall(2, func() {
		_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
	}))
	stuck := &stuckAudit{hookStore: e.st, release: make(chan struct{})}
	t.Cleanup(func() { close(stuck.release) })
	e.r.d.Store = stuck
	e.r.timeout = time.Second

	done := make(chan Finished, 1)
	go func() { done <- e.finish(s, q, ana) }()
	select {
	case f := <-done:
		assert.Equal(t, ResultState, f.Result)
	case <-time.After(10 * time.Second):
		t.Fatal("the callback waited on the audit entry past the flow's timeout")
	}
	assert.Contains(t, e.log.String(), "mcp login: the audit entry could not be written")
}

// The tokens of a sign-in that could not be stored are revoked with the
// client certificate the server's entry names, as every other request of
// the flow to the server's own origin is: here the authorization server
// is on that origin and asks for a certificate.
func TestDiscardedTokensAreRevokedWithTheEntrysCertificate(t *testing.T) {
	ctx := context.Background()
	certFile, keyFile := clientCertFiles(t)
	creds := map[string]config.NamedCredential{}
	e := newConnect(t, mcplogintest.Options{MCPWantsClientCert: true}, config.MCPOAuth{}, Deps{Credentials: creds})
	creds["internal"] = config.NamedCredential{Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile,
		Hosts: []string{hostOf(t, e.fake.URL)}}
	srv := e.srv()
	srv.ClientCert = "internal"
	e.setEntry(srv)

	s := e.begin(t)
	q := e.approve(t, s)
	from := len(e.fake.Seen())
	e.st.setUpdate(onCall(2, func() {
		_, err := e.st.DeleteMCPLogin(ctx, store.ScopeOrg, "tracker")
		require.NoError(t, err)
	}))
	assert.Equal(t, ResultState, e.finish(s, q, ana).Result)

	got := e.revocations(from)
	require.Len(t, got, 2, "the refresh token, then the access token")
	for _, r := range got {
		assert.True(t, r.ClientCert, "the revocation presented the entry's certificate")
	}
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint == "token" {
			assert.True(t, r.ClientCert, "as the code's exchange did")
		}
	}
}

// A Disconnect while a sign-in's code is exchanged ends that sign-in,
// unless a newer sign-in with the same client began before its tokens came
// back: the row then holds that client's attempt again (holds), so the
// older sign-in's login is stored and nothing is revoked. A dynamic
// registration goes with the deleted row, so the newer sign-in registers
// another client and the older one's tokens are discarded.
func TestASignInBegunAfterADisconnectWithTheSameClientKeepsTheOlderOne(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		o      mcplogintest.Options
		oauth  config.MCPOAuth
		stored bool
	}{
		{"a client_id", mcplogintest.Options{PublicClients: []string{"kojo-public"}}, config.MCPOAuth{ClientID: "kojo-public"}, true},
		{"a dynamic registration", mcplogintest.Options{}, config.MCPOAuth{Registration: config.RegistrationDynamic}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnect(t, tc.o, tc.oauth, Deps{})
			s := e.begin(t)
			q := e.approve(t, s)
			from := len(e.fake.Seen())
			e.st.setUpdate(onCall(2, func() {
				_, err := e.r.Disconnect(ctx, store.ScopeOrg, "tracker", "ana@acme.test")
				require.NoError(t, err)
				e.begin(t)
			}))
			got := e.finish(s, q, ana).Result
			if !tc.stored {
				assert.Equal(t, ResultState, got)
				assert.Len(t, e.revocations(from), 2, "the older sign-in's tokens are revoked")
				assert.NotEqual(t, store.MCPLoginConnected, e.row(t).Status)
				return
			}
			assert.Equal(t, ResultConnected, got)
			assert.Empty(t, e.revocations(from))
			assert.Equal(t, store.MCPLoginConnected, e.row(t).Status, "the older sign-in's login is stored")
		})
	}
}
