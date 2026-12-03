package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	caValidity   = 10 * 365 * 24 * time.Hour
	leafValidity = 7 * 24 * time.Hour
	// leafRenewBefore is how long before its expiry a cached leaf is replaced.
	leafRenewBefore = 24 * time.Hour
	// maxLeaves bounds the leaf cache: a wildcard credential host lets a
	// sandbox ask for an unbounded number of names.
	maxLeaves = 2048
)

// CA is the certificate authority kojo-proxy signs leaf certificates with.
//
// The proxy terminates TLS only for hosts it injects a credential on, and a
// sandbox trusts this CA so those connections verify. The CA key never
// leaves the proxy process: sandboxes get the certificate only.
type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
	now    func() time.Time
}

// LoadOrCreateCA returns the CA stored in certFile and keyFile (PEM).
//
// With both paths empty the CA lives in memory only and is new on every
// start, so sandboxes created earlier must have their policy applied again
// to trust it. With both paths set, the files are loaded when they exist and
// generated when both are missing: the certificate with mode 0644 and the
// key with mode 0600. The key is ECDSA P-256.
func LoadOrCreateCA(certFile, keyFile string) (*CA, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("proxy: CA needs both a certificate file and a key file, or neither")
	}
	if certFile == "" {
		return newCA()
	}
	certPEM, certErr := os.ReadFile(certFile)
	keyPEM, keyErr := os.ReadFile(keyFile)
	switch {
	case certErr == nil && keyErr == nil:
		return parseCA(certPEM, keyPEM)
	case errors.Is(certErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist):
		ca, err := newCA()
		if err != nil {
			return nil, err
		}
		if err := ca.write(certFile, keyFile); err != nil {
			return nil, err
		}
		return ca, nil
	case certErr != nil && !errors.Is(certErr, os.ErrNotExist):
		return nil, fmt.Errorf("proxy: read CA certificate: %w", certErr)
	case keyErr != nil && !errors.Is(keyErr, os.ErrNotExist):
		return nil, fmt.Errorf("proxy: read CA key: %w", keyErr)
	default:
		return nil, fmt.Errorf("proxy: only one of %s and %s exists: restore the missing file or remove both to generate a new CA", certFile, keyFile)
	}
}

func newCA() (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("proxy: generate CA key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "kojo-proxy CA", Organization: []string{"kojo"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("proxy: sign CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("proxy: parse CA certificate: %w", err)
	}
	return &CA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		leaves:  map[string]*tls.Certificate{},
		now:     time.Now,
	}, nil
}

func parseCA(certPEM, keyPEM []byte) (*CA, error) {
	cb, _ := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, errors.New("proxy: CA certificate file holds no PEM certificate")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("proxy: parse CA certificate: %w", err)
	}
	if !cert.IsCA {
		return nil, errors.New("proxy: the certificate in the CA file is not a CA")
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, errors.New("proxy: CA key file holds no PEM block")
	}
	key, err := parseECKey(kb)
	if err != nil {
		return nil, err
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("proxy: CA key does not match the CA certificate")
	}
	return &CA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}),
		leaves:  map[string]*tls.Certificate{},
		now:     time.Now,
	}, nil
}

func parseECKey(b *pem.Block) (*ecdsa.PrivateKey, error) {
	if b.Type == "EC PRIVATE KEY" {
		key, err := x509.ParseECPrivateKey(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("proxy: parse CA key: %w", err)
		}
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("proxy: parse CA key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("proxy: CA key must be an ECDSA key")
	}
	return key, nil
}

// write stores the CA. The key file is created with mode 0600 and never
// replaces an existing file.
func (c *CA) write(certFile, keyFile string) error {
	der, err := x509.MarshalECPrivateKey(c.key)
	if err != nil {
		return fmt.Errorf("proxy: encode CA key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	for _, f := range []string{certFile, keyFile} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			return fmt.Errorf("proxy: create CA directory: %w", err)
		}
	}
	kf, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("proxy: write CA key: %w", err)
	}
	if _, err := kf.Write(keyPEM); err != nil {
		_ = kf.Close()
		return fmt.Errorf("proxy: write CA key: %w", err)
	}
	if err := kf.Close(); err != nil {
		return fmt.Errorf("proxy: write CA key: %w", err)
	}
	if err := os.WriteFile(certFile, c.certPEM, 0o644); err != nil {
		return fmt.Errorf("proxy: write CA certificate: %w", err)
	}
	return nil
}

// CertPEM returns the CA certificate, PEM encoded. It is what a sandbox adds
// to its trust store.
func (c *CA) CertPEM() []byte { return append([]byte(nil), c.certPEM...) }

// Certificate returns the CA certificate.
func (c *CA) Certificate() *x509.Certificate { return c.cert }

// Leaf returns a certificate for host signed by the CA, valid for a week.
// Leaves are cached per host and replaced a day before they expire.
func (c *CA) Leaf(host string) (*tls.Certificate, error) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return nil, errors.New("proxy: leaf certificate needs a host")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if leaf, ok := c.leaves[host]; ok && now.Before(leaf.Leaf.NotAfter.Add(-leafRenewBefore)) {
		return leaf, nil
	}
	leaf, err := c.sign(host, now)
	if err != nil {
		return nil, err
	}
	if len(c.leaves) >= maxLeaves {
		c.leaves = map[string]*tls.Certificate{}
	}
	c.leaves[host] = leaf
	return leaf, nil
}

func (c *CA) sign(host string, now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("proxy: generate leaf key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: truncateCN(host)},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(leafValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, fmt.Errorf("proxy: sign leaf certificate for %s: %w", host, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("proxy: parse leaf certificate: %w", err)
	}
	return &tls.Certificate{
		Certificate: [][]byte{der, c.cert.Raw},
		PrivateKey:  key,
		Leaf:        parsed,
	}, nil
}

// truncateCN keeps a common name inside the 64 character limit of X.509. The
// name that matters is the subject alternative name.
func truncateCN(host string) string {
	if len(host) > 64 {
		return host[:64]
	}
	return host
}

func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("proxy: generate serial: %w", err)
	}
	return serial, nil
}
