package certificates

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	pkiv1 "github.com/openshift/api/pki/v1"
)

const (
	// CABundleDataKey is the ConfigMap data key holding PEM-encoded CA bundles.
	CABundleDataKey = "ca-bundle.crt"
)

// Algorithm returns a canonical string identifying the certificate's subject
// public key algorithm and parameters (for example "RSA-2048", "ECDSA-P-256",
// "Ed25519"), or "" when the key type is unrecognized.
func Algorithm(c *x509.Certificate) string {
	if c == nil {
		return ""
	}
	switch pub := c.PublicKey.(type) {
	case *rsa.PublicKey:
		if pub != nil && pub.N != nil {
			return fmt.Sprintf("RSA-%d", pub.N.BitLen())
		}
	case *ecdsa.PublicKey:
		if pub != nil && pub.Curve != nil {
			return fmt.Sprintf("ECDSA-%s", pub.Curve.Params().Name)
		}
	case ed25519.PublicKey:
		return "Ed25519"
	}
	return ""
}

// IsIssuedBy reports whether c's RawIssuer matches candidate's RawSubject and
// candidate's public key cryptographically verifies c's signature (with CA
// capability checks enforced by CheckSignatureFrom).
func IsIssuedBy(c, candidate *x509.Certificate) bool {
	if c == nil || candidate == nil {
		return false
	}
	if !bytes.Equal(c.RawIssuer, candidate.RawSubject) {
		return false
	}
	return c.CheckSignatureFrom(candidate) == nil
}

// Thumbprint returns the lowercase 64-character hexadecimal SHA-256 digest of
// c's DER-encoded bytes.
func Thumbprint(c *x509.Certificate) pkiv1.SHA256Digest {
	sum := sha256.Sum256(c.Raw)
	return pkiv1.SHA256Digest(hex.EncodeToString(sum[:]))
}

// BundleThumbprints computes the canonical CA bundle thumbprint (SHA-256 over
// the deduplicated, lexicographically sorted individual certificate thumbprints
// joined with "\n") and returns it together with the deduplicated, sorted slice
// of individual certificate thumbprints. Returns ("", nil) when certs is empty.
func BundleThumbprints(certs []*x509.Certificate) (pkiv1.SHA256Digest, []pkiv1.SHA256Digest) {
	if len(certs) == 0 {
		return "", nil
	}
	unique := sets.New[string]()
	for _, c := range certs {
		unique.Insert(string(Thumbprint(c)))
	}
	sorted := sets.List(unique)
	bundleSum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))

	digests := make([]pkiv1.SHA256Digest, len(sorted))
	for i, tp := range sorted {
		digests[i] = pkiv1.SHA256Digest(tp)
	}
	return pkiv1.SHA256Digest(hex.EncodeToString(bundleSum[:])), digests
}

// FromSecret parses all PEM certificates stored under tls.crt in secret.
// Returns (nil, false, nil) when tls.crt is absent or empty.
func FromSecret(secret *corev1.Secret) ([]*x509.Certificate, bool, error) {
	certPEM := secret.Data[corev1.TLSCertKey]
	if len(certPEM) == 0 {
		return nil, false, nil
	}
	certs, err := parseCertsPEM(certPEM)
	if err != nil {
		return nil, false, err
	}
	return certs, true, nil
}

// FromConfigMap parses all PEM certificates stored under ca-bundle.crt in cm.
// Returns (nil, false, nil) when the ca-bundle.crt key is absent.
// Returns (nil, true, nil) when the ca-bundle.crt key is present and empty (or
// whitespace-only), representing a valid empty CA bundle.
func FromConfigMap(cm *corev1.ConfigMap) ([]*x509.Certificate, bool, error) {
	raw, exists := cm.Data[CABundleDataKey]
	if !exists {
		return nil, false, nil
	}
	bundlePEM := bytes.TrimSpace([]byte(raw))
	if len(bundlePEM) == 0 {
		return nil, true, nil
	}
	certs, err := parseCertsPEM(bundlePEM)
	if err != nil {
		return nil, false, err
	}
	return certs, true, nil
}

func parseCertsPEM(pemBytes []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for len(pemBytes) > 0 {
		var block *pem.Block
		block, pemBytes = pem.Decode(pemBytes)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, errors.New("data does not contain any PEM CERTIFICATE blocks")
	}
	return certs, nil
}
