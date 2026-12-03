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
// conditions when next runs, the certlifecycle conditions of both the
// operator and the recovery process when legacy runs.
// recorder is the operator's event recorder; each set of controllers adds its
// own component suffix. clk is the process clock the certlifecycle
// controllers read; today's CertRotationController reads the wall clock.
func ControllersForOperator(
	kubeClient kubernetes.Interface,
	operatorClient v1helpers.StaticPodOperatorClient,
	configInformers configv1informers.SharedInformerFactory,
	kubeInformersForNamespaces v1helpers.KubeInformersForNamespaces,
	recorder events.Recorder,
	clk clock.PassiveClock,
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
		return legacy, nil, append(certlifecycleConditionTypes(Routine), certlifecycleConditionTypes(Recovery)...), nil
	}

	next, err := newCertlifecycleControllers(Routine, "certlifecycle", kubeClient, operatorClient, configInformers, kubeInformersForNamespaces, recorder, clk, fg)
	if err != nil {
		return nil, nil, nil, err
	}
	return nil, next, certRotationConditionTypes(), nil
}

// ControllersForRecovery returns the certificate controllers the recovery
// process (the cert-regeneration-controller) runs. With the ConfigurablePKI
// feature gate off (or no feature gates) it returns today's
// CertRotationController in only-when-expired mode as legacy; with the gate
// on it returns one Recovery certlifecycle controller per root, trust bundle
// and leaf as next. Exactly one of legacy and next is non-nil. recorder is
// the process's event recorder; each set of controllers adds its own
// component suffix. clk is the process clock the certlifecycle controllers
// read; today's CertRotationController reads the wall clock.
func ControllersForRecovery(
	kubeClient kubernetes.Interface,
	operatorClient v1helpers.StaticPodOperatorClient,
	configInformers configv1informers.SharedInformerFactory,
	kubeInformersForNamespaces v1helpers.KubeInformersForNamespaces,
	recorder events.Recorder,
	clk clock.PassiveClock,
	fg featuregates.FeatureGate,
) (*certrotationcontroller.CertRotationController, []factory.Controller, error) {
	if fg == nil || !fg.Enabled(features.FeatureGateConfigurablePKI) {
		legacy, err := certrotationcontroller.NewCertRotationControllerOnlyWhenExpired(
			kubeClient,
			operatorClient,
			configInformers,
			kubeInformersForNamespaces,
			recorder,
			fg,
		)
		if err != nil {
			return nil, nil, err
		}
		return legacy, nil, nil
	}
	next, err := newCertlifecycleControllers(Recovery, "certlifecycle-recovery", kubeClient, operatorClient, configInformers, kubeInformersForNamespaces, recorder, clk, fg)
	if err != nil {
		return nil, nil, err
	}
	return nil, next, nil
}

// newCertlifecycleControllers builds the certlifecycle controllers of mode
// over the cluster PKI profile, with the serving hostnames read from the
// cluster Network and Infrastructure, reading time from clk.
func newCertlifecycleControllers(
	mode Mode,
	recorderSuffix string,
	kubeClient kubernetes.Interface,
	operatorClient v1helpers.StaticPodOperatorClient,
	configInformers configv1informers.SharedInformerFactory,
	kubeInformersForNamespaces v1helpers.KubeInformersForNamespaces,
	recorder events.Recorder,
	clk clock.PassiveClock,
	fg featuregates.FeatureGate,
) ([]factory.Controller, error) {
	// Registering the PKI informer here lets the caller's later Start of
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
		Clock:     clk,
		Recorder:  recorder.WithComponentSuffix(recorderSuffix),
		Reporter:  controller.NewStaticPodConditionReporter(operatorClient),
	}
	return newControllers(mode, keys, configInformers, deps, operatorClient, fg)
}

// newControllers builds the certlifecycle controllers of mode with the
// serving hostnames read from the cluster Network and Infrastructure.
func newControllers(
	mode Mode,
	keys func(profileName string) certlifecycle.KeySource,
	configInformers configv1informers.SharedInformerFactory,
	deps controller.Dependencies,
	operatorClient v1helpers.StaticPodOperatorClient,
	fg featuregates.FeatureGate,
) ([]factory.Controller, error) {
	hostnames := NewHostnames(configInformers.Config().V1().Networks(), configInformers.Config().V1().Infrastructures())
	set := Specs(mode, certrotationcontroller.RotationDurations(fg), keys, hostnames)
	tgtConfigMaps := deps.Informers.InformersFor(operatorclient.TargetNamespace)
	if tgtConfigMaps == nil {
		return nil, fmt.Errorf("no informers for namespace %q", operatorclient.TargetNamespace)
	}
	return NewControllers(mode, set, deps, operatorClient, tgtConfigMaps.Core().V1().ConfigMaps())
}

// declaredSpecs returns the spec set of mode for its names only.
func declaredSpecs(mode Mode) SpecSet {
	noKeys := func(string) certlifecycle.KeySource { return nil }
	return Specs(mode, certrotationcontroller.RotationDurations(nil), noKeys, Hostnames{})
}

// certlifecycleConditionTypes returns the condition types the certlifecycle
// controllers of mode write, one per root, trust bundle and leaf:
// <Name>CertificateDegraded and <Name>TrustBundleDegraded. Recovery names
// carry a Recovery suffix.
func certlifecycleConditionTypes(mode Mode) []string {
	set := declaredSpecs(mode)
	out := make([]string, 0, len(set.Roots)+len(set.Bundles)+len(set.Leaves))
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

// certRotationControllerNames are the names today's CertRotationController
// gives its controllers, one per leaf it rotates (see
// certrotationcontroller.newCertRotationController). They are kept apart
// from the certlifecycle spec names, which are free to change.
var certRotationControllerNames = []string{
	"AggregatorProxyClientCert",
	"KubeAPIServerToKubeletClientCert",
	"LocalhostServing",
	"ServiceNetworkServing",
	"ExternalLoadBalancerServing",
	"InternalLoadBalancerServing",
	"LocalhostRecoveryServing",
	"KubeControllerManagerClient",
	"KubeSchedulerClient",
	"ControlPlaneNodeAdminClient",
	"CheckEndpointsClient",
	"NodeSystemAdminClient",
}

// certRotationConditionTypes returns the CertRotation_<Name>_Degraded condition
// types today's CertRotationController writes.
func certRotationConditionTypes() []string {
	out := make([]string, 0, len(certRotationControllerNames))
	for _, name := range certRotationControllerNames {
		out = append(out, fmt.Sprintf(condition.CertRotationDegradedConditionTypeFmt, name))
	}
	return out
}
