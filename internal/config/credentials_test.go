package config_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

func TestNamedCredentialDefaults(t *testing.T) {
	c := config.NamedCredential{Value: "k"}
	assert.Equal(t, "Authorization", c.HeaderName())
	assert.Equal(t, "Bearer k", c.HeaderValue())
	c = config.NamedCredential{Value: "k", Header: "x-api-key", Format: "%s"}
	assert.Equal(t, "x-api-key", c.HeaderName())
	assert.Equal(t, "k", c.HeaderValue())
}

const credBase = `
server:
  public_url: https://kojo.example.com
  auth:
    tokens:
      - name: admin
        token: "0123456789abcdef0123456789abcdef"
database:
  url: postgres://u:p@h/db
models:
  tiers:
    fast: { provider: anthropic, model: claude-opus-5-5 }
    strong: { provider: anthropic, model: claude-opus-5-5 }
sandbox:
  driver: fake
dev: true
forges:
  forgejo: { base_url: "https://f.example.com", token: "t", webhook_secret: "0123456789abcdef0123456789abcdef" }
`

func TestBootRefusesBadCredentials(t *testing.T) {
	env := func(n string) (string, bool) { return "", n == "EMPTY" }
	cases := map[string]string{
		"name":    "credentials:\n  Bad_Name: { value: key-0123456789 }\n",
		"forge":   "credentials:\n  forgejo: { value: key-0123456789 }\n",
		"empty":   "credentials:\n  a: { value: \"${EMPTY}\" }\n",
		"header":  "credentials:\n  a: { value: key-0123456789, header: \"bad header\" }\n",
		"format":  "credentials:\n  a: { value: key-0123456789, format: \"Bearer\" }\n",
		"format2": "credentials:\n  a: { value: key-0123456789, format: \"%s %s\" }\n",
		"crlf":    "credentials:\n  a: { value: \"key-0123456789\\r\\nX-Evil: 1\" }\n",
		"port":    "mcp:\n  private_hosts: [\"mcp.svc:8080\"]\n",
	}
	_, err := config.Parse([]byte(credBase), env)
	require.NoError(t, err, "the base file is valid")
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+extra), env)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "unmarshal")
			assert.NotContains(t, err.Error(), "X-Evil")
		})
	}
	_, err = config.Parse([]byte(credBase+"credentials:\n  anthropic: { value: key-0123456789, header: x-api-key, format: \"%s\" }\nmcp:\n  private_hosts: [mcp.svc]\n"), env)
	require.NoError(t, err)
}

// A credential's value is taken out, as text, of what an MCP server that
// was given it answers. A value of a few bytes would take ordinary text out
// of every answer, and cannot be kept out of one: the loader refuses a
// value shorter than 8 bytes, without quoting it.
func TestBootRefusesAShortCredential(t *testing.T) {
	env := func(n string) (string, bool) { return "abc", n == "SHORT" }
	for name, c := range map[string]struct {
		value string
		bytes int
	}{
		"one byte":             {"k", 1},
		"seven bytes":          {"1234567", 7},
		"from the environment": {`"${SHORT}"`, 3},
		"six bytes of three":   {"ééé", 6},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: "+c.value+" }\n"), env)
			require.ErrorContains(t, err, fmt.Sprintf("credentials.a.value is %d bytes: a credential shorter than 8 bytes cannot be kept out of what a server answers", c.bytes))
			assert.NotContains(t, err.Error(), "1234567")
			assert.NotContains(t, err.Error(), "abc")
		})
	}
	for name, value := range map[string]string{"eight bytes": "12345678", "eight bytes of four": "éééé"} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: "+value+" }\n"), env)
			require.NoError(t, err)
		})
	}
	// An empty value is said to be empty, once.
	_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: \"  \" }\n"), env)
	require.ErrorContains(t, err, "credentials.a.value is empty")
	assert.NotContains(t, err.Error(), "bytes")
}

func TestRedactedMasksCredentials(t *testing.T) {
	b := &config.Boot{Credentials: map[string]config.NamedCredential{"a": {Value: "secret"}}}
	assert.Equal(t, "***", b.Redacted().Credentials["a"].Value)
	assert.Equal(t, "secret", b.Credentials["a"].Value)
}

// The value is the one secret of every type: a header's key, a Basic
// password, a query key, a client secret. The other fields name things and
// are shown as they are.
func TestRedactedMasksEveryCredentialValue(t *testing.T) {
	b := &config.Boot{Credentials: map[string]config.NamedCredential{
		"key":    {Value: "header-key-1234"},
		"wiki":   {Type: config.CredentialBasic, Username: "kojo", Value: "wiki-password-1234", Hosts: []string{"wiki.example"}},
		"maps":   {Type: config.CredentialQuery, Param: "key", Value: "maps-key-1234", Hosts: []string{"maps.example"}},
		"crm":    {Type: config.CredentialOAuthClient, ClientID: "abc", Value: "client-secret-1234", TokenHosts: []string{"auth.crm.example"}, Hosts: []string{"mcp.crm.example"}},
		"cert":   {Type: config.CredentialClientCert, CertFile: "/etc/kojo/tls.crt", KeyFile: "/etc/kojo/tls.key", Hosts: []string{"mcp.internal.example"}},
		"aws":    {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{"gw.example"}},
		"google": {Type: config.CredentialGoogle, Audience: "https://tools.example", Hosts: []string{"tools.example"}},
		"azure":  {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: []string{"mcp.graph.example"}},
	}}
	r := b.Redacted()
	for _, name := range []string{"key", "wiki", "maps", "crm"} {
		assert.Equal(t, "***", r.Credentials[name].Value, name)
		assert.NotEqual(t, "***", b.Credentials[name].Value, "%s: the original keeps its value", name)
	}
	for _, name := range []string{"cert", "aws", "google", "azure"} {
		assert.Empty(t, r.Credentials[name].Value, "%s has no value to mask", name)
	}
	assert.Equal(t, "kojo", r.Credentials["wiki"].Username)
	assert.Equal(t, "key", r.Credentials["maps"].Param)
	assert.Equal(t, "abc", r.Credentials["crm"].ClientID)
	assert.Equal(t, "/etc/kojo/tls.key", r.Credentials["cert"].KeyFile)
	assert.Equal(t, "us-east-1", r.Credentials["aws"].Region)
}

// typesEnv gives the variables of the types' examples their values.
func typesEnv(n string) (string, bool) {
	switch n {
	case "DOCS_KEY", "WIKI_PASSWORD", "MAPS_KEY", "CRM_CLIENT_SECRET":
		return "value-of-" + n, true
	}
	return "", false
}

// The eight examples of the design's kojo.yaml, one per type. The client
// certificate's files do not exist: they are read at first use, not when
// kojo.yaml loads.
const credentialTypes = `credentials:
  docs-key:  {value: "${DOCS_KEY}", hosts: [mcp.docs.example, mcp.internal.example]}
  wiki:      {type: basic, username: kojo, value: "${WIKI_PASSWORD}", hosts: [wiki.example]}
  maps:      {type: query, param: key, value: "${MAPS_KEY}", hosts: [maps.example]}
  internal:  {type: client_cert, cert_file: /etc/kojo/tls/tls.crt, key_file: /etc/kojo/tls/tls.key, hosts: [mcp.internal.example]}
  gateway:   {type: aws, region: us-east-1, service: bedrock-agentcore, hosts: [gw.example]}
  tools:     {type: google, audience: "https://tools-abc.a.run.app", hosts: [tools-abc.a.run.app]}
  graph:     {type: azure, scope: "api://0000/.default", hosts: [mcp.graph.example]}
  crm-app:   {type: oauth_client, client_id: abc, value: "${CRM_CLIENT_SECRET}", token_hosts: [auth.crm.example], hosts: [mcp.crm.example, mcp.billing.example]}
`

func TestCredentialTypes(t *testing.T) {
	b, err := config.Parse([]byte(credBase+credentialTypes), typesEnv)
	require.NoError(t, err)
	for name, kind := range map[string]string{
		"docs-key": config.CredentialHeader,
		"wiki":     config.CredentialBasic,
		"maps":     config.CredentialQuery,
		"internal": config.CredentialClientCert,
		"gateway":  config.CredentialAWS,
		"tools":    config.CredentialGoogle,
		"graph":    config.CredentialAzure,
		"crm-app":  config.CredentialOAuthClient,
	} {
		require.Contains(t, b.Credentials, name)
		assert.Equal(t, kind, b.Credentials[name].Kind(), name)
	}
	assert.Equal(t, "header", config.NamedCredential{Type: "header"}.Kind())
	assert.Equal(t, []string{"auth.crm.example"}, b.Credentials["crm-app"].TokenHosts)

	// The other forms each type takes.
	for name, extra := range map[string]string{
		"a role":            "credentials:\n  a: {type: aws, region: eu-west-1, service: execute-api, role_arn: \"arn:aws:iam::123456789012:role/kojo\", hosts: [gw.example]}\n",
		"a role in a path":  "credentials:\n  a: {type: aws, region: us-gov-west-1, service: execute-api, role_arn: \"arn:aws-us-gov:iam::123456789012:role/team/kojo-mcp\", hosts: [gw.example]}\n",
		"scopes":            "credentials:\n  a: {type: google, scopes: [\"https://www.googleapis.com/auth/cloud-platform\"], hosts: [tools.example]}\n",
		"header written":    "credentials:\n  a: {type: header, value: key-0123456789, hosts: [mcp.example]}\n",
		"header, no hosts":  "credentials:\n  a: {type: header, value: key-0123456789}\n",
		"a port":            "credentials:\n  a: {type: oauth_client, client_id: abc, value: secret-0123456789, token_hosts: [\"auth.example:8443\", \"*.auth.example\"], hosts: [mcp.example]}\n",
		"param characters":  "credentials:\n  a: {type: query, param: \"api_key.v2~x-y\", value: key-0123456789, hosts: [maps.example]}\n",
		"a long param":      "credentials:\n  a: {type: query, param: " + strings.Repeat("p", 64) + ", value: key-0123456789, hosts: [maps.example]}\n",
		"user with symbols": "credentials:\n  a: {type: basic, username: \"kojo@acme.example\", value: password-1234, hosts: [wiki.example]}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+extra), typesEnv)
			require.NoError(t, err)
		})
	}
}

// Each refusal names the credential and the field it is about, and quotes
// no value.
func TestCredentialTypeValidation(t *testing.T) {
	const secret = "secret-value-1234"
	cred := func(fields string) string { return "credentials:\n  a: {" + fields + "}\n" }
	cases := []struct {
		name, yaml, field string
	}{
		{"an unknown type", cred("type: ldap, value: " + secret + ", hosts: [h.example]"), "type"},
		{"param on basic", cred("type: basic, username: kojo, value: " + secret + ", param: key, hosts: [h.example]"), "param"},
		{"header on query", cred("type: query, param: key, value: " + secret + ", header: x-key, hosts: [h.example]"), "header"},
		{"format on basic", cred("type: basic, username: kojo, value: " + secret + ", format: \"%s\", hosts: [h.example]"), "format"},
		{"value on aws", cred("type: aws, region: us-east-1, service: execute-api, value: " + secret + ", hosts: [h.example]"), "value"},
		{"token_hosts on header", cred("value: " + secret + ", token_hosts: [auth.example]"), "token_hosts"},
		{"username on header", cred("value: " + secret + ", username: kojo"), "username"},
		{"role_arn on google", cred("type: google, audience: x, role_arn: \"arn:aws:iam::123456789012:role/kojo\", hosts: [h.example]"), "role_arn"},

		{"basic without hosts", cred("type: basic, username: kojo, value: " + secret), "hosts"},
		{"query without hosts", cred("type: query, param: key, value: " + secret), "hosts"},
		{"client_cert without hosts", cred("type: client_cert, cert_file: /a.crt, key_file: /a.key"), "hosts"},
		{"aws without hosts", cred("type: aws, region: us-east-1, service: execute-api"), "hosts"},
		{"google without hosts", cred("type: google, audience: x"), "hosts"},
		{"azure without hosts", cred("type: azure, scope: \"api://0000/.default\""), "hosts"},
		{"oauth_client without hosts", cred("type: oauth_client, client_id: abc, value: " + secret + ", token_hosts: [auth.example]"), "hosts"},
		{"an empty hosts list", cred("type: basic, username: kojo, value: " + secret + ", hosts: []"), "hosts"},

		{"basic without username", cred("type: basic, value: " + secret + ", hosts: [h.example]"), "username"},
		{"basic without value", cred("type: basic, username: kojo, hosts: [h.example]"), "value"},
		{"basic with a short value", cred("type: basic, username: kojo, value: short, hosts: [h.example]"), "value"},
		{"a username with a colon", cred("type: basic, username: \"ko:jo\", value: " + secret + ", hosts: [h.example]"), "username"},
		{"a username with a control character", cred("type: basic, username: \"ko\\tjo\", value: " + secret + ", hosts: [h.example]"), "username"},

		{"query without param", cred("type: query, value: " + secret + ", hosts: [h.example]"), "param"},
		{"query without value", cred("type: query, param: key, hosts: [h.example]"), "value"},
		{"a param with a space", cred("type: query, param: \"api key\", value: " + secret + ", hosts: [h.example]"), "param"},
		{"a param with =", cred("type: query, param: \"key=x\", value: " + secret + ", hosts: [h.example]"), "param"},
		{"a param of 65 characters", cred("type: query, param: " + strings.Repeat("p", 65) + ", value: " + secret + ", hosts: [h.example]"), "param"},

		{"client_cert without cert_file", cred("type: client_cert, key_file: /a.key, hosts: [h.example]"), "cert_file"},
		{"client_cert without key_file", cred("type: client_cert, cert_file: /a.crt, hosts: [h.example]"), "key_file"},
		{"a relative cert_file", cred("type: client_cert, cert_file: tls/a.crt, key_file: /a.key, hosts: [h.example]"), "cert_file"},
		{"a relative key_file", cred("type: client_cert, cert_file: /a.crt, key_file: ./a.key, hosts: [h.example]"), "key_file"},

		{"aws without region", cred("type: aws, service: execute-api, hosts: [h.example]"), "region"},
		{"aws without service", cred("type: aws, region: us-east-1, hosts: [h.example]"), "service"},
		{"a region in capitals", cred("type: aws, region: US-EAST-1, service: execute-api, hosts: [h.example]"), "region"},
		{"a region of 33 characters", cred("type: aws, region: " + strings.Repeat("r", 33) + ", service: execute-api, hosts: [h.example]"), "region"},
		{"a service with _", cred("type: aws, region: us-east-1, service: execute_api, hosts: [h.example]"), "service"},
		{"a service of 65 characters", cred("type: aws, region: us-east-1, service: " + strings.Repeat("s", 65) + ", hosts: [h.example]"), "service"},
		{"a role_arn of a user", cred("type: aws, region: us-east-1, service: execute-api, role_arn: \"arn:aws:iam::123456789012:user/kojo\", hosts: [h.example]"), "role_arn"},
		{"a role_arn of sts", cred("type: aws, region: us-east-1, service: execute-api, role_arn: \"arn:aws:sts::123456789012:role/kojo\", hosts: [h.example]"), "role_arn"},
		{"a role_arn with a short account", cred("type: aws, region: us-east-1, service: execute-api, role_arn: \"arn:aws:iam::1234:role/kojo\", hosts: [h.example]"), "role_arn"},
		{"a role_arn without a name", cred("type: aws, region: us-east-1, service: execute-api, role_arn: \"arn:aws:iam::123456789012:role/\", hosts: [h.example]"), "role_arn"},
		{"a role_arn of another partition", cred("type: aws, region: us-east-1, service: execute-api, role_arn: \"arn:gcp:iam::123456789012:role/kojo\", hosts: [h.example]"), "role_arn"},

		{"google with audience and scopes", cred("type: google, audience: x, scopes: [y], hosts: [h.example]"), "audience"},
		{"google with neither", cred("type: google, hosts: [h.example]"), "audience"},
		{"google with an empty scope", cred("type: google, scopes: [\"\"], hosts: [h.example]"), "scopes"},
		{"google with two scopes in one", cred("type: google, scopes: [\"a b\"], hosts: [h.example]"), "scopes"},

		{"azure without scope", cred("type: azure, hosts: [h.example]"), "scope"},

		{"oauth_client without client_id", cred("type: oauth_client, value: " + secret + ", token_hosts: [auth.example], hosts: [h.example]"), "client_id"},
		{"oauth_client without value", cred("type: oauth_client, client_id: abc, token_hosts: [auth.example], hosts: [h.example]"), "value"},
		{"oauth_client with a short value", cred("type: oauth_client, client_id: abc, value: 1234567, token_hosts: [auth.example], hosts: [h.example]"), "value"},
		{"oauth_client without token_hosts", cred("type: oauth_client, client_id: abc, value: " + secret + ", hosts: [h.example]"), "token_hosts"},
		{"a token_hosts URL", cred("type: oauth_client, client_id: abc, value: " + secret + ", token_hosts: [\"https://auth.example\"], hosts: [h.example]"), "token_hosts"},
		{"a token_hosts wildcard", cred("type: oauth_client, client_id: abc, value: " + secret + ", token_hosts: [\"*\"], hosts: [h.example]"), "token_hosts"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+c.yaml), typesEnv)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "\n", "one refusal, for the case's own reason")
			assert.Contains(t, err.Error(), "credentials.a."+c.field)
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, err.Error(), "unmarshal")
		})
	}
}

// Every field but type and hosts belongs to some types and is refused on
// the others, so a field added to the struct cannot slip past the check.
func TestEveryCredentialFieldIsCheckedAgainstTheType(t *testing.T) {
	rt := reflect.TypeOf(config.NamedCredential{})
	for i := range rt.NumField() {
		f := rt.Field(i)
		key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if key == "type" || key == "hosts" {
			continue
		}
		t.Run(key, func(t *testing.T) {
			base := "type: azure, scope: api-scope, hosts: [h.example]"
			kind := "azure"
			if key == "scope" {
				base, kind = "type: aws, region: us-east-1, service: execute-api, hosts: [h.example]", "aws"
			}
			value := "x"
			if f.Type.Kind() == reflect.Slice {
				value = "[x]"
			}
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: {"+base+", "+key+": "+value+"}\n"), typesEnv)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "credentials.a."+key+" does not apply to type "+kind)
		})
	}
}

// Errors come in the credentials' name order, whatever the map's.
func TestCredentialErrorsInNameOrder(t *testing.T) {
	extra := "credentials:\n" +
		"  c: {type: basic, value: password-1234, hosts: [h.example]}\n" +
		"  a: {type: azure, hosts: [h.example]}\n" +
		"  b: {type: query, value: key-0123456789, hosts: [h.example]}\n"
	for range 20 {
		_, err := config.Parse([]byte(credBase+extra), typesEnv)
		require.Error(t, err)
		text := err.Error()
		a, b, c := strings.Index(text, "credentials.a."), strings.Index(text, "credentials.b."), strings.Index(text, "credentials.c.")
		require.True(t, a >= 0 && b >= 0 && c >= 0, text)
		require.True(t, a < b && b < c, text)
	}
}

func TestBasicHeaderValue(t *testing.T) {
	c := config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: "s3cr3t-pw"}
	assert.True(t, c.AsHeader())
	assert.Equal(t, "Authorization", c.HeaderName())
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("kojo:s3cr3t-pw")), c.HeaderValue())
	assert.Equal(t, "Basic a29qbzpzM2NyM3QtcHc=", c.HeaderValue())

	assert.True(t, config.NamedCredential{Value: "k"}.AsHeader())
	// The other types are not sent in a header: they have no header value,
	// so nothing that sets one sends their secret.
	for _, kind := range []string{config.CredentialQuery, config.CredentialClientCert, config.CredentialAWS, config.CredentialGoogle, config.CredentialAzure, config.CredentialOAuthClient} {
		c := config.NamedCredential{Type: kind, Value: "not-a-header-1234"}
		assert.False(t, c.AsHeader(), kind)
		assert.Empty(t, c.HeaderValue(), kind)
	}
}

func TestCredentialSecrets(t *testing.T) {
	query := config.NamedCredential{Type: config.CredentialQuery, Param: "key", Value: "k&y=1/2"}
	assert.ElementsMatch(t, []string{"k&y=1/2", "k%26y%3D1%2F2"}, query.Secrets())
	// A key that escaping does not change is listed once.
	assert.Equal(t, []string{"plain-key-1234"}, config.NamedCredential{Type: config.CredentialQuery, Value: "plain-key-1234"}.Secrets())

	assert.ElementsMatch(t, []string{"header-key-1234", "Bearer header-key-1234"}, config.NamedCredential{Value: "header-key-1234"}.Secrets())
	assert.Equal(t, []string{"header-key-1234"}, config.NamedCredential{Value: "header-key-1234", Header: "x-api-key", Format: "%s"}.Secrets())

	pair := base64.StdEncoding.EncodeToString([]byte("kojo:s3cr3t-pw"))
	assert.ElementsMatch(t, []string{"s3cr3t-pw", pair, "Basic " + pair},
		config.NamedCredential{Type: config.CredentialBasic, Username: "kojo", Value: "s3cr3t-pw"}.Secrets())

	assert.Equal(t, []string{"client-secret-1234"}, config.NamedCredential{Type: config.CredentialOAuthClient, ClientID: "abc", Value: "client-secret-1234"}.Secrets())

	for _, c := range []config.NamedCredential{
		{Type: config.CredentialClientCert, CertFile: "/a.crt", KeyFile: "/a.key"},
		{Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api"},
		{Type: config.CredentialGoogle, Audience: "x"},
		{Type: config.CredentialAzure, Scope: "y"},
	} {
		assert.Empty(t, c.Secrets(), c.Kind())
	}
	// No value, nothing to keep out: not even the format's "Bearer ".
	assert.Empty(t, config.NamedCredential{}.Secrets())
}

// An oauth_client's secret goes only to its token_hosts, matched as hosts
// are; a credential without token_hosts sends it nowhere.
func TestAllowsTokenHost(t *testing.T) {
	c := config.NamedCredential{Type: config.CredentialOAuthClient, TokenHosts: []string{"auth.crm.example", "*.login.example", "idp.internal:8443"}}
	for host, want := range map[string]bool{
		"auth.crm.example":      true,
		"AUTH.crm.example":      true,
		"a.login.example":       true,
		"idp.internal:8443":     true,
		"idp.internal":          false,
		"auth.crm.example:8443": false,
		"mcp.crm.example":       false,
		"login.example":         false,
	} {
		assert.Equal(t, want, c.AllowsTokenHost(host), host)
	}
	assert.False(t, config.NamedCredential{Type: config.CredentialOAuthClient}.AllowsTokenHost("auth.crm.example"))
	assert.False(t, config.NamedCredential{Value: "k"}.AllowsTokenHost("auth.crm.example"))

	// Hosts are open, when empty, for a header credential only: every
	// other type needs them, and one built without them goes nowhere.
	assert.True(t, config.NamedCredential{Value: "k"}.AllowsHost("mcp.example"))
	assert.True(t, config.NamedCredential{Type: config.CredentialHeader, Value: "k"}.AllowsHost("mcp.example"))
	for _, kind := range []string{config.CredentialBasic, config.CredentialQuery, config.CredentialClientCert, config.CredentialAWS, config.CredentialGoogle, config.CredentialAzure, config.CredentialOAuthClient} {
		assert.False(t, config.NamedCredential{Type: kind}.AllowsHost("mcp.example"), kind)
	}
}

// The list of credentials is what an admin needs to name one in
// settings/mcp: its name, its type and its hosts, never its value.
func TestCredentialListHasNoValue(t *testing.T) {
	b, err := config.Parse([]byte(credBase+credentialTypes), typesEnv)
	require.NoError(t, err)
	list := b.CredentialList()
	require.Len(t, list, 8)
	var names []string
	for _, c := range list {
		names = append(names, c.Name)
	}
	assert.Equal(t, []string{"crm-app", "docs-key", "gateway", "graph", "internal", "maps", "tools", "wiki"}, names)
	assert.Equal(t, config.CredentialInfo{Name: "crm-app", Type: "oauth_client", Hosts: []string{"mcp.crm.example", "mcp.billing.example"}}, list[0])
	assert.Equal(t, "header", list[1].Type)

	raw, err := json.Marshal(list)
	require.NoError(t, err)
	for _, v := range []string{"value-of-DOCS_KEY", "value-of-WIKI_PASSWORD", "value-of-MAPS_KEY", "value-of-CRM_CLIENT_SECRET", "auth.crm.example", "tls.key"} {
		assert.NotContains(t, string(raw), v)
	}
	var generic []map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	for _, c := range generic {
		keys := make([]string, 0, len(c))
		for k := range c {
			keys = append(keys, k)
		}
		assert.ElementsMatch(t, []string{"name", "type", "hosts"}, keys)
	}

	// A header credential without hosts lists none, as an empty list.
	b = &config.Boot{Credentials: map[string]config.NamedCredential{"open": {Value: "key-0123456789"}}}
	raw, err = json.Marshal(b.CredentialList())
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"open","type":"header","hosts":[]}]`, string(raw))
	assert.Empty(t, (&config.Boot{}).CredentialList())
}

// A credential may list the only hosts it is for, written as egress entries.
func TestCredentialHosts(t *testing.T) {
	env := func(string) (string, bool) { return "", false }
	b, err := config.Parse([]byte(credBase+"credentials:\n  anthropic: { value: key-0123456789, hosts: [api.anthropic.com, \"*.acme.example\", \"llm.internal:8443\"] }\n  open: { value: key-0123456789 }\n"), env)
	require.NoError(t, err)
	nc := b.Credentials["anthropic"]
	for host, want := range map[string]bool{
		"api.anthropic.com":      true,
		"API.Anthropic.com":      true,
		"gw.acme.example":        true,
		"llm.internal:8443":      true,
		"llm.internal":           false, // the entry names a port: 443 is another
		"api.anthropic.com:8443": false, // and an entry without one is 443 and 80
		"api.openai.com":         false,
		"evil.example":           false,
		"acme.example":           false,
	} {
		assert.Equal(t, want, nc.AllowsHost(host), host)
	}
	// Without hosts it may go anywhere a day-2 object names.
	assert.True(t, b.Credentials["open"].AllowsHost("evil.example"))
	assert.ErrorContains(t, nc.HostsError("anthropic", "evil.example"), "credentials.anthropic.hosts")

	for name, hosts := range map[string]string{
		"a url":    "[\"https://api.anthropic.com\"]",
		"a path":   "[\"api.anthropic.com/v1\"]",
		"port 0":   "[\"api.anthropic.com:0\"]",
		"wildcard": "[\"*\"]",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(credBase+"credentials:\n  a: { value: key-0123456789, hosts: "+hosts+" }\n"), env)
			require.ErrorContains(t, err, "credentials.a.hosts")
		})
	}
}
