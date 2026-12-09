package main

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/mcplogin/mcplogintest"
	"github.com/xavidop/kojo/internal/store"
)

// The demo's secrets key, and the client a demo server signs in as with
// client credentials. They are made up, exist only in this program and
// protect nothing.
const (
	demoSecretsKey   = "dashdev-demo-secrets-key-protects-nothing"
	demoClientID     = "kojo-demo"
	demoClientSecret = "demo-client-secret"
)

// demoAdmin is who connected the demo's servers.
var demoAdmin = mcplogin.Person{Subject: "ana", Actor: "ana@acme.test", Label: "ana@acme.test"}

// loginDemo is the fake authorization server and MCP server of the demo's
// logins (mcplogintest, plain http on 127.0.0.1, which dev mode accepts).
// The browser signs in on its page, so Connect works in the demo.
type loginDemo struct {
	fake   *mcplogintest.Server
	origin string
}

// startLogins starts the fake and gives boot what the demo's logins need: a
// secrets key and credentials of every type, all of them made up.
func startLogins(boot *config.Boot) (*loginDemo, error) {
	fake, err := mcplogintest.Start(mcplogintest.Options{
		IDToken: map[string]any{"preferred_username": mcplogintest.Account},
		Clients: map[string]string{demoClientID: demoClientSecret},
	})
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(fake.URL)
	if err != nil {
		fake.Close()
		return nil, err
	}
	boot.Secrets.Key = demoSecretsKey
	boot.Credentials = demoCredentials(u.Host)
	return &loginDemo{fake: fake, origin: u.Scheme + "://" + u.Host}, nil
}

// Close stops the fake.
func (d *loginDemo) Close() {
	if d != nil {
		d.fake.Close()
	}
}

// serves reports whether raw is an address of the fake, which the demo
// dials for real: every other server's tools are made up (liveTools).
func (d *loginDemo) serves(raw string) bool {
	u, err := url.Parse(raw)
	return d != nil && err == nil && u.Scheme+"://"+u.Host == d.origin
}

// demoCredentials are kojo.yaml's credentials in the demo: the engines'
// keys (demoBoot) and one of every type for the MCP servers' selects. The
// fake's host is fakeHost; the other hosts are names only, which nothing
// dials.
func demoCredentials(fakeHost string) map[string]config.NamedCredential {
	creds := map[string]config.NamedCredential{
		"linear":      {Value: "demo-linear-key", Hosts: []string{"mcp.linear.app"}},
		"docs":        {Value: "demo-docs-token", Hosts: []string{"docs.acme.test"}},
		"wiki-basic":  {Type: config.CredentialBasic, Username: "kojo", Value: "demo-password", Hosts: []string{"wiki.acme.test"}},
		"search-key":  {Type: config.CredentialQuery, Param: "key", Value: "demo-search-key", Hosts: []string{"search.acme.test"}},
		"acme-client": {Type: config.CredentialClientCert, CertFile: "/etc/kojo/acme-client.pem", KeyFile: "/etc/kojo/acme-client-key.pem", Hosts: []string{fakeHost}},
		"aws-tools":   {Type: config.CredentialAWS, Region: "eu-west-1", Service: "execute-api", Hosts: []string{"tools.execute-api.eu-west-1.amazonaws.com"}},
		"gcp-tools":   {Type: config.CredentialGoogle, Audience: "https://tools.acme.test", Hosts: []string{"tools.acme.test"}},
		"entra-tools": {Type: config.CredentialAzure, Scope: "api://acme-tools/.default", Hosts: []string{"tools.acme.test"}},
		"crm-client": {Type: config.CredentialOAuthClient, ClientID: demoClientID, Value: demoClientSecret,
			TokenHosts: []string{fakeHost}, Hosts: []string{fakeHost}},
	}
	maps.Copy(creds, demoBoot.Credentials)
	return creds
}

// seed declares the org's servers that sign in with OAuth at the fake and
// makes their logins as the demo's admin would, in process: tracker
// connected and with a note, crm not connected, wiki needing a new
// sign-in, and the login of jira, a server removed since, which is a login
// without a server.
func (d *loginDemo) seed(ctx context.Context, cfg *config.Manager, st store.Store, logins *mcplogin.Resolver) error {
	servers := maps.Clone(cfg.Snapshot("").MCP.Servers)
	if servers == nil {
		servers = map[string]config.MCPServer{}
	}
	servers["tracker"] = config.MCPServer{URL: d.fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"whoami"}, Skills: []string{"fix-bug", "triage"}}
	servers["crm"] = config.MCPServer{URL: d.fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}, Skills: []string{"daily-digest"}}
	servers["wiki"] = config.MCPServer{URL: d.fake.URL, OAuth: &config.MCPOAuth{}, ClientCert: "acme-client", Tools: []string{"*"}, Skills: []string{"docs-sync"}}
	servers["jira"] = config.MCPServer{URL: d.fake.URL, OAuth: &config.MCPOAuth{}, Tools: []string{"*"}}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers}, "ana@acme.test", "servers that sign in with OAuth"); err != nil {
		return err
	}
	for _, name := range []string{"tracker", "wiki", "jira"} {
		if err := d.connect(ctx, cfg, logins, name); err != nil {
			return err
		}
	}
	// What the resolver writes when the provider refuses the refresh
	// token: the login needs an admin to connect it again.
	now := time.Now()
	if _, err := st.UpdateMCPLogin(ctx, store.ScopeOrg, "wiki", func(l *store.MCPLogin) error {
		l.Status, l.LastFailure = store.MCPLoginNeedsLogin, "the provider refused the refresh token (invalid_grant)"
		l.Sealed, l.KeyID, l.Refreshable = nil, "", false
		l.ConnectedAt, l.Expiry = now.Add(-9*24*time.Hour), now.Add(-2*24*time.Hour)
		return nil
	}); err != nil {
		return err
	}
	delete(servers, "jira")
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: servers}, "ana@acme.test", "jira's tools come from tracker now"); err != nil {
		return err
	}
	// A note on the connected server, so Settings › MCP servers shows a
	// login and a written note on one server.
	return st.AddMemory(ctx, &store.Memory{Kind: store.MemorySource, Server: "tracker", Topic: "Tracker",
		Source: "user:ana@acme.test", CreatedAt: now.Add(-3 * 24 * time.Hour),
		Content: "Tracker is the support team's queue, read as the account kōjō signed in with. Engineering's issues are in Linear: trust Linear when the two differ."})
}

// connect signs in to the org's server called name as demoAdmin: Begin,
// the fake's "Approve", and Finish with what it sent back.
func (d *loginDemo) connect(ctx context.Context, cfg *config.Manager, logins *mcplogin.Resolver, name string) error {
	own := func(scope, server string) (config.MCPServer, bool) {
		servers, ok := cfg.OwnMCPServers(scope)
		srv, has := servers[server]
		return srv, ok && has
	}
	srv, _ := own(store.ScopeOrg, name)
	started, err := logins.Begin(ctx, store.ScopeOrg, name, srv, demoAdmin)
	if err != nil {
		return fmt.Errorf("demo login %s: %w", name, err)
	}
	back, err := d.fake.Approve(ctx, started.AuthorizeURL)
	if err != nil {
		return fmt.Errorf("demo login %s: %w", name, err)
	}
	if f := logins.Finish(ctx, started.Cookie, back.Query(), demoAdmin, own); f.Result != mcplogin.ResultConnected {
		return fmt.Errorf("demo login %s: the sign-in ended %s", name, f.Result)
	}
	return nil
}

// liveOf is the tools a server listed, as GET /api/v1/mcp/servers gives them.
func liveOf(tools []mcpclient.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{"name": t.Name, "description": t.Description,
			"read_only": t.ReadOnly != nil && *t.ReadOnly, "destructive": t.Destructive != nil && *t.Destructive})
	}
	return out
}
