package signingcertificate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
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

func generateRootAndIntermediateCA(t *testing.T, rootCN, intermediateCN string, serial int64) (rootCert, intermediateCert *x509.Certificate) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate root key: %v", err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: rootCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("failed to create root CA cert: %v", err)
	}
	rootCert, err = x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatalf("failed to parse root CA cert: %v", err)
	}

	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate intermediate key: %v", err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial + 100),
		Subject:               pkix.Name{CommonName: intermediateCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, rootCert, &interKey.PublicKey, rootKey)
	if err != nil {
		t.Fatalf("failed to create intermediate CA cert: %v", err)
	}
	intermediateCert, err = x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatalf("failed to parse intermediate CA cert: %v", err)
	}
	return rootCert, intermediateCert
}

func TestVerifyIntermediateIssuerAndSelfSignedDetection(t *testing.T) {
	rootCert, intermediateCert := generateRootAndIntermediateCA(t, "root-ca", "intermediate-ca", 1)
	otherRoot, _ := generateRootAndIntermediateCA(t, "other-root-ca", "other-intermediate-ca", 2)
	rootTP := certificates.Thumbprint(rootCert)

	if !certificates.IsIssuedBy(rootCert, rootCert) {
		t.Fatalf("expected root CA to be self-signed")
	}
	if certificates.IsIssuedBy(intermediateCert, intermediateCert) {
		t.Fatalf("expected intermediate CA not to be self-signed")
	}

	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	scInformer := pkiInformers.Pki().V1().SigningCertificates()
	signingCertsByDef, err := index.SigningCertificatesByDefinition(scInformer)
	if err != nil {
		t.Fatalf("SigningCertificatesByDefinition failed: %v", err)
	}
	if err := scInformer.Informer().GetIndexer().Add(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "root-def-2"},
		Spec: &pkiv1.SigningCertificateSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "root-def"},
			Thumbprint:                   rootTP,
		},
	}); err != nil {
		t.Fatalf("failed to add SigningCertificate: %v", err)
	}

	c := &signingCertificateController{
		signingCertsByDef: signingCertsByDef,
	}
	def := &pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "intermediate-def"},
		Spec: &pkiv1.SigningCertificateDefinitionSpec{
			Issuer: &pkiv1.SigningCertificateDefinitionReference{Name: "root-def"},
		},
	}

	res, err := c.verifyIssuer(def, []*x509.Certificate{intermediateCert, otherRoot, rootCert})
	if err != nil {
		t.Fatalf("verifyIssuer failed: %v", err)
	}
	if !res.verified || res.thumbprint != rootTP {
		t.Fatalf("got verification %+v, want verified thumbprint %q", res, rootTP)
	}
	if scName := c.resolveSigningCertificateName("root-def", res.thumbprint); scName != "root-def-2" {
		t.Fatalf("got signingCertificate %q, want %q", scName, "root-def-2")
	}

	unknownRes, err := c.verifyIssuer(def, []*x509.Certificate{intermediateCert, otherRoot})
	if err != nil {
		t.Fatalf("verifyIssuer for unrelated chain failed: %v", err)
	}
	if unknownRes.verified || unknownRes.thumbprint != "" {
		t.Fatalf("expected unverified result for unrelated chain, got %+v", unknownRes)
	}
}

func TestQueueKeyFunctions(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	defInformer := pkiInformers.Pki().V1().SigningCertificateDefinitions()
	scInformer := pkiInformers.Pki().V1().SigningCertificates()

	signingCertsByDef, err := index.SigningCertificatesByDefinition(scInformer)
	if err != nil {
		t.Fatalf("SigningCertificatesByDefinition failed: %v", err)
	}
	defsByIssuer, err := index.SigningCertificateDefinitionsByIssuer(defInformer)
	if err != nil {
		t.Fatalf("SigningCertificateDefinitionsByIssuer failed: %v", err)
	}
	defsBySecret, err := index.SigningCertificateDefinitionsBySecret(defInformer)
	if err != nil {
		t.Fatalf("SigningCertificateDefinitionsBySecret failed: %v", err)
	}

	for _, def := range []*pkiv1.SigningCertificateDefinition{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "root-def"},
			Spec: &pkiv1.SigningCertificateDefinitionSpec{
				Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "root-secret"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "inter-def"},
			Spec: &pkiv1.SigningCertificateDefinitionSpec{
				Issuer: &pkiv1.SigningCertificateDefinitionReference{Name: "root-def"},
				Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "inter-secret"},
			},
		},
	} {
		if err := defInformer.Informer().GetIndexer().Add(def); err != nil {
			t.Fatalf("failed to add SigningCertificateDefinition: %v", err)
		}
	}

	for _, sc := range []*pkiv1.SigningCertificate{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "root-def-0"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "root-def"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "inter-def-0"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "inter-def"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "inter-def-1"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "inter-def"},
			},
		},
	} {
		if err := scInformer.Informer().GetIndexer().Add(sc); err != nil {
			t.Fatalf("failed to add SigningCertificate: %v", err)
		}
	}

	c := &signingCertificateController{
		signingCertDefLister: defInformer.Lister(),
		signingCertLister:    scInformer.Lister(),
		signingCertsByDef:    signingCertsByDef,
		defsByIssuer:         defsByIssuer,
		defsBySecret:         defsBySecret,
	}

	// Updating root-def-0 enqueues itself and downstream inter-def-{0,1}.
	if got := c.queueKeysForSigningCertificate(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "root-def-0"},
		Spec:       &pkiv1.SigningCertificateSpec{SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "root-def"}},
	}); !slices.Equal(got, []string{"inter-def-0", "inter-def-1", "root-def-0"}) {
		t.Fatalf("queueKeysForSigningCertificate(root-def-0) = %v, want [inter-def-0 inter-def-1 root-def-0]", got)
	}

	// Updating inter-def-0 enqueues only itself (no downstream intermediates).
	if got := c.queueKeysForSigningCertificate(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "inter-def-0"},
		Spec:       &pkiv1.SigningCertificateSpec{SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "inter-def"}},
	}); !slices.Equal(got, []string{"inter-def-0"}) {
		t.Fatalf("queueKeysForSigningCertificate(inter-def-0) = %v, want [inter-def-0]", got)
	}

	// Updating root-def enqueues root-def-0 and downstream inter-def-{0,1}.
	if got := c.queueKeysForSigningCertificateDefinition(&pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "root-def"},
	}); !slices.Equal(got, []string{"inter-def-0", "inter-def-1", "root-def-0"}) {
		t.Fatalf("queueKeysForSigningCertificateDefinition(root-def) = %v, want [inter-def-0 inter-def-1 root-def-0]", got)
	}

	// Updating root-secret enqueues root-def-0 and downstream inter-def-{0,1}.
	if got := c.queueKeysForSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "root-secret"},
	}); !slices.Equal(got, []string{"inter-def-0", "inter-def-1", "root-def-0"}) {
		t.Fatalf("queueKeysForSecret(root-secret) = %v, want [inter-def-0 inter-def-1 root-def-0]", got)
	}

	// Updating inter-secret enqueues inter-def-{0,1}.
	if got := c.queueKeysForSecret(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "inter-secret"},
	}); !slices.Equal(got, []string{"inter-def-0", "inter-def-1"}) {
		t.Fatalf("queueKeysForSecret(inter-secret) = %v, want [inter-def-0 inter-def-1]", got)
	}
}
