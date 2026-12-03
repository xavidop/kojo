package k8s

import (
	"bytes"
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// systemRootFiles are where Linux distributions, and SSL_CERT_FILE, keep the
// system's CA bundle as one PEM file. The first one that exists is used.
var systemRootFiles = []string{
	"/etc/ssl/certs/ca-certificates.crt",                // Debian, Ubuntu, Alpine
	"/etc/pki/tls/certs/ca-bundle.crt",                  // Fedora, RHEL
	"/etc/ssl/ca-bundle.pem",                            // openSUSE
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", // RHEL 7+
	"/etc/ssl/cert.pem",                                 // Alpine, macOS
}

// SystemRootsPEM returns the CA bundle of the machine kōjō runs on, or nil
// when none of the usual files exists.
func SystemRootsPEM() []byte {
	files := systemRootFiles
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		files = append([]string{f}, files...)
	}
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil && len(bytes.TrimSpace(data)) > 0 {
			return data
		}
	}
	return nil
}

// caBundle is what a sandbox trusts: the system roots followed by the proxy
// CA, as one PEM file.
func caBundle(systemRoots, proxyCA []byte) []byte {
	var b bytes.Buffer
	for _, pem := range [][]byte{systemRoots, proxyCA} {
		pem = bytes.TrimSpace(pem)
		if len(pem) == 0 {
			continue
		}
		b.Write(pem)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// ensureCAConfigMap writes the ConfigMap the sandbox pods mount: the bundle,
// and the proxy CA on its own. It holds certificates only.
func (d *Driver) ensureCAConfigMap(ctx context.Context, proxyCA []byte) error {
	want := map[string]string{
		caBundleKey: string(caBundle(d.systemRoots, proxyCA)),
		proxyCAKey:  string(caBundle(nil, proxyCA)),
	}
	cms := d.kube.CoreV1().ConfigMaps(d.namespace)
	got, err := cms.Get(ctx, caConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      caConfigMap,
				Namespace: d.namespace,
				Labels:    map[string]string{labelManagedBy: managedBy},
			},
			Data: want,
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			// Another kōjō replica got there first with the same CA.
			return nil
		}
	} else if err == nil && (got.Data[caBundleKey] != want[caBundleKey] || got.Data[proxyCAKey] != want[proxyCAKey]) {
		got.Data = want
		_, err = cms.Update(ctx, got, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("k8s: write ConfigMap %s/%s: %w", d.namespace, caConfigMap, err)
	}
	return nil
}
