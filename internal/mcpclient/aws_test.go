package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staticAWS gives creds, or fails with err.
func staticAWS(creds aws.Credentials, err error) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return creds, err
	})
}

// received is a request as the server got it.
type received struct {
	method, host, uri string
	header            http.Header
	body              []byte
}

// signedHeaders is the SignedHeaders list of a SigV4 Authorization value.
func signedHeaders(authorization string) []string {
	for _, part := range strings.Split(authorization, ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), "SignedHeaders="); ok {
			return strings.Split(v, ";")
		}
	}
	return nil
}

// resign rebuilds the request got describes from its method, address, the
// headers its SignedHeaders names and payloadHash, signs it with creds at
// its X-Amz-Date, and returns the Authorization that gives.
func resign(t *testing.T, got received, creds aws.Credentials, payloadHash, service, region string) string {
	t.Helper()
	r, err := http.NewRequest(got.method, "http://"+got.host+got.uri, bytes.NewReader(got.body))
	require.NoError(t, err)
	r.Header = http.Header{}
	for _, name := range signedHeaders(got.header.Get("Authorization")) {
		if name == "host" || name == "content-length" {
			continue // from the address and the body
		}
		require.NotEmpty(t, got.header.Values(name), "a signed header %s that was not sent", name)
		r.Header[http.CanonicalHeaderKey(name)] = got.header.Values(name)
	}
	at, err := time.Parse("20060102T150405Z", got.header.Get("X-Amz-Date"))
	require.NoError(t, err)
	require.NoError(t, v4.NewSigner().SignHTTP(context.Background(), creds, r, payloadHash, service, region, at))
	return r.Header.Get("Authorization")
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestAWSSignatureIsRecomputed(t *testing.T) {
	const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	signedAt := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	keys := aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}
	withToken := keys
	withToken.SessionToken = "example-session-token"
	message := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		creds  aws.Credentials
	}{
		{name: "a body", method: http.MethodPost, path: "/mcp", body: message, creds: keys},
		{name: "a session token", method: http.MethodPost, path: "/mcp?stage=prod", body: message, creds: withToken},
		{name: "no body", method: http.MethodGet, path: "/mcp", creds: keys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan received, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got <- received{method: r.Method, host: r.Host, uri: r.URL.RequestURI(), header: r.Header.Clone(), body: body}
				w.WriteHeader(http.StatusAccepted)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)
			client := &http.Client{Transport: authTransport{
				next:   &http.Transport{},
				auth:   AWSAuth(staticAWS(tc.creds, nil), "us-east-1", "lambda", func() time.Time { return signedAt }),
				origin: originOf(u),
			}}

			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, body)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			resp, err := client.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusAccepted, resp.StatusCode)
			assert.Empty(t, req.Header.Get("Authorization"), "the SDK's own request is not signed")

			r := <-got
			assert.Equal(t, tc.body, string(r.body), "the body is sent whole")
			assert.Equal(t, "20261208T103000Z", r.header.Get("X-Amz-Date"))
			authorization := r.header.Get("Authorization")
			assert.True(t, strings.HasPrefix(authorization,
				"AWS4-HMAC-SHA256 Credential=AKIDEXAMPLEKEY000001/20261208/us-east-1/lambda/aws4_request, "), authorization)
			signed := signedHeaders(authorization)
			assert.Subset(t, signed, []string{"host", "x-amz-date", "content-type", "accept", "mcp-protocol-version"})

			payloadHash := hashOf(r.body)
			if tc.body == "" {
				payloadHash = emptyHash
			} else {
				assert.Contains(t, signed, "content-length")
			}
			assert.Equal(t, authorization, resign(t, r, tc.creds, payloadHash, "lambda", "us-east-1"))

			if tc.creds.SessionToken != "" {
				assert.Equal(t, "example-session-token", r.header.Get("X-Amz-Security-Token"))
				assert.Contains(t, signed, "x-amz-security-token")
			} else {
				assert.Empty(t, r.header.Values("X-Amz-Security-Token"))
				assert.NotContains(t, signed, "x-amz-security-token")
			}
		})
	}
}

func TestAWSSignsTheHostThatIsSent(t *testing.T) {
	keys := aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}
	r, err := http.NewRequest(http.MethodGet, "https://tools.example.test:443/mcp", nil)
	require.NoError(t, err)
	require.NoError(t, AWSAuth(staticAWS(keys, nil), "eu-west-1", "execute-api", nil).Authorize(r))

	// What net/http writes is what the server reads and checks.
	var wire bytes.Buffer
	require.NoError(t, r.Write(&wire))
	sent, err := http.ReadRequest(bufio.NewReader(&wire))
	require.NoError(t, err)
	assert.Equal(t, "tools.example.test", sent.Host, "a default port is neither signed nor sent")
	at, err := time.Parse("20060102T150405Z", sent.Header.Get("X-Amz-Date"))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), at, time.Minute, "without a clock, now is the time")
	got := received{method: sent.Method, host: sent.Host, uri: sent.URL.RequestURI(), header: sent.Header}
	assert.Equal(t, sent.Header.Get("Authorization"), resign(t, got, keys, hashOf(nil), "execute-api", "eu-west-1"))
}

func TestAWSNeedsABodyItCanReadAgain(t *testing.T) {
	keys := aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}
	r, err := http.NewRequest(http.MethodPost, "https://tools.example.test/mcp", io.NopCloser(strings.NewReader("{}")))
	require.NoError(t, err)
	require.Nil(t, r.GetBody)

	err = AWSAuth(staticAWS(keys, nil), "us-east-1", "lambda", nil).Authorize(r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be read again")
	assert.Empty(t, r.Header.Get("Authorization"))
	rest, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(rest), "the body is left as it was")
}

func TestAWSCredentialsThatFailStopTheRequest(t *testing.T) {
	marker := errors.New("no credentials here")
	sent := false
	client := &http.Client{Transport: authTransport{
		next:   roundTripFunc(func(*http.Request) (*http.Response, error) { sent = true; return nil, errors.New("unreachable") }),
		auth:   AWSAuth(staticAWS(aws.Credentials{}, marker), "us-east-1", "lambda", nil),
		origin: "https://tools.example.test:443",
	}}
	_, err := client.Get("https://tools.example.test/mcp")
	require.Error(t, err)
	assert.ErrorIs(t, err, marker)
	assert.False(t, sent, "nothing is sent unsigned")
}

// TestAWSSignatureSurvivesASameOriginRedirect: the signer writes the
// configured query again in SigV4's form (sorted, re-escaped), and a
// parameter it only re-wrote is not taken out of a redirect's Location, so
// the next hop carries the configured query and a signature that verifies.
func TestAWSSignatureSurvivesASameOriginRedirect(t *testing.T) {
	keys := aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}
	message := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	var mu sync.Mutex
	var hops []received
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hops = append(hops, received{method: r.Method, host: r.Host, uri: r.URL.RequestURI(), header: r.Header.Clone(), body: body})
		mu.Unlock()
		if r.URL.Path == "/mcp" {
			// A trailing-slash redirect that keeps the query it was sent.
			w.Header().Set("Location", "/mcp/?"+r.URL.RawQuery)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	client := &http.Client{Transport: authTransport{
		next:   &http.Transport{},
		auth:   AWSAuth(staticAWS(keys, nil), "us-east-1", "lambda", nil),
		origin: originOf(u),
	}}

	// Unsorted, '+' for a space, '/', '@' and ':' unescaped, two values of
	// one name in an order SigV4 does not keep.
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp?stage=x+y&path=p/q&who=u@h:1&c=p%2Fq&c=o&a=1", strings.NewReader(message))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hops, 2)
	second := hops[1]
	u2, err := url.ParseRequestURI(second.uri)
	require.NoError(t, err)
	assert.Equal(t, "/mcp/", u2.Path)
	q := u2.Query()
	assert.Equal(t, []string{"x y"}, q["stage"])
	assert.Equal(t, []string{"p/q"}, q["path"])
	assert.Equal(t, []string{"u@h:1"}, q["who"])
	assert.ElementsMatch(t, []string{"p/q", "o"}, q["c"])
	assert.Equal(t, []string{"1"}, q["a"])
	assert.Equal(t, message, string(second.body), "the body is sent again")
	for _, hop := range hops {
		assert.Equal(t, hop.header.Get("Authorization"), resign(t, hop, keys, hashOf(hop.body), "lambda", "us-east-1"), hop.uri)
	}
}

// A query part that does not decode (a=%zz) would be dropped by the
// signer, which writes the query again from what decodes: the request is
// refused rather than sent without what the address configures.
func TestAWSRefusesAQueryThatDoesNotDecode(t *testing.T) {
	keys := aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}
	r, err := http.NewRequest(http.MethodGet, "https://tools.example.test/mcp?a=%zz&b=c", nil)
	require.NoError(t, err)
	err = AWSAuth(staticAWS(keys, nil), "us-east-1", "lambda", nil).Authorize(r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not decode")
	assert.Empty(t, r.Header.Get("Authorization"), "nothing is signed")
	assert.Equal(t, "a=%zz&b=c", r.URL.RawQuery)
}
