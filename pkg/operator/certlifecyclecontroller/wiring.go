package certlifecyclecontroller

import (
	"fmt"

	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/clock"

	"github.com/openshift/api/features"
	configv1informers "github.com/openshift/client-go/config/informers/externalversions"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/certlifecycle/controller"
	"github.com/openshift/library-go/pkg/operator/condition"
	"github.com/openshift/library-go/pkg/operator/configobserver/featuregates"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/openshift/library-go/pkg/pki"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/certrotationcontroller"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
)

// ControllersForOperator returns the certificate controllers the operator
// runs. With the ConfigurablePKI feature gate off (or no feature gates) it
// returns today's CertRotationController as legacy; with the gate on it
// returns one certlifecycle controller per root, trust bundle and leaf as
// next. Exactly one of legacy and next is non-nil. staleConditions are the
// condition types written by the controllers that are not running, for the
// operator's stale conditions controller to remove: the CertRotation_*
// conditions when next runs, the certlifecycle conditions when legacy runs.
// recorder is the operator's event recorder; each set of controllers adds its
// own component suffix.
func ControllersForOperator(
	kubeClient kubernetes.Interface,
	operatorClient v1helpers.StaticPodOperatorClient,
	configInformers configv1informers.SharedInformerFactory,
	kubeInformersForNamespaces v1helpers.KubeInformersForNamespaces,
	recorder events.Recorder,
	fg featuregates.FeatureGate,
) (*certrotationcontroller.CertRotationController, []factory.Controller, []string, error) {
	if fg == nil || !fg.Enabled(features.FeatureGateConfigurablePKI) {
		legacy, err := certrotationcontroller.NewCertRotationController(
			kubeClient,
			operatorClient,
			configInformers,
			kubeInformersForNamespaces,
			recorder.WithComponentSuffix("cert-rotation-controller"),
			fg,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		return legacy, nil, certlifecycleConditionTypes(), nil
	}

	// Registering the PKI informer here lets the operator's later Start of
	// the config informer factory run it. Every certificate re-plans when
	// the cluster PKI resource changes.
	pkiInformer := configInformers.Config().V1alpha1().PKIs()
	pkiSource := pkiInformer.Informer()
	provider := unmanagedAsLegacyProvider{inner: pki.NewClusterPKIProfileProvider(pkiInformer.Lister())}
	keys := func(profileName string) certlifecycle.KeySource {
		return certlifecycle.ProfileKeys(provider, profileName, pkiSource)
	}
	deps := controller.Dependencies{
		Client:    kubeClient,
		Informers: kubeInformersForNamespaces,
		Clock:     clock.RealClock{},
		Recorder:  recorder.WithComponentSuffix("certlifecycle"),
		Reporter:  controller.NewStaticPodConditionReporter(operatorClient),
	}
	next, err := newRoutineControllers(keys, configInformers, deps, operatorClient, fg)
	if err != nil {
		return nil, nil, nil, err
	}
	return nil, next, certRotationConditionTypes(), nil
}

// newRoutineControllers builds the Routine certlifecycle controllers with
// the serving hostnames read from the cluster Network and Infrastructure.
func newRoutineControllers(
	keys func(profileName string) certlifecycle.KeySource,
	configInformers configv1informers.SharedInformerFactory,
	deps controller.Dependencies,
	operatorClient v1helpers.StaticPodOperatorClient,
	fg featuregates.FeatureGate,
) ([]factory.Controller, error) {
	hostnames := NewHostnames(configInformers.Config().V1().Networks(), configInformers.Config().V1().Infrastructures())
	set := Specs(Routine, certrotationcontroller.RotationDurations(fg), keys, hostnames)
	tgtConfigMaps := deps.Informers.InformersFor(operatorclient.TargetNamespace)
	if tgtConfigMaps == nil {
		return nil, fmt.Errorf("no informers for namespace %q", operatorclient.TargetNamespace)
	}
	return NewControllers(Routine, set, deps, operatorClient, tgtConfigMaps.Core().V1().ConfigMaps())
}

// declaredSpecs returns the Routine spec set for its names only.
func declaredSpecs() SpecSet {
	noKeys := func(string) certlifecycle.KeySource { return nil }
	return Specs(Routine, certrotationcontroller.RotationDurations(nil), noKeys, Hostnames{})
}

// certlifecycleConditionTypes returns the <Name>Degraded condition types the
// Routine certlifecycle controllers write, one per root, trust bundle and
// leaf.
func certlifecycleConditionTypes() []string {
	set := declaredSpecs()
	out := make([]string, 0, len(set.Roots)+len(set.Bundles)+len(set.Leaves))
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

// certRotationConditionTypes returns the CertRotation_<Name>_Degraded condition
// types today's CertRotationController writes. Its controllers are named
// after the leaves they rotate.
func certRotationConditionTypes() []string {
	set := declaredSpecs()
	out := make([]string, 0, len(set.Leaves))
	for _, c := range set.Leaves {
		out = append(out, fmt.Sprintf(condition.CertRotationDegradedConditionTypeFmt, c.Name))
	}
	return out
}
