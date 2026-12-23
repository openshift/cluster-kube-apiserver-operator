package cabundledefinition

import (
	"context"
	"strings"
	"testing"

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

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/certificates"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/informers"
)

func TestNewControllerRejectsInvalidInput(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	kubeInformers := informers.NewSingleObjectKubeInformers(fake.NewSimpleClientset(), 0)
	recorder := events.NewInMemoryRecorder("test", clock.RealClock{})

	if _, err := NewCABundleDefinitionController(
		"TestPrefix",
		"",
		pkiv1.CABundleDefinitionSpec{ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "ca"}},
		pkiInformers.Pki().V1().CABundleDefinitions(),
		pkiInformers.Pki().V1().CABundles(),
		kubeInformers,
		nil,
		clock.RealClock{},
		recorder,
	); err == nil || !strings.Contains(err.Error(), "name must not be empty") {
		t.Fatalf("expected empty name error, got: %v", err)
	}

	for _, ref := range []*pkiv1.ConfigMapReference{
		{Namespace: "ns-a", Name: ""},
		{Namespace: "", Name: "ca"},
		{},
		nil,
	} {
		_, err := NewCABundleDefinitionController(
			"TestPrefix",
			"ns-a-ca",
			pkiv1.CABundleDefinitionSpec{ConfigMap: ref},
			pkiInformers.Pki().V1().CABundleDefinitions(),
			pkiInformers.Pki().V1().CABundles(),
			kubeInformers,
			nil,
			clock.RealClock{},
			recorder,
		)
		if err == nil || !strings.Contains(err.Error(), "incomplete configMap reference") {
			t.Fatalf("expected incomplete configMap reference error for %+v, got: %v", ref, err)
		}
	}
}

func TestEventFiltersMatchOnlyTargetDefinition(t *testing.T) {
	defFilter := definitionNameFilter("ns-a-ca")
	matchingDef := &pkiv1.CABundleDefinition{ObjectMeta: metav1.ObjectMeta{Name: "ns-a-ca"}}
	otherDef := &pkiv1.CABundleDefinition{ObjectMeta: metav1.ObjectMeta{Name: "ns-b-other"}}

	if !defFilter(matchingDef) {
		t.Fatalf("expected definitionNameFilter to match ns-a-ca")
	}
	if !defFilter(cache.DeletedFinalStateUnknown{Key: matchingDef.Name, Obj: matchingDef}) {
		t.Fatalf("expected definitionNameFilter to match tombstone")
	}
	if defFilter(otherDef) {
		t.Fatalf("expected definitionNameFilter to ignore ns-b-other")
	}

	bundleFilter := caBundleByDefinitionFilter("ns-a-ca")
	matchingBundle := &pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-a-ca-0"},
		Spec: &pkiv1.CABundleSpec{
			CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ns-a-ca"},
		},
	}
	otherBundle := &pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-b-other-0"},
		Spec: &pkiv1.CABundleSpec{
			CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ns-b-other"},
		},
	}
	if !bundleFilter(matchingBundle) {
		t.Fatalf("expected caBundleByDefinitionFilter to match ns-a-ca-0")
	}
	if !bundleFilter(cache.DeletedFinalStateUnknown{Key: matchingBundle.Name, Obj: matchingBundle}) {
		t.Fatalf("expected caBundleByDefinitionFilter to match tombstone")
	}
	if bundleFilter(otherBundle) {
		t.Fatalf("expected caBundleByDefinitionFilter to ignore ns-b-other-0")
	}
}

type alreadyExistsCABundleClient struct {
	pkiv1client.PkiV1Interface
	appliedOrdinal int64
	created        *pkiv1.CABundle
	attempts       []string
}

func (c *alreadyExistsCABundleClient) CABundles() pkiv1client.CABundleInterface {
	return &alreadyExistsCABundles{parent: c}
}

func (c *alreadyExistsCABundleClient) CABundleDefinitions() pkiv1client.CABundleDefinitionInterface {
	return &recordingCABundleDefs{parent: c}
}

type alreadyExistsCABundles struct {
	parent *alreadyExistsCABundleClient
	pkiv1client.CABundleInterface
}

func (r *alreadyExistsCABundles) Create(_ context.Context, bundle *pkiv1.CABundle, _ metav1.CreateOptions) (*pkiv1.CABundle, error) {
	r.parent.attempts = append(r.parent.attempts, bundle.Name)
	if r.parent.created == nil {
		r.parent.created = bundle.DeepCopy()
		return bundle, nil
	}
	return nil, apierrors.NewAlreadyExists(pkiv1.Resource("cabundles"), bundle.Name)
}

type recordingCABundleDefs struct {
	pkiv1client.CABundleDefinitionInterface
	parent *alreadyExistsCABundleClient
}

func (r *recordingCABundleDefs) ApplyStatus(_ context.Context, cfg *applypkiv1.CABundleDefinitionApplyConfiguration, _ metav1.ApplyOptions) (*pkiv1.CABundleDefinition, error) {
	if cfg.Status != nil && cfg.Status.NextCABundleOrdinal != nil {
		r.parent.appliedOrdinal = *cfg.Status.NextCABundleOrdinal
	}
	return &pkiv1.CABundleDefinition{}, nil
}

func TestSyncWaitsForCachedInstanceBeforeAdvancingOrdinal(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	defInf := pkiInformers.Pki().V1().CABundleDefinitions()
	bundleInf := pkiInformers.Pki().V1().CABundles()
	caBundlesByDef, err := index.CABundlesByDefinition(bundleInf)
	if err != nil {
		t.Fatalf("CABundlesByDefinition failed: %v", err)
	}

	def := &pkiv1.CABundleDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "ns-a-ca",
			ResourceVersion: "100",
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    ControllerName,
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "pki.openshift.io/v1",
				FieldsType: "FieldsV1",
				FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:configMap":{"f:name":{},"f:namespace":{}},"f:sources":{}}}`)},
			}},
		},
		Spec: &pkiv1.CABundleDefinitionSpec{
			ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "ca"},
			Sources: []pkiv1.CABundleDefinitionSource{{
				Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
				ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "raw"},
			}},
		},
	}
	if err := defInf.Informer().GetIndexer().Add(def); err != nil {
		t.Fatalf("failed to add CABundleDefinition: %v", err)
	}

	kubeInformers := informers.NewSingleObjectKubeInformers(fake.NewSimpleClientset(), 0)
	cmInf := kubeInformers.ConfigMapInformer("ns-a", "ca")
	if err := cmInf.Informer().GetIndexer().Add(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "ca"},
		Data:       map[string]string{certificates.CABundleDataKey: ""},
	}); err != nil {
		t.Fatalf("failed to add ConfigMap: %v", err)
	}

	client := &alreadyExistsCABundleClient{}
	c := &caBundleDefinitionController{
		defName:           def.Name,
		spec:              *def.Spec,
		caBundleDefLister: defInf.Lister(),
		instanceLister:    bundleInf.Lister(),
		caBundlesByDef:    caBundlesByDef,
		targetCMLister:    cmInf.Lister(),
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
	store := bundleInf.Informer().GetIndexer()
	t.Run("occupied name references another definition", func(t *testing.T) {
		foreign := client.created.DeepCopy()
		foreign.Spec.CABundleDefinition.Name = "other-definition"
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
