package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCAInMemory(t *testing.T) {
	a, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	b, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	assert.NotEqual(t, a.CertPEM(), b.CertPEM(), "each in-memory CA is new")

	cert := a.Certificate()
	assert.True(t, cert.IsCA)
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.Equal(t, elliptic.P256(), pub.Curve)
	assert.Contains(t, string(a.CertPEM()), "BEGIN CERTIFICATE")
	assert.NotContains(t, string(a.CertPEM()), "PRIVATE KEY")
}

func TestCAFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "ca")
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")

	created, err := LoadOrCreateCA(certFile, keyFile)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(keyFile)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the CA key is private")
	}
	keyPEM, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	assert.Contains(t, string(keyPEM), "EC PRIVATE KEY")

	loaded, err := LoadOrCreateCA(certFile, keyFile)
	require.NoError(t, err)
	assert.Equal(t, created.CertPEM(), loaded.CertPEM(), "the second start loads the same CA")

	// A leaf signed after a reload verifies against the first certificate.
	leaf, err := loaded.Leaf("example.com")
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(created.Certificate())
	_, err = leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "example.com"})
	require.NoError(t, err)
}

func TestCAFileErrors(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")

	_, err := LoadOrCreateCA(certFile, "")
	require.Error(t, err, "one path without the other")
	_, err = LoadOrCreateCA("", keyFile)
	require.Error(t, err)

	_, err = LoadOrCreateCA(certFile, keyFile)
	require.NoError(t, err)

	// A key that belongs to another CA.
	otherCert, otherKey := filepath.Join(dir, "o.crt"), filepath.Join(dir, "o.key")
	_, err = LoadOrCreateCA(otherCert, otherKey)
	require.NoError(t, err)
	_, err = LoadOrCreateCA(certFile, otherKey)
	require.ErrorContains(t, err, "does not match")

	// Only one of the two files left.
	require.NoError(t, os.Remove(otherKey))
	_, err = LoadOrCreateCA(otherCert, otherKey)
	require.ErrorContains(t, err, "only one of")

	// Garbage.
	require.NoError(t, os.WriteFile(otherKey, []byte("not pem"), 0o600))
	_, err = LoadOrCreateCA(otherCert, otherKey)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(otherCert, []byte("not pem"), 0o600))
	_, err = LoadOrCreateCA(otherCert, otherKey)
	require.Error(t, err)
}

func TestLeafCertificates(t *testing.T) {
	ca, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(ca.Certificate())

	leaf, err := ca.Leaf("API.Example.com.")
	require.NoError(t, err)
	assert.Equal(t, []string{"api.example.com"}, leaf.Leaf.DNSNames)
	_, err = leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "api.example.com"})
	require.NoError(t, err)
	_, err = leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "other.example.com"})
	require.Error(t, err)

	again, err := ca.Leaf("api.example.com")
	require.NoError(t, err)
	assert.Same(t, leaf, again, "leaves are cached per host")

	ipLeaf, err := ca.Leaf("192.0.2.10")
	require.NoError(t, err)
	require.Len(t, ipLeaf.Leaf.IPAddresses, 1)
	assert.True(t, ipLeaf.Leaf.IPAddresses[0].Equal(net.ParseIP("192.0.2.10")))

	_, err = ca.Leaf("")
	require.Error(t, err)

	// A leaf close to its expiry is replaced.
	ca.now = func() time.Time { return time.Now().Add(leafValidity - time.Hour) }
	renewed, err := ca.Leaf("api.example.com")
	require.NoError(t, err)
	assert.NotSame(t, leaf, renewed)
}

func TestLeafCacheIsBoundedAndConcurrent(t *testing.T) {
	ca, err := LoadOrCreateCA("", "")
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 20 {
				_, err := ca.Leaf(net.IPv4(10, byte(i), 0, byte(j)).String())
				assert.NoError(t, err)
				_, err = ca.Leaf("shared.example.com")
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
	ca.mu.Lock()
	n := len(ca.leaves)
	ca.mu.Unlock()
	assert.Equal(t, 161, n)
	assert.LessOrEqual(t, n, maxLeaves)
}
