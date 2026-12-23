package leafcertificate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/certificates"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
)

func generateCAAndLeaf(t *testing.T, caCN, leafCN string, serial int64) (caCert *x509.Certificate, caPEM []byte, leafCert *x509.Certificate, leafPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: caCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("failed to create CA cert: %v", err)
	}
	caCert, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("failed to parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial + 100),
		Subject:      pkix.Name{CommonName: leafCN},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("failed to create leaf cert: %v", err)
	}
	leafCert, err = x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatalf("failed to parse leaf cert: %v", err)
	}
	return caCert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		leafCert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
}

func TestVerifyIssuerFromEmbeddedChainAndSigningCertLookup(t *testing.T) {
	caCert, _, leafCert, _ := generateCAAndLeaf(t, "test-ca", "test-leaf", 1)
	otherCA, _, _, _ := generateCAAndLeaf(t, "other-ca", "other-leaf", 2)
	caTP := certificates.Thumbprint(caCert)

	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	scInformer := pkiInformers.Pki().V1().SigningCertificates()
	signingCertsByDef, err := index.SigningCertificatesByDefinition(scInformer)
	if err != nil {
		t.Fatalf("SigningCertificatesByDefinition failed: %v", err)
	}
	if err := scInformer.Informer().GetIndexer().Add(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-def-2"},
		Spec: &pkiv1.SigningCertificateSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
			Thumbprint:                   caTP,
		},
	}); err != nil {
		t.Fatalf("failed to add SigningCertificate: %v", err)
	}

	c := &leafCertificateController{
		signingCertsByDef: signingCertsByDef,
	}
	def := &pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf"},
		Spec: &pkiv1.LeafCertificateDefinitionSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
		},
	}

	res, err := c.verifyIssuer(def, []*x509.Certificate{leafCert, otherCA, caCert})
	if err != nil {
		t.Fatalf("verifyIssuer failed: %v", err)
	}
	if !res.verified || res.thumbprint != caTP {
		t.Fatalf("got verification %+v, want verified thumbprint %q", res, caTP)
	}
	if scName := c.resolveSigningCertificateName("signer-def", res.thumbprint); scName != "signer-def-2" {
		t.Fatalf("got signingCertificate %q, want %q", scName, "signer-def-2")
	}

	// Unrelated chain cert must return unverified.
	unknownRes, err := c.verifyIssuer(def, []*x509.Certificate{leafCert, otherCA})
	if err != nil {
		t.Fatalf("verifyIssuer for unrelated chain failed: %v", err)
	}
	if unknownRes.verified || unknownRes.thumbprint != "" {
		t.Fatalf("expected unverified result for unrelated chain, got %+v", unknownRes)
	}
}

func TestIsIssuedByRejectsMismatchedSubjectDNWithSameKey(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate CA key: %v", err)
	}
	makeCA := func(cn string, serial int64) *x509.Certificate {
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
		if err != nil {
			t.Fatalf("failed to create CA cert: %v", err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("failed to parse CA cert: %v", err)
		}
		return parsed
	}

	realCA := makeCA("real-ca", 1)
	renamedCA := makeCA("renamed-ca", 2)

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

	if !certificates.IsIssuedBy(leafCert, realCA) {
		t.Fatalf("expected IsIssuedBy(leaf, realCA) to be true")
	}
	if err := leafCert.CheckSignatureFrom(renamedCA); err != nil {
		t.Fatalf("expected CheckSignatureFrom(renamedCA) to succeed with shared key, got: %v", err)
	}
	if certificates.IsIssuedBy(leafCert, renamedCA) {
		t.Fatalf("expected IsIssuedBy(leaf, renamedCA) to reject mismatched RawIssuer/RawSubject")
	}
}

func TestQueueKeyFunctions(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	leafDefInformer := pkiInformers.Pki().V1().LeafCertificateDefinitions()
	leafInformer := pkiInformers.Pki().V1().LeafCertificates()
	signerDefInformer := pkiInformers.Pki().V1().SigningCertificateDefinitions()

	leafCertsByDef, err := index.LeafCertificatesByDefinition(leafInformer)
	if err != nil {
		t.Fatalf("LeafCertificatesByDefinition failed: %v", err)
	}
	leafDefsBySignerDef, err := index.LeafCertificateDefinitionsBySigningCertDef(leafDefInformer)
	if err != nil {
		t.Fatalf("LeafCertificateDefinitionsBySigningCertDef failed: %v", err)
	}
	leafDefsBySecret, err := index.LeafCertificateDefinitionsBySecret(leafDefInformer)
	if err != nil {
		t.Fatalf("LeafCertificateDefinitionsBySecret failed: %v", err)
	}
	signerDefsBySecret, err := index.SigningCertificateDefinitionsBySecret(signerDefInformer)
	if err != nil {
		t.Fatalf("SigningCertificateDefinitionsBySecret failed: %v", err)
	}

	if err := leafDefInformer.Informer().GetIndexer().Add(&pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf"},
		Spec: &pkiv1.LeafCertificateDefinitionSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"},
			Secret:                       &pkiv1.SecretReference{Namespace: "ns-a", Name: "leaf-secret"},
		},
	}); err != nil {
		t.Fatalf("failed to add LeafCertificateDefinition: %v", err)
	}
	if err := signerDefInformer.Informer().GetIndexer().Add(&pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-a"},
		Spec: &pkiv1.SigningCertificateDefinitionSpec{
			Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "signer-secret"},
		},
	}); err != nil {
		t.Fatalf("failed to add SigningCertificateDefinition: %v", err)
	}

	for _, lc := range []*pkiv1.LeafCertificate{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf-0"},
			Spec: &pkiv1.LeafCertificateSpec{
				LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "ns-a-leaf"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf-1"},
			Spec: &pkiv1.LeafCertificateSpec{
				LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "ns-a-leaf"},
			},
		},
	} {
		if err := leafInformer.Informer().GetIndexer().Add(lc); err != nil {
			t.Fatalf("failed to add LeafCertificate: %v", err)
		}
	}

	c := &leafCertificateController{
		leafCertDefLister:    leafDefInformer.Lister(),
		leafCertLister:       leafInformer.Lister(),
		signingCertDefLister: signerDefInformer.Lister(),
		leafCertsByDef:       leafCertsByDef,
		leafDefsBySignerDef:  leafDefsBySignerDef,
		leafDefsBySecret:     leafDefsBySecret,
		signerDefsBySecret:   signerDefsBySecret,
	}

	if got := c.queueKeysForLeafCertificate(&pkiv1.LeafCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf-0"},
		Spec:       &pkiv1.LeafCertificateSpec{LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "ns-a-leaf"}},
	}); !slices.Equal(got, []string{"ns-a-leaf-0"}) {
		t.Fatalf("queueKeysForLeafCertificate(ns-a-leaf-0) = %v, want [ns-a-leaf-0]", got)
	}

	if got := c.queueKeysForLeafCertificateDefinition(&pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf"},
	}); !slices.Equal(got, []string{"ns-a-leaf-0", "ns-a-leaf-1"}) {
		t.Fatalf("queueKeysForLeafCertificateDefinition(ns-a-leaf) = %v, want [ns-a-leaf-0 ns-a-leaf-1]", got)
	}

	if got := c.queueKeysForSigningCertificate(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-a-0"},
		Spec:       &pkiv1.SigningCertificateSpec{SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"}},
	}); !slices.Equal(got, []string{"ns-a-leaf-0", "ns-a-leaf-1"}) {
		t.Fatalf("queueKeysForSigningCertificate(signer-a-0) = %v, want [ns-a-leaf-0 ns-a-leaf-1]", got)
	}

	if got := c.queueKeysForSigningCertificateDefinition(&pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-a"},
	}); !slices.Equal(got, []string{"ns-a-leaf-0", "ns-a-leaf-1"}) {
		t.Fatalf("queueKeysForSigningCertificateDefinition(signer-a) = %v, want [ns-a-leaf-0 ns-a-leaf-1]", got)
	}

	if got := c.queueKeysForSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "leaf-secret"},
	}); !slices.Equal(got, []string{"ns-a-leaf-0", "ns-a-leaf-1"}) {
		t.Fatalf("queueKeysForSecret(leaf-secret) = %v, want [ns-a-leaf-0 ns-a-leaf-1]", got)
	}

	if got := c.queueKeysForSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "signer-secret"},
	}); !slices.Equal(got, []string{"ns-a-leaf-0", "ns-a-leaf-1"}) {
		t.Fatalf("queueKeysForSecret(signer-secret) = %v, want [ns-a-leaf-0 ns-a-leaf-1]", got)
	}
}
