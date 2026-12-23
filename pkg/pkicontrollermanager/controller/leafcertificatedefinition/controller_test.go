package leafcertificatedefinition

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	pkiv1 "github.com/openshift/api/pki/v1"
	applypkiv1 "github.com/openshift/client-go/pki/applyconfigurations/pki/v1"
	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/informers"
)

func TestNewControllerRejectsInvalidInput(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	kubeInformers := informers.NewSingleObjectKubeInformers(fake.NewSimpleClientset(), 0)
	recorder := events.NewInMemoryRecorder("test", clock.RealClock{})

	if _, err := NewLeafCertificateDefinitionController(
		"TestPrefix",
		"",
		pkiv1.LeafCertificateDefinitionSpec{Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "leaf"}},
		pkiInformers.Pki().V1().LeafCertificateDefinitions(),
		pkiInformers.Pki().V1().LeafCertificates(),
		kubeInformers,
		nil,
		clock.RealClock{},
		recorder,
	); err == nil || !strings.Contains(err.Error(), "name must not be empty") {
		t.Fatalf("expected empty name error, got: %v", err)
	}

	for _, ref := range []*pkiv1.SecretReference{
		{Namespace: "ns-a", Name: ""},
		{Namespace: "", Name: "leaf"},
		{},
		nil,
	} {
		_, err := NewLeafCertificateDefinitionController(
			"TestPrefix",
			"ns-a-leaf",
			pkiv1.LeafCertificateDefinitionSpec{Secret: ref},
			pkiInformers.Pki().V1().LeafCertificateDefinitions(),
			pkiInformers.Pki().V1().LeafCertificates(),
			kubeInformers,
			nil,
			clock.RealClock{},
			recorder,
		)
		if err == nil || !strings.Contains(err.Error(), "incomplete secret reference") {
			t.Fatalf("expected incomplete secret reference error for %+v, got: %v", ref, err)
		}
	}
}

func TestEventFiltersMatchOnlyTargetDefinition(t *testing.T) {
	defFilter := definitionNameFilter("ns-a-leaf")
	matchingDef := &pkiv1.LeafCertificateDefinition{ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf"}}
	otherDef := &pkiv1.LeafCertificateDefinition{ObjectMeta: metav1.ObjectMeta{Name: "ns-b-other"}}

	if !defFilter(matchingDef) {
		t.Fatalf("expected definitionNameFilter to match ns-a-leaf")
	}
	if !defFilter(cache.DeletedFinalStateUnknown{Key: matchingDef.Name, Obj: matchingDef}) {
		t.Fatalf("expected definitionNameFilter to match tombstone")
	}
	if defFilter(otherDef) {
		t.Fatalf("expected definitionNameFilter to ignore ns-b-other")
	}

	certFilter := leafCertificateByDefinitionFilter("ns-a-leaf")
	matchingCert := &pkiv1.LeafCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-leaf-0"},
		Spec: &pkiv1.LeafCertificateSpec{
			LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "ns-a-leaf"},
		},
	}
	otherCert := &pkiv1.LeafCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-b-other-0"},
		Spec: &pkiv1.LeafCertificateSpec{
			LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "ns-b-other"},
		},
	}
	if !certFilter(matchingCert) {
		t.Fatalf("expected leafCertificateByDefinitionFilter to match ns-a-leaf-0")
	}
	if !certFilter(cache.DeletedFinalStateUnknown{Key: matchingCert.Name, Obj: matchingCert}) {
		t.Fatalf("expected leafCertificateByDefinitionFilter to match tombstone")
	}
	if certFilter(otherCert) {
		t.Fatalf("expected leafCertificateByDefinitionFilter to ignore ns-b-other-0")
	}
}

type alreadyExistsLeafCertClient struct {
	pkiv1client.PkiV1Interface
	appliedOrdinal int64
	created        *pkiv1.LeafCertificate
	attempts       []string
}

func (c *alreadyExistsLeafCertClient) LeafCertificates() pkiv1client.LeafCertificateInterface {
	return &alreadyExistsLeafCerts{parent: c}
}

func (c *alreadyExistsLeafCertClient) LeafCertificateDefinitions() pkiv1client.LeafCertificateDefinitionInterface {
	return &recordingLeafCertDefs{parent: c}
}

type alreadyExistsLeafCerts struct {
	parent *alreadyExistsLeafCertClient
	pkiv1client.LeafCertificateInterface
}

func (r *alreadyExistsLeafCerts) Create(_ context.Context, cert *pkiv1.LeafCertificate, _ metav1.CreateOptions) (*pkiv1.LeafCertificate, error) {
	r.parent.attempts = append(r.parent.attempts, cert.Name)
	if r.parent.created == nil {
		r.parent.created = cert.DeepCopy()
		return cert, nil
	}
	return nil, apierrors.NewAlreadyExists(pkiv1.Resource("leafcertificates"), cert.Name)
}

type recordingLeafCertDefs struct {
	pkiv1client.LeafCertificateDefinitionInterface
	parent *alreadyExistsLeafCertClient
}

func (r *recordingLeafCertDefs) ApplyStatus(_ context.Context, cfg *applypkiv1.LeafCertificateDefinitionApplyConfiguration, _ metav1.ApplyOptions) (*pkiv1.LeafCertificateDefinition, error) {
	if cfg.Status != nil && cfg.Status.NextLeafCertificateOrdinal != nil {
		r.parent.appliedOrdinal = *cfg.Status.NextLeafCertificateOrdinal
	}
	return &pkiv1.LeafCertificateDefinition{}, nil
}

func TestSyncWaitsForCachedInstanceBeforeAdvancingOrdinal(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create cert: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	defInf := pkiInformers.Pki().V1().LeafCertificateDefinitions()
	certInf := pkiInformers.Pki().V1().LeafCertificates()
	leafCertsByDef, err := index.LeafCertificatesByDefinition(certInf)
	if err != nil {
		t.Fatalf("LeafCertificatesByDefinition failed: %v", err)
	}

	def := &pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "ns-a-leaf",
			ResourceVersion: "100",
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    ControllerName,
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "pki.openshift.io/v1",
				FieldsType: "FieldsV1",
				FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:secret":{"f:name":{},"f:namespace":{}},"f:signingCertificateDefinition":{"f:name":{}}}}`)},
			}},
		},
		Spec: &pkiv1.LeafCertificateDefinitionSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "ns-a-signer"},
			Secret:                       &pkiv1.SecretReference{Namespace: "ns-a", Name: "leaf"},
		},
	}
	if err := defInf.Informer().GetIndexer().Add(def); err != nil {
		t.Fatalf("failed to add LeafCertificateDefinition: %v", err)
	}

	kubeInformers := informers.NewSingleObjectKubeInformers(fake.NewSimpleClientset(), 0)
	secretInf := kubeInformers.SecretInformer("ns-a", "leaf")
	if err := secretInf.Informer().GetIndexer().Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "leaf"},
		Data:       map[string][]byte{corev1.TLSCertKey: pemBytes},
	}); err != nil {
		t.Fatalf("failed to add Secret: %v", err)
	}

	client := &alreadyExistsLeafCertClient{}
	c := &leafCertificateDefinitionController{
		defName:           def.Name,
		spec:              *def.Spec,
		leafCertDefLister: defInf.Lister(),
		instanceLister:    certInf.Lister(),
		leafCertsByDef:    leafCertsByDef,
		leafSecretLister:  secretInf.Lister(),
		pkiClient:         client,
		clock:             clock.RealClock{},
	}

	recorder := events.NewInMemoryRecorder("test", clock.RealClock{})
	syncCtx := factory.NewSyncContext("test", recorder)
	defer syncCtx.Queue().ShutDown()

	// The create succeeds, then a second sync gets AlreadyExists before the watch arrives.
	for range 2 {
		if err := c.sync(context.Background(), syncCtx); err != nil {
			t.Fatal(err)
		}
	}
	wantName := def.Name + "-0"
	if len(client.attempts) != 2 || client.attempts[0] != wantName || client.attempts[1] != wantName || client.appliedOrdinal != 0 {
		t.Fatalf("before watch: create attempts %v, applied ordinal %d", client.attempts, client.appliedOrdinal)
	}
	store := certInf.Informer().GetIndexer()
	t.Run("occupied name references another definition", func(t *testing.T) {
		foreign := client.created.DeepCopy()
		foreign.Spec.LeafCertificateDefinition.Name = "other-definition"
		if err := store.Add(foreign); err != nil {
			t.Fatal(err)
		}
		if err := c.sync(context.Background(), syncCtx); !apierrors.IsAlreadyExists(err) || client.appliedOrdinal != 0 {
			t.Fatalf("foreign instance: got error %v, applied ordinal %d", err, client.appliedOrdinal)
		}
	})
	attemptsBeforeObservation := len(client.attempts)
	if err := store.Update(client.created); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(context.Background(), syncCtx); err != nil {
		t.Fatal(err)
	}
	if client.appliedOrdinal != 1 || len(client.attempts) != attemptsBeforeObservation {
		t.Fatalf("after watch: create attempts %v, applied ordinal %d", client.attempts, client.appliedOrdinal)
	}
}
