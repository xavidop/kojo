package mcplogin_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
)

const (
	docsKey      = "docs-key-0123456789"
	wikiPassword = "wiki-password-0123456789"
	mapsKey      = "maps-KEY/0+1=2-3456789"
	googleToken  = "ya29.google-token-0123456789"
	azureToken   = "eyJ0.azure-token-0123456789"
	awsSession   = "aws-session-token-0123456789"
	awsSecret    = "aws-secret-access-key-0123456789"
	// marker is what a cloud library's error says: the provider's own
	// words, which go to the log and nowhere else.
	marker = "the-provider-said-MARKER-42"
)

// specCredentials are the credentials of the design's kojo.yaml example
// (docs/design.md §17.12).
func specCredentials() map[string]config.NamedCredential {
	return map[string]config.NamedCredential{
		"docs-key": {Value: docsKey, Hosts: []string{"mcp.docs.example", "mcp.internal.example"}},
		"wiki":     {Type: config.CredentialBasic, Username: "kojo", Value: wikiPassword, Hosts: []string{"wiki.example"}},
		"maps":     {Type: config.CredentialQuery, Param: "key", Value: mapsKey, Hosts: []string{"maps.example"}},
		"internal": {Type: config.CredentialClientCert, CertFile: "/etc/kojo/tls/tls.crt", KeyFile: "/etc/kojo/tls/tls.key", Hosts: []string{"mcp.internal.example"}},
		"gateway":  {Type: config.CredentialAWS, Region: "us-east-1", Service: "bedrock-agentcore", Hosts: []string{"gw.example"}},
		"tools":    {Type: config.CredentialGoogle, Audience: "https://tools-abc.a.run.app", Hosts: []string{"tools-abc.a.run.app"}},
		"graph":    {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{"mcp.graph.example"}},
		"crm-app": {Type: config.CredentialOAuthClient, ClientID: "abc", Value: clientSecret, TokenHosts: []string{"auth.crm.example"},
			Hosts: []string{"mcp.crm.example", "mcp.billing.example"}},
	}
}

// fakeCloud stands for the process's cloud identities. It counts each
// lookup (a Sources call) and each token or credential fetch; a lookup that
// fails, and a fetch that fails, say marker.
type fakeCloud struct {
	lookups, fetches     atomic.Int32
	failLookup, failNext atomic.Bool
	audience, scope      atomic.Value
}

func (f *fakeCloud) token(value string) cloudid.Token {
	return func(context.Context) (string, time.Time, error) {
		f.fetches.Add(1)
		if f.failNext.Load() {
			return "", time.Time{}, errors.New("token endpoint: " + marker)
		}
		return value, time.Now().Add(time.Hour), nil
	}
}

func (f *fakeCloud) lookup() error {
	f.lookups.Add(1)
	if f.failLookup.Load() {
		return errors.New("no identity found: " + marker)
	}
	return nil
}

func (f *fakeCloud) sources() cloudid.Sources {
	return cloudid.Sources{
		AWS: func(_ context.Context, region, roleARN string) (aws.CredentialsProvider, error) {
			if err := f.lookup(); err != nil {
				return nil, err
			}
			return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				f.fetches.Add(1)
				if f.failNext.Load() {
					return aws.Credentials{}, errors.New("sts: " + marker)
				}
				return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: awsSecret, SessionToken: awsSession, Source: "fake"}, nil
			}), nil
		},
		Google: func(_ context.Context, scopes []string) (cloudid.Token, error) {
			if err := f.lookup(); err != nil {
				return nil, err
			}
			f.scope.Store(strings.Join(scopes, " "))
			return f.token(googleToken), nil
		},
		GoogleID: func(_ context.Context, audience string) (cloudid.Token, error) {
			if err := f.lookup(); err != nil {
				return nil, err
			}
			f.audience.Store(audience)
			return f.token(googleToken), nil
		},
		Azure: func(_ context.Context, scope string) (cloudid.Token, error) {
			if err := f.lookup(); err != nil {
				return nil, err
			}
			f.scope.Store(scope)
			return f.token(azureToken), nil
		},
	}
}

// authorized is the request Apply's Auth makes of a plain request to u.
func authorized(t *testing.T, o mcpclient.Options, u string) *http.Request {
	t.Helper()
	require.NotNil(t, o.Auth)
	req := httptest.NewRequest(http.MethodPost, u, nil)
	require.NoError(t, o.Auth.Authorize(req))
	return req
}

// Server resolves every login of the design's examples: what Apply puts on
// the options, and what is refused before anything is sent.
func TestServerLogin(t *testing.T) {
	cloud := &fakeCloud{}
	r := mcplogin.New(mcplogin.Deps{Credentials: specCredentials(), Cloud: cloud.sources()})
	pair := base64.StdEncoding.EncodeToString([]byte("kojo:" + wikiPassword))
	header := func(name, value string) func(*testing.T, mcpclient.Options) {
		return func(t *testing.T, o mcpclient.Options) {
			assert.Equal(t, name, o.Header)
			assert.Equal(t, value, o.Value)
			assert.Nil(t, o.Auth)
		}
	}
	for _, c := range []struct {
		name   string
		srv    config.MCPServer
		kind   string
		check  func(*testing.T, mcpclient.Options)
		cert   bool
		secret []string
	}{
		{name: "header", srv: config.MCPServer{URL: "https://mcp.docs.example/mcp", Credential: "docs-key"}, kind: "header",
			check: header("Authorization", "Bearer "+docsKey), secret: []string{docsKey, "Bearer " + docsKey}},
		{name: "basic", srv: config.MCPServer{URL: "https://wiki.example/mcp", Credential: "wiki"}, kind: "basic",
			check: header("Authorization", "Basic "+pair), secret: []string{wikiPassword, pair, "Basic " + pair}},
		{name: "query", srv: config.MCPServer{URL: "https://maps.example/mcp", Credential: "maps"}, kind: "query",
			check: func(t *testing.T, o mcpclient.Options) {
				assert.Empty(t, o.Header)
				req := authorized(t, o, "https://maps.example/mcp")
				assert.Equal(t, mapsKey, req.URL.Query().Get("key"))
			}, secret: []string{mapsKey, url.QueryEscape(mapsKey)}},
		{name: "client certificate beside a credential", srv: config.MCPServer{URL: "https://mcp.internal.example/mcp", ClientCert: "internal", Credential: "docs-key"},
			kind: "header", check: header("Authorization", "Bearer "+docsKey), cert: true},
		{name: "client certificate alone", srv: config.MCPServer{URL: "https://mcp.internal.example/mcp", ClientCert: "internal"}, kind: "none",
			check: header("", ""), cert: true},
		{name: "aws", srv: config.MCPServer{URL: "https://gw.example/mcp", Credential: "gateway"}, kind: "aws",
			check: func(t *testing.T, o mcpclient.Options) {
				assert.Empty(t, o.Header)
				req := authorized(t, o, "https://gw.example/mcp")
				assert.True(t, strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/"), req.Header.Get("Authorization"))
				assert.Contains(t, req.Header.Get("Authorization"), "/us-east-1/bedrock-agentcore/aws4_request")
				assert.Equal(t, awsSession, req.Header.Get("X-Amz-Security-Token"))
			}, secret: []string{awsSecret, awsSession}},
		{name: "google", srv: config.MCPServer{URL: "https://tools-abc.a.run.app/mcp", Credential: "tools"}, kind: "google",
			check: func(t *testing.T, o mcpclient.Options) {
				assert.Equal(t, "Bearer "+googleToken, authorized(t, o, "https://tools-abc.a.run.app/mcp").Header.Get("Authorization"))
				assert.Equal(t, "https://tools-abc.a.run.app", cloud.audience.Load(), "an identity token for the audience")
			}, secret: []string{googleToken}},
		{name: "azure", srv: config.MCPServer{URL: "https://mcp.graph.example/mcp", Credential: "graph"}, kind: "azure",
			check: func(t *testing.T, o mcpclient.Options) {
				assert.Equal(t, "Bearer "+azureToken, authorized(t, o, "https://mcp.graph.example/mcp").Header.Get("Authorization"))
				assert.Equal(t, "api://0000/.default", cloud.scope.Load())
			}, secret: []string{azureToken}},
		{name: "no login", srv: config.MCPServer{URL: "https://mcp.docs.example/mcp"}, kind: "none", check: header("", "")},
		{name: "a command server", srv: config.MCPServer{Command: []string{"srv"}, Env: map[string]config.MCPEnv{"T": {Credential: "docs-key", Hosts: []string{"x"}}}},
			kind: "none", check: header("", "")},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, err := r.Server(context.Background(), store.ScopeOrg, "srv", c.srv)
			require.NoError(t, err)
			assert.Equal(t, c.kind, l.Kind)
			o := l.Apply(mcpclient.Options{Timeout: time.Second})
			assert.Equal(t, time.Second, o.Timeout, "the rest of the options are kept")
			c.check(t, o)
			assert.Equal(t, c.cert, o.ClientCert != nil, "the client certificate")
			assert.Subset(t, l.Secrets(), c.secret, "the values no text may show, as of now")
		})
	}

	// A client credentials entry's client is checked before any request:
	// the entries below point at a listener that must accept nothing.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	listening := ln.Addr().String()
	billing := func(client string) config.MCPServer {
		return config.MCPServer{URL: "https://" + listening + "/mcp", OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: client}}
	}

	refusals := []struct {
		name string
		srv  config.MCPServer
		kind mcplogin.Kind
		msg  string
	}{
		{"client credentials with an unknown client", billing("nope"), mcplogin.NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"client credentials with a client of another type", billing("docs-key"), mcplogin.Refused,
			"credential docs-key is of type header: an oauth block's client names a credential of type oauth_client"},
		{"client credentials for a host the client does not list", billing("crm-app"), mcplogin.Refused,
			"the credential crm-app may not be sent to " + listening + ": kojo.yaml lists the hosts it is for (credentials.crm-app.hosts)"},
		{"a client certificate as the credential", config.MCPServer{URL: "https://mcp.internal.example/mcp", Credential: "internal"}, mcplogin.Refused,
			"credential internal is of type client_cert: name it as the server's client_cert"},
		{"an OAuth client as the credential", config.MCPServer{URL: "https://mcp.crm.example/mcp", Credential: "crm-app"}, mcplogin.Refused,
			"credential crm-app is of type oauth_client: name it in the server's oauth block as client"},
		{"a client_cert of another type", config.MCPServer{URL: "https://mcp.internal.example/mcp", ClientCert: "docs-key"}, mcplogin.Refused,
			"credential docs-key is of type header: a server's client_cert names a credential of type client_cert"},
		{"a host the credential does not list", config.MCPServer{URL: "https://elsewhere.example/mcp", Credential: "wiki"}, mcplogin.Refused,
			"the credential wiki may not be sent to elsewhere.example: kojo.yaml lists the hosts it is for (credentials.wiki.hosts)"},
		{"a port the credential does not list", config.MCPServer{URL: "https://gw.example:8443/mcp", Credential: "gateway"}, mcplogin.Refused,
			"the credential gateway may not be sent to gw.example:8443: kojo.yaml lists the hosts it is for (credentials.gateway.hosts)"},
		{"a cloud identity for a host it does not list", config.MCPServer{URL: "https://evil.example/mcp", Credential: "tools"}, mcplogin.Refused,
			"the credential tools may not be sent to evil.example: kojo.yaml lists the hosts it is for (credentials.tools.hosts)"},
		{"a client certificate for a host it does not list", config.MCPServer{URL: "https://mcp.docs.example/mcp", ClientCert: "internal", Credential: "docs-key"}, mcplogin.Refused,
			"the credential internal may not be sent to mcp.docs.example: kojo.yaml lists the hosts it is for (credentials.internal.hosts)"},
		{"a client certificate for a host written with a line separator", config.MCPServer{URL: "https://%E2%80%A8mcp.internal.example/mcp", ClientCert: "internal"}, mcplogin.Refused,
			"the url of the MCP server srv has the host %E2%80%A8mcp.internal.example, which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; write an internationalized name in its xn-- form"},
		{"a client certificate for a host written with the Kelvin sign", config.MCPServer{URL: "https://%E2%84%AAmcp.internal.example:8443/mcp", ClientCert: "internal"}, mcplogin.Refused,
			"the url of the MCP server srv has the host %E2%84%AAmcp.internal.example:8443, which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; write an internationalized name in its xn-- form"},
		{"an unknown credential", config.MCPServer{URL: "https://mcp.docs.example/mcp", Credential: "nope"}, mcplogin.NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"an unknown client_cert", config.MCPServer{URL: "https://mcp.docs.example/mcp", ClientCert: "nope"}, mcplogin.NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"a stored login without secrets.key", config.MCPServer{URL: "https://mcp.tracker.example/mcp", OAuth: &config.MCPOAuth{}}, mcplogin.NoKey,
			"no secrets key: set secrets.key in kojo.yaml"},
	}
	before := cloud.lookups.Load()
	for _, c := range refusals {
		t.Run(c.name, func(t *testing.T) {
			l, err := r.Server(context.Background(), store.ScopeOrg, "srv", c.srv)
			require.EqualError(t, err, c.msg)
			assert.Equal(t, c.kind, mcplogin.KindOf(err))
			assert.Nil(t, l)
		})
	}
	assert.Equal(t, before, cloud.lookups.Load(), "no cloud identity is looked up for a server it is not for")
	assert.Zero(t, accepted.Load(), "nothing was sent for a client credentials entry whose client is refused")
}

// A cloud identity is looked up once per credential, and its token fetched
// once until it is due: two dials make one token fetch.
func TestCloudTokensAreCachedAcrossDials(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "tools", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "lookup"}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{}, nil, nil
	})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	var refused atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+googleToken {
			refused.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	cloud := &fakeCloud{}
	r := mcplogin.New(mcplogin.Deps{Cloud: cloud.sources(), Credentials: map[string]config.NamedCredential{
		"tools": {Type: config.CredentialGoogle, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}, Hosts: []string{host}},
	}})
	server := config.MCPServer{URL: srv.URL + "/mcp", Credential: "tools", Tools: []string{"*"}}
	for range 2 {
		l, err := r.Server(context.Background(), store.ScopeOrg, "tools", server)
		require.NoError(t, err)
		cl, err := mcpclient.DialURL(context.Background(), server.URL, l.Apply(mcpclient.Options{Dev: true}))
		require.NoError(t, err)
		tools, err := cl.Tools(context.Background())
		require.NoError(t, err)
		assert.Len(t, tools, 1)
		require.NoError(t, cl.Close())
		assert.Contains(t, l.Secrets(), googleToken, "the token the dial used is a secret of the login")
	}
	assert.Zero(t, refused.Load())
	assert.Equal(t, int32(1), cloud.lookups.Load(), "the identity is looked up once")
	assert.Equal(t, int32(1), cloud.fetches.Load(), "and its token fetched once")
	assert.Equal(t, "https://www.googleapis.com/auth/cloud-platform", cloud.scope.Load(), "an access token for the scopes")
}

// A cloud identity that does not resolve says so in fixed words, at either
// point it can fail: when it is looked up, before the dial, and at the
// first request, where the transport reports the failure as an
// *mcpclient.AuthError. The provider's own words are in the log only.
func TestACloudIdentityThatDoesNotResolve(t *testing.T) {
	for _, c := range []struct {
		identity string
		cred     config.NamedCredential
	}{
		{"AWS", config.NamedCredential{Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", RoleARN: "arn:aws:iam::123456789012:role/kojo"}},
		{"Google", config.NamedCredential{Type: config.CredentialGoogle, Audience: "https://tools.example"}},
		{"Azure", config.NamedCredential{Type: config.CredentialAzure, Scope: "api://0000/.default"}},
	} {
		fixed := "the " + c.identity + " identity did not resolve: see the server log"
		for _, point := range []string{"looked up", "first request"} {
			t.Run(c.identity+" "+point, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
				defer srv.Close()
				var log bytes.Buffer
				cloud := &fakeCloud{}
				c.cred.Hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
				r := mcplogin.New(mcplogin.Deps{Cloud: cloud.sources(), Log: slog.New(slog.NewTextHandler(&log, nil)),
					Credentials: map[string]config.NamedCredential{"id": c.cred}})
				server := config.MCPServer{URL: srv.URL + "/mcp", Credential: "id", Tools: []string{"*"}}

				var err error
				if point == "looked up" {
					cloud.failLookup.Store(true)
					_, err = r.Server(context.Background(), store.ScopeOrg, "docs", server)
					require.EqualError(t, err, fixed)
					assert.Equal(t, mcplogin.Upstream, mcplogin.KindOf(err))
				} else {
					cloud.failNext.Store(true)
					l, serr := r.Server(context.Background(), store.ScopeOrg, "docs", server)
					require.NoError(t, serr)
					_, err = mcpclient.DialURL(context.Background(), server.URL, l.Apply(mcpclient.Options{Dev: true}))
					require.Error(t, err)
					var authErr *mcpclient.AuthError
					require.ErrorAs(t, err, &authErr, "the transport sent nothing")
					var le *mcplogin.Error
					require.ErrorAs(t, err, &le)
					assert.Equal(t, fixed, le.Msg)
					assert.Equal(t, mcplogin.Upstream, le.Kind)
				}
				assert.Equal(t, fixed, mcplogin.Message(err), "what a note, a tool result or doctor's detail shows")
				assert.NotContains(t, err.Error(), marker, "the provider's words are not in the error")
				assert.Contains(t, log.String(), marker, "they are in the log")
				assert.Contains(t, log.String(), "level=WARN", "a real failure is a warning")
				assert.Contains(t, log.String(), "server=docs")
				assert.Zero(t, hits.Load(), "nothing reached the server")
			})
		}
	}
}

// Message is the Msg of the *Error an error holds, whatever wraps it, and
// the error's own text otherwise.
func TestMessage(t *testing.T) {
	inner := &mcplogin.Error{Kind: mcplogin.Upstream, Msg: "fixed words"}
	assert.Equal(t, "fixed words", mcplogin.Message(errors.Join(errors.New("other"), inner)))
	assert.Equal(t, "fixed words", mcplogin.Message(&mcpclient.AuthError{Err: inner}))
	assert.Equal(t, "plain", mcplogin.Message(errors.New("plain")))
	assert.Empty(t, mcplogin.Message(nil), "no error has no words")
}

// Secrets gives the secrets of the credentials named, whatever their type,
// for a text about a server whose login was never resolved; a name
// kojo.yaml does not hold, and a credential with no value, give nothing.
func TestResolverSecrets(t *testing.T) {
	r := mcplogin.New(mcplogin.Deps{Credentials: specCredentials(), Cloud: (&fakeCloud{}).sources()})
	pair := base64.StdEncoding.EncodeToString([]byte("kojo:" + wikiPassword))
	got := r.Secrets("docs-key", "wiki", "maps", "crm-app", "graph", "internal", "nope", "")
	for _, want := range []string{docsKey, "Bearer " + docsKey, wikiPassword, pair, "Basic " + pair, mapsKey,
		url.QueryEscape(mapsKey), clientSecret} {
		assert.Contains(t, got, want)
	}
	assert.Len(t, got, 8, "each once, and nothing for a cloud identity, a certificate or a name not held")
	assert.Empty(t, r.Secrets())
}

// Redact takes each secret out as it is and escaped for a query, the
// longest first, so a secret that holds another leaves none of itself.
func TestRedact(t *testing.T) {
	const key = "a/b+c=d"
	text := "raw " + key + " escaped " + url.QueryEscape(key) + " header Bearer " + key + " none"
	assert.Equal(t, "raw [redacted] escaped [redacted] header [redacted] none",
		mcplogin.Redact(text, []string{key, "Bearer " + key, ""}))
	assert.Equal(t, text, mcplogin.Redact(text, nil))
}

// endedCloud is a cloudid.Sources whose lookups and fetches give the
// context's own error once it has ended, as the cloud libraries do, and
// otherwise a token.
func endedCloud() cloudid.Sources {
	token := func(ctx context.Context) (string, time.Time, error) {
		if err := ctx.Err(); err != nil {
			return "", time.Time{}, fmt.Errorf("token request: %w", err)
		}
		return azureToken, time.Now().Add(time.Hour), nil
	}
	source := func(ctx context.Context) (cloudid.Token, error) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("finding the identity: %w", err)
		}
		return token, nil
	}
	return cloudid.Sources{
		AWS: func(ctx context.Context, _, _ string) (aws.CredentialsProvider, error) {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("finding the identity: %w", err)
			}
			return aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
				if err := ctx.Err(); err != nil {
					return aws.Credentials{}, fmt.Errorf("sts: %w", err)
				}
				return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: awsSecret, SessionToken: awsSession, Source: "fake"}, nil
			}), nil
		},
		Google:   func(ctx context.Context, _ []string) (cloudid.Token, error) { return source(ctx) },
		GoogleID: func(ctx context.Context, _ string) (cloudid.Token, error) { return source(ctx) },
		Azure:    func(ctx context.Context, _ string) (cloudid.Token, error) { return source(ctx) },
	}
}

// A context that was cancelled or ran out, at the lookup or at a request,
// is no failure of the identity: nothing is logged above Debug, and the
// caller can still tell the context's end by errors.Is.
func TestAnEndedContextIsNoIdentityFailure(t *testing.T) {
	ended := map[string]func() (context.Context, error){
		"cancelled": func() (context.Context, error) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, context.Canceled
		},
		"timed out": func() (context.Context, error) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			return ctx, context.DeadlineExceeded
		},
	}
	for _, c := range []struct {
		identity string
		cred     config.NamedCredential
	}{
		{"AWS", config.NamedCredential{Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api"}},
		{"Google", config.NamedCredential{Type: config.CredentialGoogle, Audience: "https://tools.example"}},
		{"Azure", config.NamedCredential{Type: config.CredentialAzure, Scope: "api://0000/.default"}},
	} {
		for _, point := range []string{"looked up", "request"} {
			for how, end := range ended {
				t.Run(c.identity+" "+point+" "+how, func(t *testing.T) {
					var log bytes.Buffer
					c.cred.Hosts = []string{"mcp.example"}
					r := mcplogin.New(mcplogin.Deps{Cloud: endedCloud(),
						Log:         slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
						Credentials: map[string]config.NamedCredential{"id": c.cred}})
					server := config.MCPServer{URL: "https://mcp.example/mcp", Credential: "id", Tools: []string{"*"}}
					ctx, want := end()

					var err error
					if point == "looked up" {
						_, err = r.Server(ctx, store.ScopeOrg, "docs", server)
					} else {
						l, serr := r.Server(context.Background(), store.ScopeOrg, "docs", server)
						require.NoError(t, serr)
						o := l.Apply(mcpclient.Options{})
						require.NotNil(t, o.Auth)
						err = o.Auth.Authorize(httptest.NewRequest(http.MethodPost, server.URL, nil).WithContext(ctx))
					}
					require.Error(t, err)
					assert.ErrorIs(t, err, want, "the caller sees the context's end")
					assert.NotContains(t, log.String(), "level=WARN", "no warning for a context that ended")
					assert.NotContains(t, log.String(), "level=ERROR")
				})
			}
		}
	}
}
