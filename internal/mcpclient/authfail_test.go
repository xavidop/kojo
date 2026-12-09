package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failMarker is what an identity's failure says, as a provider or a token
// endpoint might quote an answer's body. No error text may hold it.
const failMarker = "MARKER-quoted-from-the-identity-provider"

// notSent is an AuthError's text.
var notSent = (&AuthError{}).Error()

// switchable is a token source and an AWS credentials provider that work
// until fail is set, and then fail with failMarker.
type switchable struct{ fail atomic.Bool }

func (s *switchable) token(context.Context) (string, time.Time, error) {
	if s.fail.Load() {
		return "", time.Time{}, errors.New(failMarker)
	}
	return "token-0123456789", time.Time{}, nil
}

func (s *switchable) Retrieve(context.Context) (aws.Credentials, error) {
	if s.fail.Load() {
		return aws.Credentials{}, errors.New(failMarker)
	}
	return aws.Credentials{AccessKeyID: "AKIDEXAMPLEKEY000001", SecretAccessKey: "example-secret-access-key"}, nil
}

// methodLog records what reaches the server: each POST's JSON-RPC method,
// and the HTTP method of any other request.
type methodLog struct {
	mu   sync.Mutex
	seen []string
}

func (m *methodLog) pre(_ http.ResponseWriter, r *http.Request) bool {
	what := r.Method
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		what = msg.Method
	}
	m.mu.Lock()
	m.seen = append(m.seen, what)
	m.mu.Unlock()
	return false
}

func (m *methodLog) list() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.seen)
}

// assertAuthFailure checks that err is an identity's failure reported
// without its words: an *AuthError that errors.As finds, whose cause holds
// the marker, in an error whose text does not.
func assertAuthFailure(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), failMarker)
	assert.NotContains(t, fmt.Sprintf("%+v", err), failMarker)
	var authErr *AuthError
	require.ErrorAs(t, err, &authErr)
	assert.NotContains(t, authErr.Error(), failMarker)
	require.Error(t, authErr.Unwrap())
	assert.Contains(t, authErr.Unwrap().Error(), failMarker)
}

func TestAnAuthFailureIsReportedWithoutItsCause(t *testing.T) {
	for name, auth := range map[string]func(*switchable) Auth{
		"a token source":  func(s *switchable) Auth { return BearerAuth(s.token) },
		"AWS credentials": func(s *switchable) Auth { return AWSAuth(s, "us-east-1", "lambda", nil) },
	} {
		t.Run(name+" at the dial", func(t *testing.T) {
			s := &switchable{}
			s.fail.Store(true)
			log := &methodLog{}
			srv := newServerWith(t, nil, log.pre)
			_, err := DialURL(context.Background(), srv.URL, opts(srv, Options{Auth: auth(s), Timeout: 5 * time.Second}))
			assertAuthFailure(t, err)
			assert.Equal(t, "mcp connect: "+notSent, err.Error(), "reported alone, without the SDK's wrapping")
			assert.Empty(t, log.list(), "nothing reaches the server")
		})

		t.Run(name+" after the dial", func(t *testing.T) {
			s := &switchable{}
			log := &methodLog{}
			srv := newServerWith(t, nil, log.pre)
			c := dialTest(t, srv, Options{Auth: auth(s), Timeout: 5 * time.Second})
			before := log.list()
			require.NotEmpty(t, before)

			s.fail.Store(true)
			_, err := c.Tools(context.Background())
			assertAuthFailure(t, err)
			assert.Equal(t, "mcp list tools: "+notSent, err.Error())
			_, err = c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
			assertAuthFailure(t, err)
			assert.Equal(t, "mcp call echo: "+notSent, err.Error())
			assert.Equal(t, before, log.list(), "nothing more reaches the server")
		})
	}
}

// TestASecondAuthorizeThatFailsIsAnAuthError: after a 401 and a renewal,
// the request is authorized again; a failure there is reported as the first
// Authorize's would be, and the 401 is not the answer.
func TestASecondAuthorizeThatFailsIsAnAuthError(t *testing.T) {
	a := &failSecond{}
	sends := 0
	tr := authTransport{
		next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sends++
			return reply(r, http.StatusUnauthorized), nil
		}),
		auth:   a,
		origin: "https://tools.example.test:443",
	}
	r, err := http.NewRequest(http.MethodGet, "https://tools.example.test/mcp", nil)
	require.NoError(t, err)
	resp, err := tr.RoundTrip(r)
	assert.Nil(t, resp)
	assertAuthFailure(t, err)
	assert.Equal(t, 1, sends, "the request is not sent again unauthorized")
}

// failSecond authorizes once, renews, and fails the second Authorize.
type failSecond struct{ calls int }

func (f *failSecond) Authorize(r *http.Request) error {
	f.calls++
	if f.calls > 1 {
		return errors.New(failMarker)
	}
	r.Header.Set("Authorization", "Bearer first-0123456789")
	return nil
}

func (f *failSecond) Unauthorized(context.Context, *http.Request) error { return nil }
