package mcplogin

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// recorder is a listener on the loopback that takes every connection and
// closes it at once, counting them: an address a test makes sure nothing
// is sent to. It speaks no TLS, so a request sent there fails, and is
// counted all the same.
type recorder struct {
	ln       net.Listener
	accepted atomic.Int64
}

func newRecorder(t *testing.T) *recorder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rec := &recorder{ln: ln}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			rec.accepted.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return rec
}

// url is an https address on the recorder.
func (r *recorder) url(path string) string { return "https://" + r.ln.Addr().String() + path }

// otherRegistration is a kind of registration an entry that leaves it to
// auto also matches.
func otherRegistration(reg string) string {
	if reg == store.MCPRegDynamic {
		return store.MCPRegDocument
	}
	return store.MCPRegDynamic
}

// tokenRequests counts the token endpoint's requests from the nth on.
func (e *connectEnv) tokenRequests(from int) int {
	n := 0
	for _, r := range e.fake.Seen()[from:] {
		if r.Endpoint == "token" {
			n++
		}
	}
	return n
}

// A row whose columns were edited outside kōjō does not open: the issuer,
// the client, its registration and the token and revocation endpoints are
// bound to the sealed part with the scope, the server and the address, so
// an edit gets no secret sent to a new place or used in a new way. The
// dial is not connected, with the note and the warning of a sealed part
// that does not open, and nothing is sent: no request to the edited
// address, no token request, no request with a token.
func TestAnEditedLoginDoesNotOpen(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		edit func(l *store.MCPLogin, rec *recorder)
	}{
		{"the token endpoint", func(l *store.MCPLogin, rec *recorder) { l.TokenEndpoint = rec.url("/token") }},
		// Nothing sends to it yet: Disconnect will revoke the tokens there.
		{"the revocation endpoint", func(l *store.MCPLogin, rec *recorder) { l.RevocationEndpoint = rec.url("/revoke") }},
		{"the issuer", func(l *store.MCPLogin, _ *recorder) { l.Issuer = "https://auth.other.example" }},
		{"the client ID", func(l *store.MCPLogin, _ *recorder) { l.ClientID = "another-client" }},
		{"the registration", func(l *store.MCPLogin, _ *recorder) { l.Registration = otherRegistration(l.Registration) }},
	} {
		for _, due := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, due %t", tc.name, due), func(t *testing.T) {
				e, refreshed := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
				rec := newRecorder(t)
				if due {
					e.pastExpiry(t)
				}
				e.setRow(t, func(l *store.MCPLogin) { tc.edit(l, rec) })
				from := len(e.fake.Seen())
				_, _, err := e.dial(ctx, t)
				require.Error(t, err)
				assert.Equal(t, NotConnected, KindOf(err))
				assert.Equal(t, notConnected, err.Error())
				assert.Contains(t, e.log.String(), "the login's sealed part does not open")
				assert.Zero(t, rec.accepted.Load(), "nothing is sent to the edited address")
				for _, r := range e.fake.Seen()[from:] {
					assert.Empty(t, r.Header.Get("Authorization"), "no request carries a token")
					assert.NotEqual(t, "token", r.Endpoint, "no token is asked for")
				}
				assert.Empty(t, refreshed.list())
			})
		}
	}
}

// A token endpoint edited while a connection is open gets nothing either:
// the refresh that a due token or a 401 starts opens the row again, finds
// that it does not open, and asks nobody. The next dial is not connected.
func TestAnEditedTokenEndpointIsNotRefreshedAt(t *testing.T) {
	ctx := context.Background()
	for _, when := range []string{"a due token", "a 401"} {
		t.Run(when, func(t *testing.T) {
			e, refreshed := newRefresh(t, mcplogintest.Options{}, config.MCPOAuth{}, Deps{})
			rec := newRecorder(t)
			c, _ := e.works(t, "the dial before the edit")
			e.setRow(t, func(l *store.MCPLogin) { l.TokenEndpoint = rec.url("/token") })
			if when == "a due token" {
				e.pastExpiry(t)
			} else {
				e.fake.ExpireAll()
			}
			from := len(e.fake.Seen())
			_, err := c.Call(ctx, "whoami", nil)
			require.Error(t, err)
			if when == "a due token" {
				assert.Equal(t, NotConnected, KindOf(err), "the request is not sent")
			} else {
				var se *mcpclient.StatusError
				require.ErrorAs(t, err, &se, "the 401 stays the answer")
				assert.Equal(t, http.StatusUnauthorized, se.Code)
			}
			assert.Contains(t, e.log.String(), "the login's sealed part does not open")
			assert.Zero(t, rec.accepted.Load(), "nothing is sent to the edited address")
			assert.Zero(t, e.tokenRequests(from), "no token is asked for")
			assert.Empty(t, refreshed.list())

			_, _, err = e.dial(ctx, t)
			require.Error(t, err)
			assert.Equal(t, NotConnected, KindOf(err))
			assert.Equal(t, notConnected, err.Error())
			assert.Zero(t, rec.accepted.Load())
		})
	}
}
