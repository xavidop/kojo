package teams

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestAcceptsAValidToken(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))

	rr := b.deliver(personalMessage("1", "hello"))

	assert.Equal(t, http.StatusOK, rr.Code)
	messages, _ := b.rec.got()
	require.Len(t, messages, 1)
	assert.Equal(t, "hello", messages[0].Text)
}

func TestRejectsBadTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		token  tokenOptions
		status int
		reason string // part of the logged reason
	}{
		{"no Authorization header", tokenOptions{noBearer: true}, http.StatusUnauthorized, "no bearer token"},
		{"not a token", tokenOptions{raw: "not-a-jwt"}, http.StatusUnauthorized, "malformed"},
		{"wrong audience", tokenOptions{claims: func(c jwt.MapClaims) { c["aud"] = "11111111-2222-3333-4444-555555555555" }}, http.StatusUnauthorized, "audience"},
		{"no audience", tokenOptions{claims: func(c jwt.MapClaims) { delete(c, "aud") }}, http.StatusUnauthorized, "audience"},
		{"a second audience", tokenOptions{claims: func(c jwt.MapClaims) { c["aud"] = []string{testAppID, "someone-else"} }}, http.StatusUnauthorized, "audience"},
		{"wrong issuer", tokenOptions{claims: func(c jwt.MapClaims) { c["iss"] = "https://login.example.com" }}, http.StatusUnauthorized, "issuer"},
		{"no issuer", tokenOptions{claims: func(c jwt.MapClaims) { delete(c, "iss") }}, http.StatusUnauthorized, "iss claim"},
		{"expired", tokenOptions{claims: func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-6 * time.Minute).Unix() }}, http.StatusUnauthorized, "expired"},
		{"no expiry", tokenOptions{claims: func(c jwt.MapClaims) { delete(c, "exp") }}, http.StatusUnauthorized, "exp"},
		{"not valid yet", tokenOptions{claims: func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(6 * time.Minute).Unix() }}, http.StatusUnauthorized, "not valid yet"},
		{"signed with another key under a published key ID", tokenOptions{key: keyRogue()}, http.StatusUnauthorized, "verification error"},
		{"signed with a key that is not published", tokenOptions{key: keyRogue(), kid: "rogue"}, http.StatusUnauthorized, "does not publish"},
		{"no key ID", tokenOptions{kid: " "}, http.StatusUnauthorized, "does not publish"},
		{"HMAC instead of RSA", tokenOptions{method: jwt.SigningMethodHS256, hmacKey: []byte("guess")}, http.StatusUnauthorized, "signing method"},
		{"unsigned", tokenOptions{raw: unsignedToken()}, http.StatusUnauthorized, "signing method"},
		{"no service URL claim", tokenOptions{claims: func(c jwt.MapClaims) { delete(c, "serviceurl") }}, http.StatusUnauthorized, "serviceurl"},
		{"a service URL other than the activity's", tokenOptions{claims: func(c jwt.MapClaims) { c["serviceurl"] = "https://smba.trafficmanager.net/emea/" }}, http.StatusForbidden, "service URL"},
		{"two service URL claims that disagree", tokenOptions{claims: func(c jwt.MapClaims) { c["serviceUrl"] = "https://evil.example/" }}, http.StatusUnauthorized, "serviceurl"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newBot(t, newWorld(t))

			rr := b.deliver(personalMessage("1", "hello"), tt.token)

			assert.Equal(t, tt.status, rr.Code)
			messages, actions := b.rec.got()
			assert.Empty(t, messages)
			assert.Empty(t, actions)
			assert.Contains(t, b.logs.String(), tt.reason)
			assert.Empty(t, b.world.sentCalls(), "nothing is called for a request that was refused")
		})
	}
}

// unsignedToken is a token with alg none.
func unsignedToken() string {
	token := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"iss": testIssuer, "aud": testAppID, "serviceurl": "https://smba.trafficmanager.net/teams/", "exp": time.Now().Add(time.Hour).Unix(),
	})
	token.Header["kid"] = "key-one"
	s, _ := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
	return s
}

func TestAcceptsTokensWithinTheClockSkew(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))

	late := b.deliver(personalMessage("1", "late"), tokenOptions{claims: func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-4 * time.Minute).Unix() }})
	early := b.deliver(personalMessage("2", "early"), tokenOptions{claims: func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(4 * time.Minute).Unix() }})

	assert.Equal(t, http.StatusOK, late.Code)
	assert.Equal(t, http.StatusOK, early.Code)
}

func TestAudienceIgnoresCase(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t), func(c *config.Teams) { c.AppID = strings.ToUpper(testAppID) })

	rr := b.deliver(personalMessage("1", "hello"))

	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestServiceURLClaimMayBeSpelledEitherWay(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))

	rr := b.deliver(personalMessage("1", "hello"), tokenOptions{claims: func(c jwt.MapClaims) {
		c["serviceUrl"] = strings.TrimRight(c["serviceurl"].(string), "/")
		delete(c, "serviceurl")
	}})

	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestRejectsActivitiesTheTokenDoesNotCover(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(w *world, act map[string]any)
		reason string
	}{
		{"another channel", func(_ *world, act map[string]any) { act["channelId"] = "webchat" }, "comes from channel"},
		{"no channel", func(_ *world, act map[string]any) { delete(act, "channelId") }, "comes from channel"},
		{"a key that does not endorse Teams", func(w *world, _ map[string]any) {
			w.set(func(w *world) { w.keys[0].endorsements = []string{"webchat", "directline"} })
		}, "endorse"},
		{"a key without endorsements", func(w *world, _ map[string]any) {
			w.set(func(w *world) { w.keys[0].endorsements = nil })
		}, "endorse"},
		{"another tenant", func(_ *world, act map[string]any) {
			act["channelData"] = map[string]any{"tenant": map[string]any{"id": "99999999-0000-0000-0000-000000000000"}}
			act["conversation"].(map[string]any)["tenantId"] = "99999999-0000-0000-0000-000000000000"
		}, "tenant"},
		{"no tenant", func(_ *world, act map[string]any) {
			delete(act, "channelData")
			delete(act["conversation"].(map[string]any), "tenantId")
		}, "tenant"},
		{"two tenants that disagree", func(_ *world, act map[string]any) {
			act["conversation"].(map[string]any)["tenantId"] = "99999999-0000-0000-0000-000000000000"
		}, "tenant"},
		{"a service URL that is not Teams", func(_ *world, act map[string]any) { act["serviceUrl"] = "https://bots.evil.example/" }, "not a Teams service URL"},
		{"a Teams host over plain HTTP", func(_ *world, act map[string]any) { act["serviceUrl"] = "http://smba.trafficmanager.net/teams/" }, "not a Teams service URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			b := newBot(t, w)
			act := personalMessage("1", "hello")
			tt.change(w, act)

			// The token is signed for whatever service URL the activity
			// names: the signature is fine, the activity is not.
			rr := b.deliver(act)

			assert.Equal(t, http.StatusForbidden, rr.Code)
			messages, _ := b.rec.got()
			assert.Empty(t, messages)
			assert.Contains(t, b.logs.String(), tt.reason)
			assert.Empty(t, w.sentCalls())
		})
	}
}

func TestAllowedTenants(t *testing.T) {
	t.Parallel()
	const other = "99999999-0000-0000-0000-000000000000"
	fromOther := func() map[string]any {
		act := personalMessage("1", "hello")
		act["channelData"] = map[string]any{"tenant": map[string]any{"id": strings.ToUpper(other)}}
		act["conversation"].(map[string]any)["tenantId"] = other
		return act
	}

	t.Run("a multi-tenant bot serves the tenants it lists", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		b := newBot(t, w, func(c *config.Teams) { c.TenantID, c.AllowedTenants = "", []string{other} })

		assert.Equal(t, http.StatusOK, b.deliver(fromOther()).Code)
		assert.Equal(t, http.StatusForbidden, b.deliver(personalMessage("2", "hello")).Code)
		w.mu.Lock()
		defer w.mu.Unlock()
		require.NotEmpty(t, w.tokenForms)
		assert.Equal(t, "botframework.com", w.tokenForms[0].Get("tenant"), "a multi-tenant bot gets its token from the botframework.com authority")
	})

	t.Run("a single-tenant bot may serve more tenants", func(t *testing.T) {
		t.Parallel()
		b := newBot(t, newWorld(t), func(c *config.Teams) { c.AllowedTenants = []string{other} })

		assert.Equal(t, http.StatusOK, b.deliver(fromOther()).Code)
		assert.Equal(t, http.StatusOK, b.deliver(personalMessage("2", "hello")).Code)
	})
}

func TestKeyRotation(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	now := time.Now()
	b.now = func() time.Time { return now }
	withKeyTwo := tokenOptions{key: keyTwo(), kid: "key-two"}

	require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "one")).Code)
	_, fetches := w.counts()
	require.Equal(t, 1, fetches)

	// A token signed with a key the Bot Connector has not published.
	assert.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("2", "two"), withKeyTwo).Code)
	_, fetches = w.counts()
	assert.Equal(t, 1, fetches, "the key set was fetched a moment ago and is not fetched again for an unknown key")

	// The Bot Connector starts signing with a new key.
	w.set(func(w *world) {
		w.keys = append(w.keys, published{kid: "key-two", key: keyTwo(), endorsements: []string{"msteams"}})
	})
	assert.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("3", "three"), withKeyTwo).Code, "still within the gap between two fetches")

	now = now.Add(keysRetryGap + time.Second)
	assert.Equal(t, http.StatusOK, b.deliver(personalMessage("4", "four"), withKeyTwo).Code, "the unknown key ID makes the adapter fetch the keys again")
	assert.Equal(t, http.StatusOK, b.deliver(personalMessage("5", "five")).Code, "the old key is still published")
	_, fetches = w.counts()
	assert.Equal(t, 2, fetches)

	// The old key is retired. The cache notices at its next refresh.
	w.set(func(w *world) { w.keys = w.keys[1:] })
	now = now.Add(keysMaxAge + time.Minute)
	assert.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("6", "six")).Code)
	assert.Equal(t, http.StatusOK, b.deliver(personalMessage("7", "seven"), withKeyTwo).Code)
}

func TestKeysUnavailable(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	b := newBot(t, w)
	now := time.Now()
	b.now = func() time.Time { return now }
	w.set(func(w *world) { w.keysDown = true })

	// Without keys nothing can be verified: 503, so that the sender tries
	// again, and no message through.
	rr := b.deliver(personalMessage("1", "one"))
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	messages, _ := b.rec.got()
	assert.Empty(t, messages)

	w.set(func(w *world) { w.keysDown = false })
	assert.Equal(t, http.StatusServiceUnavailable, b.deliver(personalMessage("1", "one")).Code, "a failed fetch is not repeated at once")
	now = now.Add(keysRetryGap + time.Second)
	require.Equal(t, http.StatusOK, b.deliver(personalMessage("1", "one")).Code)

	// Once fetched, keys outlive an outage of the key endpoint.
	w.set(func(w *world) { w.keysDown = true })
	now = now.Add(keysMaxAge + time.Hour)
	assert.Equal(t, http.StatusOK, b.deliver(personalMessage("2", "two")).Code)
	assert.Contains(t, b.logs.String(), "could not fetch the Bot Connector's signing keys")
}

func TestKeySetRules(t *testing.T) {
	t.Parallel()

	t.Run("the metadata's algorithms are honoured", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.set(func(w *world) { w.algs = []string{"RS384"} })
		b := newBot(t, w)

		assert.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("1", "one")).Code, "RS256 is not offered")
		assert.Equal(t, http.StatusOK, b.deliver(personalMessage("2", "two"), tokenOptions{method: jwt.SigningMethodRS384}).Code)
	})

	t.Run("metadata without an RSA algorithm is refused", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.set(func(w *world) { w.algs = []string{"HS256", "none"} })
		b := newBot(t, w)

		err := b.refreshKeys(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no RSA signing algorithm")
	})

	t.Run("the issuer comes from the metadata", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.set(func(w *world) { w.issuer = "https://api.botframework.us" })
		b := newBot(t, w)

		assert.Equal(t, http.StatusUnauthorized, b.deliver(personalMessage("1", "one")).Code)
		gov := tokenOptions{claims: func(c jwt.MapClaims) { c["iss"] = "https://api.botframework.us" }}
		assert.Equal(t, http.StatusOK, b.deliver(personalMessage("2", "two"), gov).Code)
	})

	t.Run("weak and malformed keys are skipped", func(t *testing.T) {
		t.Parallel()
		_, err := rsaKey("AQAB", "AQAB")
		assert.ErrorContains(t, err, "bits")
		_, err = rsaKey("!!", "AQAB")
		assert.Error(t, err)
		_, err = rsaKey(strings.Repeat("A", 400), "")
		assert.Error(t, err)
	})
}

func TestRoute(t *testing.T) {
	t.Parallel()
	b := newBot(t, newWorld(t))

	t.Run("only POST", func(t *testing.T) {
		rr := httptest.NewRecorder()
		b.route.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, MessagesPath, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
		assert.Equal(t, http.MethodPost, rr.Header().Get("Allow"))
	})

	t.Run("a body that is not an activity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, MessagesPath, strings.NewReader("{"))
		req.Header.Set("Authorization", "Bearer "+b.signed(b.world.connector.URL, tokenOptions{}))
		rr := httptest.NewRecorder()
		b.route.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("a body that is too large", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, MessagesPath, strings.NewReader(`{"text":"`+strings.Repeat("a", maxBody)+`"}`))
		req.Header.Set("Authorization", "Bearer "+b.signed(b.world.connector.URL, tokenOptions{}))
		rr := httptest.NewRecorder()
		b.route.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})

	t.Run("the path", func(t *testing.T) {
		routes := b.Routes(b.rec)
		require.Len(t, routes, 1)
		assert.Contains(t, routes, "/teams/messages")
		assert.Equal(t, "teams", b.Name())
	})
}

func TestTrustedServiceURLs(t *testing.T) {
	t.Parallel()
	a, err := New(config.Teams{AppID: testAppID, AppPassword: testPassword, TenantID: testTenant})
	require.NoError(t, err)

	for _, good := range []string{
		"https://smba.trafficmanager.net/teams/",
		"https://smba.trafficmanager.net/amer/72f988bf-86f1-41af-91ab-2d7cd011db47/",
		"https://SMBA.trafficmanager.net/emea",
		"https://smba.trafficmanager.net:443/teams",
		"https://smba.infra.gcc.teams.microsoft.com/teams",
		"https://smba.infra.gov.teams.microsoft.us/teams",
		"https://smba.infra.dod.teams.microsoft.us/teams",
	} {
		got, err := a.trusted(good)
		require.NoError(t, err, good)
		assert.False(t, strings.HasSuffix(got, "/"), good)
	}
	for _, bad := range []string{
		"",
		"smba.trafficmanager.net",
		"http://smba.trafficmanager.net/teams/",
		"https://smba.trafficmanager.net.evil.example/teams/",
		"https://evil.example/smba.trafficmanager.net/",
		"https://user:pass@smba.trafficmanager.net/teams/",
		"https://smba.trafficmanager.net:8443/teams/",
		"https://smba.trafficmanager.net/teams/?next=https://evil.example",
		"https://webchat.botframework.com/",
		"http://127.0.0.1:9/",
		// strings.ToLower took U+0130 for i: net/http would send the token
		// to what IDNA makes of the host, another name.
		"https://smba.traffİcmanager.net/teams/",
		"https://smba.%C4%B0nfra.gcc.teams.microsoft.com/teams",
	} {
		_, err := a.trusted(bad)
		assert.Error(t, err, bad)
	}

	// The configured service URL adds its host, scheme and port included.
	own, err := New(config.Teams{AppID: testAppID, AppPassword: testPassword, TenantID: testTenant, ServiceURL: "http://teamsmock:8091/"})
	require.NoError(t, err)
	_, err = own.trusted("http://teamsmock:8091/amer/")
	assert.NoError(t, err)
	_, err = own.trusted("http://teamsmock:9999/")
	assert.Error(t, err)
	_, err = own.trusted("https://smba.trafficmanager.net/teams/")
	assert.NoError(t, err)
}
