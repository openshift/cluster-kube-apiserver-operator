package certificates

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	pkiv1 "github.com/openshift/api/pki/v1"
)

func generateTestCA(t *testing.T, cn string, serial int64, key *ecdsa.PrivateKey) (*x509.Certificate, []byte) {
	t.Helper()
	if key == nil {
		var err error
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("failed to generate key: %v", err)
		}
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse certificate: %v", err)
	}
	return parsed, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestAlgorithm(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate RSA key: %v", err)
	}
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate P-256 key: %v", err)
	}
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate P-384 key: %v", err)
	}
	p521Key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate P-521 key: %v", err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate Ed25519 key: %v", err)
	}

	cases := []struct {
		name string
		cert *x509.Certificate
		want string
	}{
		{name: "RSA 2048", cert: &x509.Certificate{PublicKey: &rsaKey.PublicKey}, want: "RSA-2048"},
		{name: "ECDSA P-256", cert: &x509.Certificate{PublicKey: &p256Key.PublicKey}, want: "ECDSA-P-256"},
		{name: "ECDSA P-384", cert: &x509.Certificate{PublicKey: &p384Key.PublicKey}, want: "ECDSA-P-384"},
		{name: "ECDSA P-521", cert: &x509.Certificate{PublicKey: &p521Key.PublicKey}, want: "ECDSA-P-521"},
		{name: "Ed25519", cert: &x509.Certificate{PublicKey: edPub}, want: "Ed25519"},
		{name: "nil cert", cert: nil, want: ""},
		{name: "unknown public key", cert: &x509.Certificate{PublicKey: struct{}{}}, want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Algorithm(tc.cert); got != tc.want {
				t.Fatalf("Algorithm() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsIssuedByRejectsMismatchedSubjectDNWithSameKey(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate CA key: %v", err)
	}
	realCA, _ := generateTestCA(t, "real-ca", 1, caKey)
	renamedCA, _ := generateTestCA(t, "renamed-ca", 2, caKey)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate leaf key: %v", err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(10),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, realCA, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("failed to create leaf cert: %v", err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatalf("failed to parse leaf cert: %v", err)
	}

	if !IsIssuedBy(leafCert, realCA) {
		t.Fatalf("expected IsIssuedBy(leaf, realCA) to be true")
	}
	if err := leafCert.CheckSignatureFrom(renamedCA); err != nil {
		t.Fatalf("expected CheckSignatureFrom(renamedCA) to succeed with shared key, got: %v", err)
	}
	if IsIssuedBy(leafCert, renamedCA) {
		t.Fatalf("expected IsIssuedBy(leaf, renamedCA) to reject mismatched RawIssuer/RawSubject")
	}
	if IsIssuedBy(nil, realCA) || IsIssuedBy(leafCert, nil) {
		t.Fatalf("expected IsIssuedBy with nil argument to return false")
	}
}

func TestFromSecretAndThumbprint(t *testing.T) {
	caCert, caPEM := generateTestCA(t, "test-ca", 1, nil)
	sum := sha256.Sum256(caCert.Raw)
	wantTP := pkiv1.SHA256Digest(hex.EncodeToString(sum[:]))

	certs, ok, err := FromSecret(&corev1.Secret{
		Data: map[string][]byte{corev1.TLSCertKey: caPEM},
	})
	if err != nil || !ok || len(certs) != 1 {
		t.Fatalf("FromSecret failed: certs=%d ok=%v err=%v", len(certs), ok, err)
	}
	if got := Thumbprint(certs[0]); got != wantTP || len(got) != 64 {
		t.Fatalf("Thumbprint() = %q (len=%d), want %q", got, len(got), wantTP)
	}
	if gotAlg := Algorithm(certs[0]); gotAlg != "ECDSA-P-256" {
		t.Fatalf("Algorithm() = %q, want ECDSA-P-256", gotAlg)
	}

	emptyCerts, emptyOK, emptyErr := FromSecret(&corev1.Secret{})
	if emptyErr != nil || emptyOK || len(emptyCerts) != 0 {
		t.Fatalf("expected empty secret to return (nil, false, nil), got (%v, %v, %v)", emptyCerts, emptyOK, emptyErr)
	}
}

func TestFromConfigMapAndBundleThumbprints(t *testing.T) {
	caA, pemA := generateTestCA(t, "ca-a", 1, nil)
	caB, pemB := generateTestCA(t, "ca-b", 2, nil)
	tpA := Thumbprint(caA)
	tpB := Thumbprint(caB)

	wantCerts := []pkiv1.SHA256Digest{tpA, tpB}
	slices.Sort(wantCerts)
	wantDigestBytes := sha256.Sum256([]byte(string(wantCerts[0]) + "\n" + string(wantCerts[1])))
	wantDigest := pkiv1.SHA256Digest(hex.EncodeToString(wantDigestBytes[:]))

	// Reversed order with duplicate cert A must produce identical canonical digest and sorted set.
	cm1 := &corev1.ConfigMap{Data: map[string]string{CABundleDataKey: string(pemA) + string(pemB)}}
	cm2 := &corev1.ConfigMap{Data: map[string]string{CABundleDataKey: string(pemB) + string(pemA) + string(pemA)}}

	for name, cm := range map[string]*corev1.ConfigMap{"order-ab": cm1, "order-baa": cm2} {
		t.Run(name, func(t *testing.T) {
			certs, ok, err := FromConfigMap(cm)
			if err != nil || !ok {
				t.Fatalf("FromConfigMap failed: ok=%v err=%v", ok, err)
			}
			digest, tps := BundleThumbprints(certs)
			if digest != wantDigest {
				t.Fatalf("got digest %q, want %q", digest, wantDigest)
			}
			if !slices.Equal(tps, wantCerts) {
				t.Fatalf("got thumbprints %v, want %v", tps, wantCerts)
			}
		})
	}

	// Missing ca-bundle.crt key returns ok=false.
	if certs, ok, err := FromConfigMap(&corev1.ConfigMap{}); err != nil || ok || len(certs) != 0 {
		t.Fatalf("expected missing key to return (nil, false, nil), got (%v, %v, %v)", certs, ok, err)
	}

	// Present empty/whitespace-only ca-bundle.crt returns ok=true with empty bundle.
	for name, raw := range map[string]string{"empty": "", "whitespace": "  \n\t "} {
		t.Run(name, func(t *testing.T) {
			certs, ok, err := FromConfigMap(&corev1.ConfigMap{Data: map[string]string{CABundleDataKey: raw}})
			if err != nil || !ok || len(certs) != 0 {
				t.Fatalf("expected %s ca-bundle.crt to return (nil, true, nil), got (%v, %v, %v)", name, certs, ok, err)
			}
			digest, tps := BundleThumbprints(certs)
			if digest != "" || len(tps) != 0 {
				t.Fatalf("expected empty BundleThumbprints, got (%q, %v)", digest, tps)
			}
		})
	}

	// Malformed PEM returns an algorithm-agnostic error.
	if _, ok, err := FromConfigMap(&corev1.ConfigMap{Data: map[string]string{CABundleDataKey: "not-a-valid-pem"}}); err == nil || ok {
		t.Fatalf("expected malformed ca-bundle.crt to return parse error, got ok=%v err=%v", ok, err)
	} else if strings.Contains(err.Error(), "RSA") || strings.Contains(err.Error(), "ECDSA") {
		t.Fatalf("expected algorithm-agnostic error, got %q", err.Error())
	}

	// Comments and non-CERTIFICATE PEM blocks around valid certificates are ignored.
	commented := "# user CA comment\n" +
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("ignored")})) +
		string(pemA)
	if certs, ok, err := FromConfigMap(&corev1.ConfigMap{Data: map[string]string{CABundleDataKey: commented}}); err != nil || !ok || len(certs) != 1 || Thumbprint(certs[0]) != tpA {
		t.Fatalf("expected commented PEM to parse 1 cert %q, got certs=%d ok=%v err=%v", tpA, len(certs), ok, err)
	}

	// Corrupt DER inside a CERTIFICATE block returns an error.
	corruptDER := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-der")})
	if _, ok, err := FromSecret(&corev1.Secret{Data: map[string][]byte{corev1.TLSCertKey: corruptDER}}); err == nil || ok {
		t.Fatalf("expected corrupt DER in CERTIFICATE block to return error, got ok=%v err=%v", ok, err)
	}
}
