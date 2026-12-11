package signingcertificate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	pkiv1 "github.com/openshift/api/pki/v1"
)

func TestParseSigningCertOrdinal(t *testing.T) {
	cases := []struct {
		name      string
		defName   string
		certName  string
		wantOrd   int64
		wantMatch bool
	}{
		{name: "zero ordinal", defName: "ns-signer", certName: "ns-signer-0", wantOrd: 0, wantMatch: true},
		{name: "multi-digit ordinal", defName: "ns-signer", certName: "ns-signer-10", wantOrd: 10, wantMatch: true},
		{name: "prefix collision rejected", defName: "ns-signer", certName: "ns-signer-extra-0", wantMatch: false},
		{name: "leading zero rejected", defName: "ns-signer", certName: "ns-signer-01", wantMatch: false},
		{name: "negative rejected", defName: "ns-signer", certName: "ns-signer--1", wantMatch: false},
		{name: "empty suffix rejected", defName: "ns-signer", certName: "ns-signer-", wantMatch: false},
		{name: "no dash rejected", defName: "ns-signer", certName: "ns-signer0", wantMatch: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotOrd, gotMatch := parseSigningCertOrdinal(tc.defName, tc.certName)
			if gotMatch != tc.wantMatch || gotOrd != tc.wantOrd {
				t.Fatalf("parseSigningCertOrdinal(%q, %q) = (%d, %v), want (%d, %v)",
					tc.defName, tc.certName, gotOrd, gotMatch, tc.wantOrd, tc.wantMatch)
			}
		})
	}
}

func TestFindLatestSigningCertificateNumericOrder(t *testing.T) {
	candidates := []*pkiv1.SigningCertificate{
		{ObjectMeta: metav1.ObjectMeta{Name: "def-a-0"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "def-a-10"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "def-a-2"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "def-a-other-99"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "def-b-100"}},
	}

	latest, latestOrd := findLatestSigningCertificate("def-a", candidates)
	if latest == nil || latest.Name != "def-a-10" || latestOrd != 10 {
		t.Fatalf("expected (def-a-10, 10), got (%v, %d)", latest, latestOrd)
	}

	if none, ord := findLatestSigningCertificate("def-missing", candidates); none != nil || ord != -1 {
		t.Fatalf("expected (nil, -1) for missing definition, got (%v, %d)", none, ord)
	}
}

func TestCertThumbprintFromSecret(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	expectedSum := sha256.Sum256(der)
	expectedThumbprint := hex.EncodeToString(expectedSum[:])

	secret := &corev1.Secret{
		Data: map[string][]byte{
			corev1.TLSCertKey: pemBytes,
		},
	}
	got, ok, err := certThumbprintFromSecret(secret)
	if err != nil || !ok {
		t.Fatalf("certThumbprintFromSecret failed: ok=%v, err=%v", ok, err)
	}
	if got != expectedThumbprint || len(got) != 64 {
		t.Fatalf("got thumbprint %q (len=%d), want %q", got, len(got), expectedThumbprint)
	}

	emptyGot, emptyOK, emptyErr := certThumbprintFromSecret(&corev1.Secret{})
	if emptyErr != nil || emptyOK || emptyGot != "" {
		t.Fatalf("expected empty secret to return ('', false, nil), got (%q, %v, %v)", emptyGot, emptyOK, emptyErr)
	}
}
