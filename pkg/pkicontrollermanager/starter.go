package pkicontrollermanager

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiclient "github.com/openshift/client-go/pki/clientset/versioned"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/cabundle"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/cabundledefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/leafcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/leafcertificatedefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/signingcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/signingcertificatedefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/informers"
)

const (
	// ControllerInstancePrefix scopes controller instance names for this subcommand.
	ControllerInstancePrefix = "KubeAPIServerPKI"

	kcmOperatorNamespace = "openshift-kube-controller-manager-operator"
	kcmTargetNamespace   = "openshift-kube-controller-manager"
)

func definitionName(namespace, name string) string {
	return fmt.Sprintf("%s-%s", namespace, name)
}

// StaticSigningCertificateDefinitions is the static set of
// SigningCertificateDefinition resources managed by pki-controller-manager.
var StaticSigningCertificateDefinitions = []pkiv1.SigningCertificateDefinition{
	signingCertDef(operatorclient.OperatorNamespace, "aggregator-client-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "localhost-serving-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "service-network-serving-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "loadbalancer-serving-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "localhost-recovery-serving-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "kube-control-plane-signer"),
	signingCertDef(operatorclient.OperatorNamespace, "node-system-admin-signer"),

	// kube-controller-manager CSR signer hierarchy (root + intermediate signers)
	signingCertDef(kcmOperatorNamespace, "csr-signer-signer"),
	intermediateSigningCertDef(kcmOperatorNamespace, "csr-signer", kcmOperatorNamespace, "csr-signer-signer"),
	intermediateSigningCertDef(kcmTargetNamespace, "csr-signer", kcmOperatorNamespace, "csr-signer-signer"),
}

func signingCertDef(secretNamespace, secretName string) pkiv1.SigningCertificateDefinition {
	return pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: definitionName(secretNamespace, secretName),
		},
		Spec: &pkiv1.SigningCertificateDefinitionSpec{
			Secret: &pkiv1.SecretReference{
				Namespace: secretNamespace,
				Name:      secretName,
			},
		},
	}
}

func intermediateSigningCertDef(secretNamespace, secretName, issuerNamespace, issuerName string) pkiv1.SigningCertificateDefinition {
	def := signingCertDef(secretNamespace, secretName)
	def.Spec.Issuer = &pkiv1.SigningCertificateDefinitionReference{
		Name: definitionName(issuerNamespace, issuerName),
	}
	return def
}

// StaticCABundleDefinitions is the static set of kube-apiserver CA bundle
// ConfigMaps managed by CertRotationController, TargetConfigController, and
// ResourceSyncController, correlated with their upstream signers, nested CA
// bundles, and raw ConfigMaps.
var StaticCABundleDefinitions = []pkiv1.CABundleDefinition{
	// Direct signer CA bundles (certrotationcontroller.go)
	caBundleFromSigner(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-apiserver-aggregator-client-ca",
		operatorclient.OperatorNamespace, "aggregator-client-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-client-ca",
		operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "localhost-serving-ca",
		operatorclient.OperatorNamespace, "localhost-serving-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "service-network-serving-ca",
		operatorclient.OperatorNamespace, "service-network-serving-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "loadbalancer-serving-ca",
		operatorclient.OperatorNamespace, "loadbalancer-serving-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "localhost-recovery-serving-ca",
		operatorclient.OperatorNamespace, "localhost-recovery-serving-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "kube-control-plane-signer-ca",
		operatorclient.OperatorNamespace, "kube-control-plane-signer",
	),
	caBundleFromSigner(
		operatorclient.OperatorNamespace, "node-system-admin-ca",
		operatorclient.OperatorNamespace, "node-system-admin-signer",
	),

	// Combined CA bundles (targetconfigcontroller.go)
	caBundleDef(
		operatorclient.TargetNamespace, "kube-apiserver-server-ca",
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "loadbalancer-serving-ca"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "localhost-serving-ca"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "service-network-serving-ca"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "localhost-recovery-serving-ca"),
	),
	caBundleDef(
		operatorclient.TargetNamespace, "client-ca",
		caBundleSourceFromConfigMap(operatorclient.GlobalUserSpecifiedConfigNamespace, "admin-kubeconfig-client-ca"),
		caBundleSourceFromDef(operatorclient.GlobalMachineSpecifiedConfigNamespace, "csr-controller-ca"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-client-ca"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "kube-control-plane-signer-ca"),
		caBundleSourceFromConfigMap(operatorclient.TargetNamespace, "user-client-ca"),
		caBundleSourceFromConfigMap(operatorclient.GlobalMachineSpecifiedConfigNamespace, "kubelet-bootstrap-kubeconfig"),
		caBundleSourceFromDef(operatorclient.OperatorNamespace, "node-system-admin-ca"),
	),

	// Synced CA bundles (resourcesynccontroller.go)
	caBundleDef(
		operatorclient.TargetNamespace, "aggregator-client-ca",
		caBundleSourceFromDef(operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-apiserver-aggregator-client-ca"),
	),
	caBundleDef(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-apiserver-client-ca",
		caBundleSourceFromDef(operatorclient.TargetNamespace, "client-ca"),
	),
	caBundleDef(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-apiserver-server-ca",
		caBundleSourceFromDef(operatorclient.TargetNamespace, "kube-apiserver-server-ca"),
	),
	caBundleDef(
		operatorclient.TargetNamespace, "etcd-serving-ca",
		caBundleSourceFromConfigMap(operatorclient.GlobalUserSpecifiedConfigNamespace, "etcd-serving-ca"),
	),
	caBundleDef(
		operatorclient.TargetNamespace, "kubelet-serving-ca",
		caBundleSourceFromDef(operatorclient.GlobalMachineSpecifiedConfigNamespace, "csr-controller-ca"),
	),
	caBundleDef(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kubelet-serving-ca",
		caBundleSourceFromDef(operatorclient.TargetNamespace, "kubelet-serving-ca"),
	),

	// kube-controller-manager CSR CA bundles (cluster-kube-controller-manager-operator)
	caBundleFromSigner(
		kcmOperatorNamespace, "csr-controller-signer-ca",
		kcmOperatorNamespace, "csr-signer-signer",
	),
	// ManageCSRIntermediateCABundle copies the full chain from the operator-namespace
	// csr-signer Secret, so the bundle contains both the intermediate and its root.
	caBundleDef(
		kcmOperatorNamespace, "csr-signer-ca",
		caBundleSourceFromSigner(kcmOperatorNamespace, "csr-signer"),
		caBundleSourceFromSigner(kcmOperatorNamespace, "csr-signer-signer"),
	),
	caBundleDef(
		kcmOperatorNamespace, "csr-controller-ca",
		caBundleSourceFromDef(kcmOperatorNamespace, "csr-signer-ca"),
		caBundleSourceFromDef(kcmOperatorNamespace, "csr-controller-signer-ca"),
	),
	caBundleDef(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "csr-controller-ca",
		caBundleSourceFromDef(kcmOperatorNamespace, "csr-controller-ca"),
	),
}

func caBundleDef(cmNamespace, cmName string, sources ...pkiv1.CABundleDefinitionSource) pkiv1.CABundleDefinition {
	return pkiv1.CABundleDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: definitionName(cmNamespace, cmName),
		},
		Spec: &pkiv1.CABundleDefinitionSpec{
			ConfigMap: &pkiv1.ConfigMapReference{
				Namespace: cmNamespace,
				Name:      cmName,
			},
			Sources: sources,
		},
	}
}

func caBundleFromSigner(cmNamespace, cmName, signerNamespace, signerName string) pkiv1.CABundleDefinition {
	return caBundleDef(cmNamespace, cmName, caBundleSourceFromSigner(signerNamespace, signerName))
}

func caBundleSourceFromSigner(signerNamespace, signerName string) pkiv1.CABundleDefinitionSource {
	return pkiv1.CABundleDefinitionSource{
		Type: pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition,
		SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{
			Name: definitionName(signerNamespace, signerName),
		},
	}
}

func caBundleSourceFromDef(cmNamespace, cmName string) pkiv1.CABundleDefinitionSource {
	return pkiv1.CABundleDefinitionSource{
		Type: pkiv1.CABundleDefinitionSourceTypeCABundleDefinition,
		CABundleDefinition: &pkiv1.CABundleDefinitionReference{
			Name: definitionName(cmNamespace, cmName),
		},
	}
}

func caBundleSourceFromConfigMap(cmNamespace, cmName string) pkiv1.CABundleDefinitionSource {
	return pkiv1.CABundleDefinitionSource{
		Type: pkiv1.CABundleDefinitionSourceTypeConfigMap,
		ConfigMap: &pkiv1.ConfigMapReference{
			Namespace: cmNamespace,
			Name:      cmName,
		},
	}
}

// StaticLeafCertificateDefinitions is the static set of kube-apiserver leaf
// certificate Secrets managed by CertRotationController, correlated with their
// upstream SigningCertificateDefinition signers.
var StaticLeafCertificateDefinitions = []pkiv1.LeafCertificateDefinition{
	leafCertFromSigner(
		operatorclient.TargetNamespace, "aggregator-client",
		operatorclient.OperatorNamespace, "aggregator-client-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "kubelet-client",
		operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "localhost-serving-cert-certkey",
		operatorclient.OperatorNamespace, "localhost-serving-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "service-network-serving-certkey",
		operatorclient.OperatorNamespace, "service-network-serving-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "external-loadbalancer-serving-certkey",
		operatorclient.OperatorNamespace, "loadbalancer-serving-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "internal-loadbalancer-serving-certkey",
		operatorclient.OperatorNamespace, "loadbalancer-serving-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "localhost-recovery-serving-certkey",
		operatorclient.OperatorNamespace, "localhost-recovery-serving-signer",
	),
	leafCertFromSigner(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-controller-manager-client-cert-key",
		operatorclient.OperatorNamespace, "kube-control-plane-signer",
	),
	leafCertFromSigner(
		operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-scheduler-client-cert-key",
		operatorclient.OperatorNamespace, "kube-control-plane-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "control-plane-node-admin-client-cert-key",
		operatorclient.OperatorNamespace, "kube-control-plane-signer",
	),
	leafCertFromSigner(
		operatorclient.TargetNamespace, "check-endpoints-client-cert-key",
		operatorclient.OperatorNamespace, "kube-control-plane-signer",
	),
	leafCertFromSigner(
		operatorclient.OperatorNamespace, "node-system-admin-client",
		operatorclient.OperatorNamespace, "node-system-admin-signer",
	),
}

func leafCertFromSigner(secretNamespace, secretName, signerNamespace, signerName string) pkiv1.LeafCertificateDefinition {
	return pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: definitionName(secretNamespace, secretName),
		},
		Spec: &pkiv1.LeafCertificateDefinitionSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{
				Name: definitionName(signerNamespace, signerName),
			},
			Secret: &pkiv1.SecretReference{
				Namespace: secretNamespace,
				Name:      secretName,
			},
		},
	}
}

// InformerFactory is a minimal lifecycle interface satisfied by standard
// Kubernetes informer factories and library-go namespaced informer factories.
type InformerFactory interface {
	Start(ctx context.Context)
	WaitForCacheSync(ctx context.Context)
}

// ControllerInput holds the external dependencies needed to assemble the PKI
// controllers. Separating input construction from controller wiring keeps the
// client/clock/recorder boundary injectable for both live clusters and
// snapshot-and-journal tests.
type ControllerInput struct {
	KubeClient                          kubernetes.Interface
	PKIClient                           pkiclient.Interface
	EventRecorder                       events.Recorder
	Clock                               clock.PassiveClock
	StaticSigningCertificateDefinitions []pkiv1.SigningCertificateDefinition
	StaticCABundleDefinitions           []pkiv1.CABundleDefinition
	StaticLeafCertificateDefinitions    []pkiv1.LeafCertificateDefinition
}

// NewControllerInputFromControllerContext builds ControllerInput from a live
// controllercmd.ControllerContext.
func NewControllerInputFromControllerContext(controllerContext *controllercmd.ControllerContext) (*ControllerInput, error) {
	kubeClient, err := kubernetes.NewForConfig(controllerContext.ProtoKubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	pkiClient, err := pkiclient.NewForConfig(controllerContext.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create pki client: %w", err)
	}
	return &ControllerInput{
		KubeClient:                          kubeClient,
		PKIClient:                           pkiClient,
		EventRecorder:                       controllerContext.EventRecorder,
		Clock:                               controllerContext.Clock,
		StaticSigningCertificateDefinitions: StaticSigningCertificateDefinitions,
		StaticCABundleDefinitions:           StaticCABundleDefinitions,
		StaticLeafCertificateDefinitions:    StaticLeafCertificateDefinitions,
	}, nil
}

// NewControllerInputFromRESTConfigAndClient builds ControllerInput over a
// caller-provided rest.Config and http.Client (for example, a manifestclient
// RoundTripper in snapshot-and-journal tests).
func NewControllerInputFromRESTConfigAndClient(
	restConfig *rest.Config,
	httpClient *http.Client,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (*ControllerInput, error) {
	kubeClient, err := kubernetes.NewForConfigAndClient(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	pkiClient, err := pkiclient.NewForConfigAndClient(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create pki client: %w", err)
	}
	return &ControllerInput{
		KubeClient:                          kubeClient,
		PKIClient:                           pkiClient,
		EventRecorder:                       eventRecorder,
		Clock:                               clk,
		StaticSigningCertificateDefinitions: StaticSigningCertificateDefinitions,
		StaticCABundleDefinitions:           StaticCABundleDefinitions,
		StaticLeafCertificateDefinitions:    StaticLeafCertificateDefinitions,
	}, nil
}

// ControllerSet holds the assembled informer factories and library-go
// controllers for the pki-controller-manager subcommand. The same data drives both
// continuous execution in production (Start) and single-iteration execution in
// snapshot-and-journal tests.
type ControllerSet struct {
	Informers    []InformerFactory
	PKIInformers pkiinformers.SharedInformerFactory
	Controllers  []factory.Controller
}

// Start launches all informers and controllers asynchronously until ctx is cancelled.
func (s *ControllerSet) Start(ctx context.Context) {
	for _, informer := range s.Informers {
		informer.Start(ctx)
	}
	for _, controller := range s.Controllers {
		go controller.Run(ctx, 1)
	}
}

// BuildControllers constructs all informers and controllers for the
// pki-controller-manager subcommand without starting them.
func BuildControllers(_ context.Context, input *ControllerInput) (*ControllerSet, error) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(input.PKIClient, 10*time.Minute)
	kubeInformers := informers.NewSingleObjectKubeInformers(input.KubeClient, 10*time.Minute)

	controllers := make(
		[]factory.Controller,
		0,
		len(input.StaticSigningCertificateDefinitions)+len(input.StaticCABundleDefinitions)+len(input.StaticLeafCertificateDefinitions)+3,
	)

	for _, def := range input.StaticSigningCertificateDefinitions {
		var spec pkiv1.SigningCertificateDefinitionSpec
		if def.Spec != nil {
			spec = *def.Spec
		}
		ctrl, err := signingcertificatedefinition.NewSigningCertificateDefinitionController(
			ControllerInstancePrefix,
			def.Name,
			spec,
			pkiInformers.Pki().V1().SigningCertificateDefinitions(),
			pkiInformers.Pki().V1().SigningCertificates(),
			kubeInformers,
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s for %q: %w", signingcertificatedefinition.ControllerName, def.Name, err)
		}
		controllers = append(controllers, ctrl)
	}

	for _, def := range input.StaticCABundleDefinitions {
		var spec pkiv1.CABundleDefinitionSpec
		if def.Spec != nil {
			spec = *def.Spec
		}
		ctrl, err := cabundledefinition.NewCABundleDefinitionController(
			ControllerInstancePrefix,
			def.Name,
			spec,
			pkiInformers.Pki().V1().CABundleDefinitions(),
			pkiInformers.Pki().V1().CABundles(),
			kubeInformers,
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s for %q: %w", cabundledefinition.ControllerName, def.Name, err)
		}
		controllers = append(controllers, ctrl)
	}

	for _, def := range input.StaticLeafCertificateDefinitions {
		var spec pkiv1.LeafCertificateDefinitionSpec
		if def.Spec != nil {
			spec = *def.Spec
		}
		ctrl, err := leafcertificatedefinition.NewLeafCertificateDefinitionController(
			ControllerInstancePrefix,
			def.Name,
			spec,
			pkiInformers.Pki().V1().LeafCertificateDefinitions(),
			pkiInformers.Pki().V1().LeafCertificates(),
			kubeInformers,
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s for %q: %w", leafcertificatedefinition.ControllerName, def.Name, err)
		}
		controllers = append(controllers, ctrl)
	}

	if len(input.StaticSigningCertificateDefinitions) > 0 {
		ctrl, err := signingcertificate.NewSigningCertificateController(
			ControllerInstancePrefix,
			pkiInformers.Pki().V1().SigningCertificateDefinitions(),
			pkiInformers.Pki().V1().SigningCertificates(),
			kubeInformers.SecretsInformer(),
			kubeInformers.SecretLister(),
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s: %w", signingcertificate.ControllerName, err)
		}
		controllers = append(controllers, ctrl)
	}

	if len(input.StaticCABundleDefinitions) > 0 {
		ctrl, err := cabundle.NewCABundleController(
			ControllerInstancePrefix,
			pkiInformers.Pki().V1().CABundleDefinitions(),
			pkiInformers.Pki().V1().CABundles(),
			pkiInformers.Pki().V1().SigningCertificates(),
			kubeInformers.ConfigMapsInformer(),
			kubeInformers.ConfigMapLister(),
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s: %w", cabundle.ControllerName, err)
		}
		controllers = append(controllers, ctrl)
	}

	if len(input.StaticLeafCertificateDefinitions) > 0 {
		ctrl, err := leafcertificate.NewLeafCertificateController(
			ControllerInstancePrefix,
			pkiInformers.Pki().V1().LeafCertificateDefinitions(),
			pkiInformers.Pki().V1().LeafCertificates(),
			pkiInformers.Pki().V1().SigningCertificateDefinitions(),
			pkiInformers.Pki().V1().SigningCertificates(),
			kubeInformers.SecretsInformer(),
			kubeInformers.SecretLister(),
			input.PKIClient.PkiV1(),
			input.Clock,
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s: %w", leafcertificate.ControllerName, err)
		}
		controllers = append(controllers, ctrl)
	}

	return &ControllerSet{
		Informers: []InformerFactory{
			sharedInformerFactoryAdapter{delegate: pkiInformers},
			kubeInformers,
		},
		PKIInformers: pkiInformers,
		Controllers:  controllers,
	}, nil
}

// Run is the controllercmd.StartFunc entry point for the pki-controller-manager subcommand.
func Run(ctx context.Context, controllerContext *controllercmd.ControllerContext) error {
	input, err := NewControllerInputFromControllerContext(controllerContext)
	if err != nil {
		return err
	}

	controllers, err := BuildControllers(ctx, input)
	if err != nil {
		return err
	}

	controllers.Start(ctx)
	<-ctx.Done()
	return nil
}

type sharedInformerFactory interface {
	Start(stopCh <-chan struct{})
	WaitForCacheSync(stopCh <-chan struct{}) map[reflect.Type]bool
}

type sharedInformerFactoryAdapter struct {
	delegate sharedInformerFactory
}

func (a sharedInformerFactoryAdapter) Start(ctx context.Context) {
	a.delegate.Start(ctx.Done())
}

func (a sharedInformerFactoryAdapter) WaitForCacheSync(ctx context.Context) {
	a.delegate.WaitForCacheSync(ctx.Done())
}
