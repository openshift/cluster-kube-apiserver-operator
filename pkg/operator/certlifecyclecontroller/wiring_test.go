package certlifecyclecontroller

import (
	"context"
	"fmt"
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
		out = append(out, c.Name+"Degraded")
	}
	for _, b := range set.Bundles {
		out = append(out, b.Name+"Degraded")
	}
	for _, c := range set.Leaves {
		out = append(out, c.Name+"Degraded")
	}
	return out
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
			wantStaleConditions: routineConditionTypes(),
		},
		{
			name:                "no feature gates runs today's controller",
			gate:                nil,
			wantLegacy:          true,
			wantNext:            0,
			wantStaleConditions: routineConditionTypes(),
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
			recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))

			legacy, next, staleConditions, err := ControllersForOperator(kubeClient, newTestOperatorClient(1, "master-0"), configInformers, kubeInformers, recorder, tc.gate)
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
			if tc.wantLegacy && !sets.New(staleConditions...).Has("KubeSchedulerClientDegraded") {
				t.Errorf("stale conditions should contain KubeSchedulerClientDegraded, got %v", staleConditions)
			}
			if !tc.wantLegacy && !sets.New(staleConditions...).Has("CertRotation_KubeSchedulerClient_Degraded") {
				t.Errorf("stale conditions should contain CertRotation_KubeSchedulerClient_Degraded, got %v", staleConditions)
			}
		})
	}
}

// legacyRSAProfile resolves every certificate type to the RSA 2048 keys
// today's certrotation generates without a PKI profile.
func legacyRSAProfile() *configv1alpha1.PKIProfile {
	return &configv1alpha1.PKIProfile{
		Defaults: configv1alpha1.DefaultCertificateConfig{
			Key: configv1alpha1.KeyConfig{
				Algorithm: configv1alpha1.KeyAlgorithmRSA,
				RSA:       configv1alpha1.RSAKeyConfig{KeySize: 2048},
			},
		},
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

// TestAdoptionIsQuiet turns ConfigurablePKI on over the objects today's
// CertRotationController wrote: the certlifecycle controllers must adopt all
// 28 objects as they are, without reissuing or rewriting any of them.
func TestAdoptionIsQuiet(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := fake.NewClientset()
	configClient := configfake.NewClientset(
		clusterNetwork("172.30.0.0/16"),
		clusterInfra("https://api.example.com:6443", "https://api-int.example.com:6443"),
	)
	configInformers := configinformers.NewSharedInformerFactory(configClient, 0)
	kubeInformers := v1helpers.NewKubeInformersForNamespaces(kubeClient, op, tgt, ocm)
	operatorClient := newTestOperatorClient(1, "master-0", "master-1", "master-2")
	recorder := events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now()))
	gateOff := testFeatureGate(false)

	// Seed the cluster with today's controller, built the way the operator
	// builds it with the gate off: no PKI profile, so legacy RSA keys.
	legacy, _, _, err := ControllersForOperator(kubeClient, operatorClient, configInformers, kubeInformers, recorder, gateOff)
	if err != nil {
		t.Fatalf("ControllersForOperator: %v", err)
	}
	if legacy == nil {
		t.Fatal("expected today's controller with the gate off")
	}
	configInformers.Start(ctx.Done())
	// WaitForReady syncs the dynamic serving hostnames from Network and
	// Infrastructure, as the operator does before its first rotation.
	legacy.WaitForReady(ctx.Done())

	// Rotators that share a signer only see it once the listers do, so run
	// until every rotator converges, refreshing the listers between runs.
	for i := 0; ; i++ {
		syncIndexers(t, kubeClient, kubeInformers)
		err := legacy.RunOnce()
		if err == nil {
			break
		}
		if i == 5 {
			t.Fatalf("today's controller did not converge: %v", err)
		}
	}
	syncIndexers(t, kubeClient, kubeInformers)

	routine := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	for _, c := range append(append([]certlifecycle.Certificate(nil), routine.Roots...), routine.Leaves...) {
		if _, err := kubeClient.CoreV1().Secrets(c.Secret.Namespace).Get(ctx, c.Secret.Name, metav1.GetOptions{}); err != nil {
			t.Fatalf("today's controller did not write %s: %v", c.Name, err)
		}
	}
	for _, b := range routine.Bundles {
		if _, err := kubeClient.CoreV1().ConfigMaps(b.ConfigMap.Namespace).Get(ctx, b.ConfigMap.Name, metav1.GetOptions{}); err != nil {
			t.Fatalf("today's controller did not write %s: %v", b.Name, err)
		}
	}

	// Today's controller is itself quiet on what it wrote, so any write below
	// comes from the certlifecycle controllers.
	kubeClient.ClearActions()
	if err := legacy.RunOnce(); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := writes(kubeClient.Actions()); len(got) != 0 {
		t.Fatalf("today's controller rewrote its own objects: %v", got)
	}

	// Flip the gate: build the certlifecycle controllers over the same
	// cluster with a profile equivalent to today's keys, a minute later.
	provider := pki.NewStaticPKIProfileProvider(legacyRSAProfile())
	keys := func(profileName string) certlifecycle.KeySource {
		return certlifecycle.ProfileKeys(provider, profileName)
	}
	deps := controller.Dependencies{
		Client:    kubeClient,
		Informers: kubeInformers,
		Clock:     clocktesting.NewFakePassiveClock(time.Now().Add(time.Minute)),
		Recorder:  recorder,
		Reporter:  controller.NewStaticPodConditionReporter(operatorClient),
	}
	next, err := newRoutineControllers(keys, configInformers, deps, operatorClient, gateOff)
	if err != nil {
		t.Fatalf("newRoutineControllers: %v", err)
	}
	if len(next) != 28 {
		t.Fatalf("expected 28 certlifecycle controllers, got %d", len(next))
	}
	configInformers.Start(ctx.Done())
	for typ, synced := range configInformers.WaitForCacheSync(ctx.Done()) {
		if !synced {
			t.Fatalf("informer for %v did not sync", typ)
		}
	}

	kubeClient.ClearActions()
	for _, c := range next {
		if err := c.Sync(ctx, factory.NewSyncContext(c.Name(), recorder)); err != nil {
			t.Errorf("%s: Sync: %v", c.Name(), err)
		}
	}
	if got := writes(kubeClient.Actions()); len(got) != 0 {
		t.Errorf("adoption wrote %d objects, expected none:", len(got))
		for _, w := range got {
			t.Errorf("  %s", w)
		}
	}

	// Every object reports a healthy condition, none Degraded.
	_, status, _, err := operatorClient.GetStaticPodOperatorState()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range routineConditionTypes() {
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
