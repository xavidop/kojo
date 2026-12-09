package mcpclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCA is a certificate authority made for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1000),
		Subject:               pkix.Name{CommonName: "kojo test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key}
}

// issue makes a client certificate with serial and a key of its own, and
// writes them as PEM to client.crt and client.key in dir.
func (ca testCA) issue(t *testing.T, dir string, serial int64) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "kojo"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM(t, key), 0o600))
	return certFile, keyFile
}

func keyPEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// newMTLSServer starts an MCP server that requires a client certificate
// issued by ca, and stores the serial of the last one it was shown.
func newMTLSServer(t *testing.T, ca testCA, serial *atomic.Int64) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo"}, func(_ context.Context, _ *sdk.CallToolRequest, in echoIn) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: in.Text}}}, nil, nil
	})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			serial.Store(r.TLS.PeerCertificates[0].SerialNumber.Int64())
		}
		h.ServeHTTP(w, r)
	}))
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	// The refused handshake is the point of a test, not something to log.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestClientCertificate(t *testing.T) {
	ca := newTestCA(t)
	certFile, keyFile := ca.issue(t, t.TempDir(), 7)
	var serial atomic.Int64
	srv := newMTLSServer(t, ca, &serial)

	files := NewCertFiles(certFile, keyFile)
	o := opts(srv, Options{ClientCert: files.Certificate})
	c, err := DialURL(context.Background(), srv.URL, o)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	require.NoError(t, err)
	assert.Equal(t, "hi", res.Text)
	assert.EqualValues(t, 7, serial.Load())
	assert.Nil(t, o.TLSConfig.GetClientCertificate, "the caller's TLS configuration is not changed")

	_, err = DialURL(context.Background(), srv.URL, opts(srv, Options{Timeout: 5 * time.Second}))
	require.Error(t, err, "the server refuses a client without a certificate")
}

func TestARotatedCertificateIsReadAgain(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	certFile, keyFile := ca.issue(t, dir, 1)
	var serial atomic.Int64
	srv := newMTLSServer(t, ca, &serial)
	files := NewCertFiles(certFile, keyFile)

	dialTest(t, srv, Options{ClientCert: files.Certificate})
	assert.EqualValues(t, 1, serial.Load())
	leaf, err := files.Leaf()
	require.NoError(t, err)
	assert.EqualValues(t, 1, leaf.SerialNumber.Int64())

	ca.issue(t, dir, 2)
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(certFile, later, later))
	require.NoError(t, os.Chtimes(keyFile, later, later))

	dialTest(t, srv, Options{ClientCert: files.Certificate})
	assert.EqualValues(t, 2, serial.Load(), "a new connection presents the new certificate")
	leaf, err = files.Leaf()
	require.NoError(t, err)
	assert.EqualValues(t, 2, leaf.SerialNumber.Int64())
}

func TestCertFilesErrors(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	certFile, keyFile := ca.issue(t, dir, 1)
	certPEM, err := os.ReadFile(certFile)
	require.NoError(t, err)
	goodKeyPEM, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	otherKey := filepath.Join(dir, "other.key")
	otherPEM := keyPEM(t, other)
	require.NoError(t, os.WriteFile(otherKey, otherPEM, 0o600))

	// noPEM fails when err holds any line of any of the PEM files.
	noPEM := func(t *testing.T, err error) {
		t.Helper()
		assert.NotContains(t, err.Error(), "-----")
		for _, file := range [][]byte{certPEM, goodKeyPEM, otherPEM} {
			for _, line := range strings.Split(string(file), "\n") {
				if line != "" && !strings.HasPrefix(line, "-----") {
					assert.NotContains(t, err.Error(), line)
				}
			}
		}
	}

	for name, c := range map[string]struct{ cert, key, names string }{
		"a missing certificate":       {filepath.Join(dir, "nope.crt"), keyFile, filepath.Join(dir, "nope.crt")},
		"a missing key":               {certFile, filepath.Join(dir, "nope.key"), filepath.Join(dir, "nope.key")},
		"a key that does not match":   {certFile, otherKey, otherKey},
		"a key file in place of both": {otherKey, otherKey, otherKey},
	} {
		t.Run(name, func(t *testing.T) {
			files := NewCertFiles(c.cert, c.key)
			_, err := files.Certificate(nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.names)
			noPEM(t, err)
			_, err = files.Leaf()
			require.Error(t, err)
			noPEM(t, err)
		})
	}
}

func TestGuardedTransportCarriesNoClientCertificate(t *testing.T) {
	files := NewCertFiles("client.crt", "client.key")
	for _, o := range []Options{
		{ClientCert: files.Certificate},
		{ClientCert: files.Certificate, TLSConfig: &tls.Config{}},
	} {
		tr := GuardedTransport(o)
		if tr.TLSClientConfig != nil {
			assert.Nil(t, tr.TLSClientConfig.GetClientCertificate)
			assert.Empty(t, tr.TLSClientConfig.Certificates)
		}
	}
}

// The client certificate is presented to the server's configured origin
// alone: a request DialURL's client is handed for another origin is not
// sent, whatever made it, so no handshake with that origin presents the
// certificate.
func TestTheClientCertificateGoesToTheConfiguredOriginAlone(t *testing.T) {
	ca := newTestCA(t)
	certFile, keyFile := ca.issue(t, t.TempDir(), 7)
	var at, other atomic.Int64
	srv := newMTLSServer(t, ca, &at)
	elsewhere := newMTLSServer(t, ca, &other)

	o := opts(srv, Options{ClientCert: NewCertFiles(certFile, keyFile).Certificate}).withDefaults()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	hc, _ := httpClient(o, nil, originOf(u))
	resp, err := hc.Get(elsewhere.URL)
	if err == nil {
		discard(resp)
	}
	require.Error(t, err)
	assert.Zero(t, other.Load(), "the other origin never saw the certificate")

	resp, err = hc.Get(srv.URL)
	require.NoError(t, err)
	discard(resp)
	assert.EqualValues(t, 7, at.Load(), "the configured origin did")
}
