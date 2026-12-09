package cloudid

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/models/modelstest"
)

// isolate points every variable and file the three clouds' SDKs read at
// nothing, so that no test finds this machine's own cloud login, a shared
// config file, a metadata server or a container credential endpoint. A
// test then sets what it needs on top.
func isolate(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	none := filepath.Join(home, "absent")
	for k, v := range map[string]string{
		"HOME": home,

		"AWS_ACCESS_KEY_ID":                      "",
		"AWS_SECRET_ACCESS_KEY":                  "",
		"AWS_SESSION_TOKEN":                      "",
		"AWS_PROFILE":                            "",
		"AWS_DEFAULT_PROFILE":                    "",
		"AWS_REGION":                             "",
		"AWS_DEFAULT_REGION":                     "",
		"AWS_CONFIG_FILE":                        none,
		"AWS_SHARED_CREDENTIALS_FILE":            none,
		"AWS_EC2_METADATA_DISABLED":              "true",
		"AWS_EC2_METADATA_SERVICE_ENDPOINT":      "",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":            "",
		"AWS_ROLE_ARN":                           "",
		"AWS_ROLE_SESSION_NAME":                  "",
		"AWS_ENDPOINT_URL":                       "",
		"AWS_ENDPOINT_URL_STS":                   "",
		"AWS_IGNORE_CONFIGURED_ENDPOINT_URLS":    "",
		"AWS_CA_BUNDLE":                          "",

		"GOOGLE_APPLICATION_CREDENTIALS":     none,
		"GCE_METADATA_HOST":                  "",
		"GOOGLE_CLOUD_UNIVERSE_DOMAIN":       "",
		"GOOGLE_CLOUD_QUOTA_PROJECT":         "",
		"GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED": "",

		"AZURE_CLIENT_ID":               "",
		"AZURE_TENANT_ID":               "",
		"AZURE_CLIENT_SECRET":           "",
		"AZURE_CLIENT_CERTIFICATE_PATH": "",
		"AZURE_FEDERATED_TOKEN_FILE":    "",
		"AZURE_USERNAME":                "",
		"AZURE_PASSWORD":                "",
		"AZURE_AUTHORITY_HOST":          "",
		"AZURE_TOKEN_CREDENTIALS":       "",
		"IDENTITY_ENDPOINT":             "",
		"MSI_ENDPOINT":                  "",
	} {
		t.Setenv(k, v)
	}
}

// fakeSTS answers AssumeRole with the role's keys, which expire after
// lifetime, and records each request's form and Authorization header.
type fakeSTS struct {
	*httptest.Server
	lifetime time.Duration

	mu    sync.Mutex
	forms []url.Values
	auths []string
}

func newFakeSTS(t *testing.T, lifetime time.Duration) *fakeSTS {
	f := &fakeSTS{lifetime: lifetime}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.forms = append(f.forms, r.PostForm)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		expiration := time.Now().Add(f.lifetime).UTC().Format("2006-01-02T15:04:05Z")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">`+
			`<AssumeRoleResult><Credentials>`+
			`<AccessKeyId>ASIAROLEKEY000000001</AccessKeyId>`+
			`<SecretAccessKey>role-secret-access-key</SecretAccessKey>`+
			`<SessionToken>role-session-token</SessionToken>`+
			`<Expiration>%s</Expiration>`+
			`</Credentials><AssumedRoleUser>`+
			`<Arn>arn:aws:sts::123456789012:assumed-role/mcp-tools/kojo</Arn>`+
			`<AssumedRoleId>AROAEXAMPLEROLEID0001:kojo</AssumedRoleId>`+
			`</AssumedRoleUser></AssumeRoleResult>`+
			`<ResponseMetadata><RequestId>c6104cbe-af31-11e0-8154-cbc7ccf896c7</RequestId></ResponseMetadata>`+
			`</AssumeRoleResponse>`, expiration)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeSTS) requests() ([]url.Values, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.forms...), append([]string(nil), f.auths...)
}

func TestAWSRole(t *testing.T) {
	const roleARN = "arn:aws:iam::123456789012:role/mcp-tools"
	setup := func(t *testing.T, lifetime time.Duration) *fakeSTS {
		isolate(t)
		modelstest.AWSCredentials(t, "AKIDBASEIDENTITY0001", "base-secret-access-key")
		sts := newFakeSTS(t, lifetime)
		t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
		return sts
	}

	t.Run("the role's keys, asked for once while they are valid", func(t *testing.T) {
		sts := setup(t, time.Hour)
		ctx := context.Background()
		creds, err := Default().AWS(ctx, "us-east-1", roleARN)
		require.NoError(t, err)

		got, err := creds.Retrieve(ctx)
		require.NoError(t, err)
		assert.Equal(t, "ASIAROLEKEY000000001", got.AccessKeyID)
		assert.Equal(t, "role-secret-access-key", got.SecretAccessKey)
		assert.Equal(t, "role-session-token", got.SessionToken)
		assert.True(t, got.CanExpire)

		forms, auths := sts.requests()
		require.Len(t, forms, 1)
		assert.Equal(t, "AssumeRole", forms[0].Get("Action"))
		assert.Equal(t, roleARN, forms[0].Get("RoleArn"))
		assert.Equal(t, "kojo", forms[0].Get("RoleSessionName"), "CloudTrail names kōjō as the role's session")
		assert.Contains(t, auths[0], "Credential=AKIDBASEIDENTITY0001/", "STS is asked with the base identity")
		assert.Contains(t, auths[0], "/us-east-1/sts/aws4_request")

		again, err := creds.Retrieve(ctx)
		require.NoError(t, err)
		assert.Equal(t, got.AccessKeyID, again.AccessKeyID)
		forms, _ = sts.requests()
		assert.Len(t, forms, 1, "a second Retrieve within validity asks STS nothing")
	})

	t.Run("keys with less than a minute left are asked for again", func(t *testing.T) {
		sts := setup(t, 30*time.Second)
		ctx := context.Background()
		creds, err := Default().AWS(ctx, "us-east-1", roleARN)
		require.NoError(t, err)
		_, err = creds.Retrieve(ctx)
		require.NoError(t, err)
		_, err = creds.Retrieve(ctx)
		require.NoError(t, err)
		forms, _ := sts.requests()
		assert.Len(t, forms, 2)
	})

	t.Run("without a role, the chain's own keys", func(t *testing.T) {
		sts := setup(t, time.Hour)
		ctx := context.Background()
		creds, err := Default().AWS(ctx, "us-east-1", "")
		require.NoError(t, err)
		got, err := creds.Retrieve(ctx)
		require.NoError(t, err)
		assert.Equal(t, "AKIDBASEIDENTITY0001", got.AccessKeyID)
		assert.Equal(t, "base-secret-access-key", got.SecretAccessKey)
		forms, _ := sts.requests()
		assert.Empty(t, forms)
	})
}

func TestAWSConfig(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(config, []byte("[profile tools]\nregion = eu-west-1\n"), 0o600))
	creds := filepath.Join(dir, "credentials")
	require.NoError(t, os.WriteFile(creds, []byte("[tools]\naws_access_key_id = AKIDPROFILEKEY000001\naws_secret_access_key = profile-secret\n"), 0o600))
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	ctx := context.Background()

	cfg, err := AWSConfig(ctx, "us-west-2", "tools")
	require.NoError(t, err)
	assert.Equal(t, "us-west-2", cfg.Region, "the region given wins over the profile's")
	got, err := cfg.Credentials.Retrieve(ctx)
	require.NoError(t, err)
	assert.Equal(t, "AKIDPROFILEKEY000001", got.AccessKeyID)

	_, err = AWSConfig(ctx, "us-west-2", "missing")
	assert.Error(t, err, "a profile the files do not have")
}

// googleTokens is a fake Google OAuth token endpoint. It answers an
// assertion that carries target_audience with an ID token and any other
// with an access token, and records each assertion's claims.
type googleTokens struct {
	*httptest.Server
	idTokenExp time.Time

	mu     sync.Mutex
	grants []string
	claims []map[string]any
}

func newGoogleTokens(t *testing.T) *googleTokens {
	g := &googleTokens{idTokenExp: time.Now().Add(time.Hour).Truncate(time.Second)}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.ParseForm() != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		claims, err := jwtClaims(r.PostForm.Get("assertion"))
		if err != nil {
			http.Error(w, "bad assertion", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		g.grants = append(g.grants, r.PostForm.Get("grant_type"))
		g.claims = append(g.claims, claims)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, ok := claims["target_audience"]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"id_token": g.idToken(claims["target_audience"])})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ya29.fake-access-token", "token_type": "Bearer", "expires_in": 3599})
	}))
	t.Cleanup(g.Close)
	return g
}

// idToken is an unsigned JWT for audience that expires at idTokenExp; the
// client reads its expiry without checking a signature.
func (g *googleTokens) idToken(audience any) string {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload, _ := json.Marshal(map[string]any{
		"iss": "https://accounts.google.com", "aud": audience,
		"email": "kojo@acme-tools.iam.gserviceaccount.com", "exp": g.idTokenExp.Unix(),
	})
	return enc.EncodeToString(header) + "." + enc.EncodeToString(payload) + "." + enc.EncodeToString([]byte("signature"))
}

func (g *googleTokens) requests() ([]string, []map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.grants...), append([]map[string]any(nil), g.claims...)
}

// jwtClaims decodes a JWT's claims without checking its signature.
func jwtClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("a JWT has 3 parts, this one has %d", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	return claims, json.Unmarshal(raw, &claims)
}

// serviceAccount writes a service account key file whose token endpoint is
// tokenURL and returns its path (as modelstest.VertexCredentials does for
// the Vertex fake).
func serviceAccount(t *testing.T, tokenURL string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "acme-tools",
		"private_key_id": "fake-key-id",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "kojo@acme-tools.iam.gserviceaccount.com",
		"client_id":      "1234567890",
		"token_uri":      tokenURL,
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "service-account.json")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

func TestGoogleIdentityToken(t *testing.T) {
	isolate(t)
	tokens := newGoogleTokens(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, tokens.URL+"/token"))
	const audience = "https://tools-abc.a.run.app"
	ctx := context.Background()

	src, err := Default().GoogleID(ctx, audience)
	require.NoError(t, err)
	value, expiry, err := src(ctx)
	require.NoError(t, err)

	grants, claims := tokens.requests()
	require.Len(t, claims, 1)
	assert.Equal(t, "urn:ietf:params:oauth:grant-type:jwt-bearer", grants[0])
	assert.Equal(t, audience, claims[0]["target_audience"])
	assert.Equal(t, "kojo@acme-tools.iam.gserviceaccount.com", claims[0]["iss"])
	assert.Equal(t, tokens.idToken(audience), value)
	assert.True(t, tokens.idTokenExp.Equal(expiry), "the expiry is the ID token's exp: got %v, want %v", expiry, tokens.idTokenExp)
}

func TestGoogleAccessToken(t *testing.T) {
	isolate(t)
	tokens := newGoogleTokens(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, tokens.URL+"/token"))
	scopes := []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}
	ctx := context.Background()

	src, err := Default().Google(ctx, scopes)
	require.NoError(t, err)
	before := time.Now()
	value, expiry, err := src(ctx)
	require.NoError(t, err)

	_, claims := tokens.requests()
	require.Len(t, claims, 1)
	assert.Equal(t, strings.Join(scopes, " "), claims[0]["scope"])
	assert.NotContains(t, claims[0], "target_audience")
	assert.Equal(t, "ya29.fake-access-token", value)
	assert.WithinDuration(t, before.Add(3599*time.Second), expiry, 5*time.Second)
}

// GoogleID is not tried here: without a key file the idtoken package asks
// whether a metadata server answers, which a test must not.
func TestGoogleWithoutCredentials(t *testing.T) {
	isolate(t)
	_, err := Default().Google(context.Background(), []string{"https://www.googleapis.com/auth/cloud-platform"})
	assert.Error(t, err, "GOOGLE_APPLICATION_CREDENTIALS names a file that does not exist")
}

// fakeAzure is an azcore.TokenCredential that records the scopes it is
// asked for.
type fakeAzure struct {
	expires time.Time
	err     error

	mu     sync.Mutex
	scopes [][]string
}

func (f *fakeAzure) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	f.mu.Lock()
	f.scopes = append(f.scopes, opts.Scopes)
	f.mu.Unlock()
	if f.err != nil {
		return azcore.AccessToken{}, f.err
	}
	return azcore.AccessToken{Token: "entra-access-token", ExpiresOn: f.expires}, nil
}

func TestAzureToken(t *testing.T) {
	ctx := context.Background()
	cred := &fakeAzure{expires: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)}
	src, err := azureToken(cred)(ctx, "api://tools-abc/.default")
	require.NoError(t, err)
	value, expiry, err := src(ctx)
	require.NoError(t, err)
	assert.Equal(t, "entra-access-token", value)
	assert.True(t, cred.expires.Equal(expiry))
	assert.Equal(t, [][]string{{"api://tools-abc/.default"}}, cred.scopes)

	failing := &fakeAzure{err: fmt.Errorf("no identity")}
	src, err = azureToken(failing)(ctx, "api://tools-abc/.default")
	require.NoError(t, err)
	_, _, err = src(ctx)
	assert.ErrorContains(t, err, "no identity")
}

// TestGoogleIDWithAKeyFileThatCannotBeRead: when
// GOOGLE_APPLICATION_CREDENTIALS names a file that cannot be read, GoogleID
// fails, as Google does, rather than turning to the metadata server's
// service account (which idtoken.NewCredentials does: it drops the read
// error). GCE_METADATA_HOST names a fake, which makes the library take
// this machine for Google Cloud without asking anything: for a file that is
// missing or unreadable idtoken would then build the metadata server's
// identity and return no error, so the error is what shows it was not
// taken. The fake is never asked, either way, since a
// token is fetched only at a Token's call; it keeps a real metadata server
// out of reach.
func TestGoogleIDWithAKeyFileThatCannotBeRead(t *testing.T) {
	isolate(t)
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not here", http.StatusNotFound)
	}))
	defer metadata.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadata.URL, "http://"))

	unreadable := filepath.Join(t.TempDir(), "service-account.json")
	require.NoError(t, os.WriteFile(unreadable, []byte("{}"), 0o000))
	for name, path := range map[string]string{
		"a file that does not exist": filepath.Join(t.TempDir(), "absent.json"),
		"a directory":                t.TempDir(),
		"a file without read access": unreadable,
	} {
		t.Run(name, func(t *testing.T) {
			if name == "a file without read access" && os.Geteuid() == 0 {
				t.Skip("root reads a file without read access")
			}
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
			_, err := Default().GoogleID(context.Background(), "https://tools-abc.a.run.app")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "GOOGLE_APPLICATION_CREDENTIALS")
		})
	}
}
