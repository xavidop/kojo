package mcpclient

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"time"
)

// CertFiles is a client certificate kept in two PEM files: the certificate
// (with its chain, if any) and its private key. They are read at first use
// and again whenever either file's modification time changes, so a rotated
// certificate needs no restart. An error names the files and never holds
// what they contain. It is safe for concurrent use.
type CertFiles struct {
	certFile, keyFile string

	mu              sync.Mutex
	cert            *tls.Certificate
	certMod, keyMod time.Time
}

// NewCertFiles reads nothing yet: the files are read at first use.
func NewCertFiles(certFile, keyFile string) *CertFiles {
	return &CertFiles{certFile: certFile, keyFile: keyFile}
}

// Certificate is a tls.Config's GetClientCertificate.
func (f *CertFiles) Certificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return f.load()
}

// Leaf is the certificate itself, parsed.
func (f *CertFiles) Leaf() (*x509.Certificate, error) {
	cert, err := f.load()
	if err != nil {
		return nil, err
	}
	if cert.Leaf != nil {
		return cert.Leaf, nil
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("client certificate %s: %w", f.certFile, err)
	}
	return leaf, nil
}

// load gives the certificate read last, or reads the files again when
// either changed since. The modification times are taken before the files
// are read: a file written in between is read again next time.
func (f *CertFiles) load() (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	certInfo, err := os.Stat(f.certFile)
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	keyInfo, err := os.Stat(f.keyFile)
	if err != nil {
		return nil, fmt.Errorf("client certificate key: %w", err)
	}
	if f.cert != nil && certInfo.ModTime().Equal(f.certMod) && keyInfo.ModTime().Equal(f.keyMod) {
		return f.cert, nil
	}
	certPEM, err := os.ReadFile(f.certFile)
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(f.keyFile)
	if err != nil {
		return nil, fmt.Errorf("client certificate key: %w", err)
	}
	// crypto/tls's errors are fixed words and PEM block types, never the
	// files' bytes.
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("client certificate %s with key %s: %w", f.certFile, f.keyFile, err)
	}
	f.cert, f.certMod, f.keyMod = &cert, certInfo.ModTime(), keyInfo.ModTime()
	return f.cert, nil
}
