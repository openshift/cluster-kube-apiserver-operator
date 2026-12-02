package certlifecyclecontroller

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"

	configv1 "github.com/openshift/api/config/v1"
	configv1alpha1 "github.com/openshift/api/config/v1alpha1"
	"github.com/openshift/api/features"
	operatorv1 "github.com/openshift/api/operator/v1"
	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/certlifecycle/controller"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/openshift/library-go/pkg/pki"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/certrotationcontroller"
)

func testFeatureGate(configurablePKI bool) featuregates.FeatureGate {
	gates := []configv1.FeatureGateName{features.FeatureGateConfigurablePKI}
	disabled := []configv1.FeatureGateName{features.FeatureShortCertRotation}
	if configurablePKI {
		return featuregates.NewFeatureGate(gates, disabled)
	}
	return featuregates.NewFeatureGate(nil, append(disabled, gates...))
}

// legacyConditionTypes are the conditions today's CertRotationController
// writes, one per controller.
var legacyConditionTypes = []string{
	"CertRotation_AggregatorProxyClientCert_Degraded",
	"CertRotation_KubeAPIServerToKubeletClientCert_Degraded",
	"CertRotation_LocalhostServing_Degraded",
	"CertRotation_ServiceNetworkServing_Degraded",
	"CertRotation_ExternalLoadBalancerServing_Degraded",
	"CertRotation_InternalLoadBalancerServing_Degraded",
	"CertRotation_LocalhostRecoveryServing_Degraded",
	"CertRotation_KubeControllerManagerClient_Degraded",
	"CertRotation_KubeSchedulerClient_Degraded",
	"CertRotation_ControlPlaneNodeAdminClient_Degraded",
	"CertRotation_CheckEndpointsClient_Degraded",
	"CertRotation_NodeSystemAdminClient_Degraded",
}

// routineConditionTypes are the conditions the certlifecycle controllers
// write, one per root, trust bundle and leaf.
func routineConditionTypes() []string {
	set := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	var out []string
	for _, c := range set.Roots {
		out = append(out, controller.CertificateConditionType(c))
	}
	for _, b := range set.Bundles {
		out = append(out, controller.TrustBundleConditionType(b))
	}
	for _, c := range set.Leaves {
		out = append(out, controller.CertificateConditionType(c))
	}
	return out
}

// recoveryConditionTypes are the conditions the Recovery certlifecycle
// controllers write, one per root, trust bundle and leaf.
func recoveryConditionTypes() []string {
	set := Specs(Recovery, testDurations(), newFakeKeys, testHostnames())
	var out []string
	for _, c := range set.Roots {
		out = append(out, controller.CertificateConditionType(c))
	}
	for _, b := range set.Bundles {
		out = append(out, controller.TrustBundleConditionType(b))
	}
	for _, c := range set.Leaves {
		out = append(out, controller.CertificateConditionType(c))
	}
	return out
}

func TestControllersForRecovery(t *testing.T) {
	testCases := []struct {
		name       string
		gate       featuregates.FeatureGate
		wantLegacy bool
		wantNext   int
	}{
		{
			name:       "gate off runs today's only-when-expired controller",
			gate:       testFeatureGate(false),
			wantLegacy: true,
			wantNext:   0,
		},
		{
			name:       "no feature gates runs today's only-when-expired controller",
			gate:       nil,
			wantLegacy: true,
			wantNext:   0,
		},
		{
			name:       "gate on runs the recovery certlifecycle controllers",
			gate:       testFeatureGate(true),
			wantLegacy: false,
			wantNext:   28,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kubeClient := fake.NewClientset()
			configInformers := configinformers.NewSharedInformerFactory(configfake.NewClientset(), 0)
			kubeInformers := v1helpers.NewKubeInformersForNamespaces(kubeClient, op, tgt, ocm)
			clk := clocktesting.NewFakePassiveClock(testEpoch)
			recorder := events.NewInMemoryRecorder("test", clk)

			legacy, next, err := ControllersForRecovery(kubeClient, newTestOperatorClient(1, "master-0"), configInformers, kubeInformers, recorder, clk, tc.gate)
			if err != nil {
				t.Fatalf("ControllersForRecovery: %v", err)
			}
			if got := legacy != nil; got != tc.wantLegacy {
				t.Errorf("legacy controller: expected present=%v, got %v", tc.wantLegacy, got)
			}
			if len(next) != tc.wantNext {
				t.Fatalf("expected %d certlifecycle controllers, got %d", tc.wantNext, len(next))
			}
			names := sets.New[string]()
			for _, c := range next {
				names.Insert(c.Name())
				if !strings.HasSuffix(c.Name(), "RecoveryCertificate") && !strings.HasSuffix(c.Name(), "RecoveryTrustBundle") {
					t.Errorf("controller %s: name does not end in RecoveryCertificate or RecoveryTrustBundle", c.Name())
				}
			}
			if names.Len() != len(next) {
				t.Errorf("controller names are not unique: %v", sets.List(names))
			}
		})
	}
}

func TestControllersForOperator(t *testing.T) {
	testCases := []struct {
		name                string
		gate                featuregates.FeatureGate
		wantLegacy          bool
		wantNext            int
		wantStaleConditions []string
	}{
		{
			name:                "gate off runs today's controller and cleans up certlifecycle conditions",
			gate:                testFeatureGate(false),
			wantLegacy:          true,
			wantNext:            0,
			wantStaleConditions: append(routineConditionTypes(), recoveryConditionTypes()...),
		},
		{
			name:                "no feature gates runs today's controller",
			gate:                nil,
			wantLegacy:          true,
			wantNext:            0,
			wantStaleConditions: append(routineConditionTypes(), recoveryConditionTypes()...),
		},
		{
			name:                "gate on runs the certlifecycle controllers and cleans up today's conditions",
			gate:                testFeatureGate(true),
			wantLegacy:          false,
			wantNext:            28,
			wantStaleConditions: legacyConditionTypes,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kubeClient := fake.NewClientset()
			configInformers := configinformers.NewSharedInformerFactory(configfake.NewClientset(), 0)
			kubeInformers := v1helpers.NewKubeInformersForNamespaces(kubeClient, op, tgt, ocm)
			clk := clocktesting.NewFakePassiveClock(testEpoch)
			recorder := events.NewInMemoryRecorder("test", clk)

			legacy, next, staleConditions, err := ControllersForOperator(kubeClient, newTestOperatorClient(1, "master-0"), configInformers, kubeInformers, recorder, clk, tc.gate)
			if err != nil {
				t.Fatalf("ControllersForOperator: %v", err)
			}
			if got := legacy != nil; got != tc.wantLegacy {
				t.Errorf("legacy controller: expected present=%v, got %v", tc.wantLegacy, got)
			}
			if tc.wantNext == 0 && next != nil {
				t.Errorf("expected no certlifecycle controllers, got %d", len(next))
			}
			if len(next) != tc.wantNext {
				t.Errorf("expected %d certlifecycle controllers, got %d", tc.wantNext, len(next))
			}
			if !sets.New(staleConditions...).Equal(sets.New(tc.wantStaleConditions...)) || len(staleConditions) != len(tc.wantStaleConditions) {
				t.Errorf("stale conditions: expected %v, got %v", tc.wantStaleConditions, staleConditions)
			}
			if tc.wantLegacy && !sets.New(staleConditions...).Has("KubeSchedulerClientCertificateDegraded") {
				t.Errorf("stale conditions should contain KubeSchedulerClientCertificateDegraded, got %v", staleConditions)
			}
			if tc.wantLegacy && !sets.New(staleConditions...).Has("KubeSchedulerClientRecoveryCertificateDegraded") {
				t.Errorf("stale conditions should contain KubeSchedulerClientRecoveryCertificateDegraded, got %v", staleConditions)
			}
			if !tc.wantLegacy && !sets.New(staleConditions...).Has("CertRotation_KubeSchedulerClient_Degraded") {
				t.Errorf("stale conditions should contain CertRotation_KubeSchedulerClient_Degraded, got %v", staleConditions)
			}
		})
	}
}

// TestStaleCertlifecycleConditionTypes pins the condition types the
// certlifecycle controllers write, named after their controllers, and checks
// that with the gate off the stale list holds every one of them once: 28
// routine and 28 recovery types.
func TestStaleCertlifecycleConditionTypes(t *testing.T) {
	routine := certlifecycleConditionTypes(Routine)
	recovery := certlifecycleConditionTypes(Recovery)
	if len(routine) != 28 {
		t.Errorf("expected 28 routine condition types, got %d: %v", len(routine), routine)
	}
	if len(recovery) != 28 {
		t.Errorf("expected 28 recovery condition types, got %d: %v", len(recovery), recovery)
	}

	kubeClient := fake.NewClientset()
	configInformers := configinformers.NewSharedInformerFactory(configfake.NewClientset(), 0)
	kubeInformers := v1helpers.NewKubeInformersForNamespaces(kubeClient, op, tgt, ocm)
	clk := clocktesting.NewFakePassiveClock(testEpoch)
	_, _, stale, err := ControllersForOperator(kubeClient, newTestOperatorClient(1, "master-0"), configInformers, kubeInformers, events.NewInMemoryRecorder("test", clk), clk, testFeatureGate(false))
	if err != nil {
		t.Fatalf("ControllersForOperator: %v", err)
	}
	if got := sets.New(stale...); len(stale) != 56 || got.Len() != 56 {
		t.Errorf("expected 56 distinct stale condition types, got %d (%d distinct): %v", len(stale), got.Len(), stale)
	}

	testCases := []struct {
		name          string
		conditionType string
	}{
		{
			name:          "root",
			conditionType: "KubeControlPlaneSignerCertificateDegraded",
		},
		{
			name:          "trust bundle",
			conditionType: "KubeControlPlaneSignerTrustBundleDegraded",
		},
		{
			name:          "leaf",
			conditionType: "AggregatorProxyClientCertificateDegraded",
		},
		{
			name:          "recovery root",
			conditionType: "NodeSystemAdminSignerRecoveryCertificateDegraded",
		},
		{
			name:          "recovery trust bundle",
			conditionType: "LocalhostServingSignerRecoveryTrustBundleDegraded",
		},
		{
			name:          "recovery leaf",
			conditionType: "KubeSchedulerClientRecoveryCertificateDegraded",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if !sets.New(stale...).Has(tc.conditionType) {
				t.Errorf("stale conditions should contain %s, got %v", tc.conditionType, stale)
			}
		})
	}
}

// legacyRSAProfile resolves every certificate type to the RSA 2048 keys
// today's certrotation generates without a PKI profile.
func legacyRSAProfile() *configv1alpha1.PKIProfile {
	rsa2048 := configv1alpha1.KeyConfig{
		Algorithm: configv1alpha1.KeyAlgorithmRSA,
		RSA:       configv1alpha1.RSAKeyConfig{KeySize: 2048},
	}
	return &configv1alpha1.PKIProfile{
		Defaults:            configv1alpha1.DefaultCertificateConfig{Key: rsa2048},
		SignerCertificates:  configv1alpha1.CertificateConfig{Key: rsa2048},
		ServingCertificates: configv1alpha1.CertificateConfig{Key: rsa2048},
		ClientCertificates:  configv1alpha1.CertificateConfig{Key: rsa2048},
	}
}

// syncIndexers copies every Secret and ConfigMap of the managed namespaces
// from the fake clientset into the informer indexers, so listers see exactly
// what the client holds without starting the informers.
func syncIndexers(t *testing.T, client *fake.Clientset, informers v1helpers.KubeInformersForNamespaces) {
	t.Helper()
	ctx := context.Background()
	for _, ns := range []string{op, tgt, ocm} {
		secrets, err := client.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range secrets.Items {
			if err := informers.InformersFor(ns).Core().V1().Secrets().Informer().GetIndexer().Update(&secrets.Items[i]); err != nil {
				t.Fatal(err)
			}
		}
		configMaps, err := client.CoreV1().ConfigMaps(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range configMaps.Items {
			if err := informers.InformersFor(ns).Core().V1().ConfigMaps().Informer().GetIndexer().Update(&configMaps.Items[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// writes returns the create, update, patch and delete actions on Secrets and
// ConfigMaps, as "verb resource namespace/name".
func writes(actions []clienttesting.Action) []string {
	var out []string
	for _, a := range actions {
		if a.GetResource().Resource != "secrets" && a.GetResource().Resource != "configmaps" {
			continue
		}
		var name string
		switch a := a.(type) {
		case clienttesting.CreateAction:
			if m, err := meta.Accessor(a.GetObject()); err == nil {
				name = m.GetName()
			}
		case clienttesting.UpdateAction:
			if m, err := meta.Accessor(a.GetObject()); err == nil {
				name = m.GetName()
			}
		case clienttesting.PatchAction:
			name = a.GetName()
		case clienttesting.DeleteAction:
			name = a.GetName()
		default:
			continue
		}
		out = append(out, fmt.Sprintf("%s %s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetNamespace(), name))
	}
	return out
}

// legacyCluster is a fake cluster holding the 28 objects today's
// CertRotationController wrote.
type legacyCluster struct {
	kubeClient      *fake.Clientset
	configInformers configinformers.SharedInformerFactory
	kubeInformers   v1helpers.KubeInformersForNamespaces
	operatorClient  v1helpers.StaticPodOperatorClient
	// clock is based on the wall clock because today's controller reads it.
	clock    *clocktesting.FakePassiveClock
	recorder events.Recorder
	gateOff  featuregates.FeatureGate
}

// newEmptyCluster returns a fake cluster with no Secrets or ConfigMaps.
func newEmptyCluster() legacyCluster {
	c := legacyCluster{
		kubeClient: fake.NewClientset(),
		configInformers: configinformers.NewSharedInformerFactory(configfake.NewClientset(
			clusterNetwork("172.30.0.0/16"),
			clusterInfra("https://api.example.com:6443", "https://api-int.example.com:6443"),
		), 0),
		operatorClient: newTestOperatorClient(1, "master-0", "master-1", "master-2"),
		clock:          clocktesting.NewFakePassiveClock(time.Now()),
		gateOff:        testFeatureGate(false),
	}
	c.recorder = events.NewInMemoryRecorder("test", c.clock)
	c.kubeInformers = v1helpers.NewKubeInformersForNamespaces(c.kubeClient, op, tgt, ocm)
	return c
}

// legacyController builds today's controller the way the operator builds it
// with the gate off (no PKI profile, so legacy RSA keys) and waits until it
// is ready to rotate.
func (c legacyCluster) legacyController(t *testing.T) *certrotationcontroller.CertRotationController {
	t.Helper()
	legacy, _, _, err := ControllersForOperator(c.kubeClient, c.operatorClient, c.configInformers, c.kubeInformers, c.recorder, c.clock, c.gateOff)
	if err != nil {
		t.Fatalf("ControllersForOperator: %v", err)
	}
	if legacy == nil {
		t.Fatal("expected today's controller with the gate off")
	}
	c.configInformers.Start(t.Context().Done())
	// WaitForReady syncs the dynamic serving hostnames from Network and
	// Infrastructure, as the operator does before its first rotation.
	legacy.WaitForReady(t.Context().Done())
	return legacy
}

// seedLegacyCluster runs today's controller, built the way the operator
// builds it with the gate off (no PKI profile, so legacy RSA keys), until it
// has written every object, and checks it is quiet on what it wrote.
func seedLegacyCluster(t *testing.T) legacyCluster {
	t.Helper()
	ctx := t.Context()
	c := newEmptyCluster()
	legacy := c.legacyController(t)

	// Rotators that share a signer only see it once the listers do, so run
	// until every rotator converges, refreshing the listers between runs.
	for i := 0; ; i++ {
		syncIndexers(t, c.kubeClient, c.kubeInformers)
		err := legacy.RunOnce()
		if err == nil {
			break
		}
		if i == 5 {
			t.Fatalf("today's controller did not converge: %v", err)
		}
	}
	syncIndexers(t, c.kubeClient, c.kubeInformers)

	routine := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	for _, cert := range append(append([]certlifecycle.Certificate(nil), routine.Roots...), routine.Leaves...) {
		if _, err := c.kubeClient.CoreV1().Secrets(cert.Secret.Namespace).Get(ctx, cert.Secret.Name, metav1.GetOptions{}); err != nil {
			t.Fatalf("today's controller did not write %s: %v", cert.Name, err)
		}
	}
	for _, b := range routine.Bundles {
		if _, err := c.kubeClient.CoreV1().ConfigMaps(b.ConfigMap.Namespace).Get(ctx, b.ConfigMap.Name, metav1.GetOptions{}); err != nil {
			t.Fatalf("today's controller did not write %s: %v", b.Name, err)
		}
	}

	// Today's controller is itself quiet on what it wrote, so any later write
	// comes from the certlifecycle controllers.
	c.kubeClient.ClearActions()
	if err := legacy.RunOnce(); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := writes(c.kubeClient.Actions()); len(got) != 0 {
		t.Fatalf("today's controller rewrote its own objects: %v", got)
	}
	return c
}

// flipGate builds the certlifecycle controllers over the cluster with the
// given PKI provider and a clock a minute after the seeding, and syncs the
// informers they need.
func (c legacyCluster) flipGate(t *testing.T, provider pki.PKIProfileProvider) []factory.Controller {
	t.Helper()
	return c.controllers(t, Routine, provider, time.Now().Add(time.Minute))
}

// controllers builds the certlifecycle controllers of mode over the cluster
// with the given PKI provider and a fake clock at now, and syncs the
// informers they need.
func (c legacyCluster) controllers(t *testing.T, mode Mode, provider pki.PKIProfileProvider, now time.Time) []factory.Controller {
	t.Helper()
	keys := func(profileName string) certlifecycle.KeySource {
		return certlifecycle.ProfileKeys(provider, profileName)
	}
	deps := controller.Dependencies{
		Client:    c.kubeClient,
		Informers: c.kubeInformers,
		Clock:     clocktesting.NewFakePassiveClock(now),
		Recorder:  c.recorder,
		Reporter:  controller.NewStaticPodConditionReporter(c.operatorClient),
	}
	next, err := newControllers(mode, keys, c.configInformers, deps, c.operatorClient, c.gateOff)
	if err != nil {
		t.Fatalf("newControllers: %v", err)
	}
	if len(next) != 28 {
		t.Fatalf("expected 28 certlifecycle controllers, got %d", len(next))
	}
	c.configInformers.Start(t.Context().Done())
	for typ, synced := range c.configInformers.WaitForCacheSync(t.Context().Done()) {
		if !synced {
			t.Fatalf("informer for %v did not sync", typ)
		}
	}
	return next
}

// controllerNamed returns the controller called name, failing the test when
// there is none.
func controllerNamed(t *testing.T, controllers []factory.Controller, name string) factory.Controller {
	t.Helper()
	for _, c := range controllers {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("no controller named %s", name)
	return nil
}

// sync runs one sync of each controller.
func (c legacyCluster) sync(t *testing.T, controllers ...factory.Controller) {
	t.Helper()
	for _, ctrl := range controllers {
		if err := ctrl.Sync(t.Context(), factory.NewSyncContext(ctrl.Name(), c.recorder)); err != nil {
			t.Errorf("%s: Sync: %v", ctrl.Name(), err)
		}
	}
}

// checkConditions fails unless every condition type is reported False.
func (c legacyCluster) checkConditions(t *testing.T, types ...string) {
	t.Helper()
	_, status, _, err := c.operatorClient.GetStaticPodOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		cond := v1helpers.FindOperatorCondition(status.Conditions, typ)
		if cond == nil {
			t.Errorf("condition %s was not reported", typ)
			continue
		}
		if cond.Status != operatorv1.ConditionFalse {
			t.Errorf("condition %s: expected False, got %s: %s", typ, cond.Status, cond.Message)
		}
	}
}

// checkNoWaiting fails unless every condition type has an empty message: a
// certificate waiting on a closed gate reports False with the gate in the
// message.
func (c legacyCluster) checkNoWaiting(t *testing.T, types ...string) {
	t.Helper()
	_, status, _, err := c.operatorClient.GetStaticPodOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range types {
		cond := v1helpers.FindOperatorCondition(status.Conditions, typ)
		if cond == nil {
			t.Errorf("condition %s was not reported", typ)
			continue
		}
		if cond.Message != "" {
			t.Errorf("condition %s: expected no message, got %q", typ, cond.Message)
		}
	}
}

// TestAdoptionIsQuiet turns ConfigurablePKI on over the objects today's
// CertRotationController wrote: the certlifecycle controllers must adopt all
// 28 objects as they are, without reissuing or rewriting any of them.
func TestAdoptionIsQuiet(t *testing.T) {
	testCases := []struct {
		name     string
		provider pki.PKIProfileProvider
	}{
		{
			name:     "a profile with today's RSA 2048 keys",
			provider: pki.NewStaticPKIProfileProvider(legacyRSAProfile()),
		},
		{
			name:     "an unmanaged PKI profile",
			provider: unmanagedAsLegacyProvider{inner: pki.NewStaticPKIProfileProvider(nil)},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := seedLegacyCluster(t)
			next := cluster.flipGate(t, tc.provider)

			cluster.kubeClient.ClearActions()
			cluster.sync(t, next...)
			if got := writes(cluster.kubeClient.Actions()); len(got) != 0 {
				t.Errorf("adoption wrote %d objects, expected none:", len(got))
				for _, w := range got {
					t.Errorf("  %s", w)
				}
			}
			cluster.checkConditions(t, routineConditionTypes()...)
			cluster.checkNoWaiting(t, routineConditionTypes()...)
		})
	}
}

// TestUnmanagedRecreatesDeletedSecret covers deleting a Secret to have it
// regenerated, which works today under an unmanaged PKI profile: after the
// gate flip, one sync recreates the deleted leaf instead of blocking.
func TestUnmanagedRecreatesDeletedSecret(t *testing.T) {
	cluster := seedLegacyCluster(t)
	next := cluster.flipGate(t, unmanagedAsLegacyProvider{inner: pki.NewStaticPKIProfileProvider(nil)})
	cluster.sync(t, next...)

	leaf := findLeaf(t, Specs(Routine, testDurations(), newFakeKeys, testHostnames()), "KubeSchedulerClient")
	var leafController factory.Controller
	for _, c := range next {
		if c.Name() == leaf.Name+"Certificate" {
			leafController = c
		}
	}
	if leafController == nil {
		t.Fatalf("no controller for %s", leaf.Name)
	}

	secret, err := cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Get(t.Context(), leaf.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Delete(t.Context(), leaf.Secret.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cluster.kubeInformers.InformersFor(leaf.Secret.Namespace).Core().V1().Secrets().Informer().GetIndexer().Delete(secret); err != nil {
		t.Fatal(err)
	}

	cluster.kubeClient.ClearActions()
	cluster.sync(t, leafController)
	want := fmt.Sprintf("create secrets %s/%s", leaf.Secret.Namespace, leaf.Secret.Name)
	if got := writes(cluster.kubeClient.Actions()); len(got) != 1 || got[0] != want {
		t.Errorf("expected only %q, got %v", want, got)
	}
	recreated, err := cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Get(t.Context(), leaf.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the deleted Secret was not recreated: %v", err)
	}
	chain, err := certlifecycle.ParseChain(recreated.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	if pub, ok := chain[0].PublicKey.(*rsa.PublicKey); !ok || pub.N.BitLen() != 2048 {
		t.Errorf("expected the recreated certificate to have an RSA 2048 key, got %T", chain[0].PublicKey)
	}
	cluster.checkConditions(t, controller.CertificateConditionType(leaf))
}

// TestRecoveryIsQuiet runs the recovery certlifecycle controllers over the
// objects today's CertRotationController wrote, at a time when Routine would
// rotate several of them: Recovery replaces only unusable certificates, so it
// writes nothing until a Secret asks for regeneration, and then rewrites only
// that Secret.
func TestRecoveryIsQuiet(t *testing.T) {
	cluster := seedLegacyCluster(t)
	// Past the six hour RenewAfter of the monthly leaves, before their twelve
	// hour validity ends.
	now := time.Now().Add(8 * time.Hour)
	recovery := cluster.controllers(t, Recovery, pki.NewStaticPKIProfileProvider(legacyRSAProfile()), now)

	forced := findLeaf(t, Specs(Routine, testDurations(), newFakeKeys, testHostnames()), "KubeSchedulerClient")
	secret, err := cluster.kubeClient.CoreV1().Secrets(forced.Secret.Namespace).Get(t.Context(), forced.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	chain, err := certlifecycle.ParseChain(secret.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	// Routine would rotate this leaf now.
	if reason := certlifecycle.Due().Fire(certlifecycle.TriggerInput{Spec: forced, Chain: chain, Now: now}); reason == "" {
		t.Fatalf("%s is not due at %v, so this test does not cover a time when Routine rotates", forced.Name, now)
	}

	cluster.kubeClient.ClearActions()
	cluster.sync(t, recovery...)
	if got := writes(cluster.kubeClient.Actions()); len(got) != 0 {
		t.Errorf("recovery wrote %d objects, expected none:", len(got))
		for _, w := range got {
			t.Errorf("  %s", w)
		}
	}

	// oc adm ocp-certificates regenerate-leaf asks for regeneration this way.
	secret.Annotations[certlifecycle.AnnotationNotAfter] = certlifecycle.ForceRegenerationValue
	secret, err = cluster.kubeClient.CoreV1().Secrets(forced.Secret.Namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.kubeInformers.InformersFor(forced.Secret.Namespace).Core().V1().Secrets().Informer().GetIndexer().Update(secret); err != nil {
		t.Fatal(err)
	}

	cluster.kubeClient.ClearActions()
	cluster.sync(t, controllerNamed(t, recovery, forced.Name+"RecoveryCertificate"))
	want := fmt.Sprintf("update secrets %s/%s", forced.Secret.Namespace, forced.Secret.Name)
	if got := writes(cluster.kubeClient.Actions()); len(got) != 1 || got[0] != want {
		t.Errorf("expected only %q, got %v", want, got)
	}
	regenerated, err := cluster.kubeClient.CoreV1().Secrets(forced.Secret.Namespace).Get(t.Context(), forced.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if certlifecycle.ForceRegenerationRequested(regenerated.Annotations) {
		t.Errorf("the regenerated Secret still asks for regeneration")
	}
	if string(regenerated.Data["tls.crt"]) == string(secret.Data["tls.crt"]) {
		t.Errorf("the Secret was rewritten with the same certificate")
	}
}

// converge syncs the controllers, refreshing the listers between rounds,
// until a round writes nothing. Controllers that share a signer only see it
// once the listers do, so early rounds may fail; the last round must not.
func (c legacyCluster) converge(t *testing.T, controllers []factory.Controller) {
	t.Helper()
	for i := 0; ; i++ {
		syncIndexers(t, c.kubeClient, c.kubeInformers)
		c.kubeClient.ClearActions()
		var errs []string
		for _, ctrl := range controllers {
			if err := ctrl.Sync(t.Context(), factory.NewSyncContext(ctrl.Name(), c.recorder)); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", ctrl.Name(), err))
			}
		}
		if len(errs) == 0 && len(writes(c.kubeClient.Actions())) == 0 {
			return
		}
		if i == 10 {
			t.Fatalf("the controllers did not converge: errors %v, writes %v", errs, writes(c.kubeClient.Actions()))
		}
	}
}

// TestFlipBackIsQuiet turns ConfigurablePKI off over objects the
// certlifecycle controllers wrote, including a root they rotated with
// cross-signing: its Secret holds the new CA and a bridge, and its trust
// bundle both roots. Today's CertRotationController must take them over
// without rewriting any of them.
func TestFlipBackIsQuiet(t *testing.T) {
	// The certlifecycle controllers created everything two hours ago and
	// rotated the root an hour ago; today's controller runs on the real
	// clock.
	cluster := newEmptyCluster()
	provider := pki.NewStaticPKIProfileProvider(legacyRSAProfile())
	cluster.converge(t, cluster.controllers(t, Routine, provider, time.Now().Add(-2*time.Hour)))

	set := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	var root certlifecycle.Certificate
	var bundle certlifecycle.TrustBundle
	for i := range set.Roots {
		if set.Roots[i].Name == "KubeControlPlaneSigner" {
			root, bundle = set.Roots[i], set.Bundles[i]
		}
	}
	if root.Name == "" {
		t.Fatal("no KubeControlPlaneSigner root")
	}

	// Rotate the root: the reissued CA is cross-signed by the one it
	// replaces, and the leaves follow it through the bridge.
	secret, err := cluster.kubeClient.CoreV1().Secrets(root.Secret.Namespace).Get(t.Context(), root.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	oldChain, err := certlifecycle.ParseChain(secret.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	secret.Annotations[certlifecycle.AnnotationNotAfter] = certlifecycle.ForceRegenerationValue
	if _, err := cluster.kubeClient.CoreV1().Secrets(root.Secret.Namespace).Update(t.Context(), secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cluster.converge(t, cluster.controllers(t, Routine, provider, time.Now().Add(-time.Hour)))

	rotated, err := cluster.kubeClient.CoreV1().Secrets(root.Secret.Namespace).Get(t.Context(), root.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	newChain, err := certlifecycle.ParseChain(rotated.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	if len(newChain) != 2 || newChain[0].Equal(oldChain[0]) || newChain[1].CheckSignatureFrom(oldChain[0]) != nil {
		t.Fatalf("expected the rotated CA Secret to hold [new CA, bridge signed by the old CA], got %d certificates", len(newChain))
	}
	cm, err := cluster.kubeClient.CoreV1().ConfigMaps(bundle.ConfigMap.Namespace).Get(t.Context(), bundle.ConfigMap.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	roots, err := certlifecycle.ParseChain([]byte(cm.Data["ca-bundle.crt"]))
	if err != nil {
		t.Fatal(err)
	}
	trusted := func(want *x509.Certificate) bool {
		for _, c := range roots {
			if c.Equal(want) {
				return true
			}
		}
		return false
	}
	if !trusted(oldChain[0]) || !trusted(newChain[0]) {
		t.Fatalf("expected %s to trust both the old and the new root, got %d certificates", bundle.Name, len(roots))
	}

	leaf := findLeaf(t, set, "KubeSchedulerClient")
	leafSecret, err := cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Get(t.Context(), leaf.Secret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leafChain, err := certlifecycle.ParseChain(leafSecret.Data["tls.crt"])
	if err != nil {
		t.Fatal(err)
	}
	if err := leafChain[0].CheckSignatureFrom(newChain[0]); err != nil {
		t.Fatalf("expected %s to be reissued by the new root: %v", leaf.Name, err)
	}

	legacy := cluster.legacyController(t)
	syncIndexers(t, cluster.kubeClient, cluster.kubeInformers)
	cluster.kubeClient.ClearActions()
	if err := legacy.RunOnce(); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := writes(cluster.kubeClient.Actions()); len(got) != 0 {
		t.Errorf("today's controller wrote %d objects after the flip back, expected none:", len(got))
		for _, w := range got {
			t.Errorf("  %s", w)
		}
	}
}

// TestEmptyHostnameSourceBlocksOnlyIssuance syncs the internal load balancer
// serving certificate after Infrastructure loses its apiServerInternalURL:
// the usable certificate is kept, and a regeneration request reports
// Degraded instead of issuing a certificate without hostnames.
func TestEmptyHostnameSourceBlocksOnlyIssuance(t *testing.T) {
	testCases := []struct {
		name              string
		forceRegeneration bool
		expectedStatus    operatorv1.ConditionStatus
		expectedMessage   string
	}{
		{
			name:              "a usable certificate is kept",
			forceRegeneration: false,
			expectedStatus:    operatorv1.ConditionFalse,
		},
		{
			name:              "a regeneration request is blocked",
			forceRegeneration: true,
			expectedStatus:    operatorv1.ConditionTrue,
			expectedMessage:   "hostnames",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := seedLegacyCluster(t)
			// The certlifecycle controllers read an Infrastructure without
			// apiServerInternalURL.
			cluster.configInformers = configinformers.NewSharedInformerFactory(configfake.NewClientset(
				clusterNetwork("172.30.0.0/16"),
				clusterInfra("https://api.example.com:6443", ""),
			), 0)
			next := cluster.flipGate(t, pki.NewStaticPKIProfileProvider(legacyRSAProfile()))

			leaf := findLeaf(t, Specs(Routine, testDurations(), newFakeKeys, testHostnames()), "InternalLoadBalancerServing")
			if tc.forceRegeneration {
				secret, err := cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Get(t.Context(), leaf.Secret.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				secret.Annotations[certlifecycle.AnnotationNotAfter] = certlifecycle.ForceRegenerationValue
				secret, err = cluster.kubeClient.CoreV1().Secrets(leaf.Secret.Namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if err := cluster.kubeInformers.InformersFor(leaf.Secret.Namespace).Core().V1().Secrets().Informer().GetIndexer().Update(secret); err != nil {
					t.Fatal(err)
				}
			}

			cluster.kubeClient.ClearActions()
			cluster.sync(t, controllerNamed(t, next, leaf.Name+"Certificate"))
			if got := writes(cluster.kubeClient.Actions()); len(got) != 0 {
				t.Errorf("expected no writes, got %v", got)
			}

			_, status, _, err := cluster.operatorClient.GetStaticPodOperatorState()
			if err != nil {
				t.Fatal(err)
			}
			cond := v1helpers.FindOperatorCondition(status.Conditions, controller.CertificateConditionType(leaf))
			if cond == nil {
				t.Fatalf("condition %s was not reported", controller.CertificateConditionType(leaf))
			}
			if cond.Status != tc.expectedStatus {
				t.Errorf("condition %s: expected %s, got %s: %s", cond.Type, tc.expectedStatus, cond.Status, cond.Message)
			}
			switch {
			case tc.expectedMessage == "" && cond.Message != "":
				t.Errorf("condition %s: expected no message, got %q", cond.Type, cond.Message)
			case !strings.Contains(cond.Message, tc.expectedMessage):
				t.Errorf("condition %s: expected a message containing %q, got %q", cond.Type, tc.expectedMessage, cond.Message)
			}
		})
	}
}
