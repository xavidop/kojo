package mcplogin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
)

// publicURL is kōjō's server.public_url in these tests.
const publicURL = "https://kojo.test"

// testResolver is a resolver of d whose log is the returned buffer, with a
// shorter timeout than a deployment's.
func testResolver(d Deps) (*Resolver, *bytes.Buffer) {
	var log bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := New(d)
	r.timeout = 5 * time.Second
	return r, &log
}

// tlsResolver reaches the https fake s on loopback, as mcp.private_hosts
// lets a deployment reach a server on its own network.
func tlsResolver(s *mcplogintest.Server, d Deps) (*Resolver, *bytes.Buffer) {
	d.PrivateHosts = append(d.PrivateHosts, "127.0.0.1")
	d.TLSConfig = s.TLSConfig()
	if d.PublicURL == "" {
		d.PublicURL = publicURL
	}
	return testResolver(d)
}

// devResolver reaches plain http fakes on loopback, as dev mode does.
func devResolver(d Deps) (*Resolver, *bytes.Buffer) {
	d.Dev = true
	if d.PublicURL == "" {
		d.PublicURL = publicURL
	}
	return testResolver(d)
}

// oauthEntry is a url server at u that signs in with the oauth block o.
func oauthEntry(u string, o config.MCPOAuth) config.MCPServer {
	return config.MCPServer{URL: u, OAuth: &o, Tools: []string{"*"}}
}

// hostOf is the host (and port) of the address raw.
func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Host
}

// endpoints are the endpoints of the requests s saw, in order.
func endpoints(s *mcplogintest.Server) []string {
	var out []string
	for _, r := range s.Seen() {
		out = append(out, r.Endpoint)
	}
	return out
}

// prmPaths are the paths of the protected resource metadata requests s saw,
// in order.
func prmPaths(s *mcplogintest.Server) []string {
	var out []string
	for _, r := range s.Seen() {
		if r.Endpoint == "resource_metadata" {
			out = append(out, r.Path)
		}
	}
	return out
}

// unshowable is a character a message a person reads may not hold: a
// control character, a format character (a bidi override among them), a
// line or a paragraph separator.
func unshowable(c rune) bool {
	return unicode.IsControl(c) || unicode.In(c, unicode.Cf, unicode.Zl, unicode.Zp)
}

func TestDiscover(t *testing.T) {
	ctx := context.Background()

	t.Run("from the challenge's resource_metadata", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		// An MCP server whose challenge names its metadata at an address
		// no well-known rule gives, so only the challenge leads there.
		var (
			mu    sync.Mutex
			paths []string
			stub  *httptest.Server
		)
		stub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			paths = append(paths, req.Method+" "+req.URL.Path)
			mu.Unlock()
			switch req.URL.Path {
			case "/mcp":
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+stub.URL+`/meta/prm", scope="read"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			case "/meta/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"resource": stub.URL + "/mcp", "authorization_servers": []string{fake.Issuer}})
			default:
				http.NotFound(w, req)
			}
		}))
		t.Cleanup(stub.Close)
		r, _ := devResolver(Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(stub.URL+"/mcp", config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{"POST /mcp", "GET /meta/prm"}, paths)
		assert.Equal(t, stub.URL+"/mcp", d.Resource)
		assert.Equal(t, fake.Issuer, d.Issuer)
		assert.False(t, d.IssuerSet)
		assert.Equal(t, fake.Issuer+"/authorize", d.AuthorizationEndpoint)
		assert.Equal(t, fake.Issuer+"/token", d.TokenEndpoint)
		assert.Equal(t, fake.Issuer+"/register", d.RegistrationEndpoint)
		assert.Equal(t, fake.Issuer+"/revoke", d.RevocationEndpoint)
		assert.Equal(t, []string{"read"}, d.Scopes)
		assert.Equal(t, []string{"server_metadata"}, endpoints(fake))
	})

	t.Run("the probe is an initialize without a token", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		r, _ := tlsResolver(fake, Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		seen := fake.Seen()
		require.NotEmpty(t, seen)
		probe := seen[0]
		assert.Equal(t, "mcp", probe.Endpoint)
		assert.Equal(t, http.MethodPost, probe.Method)
		assert.Empty(t, probe.Header.Get("Authorization"))
		assert.Contains(t, probe.Body, `"method":"initialize"`)
		assert.Equal(t, []string{"mcp", "resource_metadata", "server_metadata"}, endpoints(fake))
		assert.Equal(t, fake.URL, d.Resource)
		assert.Equal(t, fake.Issuer, d.Issuer)
	})

	t.Run("without a challenge, at the path's well-known address", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, NoChallenge: true, SeparateIssuer: true})
		r, _ := tlsResolver(fake, Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		var prm []string
		for _, s := range fake.Seen() {
			if s.Endpoint == "resource_metadata" {
				prm = append(prm, s.Path)
			}
		}
		assert.Equal(t, []string{"/.well-known/oauth-protected-resource/mcp"}, prm)
		assert.Equal(t, fake.Issuer, d.Issuer)
		assert.Equal(t, fake.Issuer+"/token", d.TokenEndpoint)
	})

	t.Run("without a challenge, then at the root", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, NoChallenge: true})
		fake.Fail("resource_metadata", http.StatusNotFound, nil, "", 1)
		r, _ := tlsResolver(fake, Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		var prm []string
		for _, s := range fake.Seen() {
			if s.Endpoint == "resource_metadata" {
				prm = append(prm, s.Path)
			}
		}
		assert.Equal(t, []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"}, prm)
		assert.Equal(t, fake.Issuer, d.Issuer)
		// The resource is the server's address, whichever document named
		// the authorization server.
		assert.Equal(t, fake.URL, d.Resource)
	})

	t.Run("without resource metadata the server's origin is the issuer", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, NoResourceMetadata: true})
		r, _ := tlsResolver(fake, Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		origin := strings.TrimSuffix(fake.URL, "/mcp")
		assert.Equal(t, origin, d.Issuer)
		assert.False(t, d.IssuerSet)
		assert.Equal(t, origin+"/token", d.TokenEndpoint)
	})

	t.Run("the entry's issuer wins over what the server says", func(t *testing.T) {
		said := mcplogintest.New(t, mcplogintest.Options{})
		named := mcplogintest.New(t, mcplogintest.Options{SeparateIssuer: true})
		r, _ := devResolver(Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(said.URL, config.MCPOAuth{Issuer: named.Issuer}))
		require.NoError(t, err)
		assert.Equal(t, named.Issuer, d.Issuer)
		assert.True(t, d.IssuerSet)
		assert.Equal(t, named.Issuer+"/token", d.TokenEndpoint)
		assert.Equal(t, named.Issuer+"/authorize", d.AuthorizationEndpoint)
		assert.NotContains(t, endpoints(said), "server_metadata", "the server's own authorization server is not asked")
	})
}

func TestDiscoverScopes(t *testing.T) {
	ctx := context.Background()
	all := []string{"read", "write", "offline_access"}
	for _, tc := range []struct {
		name      string
		o         mcplogintest.Options
		oauth     config.MCPOAuth
		want      []string
		wantEmpty bool
	}{
		{name: "the entry's scopes exactly", o: mcplogintest.Options{Scopes: all, ChallengeScope: "read"},
			oauth: config.MCPOAuth{Scopes: []string{"write"}}, want: []string{"write"}},
		{name: "else the challenge's scope", o: mcplogintest.Options{Scopes: all, ChallengeScope: "read"},
			want: []string{"read", "offline_access"}},
		{name: "else the resource metadata's scopes", o: mcplogintest.Options{Scopes: all},
			want: []string{"read", "write", "offline_access"}},
		{name: "offline_access only when the authorization server lists it", o: mcplogintest.Options{Scopes: []string{"read", "write"}},
			want: []string{"read", "write"}},
		{name: "the challenge's scope without offline_access listed", o: mcplogintest.Options{Scopes: []string{"read"}, ChallengeScope: "read"},
			want: []string{"read"}},
		{name: "no scope known asks for none", o: mcplogintest.Options{}, wantEmpty: true},
		{name: "client credentials get no offline_access", o: mcplogintest.Options{Scopes: all},
			oauth: config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app"}, want: []string{"read", "write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.TLS = true
			fake := mcplogintest.New(t, tc.o)
			r, _ := tlsResolver(fake, Deps{})
			d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, tc.oauth))
			require.NoError(t, err)
			if tc.wantEmpty {
				assert.Empty(t, d.Scopes)
				return
			}
			assert.Equal(t, tc.want, d.Scopes)
		})
	}

	t.Run("a scope that is not one is not asked for", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.SetMetadata(func(res, _ map[string]any) {
			res["scopes_supported"] = []string{"read", `bad"scope`, strings.Repeat("x", 129), "read", "write"}
		})
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{"read", "write"}, d.Scopes)
	})
}

func TestDiscoveredIssuerEndpointsStayOnItsHost(t *testing.T) {
	ctx := context.Background()
	for _, field := range []string{"token_endpoint", "authorization_endpoint"} {
		t.Run(field, func(t *testing.T) {
			fake := mcplogintest.New(t, mcplogintest.Options{})
			elsewhere := mcplogintest.New(t, mcplogintest.Options{})
			moved := elsewhere.Issuer + "/" + strings.TrimSuffix(field, "_endpoint")
			fake.SetMetadata(func(_, srv map[string]any) { srv[field] = moved })
			r, _ := devResolver(Deps{})

			_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			msg := Message(err)
			assert.Contains(t, msg, hostOf(t, fake.Issuer))
			assert.Contains(t, msg, hostOf(t, elsewhere.Issuer))
			assert.Contains(t, msg, "an issuer the server's entry names")
			assert.Contains(t, msg, "set issuer")
			assert.NotContains(t, msg, "kojo.yaml", "the oauth block is in settings/mcp")

			// The same metadata is accepted for an issuer the entry names.
			d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: fake.Issuer}))
			require.NoError(t, err)
			if field == "token_endpoint" {
				assert.Equal(t, moved, d.TokenEndpoint)
			} else {
				assert.Equal(t, moved, d.AuthorizationEndpoint)
			}
			assert.Equal(t, mcplogintest.Counts{}, elsewhere.Requests(), "nothing is sent while discovering")
		})
	}

	t.Run("a registration or revocation endpoint on another host is dropped", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		elsewhere := mcplogintest.New(t, mcplogintest.Options{})
		fake.SetMetadata(func(_, srv map[string]any) {
			srv["registration_endpoint"] = elsewhere.Issuer + "/register"
			srv["revocation_endpoint"] = elsewhere.Issuer + "/revoke"
		})
		r, log := devResolver(Deps{})

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Empty(t, d.RegistrationEndpoint)
		assert.Empty(t, d.RevocationEndpoint)
		assert.Equal(t, fake.Issuer+"/token", d.TokenEndpoint)
		assert.Contains(t, log.String(), "server=tracker")

		// An issuer the entry names keeps them.
		d, err = r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: fake.Issuer}))
		require.NoError(t, err)
		assert.Equal(t, elsewhere.Issuer+"/register", d.RegistrationEndpoint)
		assert.Equal(t, elsewhere.Issuer+"/revoke", d.RevocationEndpoint)
	})
}

func TestMetadataMustNameItsIssuer(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	fake.SetMetadata(func(_, srv map[string]any) { srv["issuer"] = "https://issuer.other.example" })
	r, log := tlsResolver(fake, Deps{})

	_, err := r.discover(context.Background(), "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
	require.Error(t, err)
	assert.Equal(t, Upstream, KindOf(err))
	assert.Contains(t, Message(err), "another issuer")
	assert.NotContains(t, Message(err), "issuer.other.example", "what the metadata says is not quoted")
	assert.NotContains(t, log.String(), "issuer.other.example")
}

func TestS256IsRequired(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, NoS256: true})
	r, _ := tlsResolver(fake, Deps{})

	_, err := r.discover(context.Background(), "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	assert.Contains(t, Message(err), "S256")

	t.Run("not for client credentials, which use no PKCE", func(t *testing.T) {
		_, err := r.discover(context.Background(), "tracker",
			oauthEntry(fake.URL, config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "crm-app"}))
		require.NoError(t, err)
	})
}

func TestCheckEndpoint(t *testing.T) {
	long := "https://auth.example/" + strings.Repeat("a", maxEndpoint-len("https://auth.example/"))
	require.Len(t, long, maxEndpoint)
	for _, tc := range []struct {
		name    string
		d       Deps
		raw     string
		refused bool
	}{
		{name: "https", raw: "https://auth.example/token"},
		{name: "https with a port", raw: "https://auth.example:8443/token"},
		{name: "512 bytes", raw: long},
		{name: "513 bytes", raw: long + "a", refused: true},
		{name: "plain http", raw: "http://auth.example/token", refused: true},
		{name: "plain http to loopback outside dev mode", raw: "http://127.0.0.1:8080/token", refused: true},
		{name: "plain http to loopback outside dev mode, named in private_hosts", d: Deps{PrivateHosts: []string{"127.0.0.1"}}, raw: "http://127.0.0.1:8080/token", refused: true},
		{name: "plain http to loopback in dev mode", d: Deps{Dev: true}, raw: "http://127.0.0.1:8080/token"},
		{name: "plain http to localhost in dev mode", d: Deps{Dev: true}, raw: "http://localhost:8080/token"},
		{name: "plain http to ::1 in dev mode", d: Deps{Dev: true}, raw: "http://[::1]:8080/token"},
		{name: "plain http to another host in dev mode", d: Deps{Dev: true}, raw: "http://auth.example/token", refused: true},
		{name: "a user", raw: "https://kojo:pw-0123456789@auth.example/token", refused: true},
		{name: "a fragment", raw: "https://auth.example/token#x", refused: true},
		{name: "an empty fragment", raw: "https://auth.example/token#", refused: true},
		{name: "another scheme", raw: "ftp://auth.example/token", refused: true},
		{name: "javascript", raw: "javascript:alert(1)", refused: true},
		{name: "relative", raw: "/token", refused: true},
		{name: "no host", raw: "https:///token", refused: true},
		{name: "a loopback address outside dev mode", raw: "https://127.0.0.1/token", refused: true},
		{name: "a loopback address in private_hosts", d: Deps{PrivateHosts: []string{"127.0.0.1"}}, raw: "https://127.0.0.1/token"},
		{name: "a loopback address in dev mode", d: Deps{Dev: true}, raw: "https://127.0.0.1/token"},
		{name: "a private address", raw: "https://10.0.0.1/token", refused: true},
		{name: "a private address in private_hosts", d: Deps{PrivateHosts: []string{"10.0.0.1"}}, raw: "https://10.0.0.1/token", refused: true},
		{name: "a private address in dev mode", d: Deps{Dev: true}, raw: "https://192.168.1.1/token", refused: true},
		{name: "the metadata address", d: Deps{Dev: true}, raw: "https://169.254.169.254/token", refused: true},
		{name: "a public address", raw: "https://203.0.114.1/token"},
		{name: "a line separator escaped in the host", raw: "https://%E2%80%A8evil.example/token", refused: true},
		{name: "a bidi override escaped in the host", raw: "https://evil%E2%80%AE.example/token", refused: true},
		{name: "a letter outside ASCII escaped in the host", raw: "https://%C3%A9vil.example/token", refused: true},
		{name: "a percent sign escaped in the host", raw: "https://evil%25.example/token", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(tc.d)
			u, err := r.checkEndpoint(tc.raw)
			if !tc.refused {
				require.NoError(t, err)
				assert.Equal(t, tc.raw, u.String())
				return
			}
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			assert.NotContains(t, Message(err), "pw-0123456789")
			assert.False(t, strings.ContainsFunc(Message(err), unshowable), "%q", Message(err))
		})
	}
}

// TestAnUnprintableHostIsNeverShown: a host the authorization server chose
// reaches a message a person reads, and url.Parse decodes the percent-escapes
// of its bytes outside ASCII.
func TestAnUnprintableHostIsNeverShown(t *testing.T) {
	fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
	fake.SetMetadata(func(_, srv map[string]any) {
		srv["token_endpoint"] = "https://%E2%80%A8evil%E2%80%AE.example/token"
	})
	r, log := tlsResolver(fake, Deps{})
	_, err := r.discover(context.Background(), "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
	require.Error(t, err)
	assert.Equal(t, Refused, KindOf(err))
	msg := Message(err)
	assert.Contains(t, msg, "the token endpoint")
	assert.Contains(t, msg, "%E2%80%A8evil%E2%80%AE.example")
	assert.False(t, strings.ContainsFunc(msg, unshowable), "%q", msg)
	assert.False(t, strings.ContainsFunc(log.String(), unshowable), "%q", log.String())
}

func TestEndpointRules(t *testing.T) {
	ctx := context.Background()

	t.Run("plain http is refused outside dev mode", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		r, _ := testResolver(Deps{PrivateHosts: []string{"127.0.0.1"}, PublicURL: publicURL})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "plain http")
		assert.Equal(t, mcplogintest.Counts{}, fake.Requests())
	})

	t.Run("plain http to a host that is not loopback is refused in dev mode", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		r, _ := devResolver(Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: "http://auth.example.test"}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "issuer")
		assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "refused before any request")
	})

	for _, tc := range []struct {
		name  string
		token string
		words string
	}{
		{name: "a plain http token endpoint", token: "http://auth.example.test/token", words: "plain http"},
		{name: "a token endpoint with a fragment", words: "fragment"},
		{name: "a token endpoint with a user", words: "user name"},
		{name: "a token endpoint over 512 bytes", words: "513 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			token := tc.token
			switch tc.words {
			case "fragment":
				token = fake.Issuer + "/token#x"
			case "user name":
				token = strings.Replace(fake.Issuer, "https://", "https://kojo:pw-0123456789@", 1) + "/token"
			case "513 bytes":
				token = fake.Issuer + "/"
				token += strings.Repeat("t", maxEndpoint+1-len(token))
			}
			fake.SetMetadata(func(_, srv map[string]any) { srv["token_endpoint"] = token })
			r, _ := tlsResolver(fake, Deps{})
			_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			assert.Contains(t, Message(err), "token endpoint")
			assert.Contains(t, Message(err), tc.words)
			assert.NotContains(t, Message(err), "pw-0123456789")
		})
	}

	t.Run("metadata that redirects to another origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		elsewhere := mcplogintest.New(t, mcplogintest.Options{})
		fake.RedirectFrom("metadata", strings.TrimSuffix(elsewhere.URL, "/mcp")+"/.well-known/oauth-protected-resource/mcp")
		r, _ := devResolver(Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "another origin")
		assert.NotContains(t, Message(err), hostOf(t, elsewhere.URL))
		assert.Equal(t, mcplogintest.Counts{}, elsewhere.Requests())
	})

	t.Run("authorization server metadata that redirects to another origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{SeparateIssuer: true})
		elsewhere := mcplogintest.New(t, mcplogintest.Options{})
		fake.RedirectFrom("server_metadata", elsewhere.Issuer+"/.well-known/oauth-authorization-server")
		r, _ := devResolver(Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "another origin")
		assert.Equal(t, mcplogintest.Counts{}, elsewhere.Requests())
	})

	t.Run("a token endpoint that redirects to another origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{})
		elsewhere := mcplogintest.New(t, mcplogintest.Options{})
		fake.RedirectFrom("token", elsewhere.Issuer+"/token")
		r, _ := devResolver(Deps{})
		hc := r.tokenClient(oauthEntry(fake.URL, config.MCPOAuth{}))
		resp, err := hc.PostForm(fake.Issuer+"/token", url.Values{"grant_type": {"client_credentials"}})
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		assert.ErrorIs(t, err, errCrossOrigin)
		assert.Equal(t, mcplogintest.Counts{}, elsewhere.Requests())
	})

	t.Run("an issuer on a private address outside private_hosts", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		r, _ := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: "https://10.20.30.40/oauth"}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "10.20.30.40")
		assert.Equal(t, mcplogintest.Counts{}, fake.Requests(), "refused before any request")
	})

	t.Run("an issuer named by a host that resolves to a private address outside private_hosts", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		r, _ := tlsResolver(fake, Deps{})
		issuer := strings.Replace(fake.Issuer, "127.0.0.1", "localhost", 1)
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: issuer}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "mcp.private_hosts")
		assert.Equal(t, 1, fake.Requests().Discovery, "only the resource metadata reached the fake")
		assert.NotContains(t, endpoints(fake), "server_metadata")
	})
}

// clientCertFiles writes a self-signed client certificate and its key to
// dir.
func clientCertFiles(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "kojo"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), 0o600))
	return certFile, keyFile
}

func TestDiscoveryPresentsTheCertificateOnTheServersOriginOnly(t *testing.T) {
	ctx := context.Background()
	certFile, keyFile := clientCertFiles(t)
	creds := func(host string) map[string]config.NamedCredential {
		return map[string]config.NamedCredential{
			"internal": {Type: config.CredentialClientCert, CertFile: certFile, KeyFile: keyFile, Hosts: []string{host}},
		}
	}

	t.Run("an authorization server on its own origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, SeparateIssuer: true, MCPWantsClientCert: true, IssuerWantsClientCert: true})
		// Even with the issuer's host among the credential's hosts.
		c := creds(hostOf(t, fake.URL))
		cc := c["internal"]
		cc.Hosts = append(cc.Hosts, hostOf(t, fake.Issuer))
		c["internal"] = cc
		r, _ := tlsResolver(fake, Deps{Credentials: c})
		srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
		srv.ClientCert = "internal"

		d, err := r.discover(ctx, "internal-mcp", srv)
		require.NoError(t, err)
		_, _, err = r.clientFor(ctx, "internal-mcp", srv, d, nil)
		require.NoError(t, err)

		mcpPeers, issuerPeers := fake.PeerCertificates()
		assert.Positive(t, mcpPeers)
		assert.Zero(t, issuerPeers)
		for _, s := range fake.Seen() {
			switch s.Endpoint {
			case "mcp", "resource_metadata":
				assert.True(t, s.ClientCert, s.Endpoint)
			case "server_metadata", "registration":
				assert.False(t, s.ClientCert, s.Endpoint)
			}
		}
		assert.Equal(t, 1, fake.Requests().Registration)
	})

	t.Run("an authorization server on the server's own origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, MCPWantsClientCert: true})
		r, _ := tlsResolver(fake, Deps{Credentials: creds(hostOf(t, fake.URL))})
		srv := oauthEntry(fake.URL, config.MCPOAuth{Registration: config.RegistrationDynamic})
		srv.ClientCert = "internal"

		d, err := r.discover(ctx, "internal-mcp", srv)
		require.NoError(t, err)
		_, _, err = r.clientFor(ctx, "internal-mcp", srv, d, nil)
		require.NoError(t, err)

		seen := fake.Seen()
		assert.Equal(t, []string{"mcp", "resource_metadata", "server_metadata", "registration"}, endpoints(fake))
		for _, s := range seen {
			assert.True(t, s.ClientCert, s.Endpoint)
		}
	})

	t.Run("a certificate whose hosts do not list the server is refused before any request", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, MCPWantsClientCert: true})
		r, _ := tlsResolver(fake, Deps{Credentials: creds("mcp.other.example")})
		srv := oauthEntry(fake.URL, config.MCPOAuth{})
		srv.ClientCert = "internal"

		_, err := r.discover(ctx, "internal-mcp", srv)
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Equal(t, mcplogintest.Counts{}, fake.Requests())
	})
}

func TestSameResource(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://mcp.example/mcp", "https://mcp.example/mcp", true},
		{"https://mcp.example/mcp", "HTTPS://MCP.Example/mcp", true},
		{"https://mcp.example/mcp", "https://mcp.example:443/mcp", true},
		{"http://mcp.example/mcp", "http://mcp.example:80/mcp", true},
		{"https://mcp.example/mcp", "https://mcp.example/mcp/", true},
		{"https://mcp.example", "https://mcp.example/", true},
		{"https://mcp.example/mcp", "https://mcp.example/MCP", false},
		{"https://mcp.example/mcp", "https://mcp.example/mcp//", false},
		{"https://mcp.example/mcp", "https://mcp.example:8443/mcp", false},
		{"https://mcp.example/mcp", "http://mcp.example/mcp", false},
		{"https://mcp.example/mcp", "https://other.example/mcp", false},
		{"https://mcp.example/mcp", "https://mcp.example/mcp?x=1", false},
		{"https://mcp.example/mcp", "https://mcp.example/mcp#x", false},
		{"https://mcp.example/mcp", "https://kojo@mcp.example/mcp", false},
		{"https://mcp.example/mcp", "https://mcp.example", false},
		{"https://mcp.example/mcp", "not a url \x00", false},
		// strings.ToLower maps the Kelvin sign (U+212A) to k and U+0130 to i.
		{"https://kojo.example/mcp", "https://%E2%84%AAojo.example/mcp", false},
		{"https://invalid.example/mcp", "https://%C4%B0nvalid.example/mcp", false},
	} {
		assert.Equal(t, tc.same, sameResource(tc.a, tc.b), "%q %q", tc.a, tc.b)
		assert.Equal(t, tc.same, sameResource(tc.b, tc.a), "%q %q", tc.b, tc.a)
	}
}

// The well-known addresses of the fake's protected resource metadata.
const (
	prmPath = "/.well-known/oauth-protected-resource/mcp"
	prmRoot = "/.well-known/oauth-protected-resource"
)

func TestResourceMetadataNamesTheServer(t *testing.T) {
	ctx := context.Background()

	t.Run("another resource is refused, named by its host", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.SetMetadata(func(res, _ map[string]any) { res["resource"] = "https://mcp.other.example/marker-path-7c" })
		r, log := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		msg := Message(err)
		assert.Contains(t, msg, "mcp.other.example")
		assert.Contains(t, msg, "tracker")
		assert.NotContains(t, msg, "marker-path-7c", "a path the server chose is not shown")
		assert.NotContains(t, log.String(), "marker-path-7c")
		assert.Equal(t, []string{prmPath, prmRoot}, prmPaths(fake), "every candidate is asked")
		assert.NotContains(t, endpoints(fake), "server_metadata")
	})

	t.Run("a resource that is not an address is not quoted", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.SetMetadata(func(res, _ map[string]any) { res["resource"] = "marker-31ab not an address" })
		r, log := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.NotContains(t, Message(err), "marker-31ab")
		assert.NotContains(t, log.String(), "marker-31ab")
	})

	t.Run("the same resource written another way is accepted", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		written := strings.Replace(fake.URL, "https://", "HTTPS://", 1) + "/"
		fake.SetMetadata(func(res, _ map[string]any) { res["resource"] = written })
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, fake.URL, d.Resource, "the resource sent is the server's address as configured")
		assert.Equal(t, fake.Issuer, d.Issuer)
	})

	t.Run("a document that names no authorization server", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.SetMetadata(func(res, _ map[string]any) { delete(res, "authorization_servers") })
		r, _ := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.Contains(t, Message(err), "issuer")

		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: fake.Issuer}))
		require.NoError(t, err)
		assert.Equal(t, fake.Issuer, d.Issuer)
	})
}

func TestResourceMetadataCandidates(t *testing.T) {
	ctx := context.Background()

	t.Run("the challenge's document names the origin: the root is asked for the origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		origin := strings.TrimSuffix(fake.URL, "/mcp")
		fake.SetMetadata(func(res, _ map[string]any) { res["resource"] = origin })
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{prmPath, prmRoot}, prmPaths(fake))
		assert.Equal(t, fake.Issuer, d.Issuer)
		assert.Equal(t, fake.URL, d.Resource)
	})

	t.Run("a challenge that names the root: the root is asked again for the origin", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		origin := strings.TrimSuffix(fake.URL, "/mcp")
		h := http.Header{}
		h.Set("WWW-Authenticate", `Bearer resource_metadata="`+origin+prmRoot+`"`)
		fake.Fail("mcp", http.StatusUnauthorized, h, "", 1)
		fake.SetMetadata(func(res, _ map[string]any) {
			if res["resource"] == fake.URL {
				res["resource"] = "https://mcp.other.example/mcp"
			}
		})
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{prmRoot, prmPath, prmRoot}, prmPaths(fake))
		assert.Equal(t, fake.Issuer, d.Issuer)
	})

	t.Run("a candidate that answers 500 is passed over", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.Fail("resource_metadata", http.StatusInternalServerError, nil, `{"error":"server_error"}`, 1)
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{prmPath, prmRoot}, prmPaths(fake))
		assert.Equal(t, fake.Issuer, d.Issuer)
	})

	t.Run("every candidate failing is the first failure", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.Fail("resource_metadata", http.StatusInternalServerError, nil, `{"error":"server_error"}`, 1)
		fake.Fail("metadata", http.StatusBadGateway, nil, "", 5)
		r, _ := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.Contains(t, Message(err), "HTTP 500", "the first failure, not the root's 502")
		assert.Equal(t, []string{prmPath, prmRoot}, prmPaths(fake))
	})

	t.Run("a challenge's address kōjō refuses is passed over", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		h := http.Header{}
		h.Set("WWW-Authenticate", `Bearer resource_metadata="http://203.0.114.1/prm"`)
		fake.Fail("mcp", http.StatusUnauthorized, h, "", 1)
		r, _ := tlsResolver(fake, Deps{})
		d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.NoError(t, err)
		assert.Equal(t, []string{prmPath}, prmPaths(fake))
		assert.Equal(t, fake.Issuer, d.Issuer)

		fake.Fail("mcp", http.StatusUnauthorized, h, "", 1)
		fake.Fail("resource_metadata", http.StatusNotFound, nil, "", 2)
		_, err = r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "the challenge's resource_metadata")
	})

	t.Run("a document for this resource that cannot be used ends the walk", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.SetMetadata(func(res, _ map[string]any) { res["authorization_servers"] = []string{"https://10.0.0.1"} })
		r, _ := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Refused, KindOf(err))
		assert.Contains(t, Message(err), "an authorization server the protected resource metadata names")
		assert.Equal(t, []string{prmPath}, prmPaths(fake), "the root is not asked")
	})

	t.Run("with the entry's issuer, no usable resource metadata costs only its scopes", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			spoil  func(*mcplogintest.Server)
			scopes []string
			want   []string
		}{
			{name: "every candidate answers 500, the challenge's scope",
				spoil: func(f *mcplogintest.Server) { f.Fail("resource_metadata", http.StatusInternalServerError, nil, "", 5) },
				want:  []string{"read"}},
			{name: "every candidate names another resource, the challenge's scope",
				spoil: func(f *mcplogintest.Server) {
					f.SetMetadata(func(res, _ map[string]any) { res["resource"] = "https://mcp.other.example/mcp" })
				},
				want: []string{"read"}},
			{name: "a document that names an authorization server kōjō refuses, the entry's scopes",
				spoil: func(f *mcplogintest.Server) {
					f.SetMetadata(func(res, _ map[string]any) { res["authorization_servers"] = []string{"https://10.0.0.1"} })
				},
				scopes: []string{"write"}, want: []string{"write"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake := mcplogintest.New(t, mcplogintest.Options{TLS: true, Scopes: []string{"read", "write"}, ChallengeScope: "read"})
				tc.spoil(fake)
				r, log := tlsResolver(fake, Deps{})
				d, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Issuer: fake.Issuer, Scopes: tc.scopes}))
				require.NoError(t, err)
				assert.Equal(t, fake.Issuer, d.Issuer)
				assert.True(t, d.IssuerSet)
				assert.Equal(t, tc.want, d.Scopes)
				assert.Equal(t, fake.Issuer+"/token", d.TokenEndpoint)
				assert.Contains(t, log.String(), "the entry's issuer")

				// Without the entry's issuer the same metadata stops discovery.
				_, err = r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{Scopes: tc.scopes}))
				require.Error(t, err)
			})
		}
	})

	t.Run("a cancelled context ends the walk at the first candidate", func(t *testing.T) {
		for _, issuer := range []bool{false, true} {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			fake.Delay("resource_metadata", time.Minute)
			r, log := tlsResolver(fake, Deps{})
			r.timeout = time.Minute
			o := config.MCPOAuth{}
			if issuer {
				o.Issuer = fake.Issuer
			}
			cctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go whenSeen(fake, "resource_metadata", done, cancel)
			_, err := r.discover(cctx, "tracker", oauthEntry(fake.URL, o))
			close(done)
			cancel()
			require.Error(t, err, "issuer %v", issuer)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Contains(t, Message(err), "protected resource metadata")
			assert.Equal(t, []string{prmPath}, prmPaths(fake))
			assert.Equal(t, 1, strings.Count(log.String(), `request="reading the protected resource metadata"`), log.String())
			assert.NotContains(t, endpoints(fake), "server_metadata")
		}
	})

	// The walk alone, through the resolver's own client: the resolver's
	// timeout bounds each request, so in discover it would bound the probe
	// too.
	t.Run("the resolver's timeout ends the walk at the first candidate", func(t *testing.T) {
		for _, issuer := range []bool{false, true} {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			fake.Delay("resource_metadata", time.Minute)
			r, log := tlsResolver(fake, Deps{})
			r.timeout = 200 * time.Millisecond
			meta, asked := counted(r.metaClient(oauthEntry(fake.URL, config.MCPOAuth{})))
			ru, err := url.Parse(fake.URL)
			require.NoError(t, err)
			_, err = r.resourceMetadata(ctx, "tracker", meta, fake.URL, ru, "", issuer)
			require.Error(t, err, "issuer %v", issuer)
			assert.Equal(t, Upstream, KindOf(err))
			assert.Contains(t, Message(err), "in time")
			assert.Contains(t, Message(err), "protected resource metadata")
			assert.Equal(t, int32(1), asked.Load(), "one request (issuer %v)\nresolver log:\n%s", issuer, log.String())
		}
	})
}

// whenSeen calls fn once s has seen a request to endpoint, or not at all
// when stop closes first.
func whenSeen(s *mcplogintest.Server, endpoint string, stop <-chan struct{}, fn func()) {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		for _, r := range s.Seen() {
			if r.Endpoint == endpoint {
				fn()
				return
			}
		}
		select {
		case <-stop:
			return
		case <-tick.C:
		}
	}
}

// counted is c with its requests counted.
func counted(c *http.Client) (*http.Client, *atomic.Int32) {
	var n atomic.Int32
	next := c.Transport
	cc := *c
	cc.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
		n.Add(1)
		return next.RoundTrip(req)
	})
	return &cc, &n
}

// TestAHostIsShownAsWritten: a host a server wrote is named with its ASCII
// letters in lower case and nothing else changed: strings.ToLower maps the
// Kelvin sign (U+212A) to k and U+0130 to i, which would name an ASCII host
// the server did not.
func TestAHostIsShownAsWritten(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, host, ascii string }{
		{"the Kelvin sign", "%E2%84%AAojo.example", "kojo.example"},
		{"a capital I with a dot", "%C4%B0nvalid.example", "invalid.example"},
	} {
		t.Run(tc.name+", in a challenge's address", func(t *testing.T) {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			h := http.Header{}
			h.Set("WWW-Authenticate", `Bearer resource_metadata="https://`+tc.host+`/prm"`)
			fake.Fail("mcp", http.StatusUnauthorized, h, "", 1)
			fake.Fail("resource_metadata", http.StatusNotFound, nil, "", 2)
			r, log := tlsResolver(fake, Deps{})
			_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			msg := Message(err)
			assert.Contains(t, msg, "the challenge's resource_metadata on "+tc.host+" has a host kōjō does not take")
			assert.NotContains(t, msg, tc.ascii)
			assert.NotContains(t, log.String(), tc.ascii)
		})

		t.Run(tc.name+", as another resource", func(t *testing.T) {
			fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
			fake.SetMetadata(func(res, _ map[string]any) { res["resource"] = "https://" + tc.host + "/mcp" })
			r, log := tlsResolver(fake, Deps{})
			_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
			require.Error(t, err)
			assert.Equal(t, Refused, KindOf(err))
			msg := Message(err)
			assert.Contains(t, msg, "is for a resource on "+tc.host+",")
			assert.NotContains(t, msg, tc.ascii)
			assert.NotContains(t, log.String(), tc.ascii)
		})
	}
}

func TestDiscoveryFailuresAreFixedWords(t *testing.T) {
	ctx := context.Background()
	const marker = "marker-5e0d"

	t.Run("authorization server metadata answering 500", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.Fail("server_metadata", http.StatusInternalServerError, nil, `{"error":"server_error","error_description":"`+marker+`"}`, 1)
		r, log := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.Contains(t, Message(err), "500")
		assert.NotContains(t, Message(err), marker)
		assert.NotContains(t, log.String(), marker)
	})

	t.Run("no authorization server metadata", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.Fail("server_metadata", http.StatusNotFound, nil, "", 5)
		r, _ := tlsResolver(fake, Deps{})
		_, err := r.discover(ctx, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.Contains(t, Message(err), "no metadata")
	})

	// The authorization server's metadata alone, through the resolver's own
	// client: in discover the resolver's timeout would bound the probe and
	// the resource metadata too.
	t.Run("a server that does not answer in time", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		fake.Delay("server_metadata", time.Minute)
		r, _ := tlsResolver(fake, Deps{})
		r.timeout = 200 * time.Millisecond
		_, err := r.serverMetadata(ctx, "tracker", r.metaClient(oauthEntry(fake.URL, config.MCPOAuth{})), fake.Issuer, false, true)
		require.Error(t, err)
		assert.Equal(t, Upstream, KindOf(err))
		assert.Contains(t, Message(err), "in time")
	})

	t.Run("a context that ended", func(t *testing.T) {
		fake := mcplogintest.New(t, mcplogintest.Options{TLS: true})
		r, _ := tlsResolver(fake, Deps{})
		ended, cancel := context.WithCancel(ctx)
		cancel()
		_, err := r.discover(ended, "tracker", oauthEntry(fake.URL, config.MCPOAuth{}))
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}
