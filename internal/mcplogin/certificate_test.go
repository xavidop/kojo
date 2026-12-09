package mcplogin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cloudid"
	"github.com/xavidop/kojo/internal/config"
)

// certPair writes a self-signed client certificate valid until notAfter,
// and its key, to dir as name.crt and name.key.
func certPair(t *testing.T, dir, name string, notAfter time.Time) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kojo"},
		NotBefore:    notAfter.Add(-90 * 24 * time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), 0o600))
	return certFile, keyFile
}

// Check refuses what Server refuses of the names an entry gives, in
// Server's words, before it reads a file, the store or the network: a name
// kojo.yaml does not hold first, whichever field gives it, then a url
// Server sends nothing to, a type a field cannot take or a host outside a
// credential's hosts.
func TestCheck(t *testing.T) {
	var lookups atomic.Int32
	creds := map[string]config.NamedCredential{
		"docs-key": {Value: "docs-key-0123456789", Hosts: []string{"mcp.docs.example", "mcp.internal.example"}},
		// Files that do not exist: Check reads none.
		"internal": {Type: config.CredentialClientCert, CertFile: "/nonexistent/tls.crt", KeyFile: "/nonexistent/tls.key", Hosts: []string{"mcp.internal.example"}},
		"crm-app": {Type: config.CredentialOAuthClient, ClientID: "abc", Value: "crm-secret-0123456789", TokenHosts: []string{"auth.crm.example"},
			Hosts: []string{"mcp.crm.example"}},
		"gateway": {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{"gw.example"}},
	}
	r := New(Deps{Credentials: creds, Cloud: cloudid.Sources{AWS: func(context.Context, string, string) (aws.CredentialsProvider, error) {
		lookups.Add(1)
		return nil, assert.AnError
	}}})
	cc := func(client string) config.MCPServer {
		return config.MCPServer{URL: "https://mcp.crm.example/mcp", OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: client}}
	}
	for _, c := range []struct {
		name string
		srv  config.MCPServer
		kind Kind
		msg  string
	}{
		{"a header credential", config.MCPServer{URL: "https://mcp.docs.example/mcp", Credential: "docs-key"}, 0, ""},
		{"a client certificate beside a credential", config.MCPServer{URL: "https://mcp.internal.example/mcp", Credential: "docs-key", ClientCert: "internal"}, 0, ""},
		{"client credentials", cc("crm-app"), 0, ""},
		{"a cloud identity, not looked up", config.MCPServer{URL: "https://gw.example/mcp", Credential: "gateway"}, 0, ""},
		{"an OAuth sign-in", config.MCPServer{URL: "https://mcp.crm.example/mcp", OAuth: &config.MCPOAuth{}}, 0, ""},
		{"no login", config.MCPServer{URL: "https://mcp.docs.example/mcp"}, 0, ""},
		{"a command server", config.MCPServer{Command: []string{"srv"}, ClientCert: "nope"}, 0, ""},

		{"an unknown credential", config.MCPServer{URL: "https://mcp.docs.example/mcp", Credential: "nope"}, NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"an unknown client_cert beside a credential of a type it cannot take", config.MCPServer{URL: "https://mcp.internal.example/mcp", Credential: "internal", ClientCert: "nope"}, NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"an unknown client beside a client_cert of another type", config.MCPServer{URL: "https://mcp.crm.example/mcp", ClientCert: "docs-key",
			OAuth: &config.MCPOAuth{Grant: config.GrantClientCredentials, Client: "nope"}}, NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},
		{"an unknown client of an OAuth sign-in", config.MCPServer{URL: "https://mcp.crm.example/mcp", OAuth: &config.MCPOAuth{Client: "nope"}}, NotFound,
			"the credential nope is not one of kojo.yaml's credentials"},

		{"a client certificate as the credential", config.MCPServer{URL: "https://mcp.internal.example/mcp", Credential: "internal"}, Refused,
			"credential internal is of type client_cert: name it as the server's client_cert"},
		{"a host the credential does not list", config.MCPServer{URL: "https://elsewhere.example/mcp", Credential: "docs-key"}, Refused,
			"the credential docs-key may not be sent to elsewhere.example: kojo.yaml lists the hosts it is for (credentials.docs-key.hosts)"},
		{"a client_cert of another type", config.MCPServer{URL: "https://mcp.docs.example/mcp", ClientCert: "docs-key"}, Refused,
			"credential docs-key is of type header: a server's client_cert names a credential of type client_cert"},
		{"a client certificate for a host it does not list", config.MCPServer{URL: "https://mcp.docs.example/mcp", Credential: "docs-key", ClientCert: "internal"}, Refused,
			"the credential internal may not be sent to mcp.docs.example: kojo.yaml lists the hosts it is for (credentials.internal.hosts)"},
		{"a client of another type", cc("docs-key"), Refused,
			"credential docs-key is of type header: an oauth block's client names a credential of type oauth_client"},
		{"a client for a host it does not list", config.MCPServer{URL: "https://mcp.billing.example/mcp", OAuth: &config.MCPOAuth{Client: "crm-app"}}, Refused,
			"the credential crm-app may not be sent to mcp.billing.example: kojo.yaml lists the hosts it is for (credentials.crm-app.hosts)"},
		{"a host outside ASCII", config.MCPServer{URL: "https://%E2%80%AEmcp.docs.example/mcp", Credential: "docs-key"}, Refused,
			"the url of the MCP server srv has the host %E2%80%AEmcp.docs.example, which holds a byte outside ASCII or a percent-escape: kōjō sends nothing there; write an internationalized name in its xn-- form"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := r.Check("srv", c.srv)
			if c.msg == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, c.msg)
			assert.Equal(t, c.kind, KindOf(err))
			// Server says the same of an entry it refuses before any
			// request (an oauth block's login is the store's or a token's).
			if c.srv.OAuth == nil {
				_, serr := r.Server(context.Background(), "org", "srv", c.srv)
				assert.Equal(t, Message(serr), c.msg, "Server's words")
			}
		})
	}
	assert.Zero(t, lookups.Load(), "Check looks up no cloud identity")
	r.mu.Lock()
	assert.Empty(t, r.certs, "Check keeps no certificate")
	r.mu.Unlock()
}

// Certificate is the client certificate a dial presents, parsed once its
// key is checked: a file that does not parse and a key that is not the
// certificate's are told apart, in words that name the certificate file
// and nothing the files hold, and a rotated file is read again.
func TestCertificate(t *testing.T) {
	dir := t.TempDir()
	notAfter := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	certFile, keyFile := certPair(t, dir, "good", notAfter)
	_, otherKey := certPair(t, dir, "other", notAfter)
	garbage := filepath.Join(dir, "garbage.crt")
	require.NoError(t, os.WriteFile(garbage, []byte("not a certificate"), 0o600))
	keyPEM, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	client := func(cert, key string) config.NamedCredential {
		return config.NamedCredential{Type: config.CredentialClientCert, CertFile: cert, KeyFile: key, Hosts: []string{"mcp.internal.example"}}
	}
	r, log := testResolver(Deps{Credentials: map[string]config.NamedCredential{
		"good":     client(certFile, keyFile),
		"mismatch": client(certFile, otherKey),
		"garbage":  client(garbage, keyFile),
		"missing":  client(filepath.Join(dir, "none.crt"), keyFile),
		"keyless":  client(certFile, filepath.Join(dir, "none.key")),
		"docs-key": {Value: "docs-key-0123456789"},
	}})

	leaf, err := r.Certificate("good")
	require.NoError(t, err)
	assert.Equal(t, notAfter, leaf.NotAfter)

	for _, c := range []struct {
		name string
		kind Kind
		msg  string
	}{
		{"mismatch", 0, "certificate " + certFile + " does not match its key"},
		{"keyless", 0, "certificate " + certFile + " does not match its key"},
		{"garbage", 0, "certificate " + garbage + " does not parse"},
		{"missing", 0, "certificate " + filepath.Join(dir, "none.crt") + " does not parse"},
		{"nope", NotFound, "the credential nope is not one of kojo.yaml's credentials"},
		{"docs-key", Refused, "credential docs-key is of type header: a server's client_cert names a credential of type client_cert"},
	} {
		leaf, err := r.Certificate(c.name)
		require.EqualError(t, err, c.msg, c.name)
		assert.Equal(t, c.kind, KindOf(err), c.name)
		assert.Nil(t, leaf, c.name)
	}
	assert.Contains(t, log.String(), "does not match its key", "the cause is logged")
	assert.NotContains(t, log.String(), string(keyPEM), "never what a file holds")
	assert.NotContains(t, log.String(), "not a certificate")

	// The certificate a dial presents is the one Certificate read: a
	// rotated pair is read again by both.
	later := notAfter.Add(365 * 24 * time.Hour)
	rotated, rotatedKey := certPair(t, t.TempDir(), "good", later)
	for _, f := range [][2]string{{rotated, certFile}, {rotatedKey, keyFile}} {
		b, err := os.ReadFile(f[0])
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(f[1], b, 0o600))
		mod := time.Now().Add(time.Minute)
		require.NoError(t, os.Chtimes(f[1], mod, mod))
	}
	leaf, err = r.Certificate("good")
	require.NoError(t, err)
	assert.Equal(t, later, leaf.NotAfter)
	present, err := r.clientCert("srv", config.MCPServer{URL: "https://mcp.internal.example/mcp", ClientCert: "good"})
	require.NoError(t, err)
	tc, err := present(nil)
	require.NoError(t, err)
	got, err := x509.ParseCertificate(tc.Certificate[0])
	require.NoError(t, err)
	assert.Equal(t, later, got.NotAfter)
}
