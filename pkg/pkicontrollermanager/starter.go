package pkicontrollermanager

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"time"

	kubeinformers "k8s.io/client-go/informers"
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
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/cabundledefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/signingcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/signingcertificatedefinition"
)

const (
	// ControllerInstancePrefix scopes controller instance names for this subcommand.
	ControllerInstancePrefix = "KubeAPIServerPKI"
)

// StaticSignerSecrets is the static set of kube-apiserver signing certificate
// Secrets for which SigningCertificateDefinition objects are ensured.
var StaticSignerSecrets = []pkiv1.SecretReference{
	{Namespace: operatorclient.OperatorNamespace, Name: "aggregator-client-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "kube-apiserver-to-kubelet-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "localhost-serving-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "service-network-serving-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "loadbalancer-serving-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "localhost-recovery-serving-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "kube-control-plane-signer"},
	{Namespace: operatorclient.OperatorNamespace, Name: "node-system-admin-signer"},
}

// StaticCABundleDefinitions is the static set of kube-apiserver CA bundle
// ConfigMaps managed by CertRotationController, correlated with their upstream
// SigningCertificateDefinition signers.
var StaticCABundleDefinitions = []pkiv1.CABundleDefinitionSpec{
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
}

func caBundleFromSigner(cmNamespace, cmName, signerNamespace, signerName string) pkiv1.CABundleDefinitionSpec {
	signerDefName := signingcertificatedefinition.DefinitionName(pkiv1.SecretReference{
		Namespace: signerNamespace,
		Name:      signerName,
	})
	return pkiv1.CABundleDefinitionSpec{
		ConfigMap: pkiv1.ConfigMapReference{
			Namespace: cmNamespace,
			Name:      cmName,
		},
		Sources: []pkiv1.CABundleDefinitionSource{
			{
				Type: pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition,
				SigningCertificateDefinition: pkiv1.SigningCertificateDefinitionReference{
					Name: signerDefName,
				},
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
	KubeClient    kubernetes.Interface
	PKIClient     pkiclient.Interface
	EventRecorder events.Recorder
	Clock         clock.PassiveClock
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
		KubeClient:    kubeClient,
		PKIClient:     pkiClient,
		EventRecorder: controllerContext.EventRecorder,
		Clock:         controllerContext.Clock,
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
		KubeClient:    kubeClient,
		PKIClient:     pkiClient,
		EventRecorder: eventRecorder,
		Clock:         clk,
	}, nil
}

// ControllerSet holds the assembled informer factories and library-go
// controllers for the pki-controller-manager subcommand. The same data drives both
// continuous execution in production (Start) and single-iteration execution in
// snapshot-and-journal tests.
type ControllerSet struct {
	Informers   []InformerFactory
	Controllers []factory.Controller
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
	kubeInformers := kubeinformers.NewSharedInformerFactory(input.KubeClient, 10*time.Minute)
	pkiInformers := pkiinformers.NewSharedInformerFactory(input.PKIClient, 10*time.Minute)

	signingCertDefController := signingcertificatedefinition.NewSigningCertificateDefinitionController(
		ControllerInstancePrefix,
		StaticSignerSecrets,
		pkiInformers.Pki().V1().SigningCertificateDefinitions(),
		input.PKIClient.PkiV1(),
		input.EventRecorder,
	)

	caBundleDefController := cabundledefinition.NewCABundleDefinitionController(
		ControllerInstancePrefix,
		StaticCABundleDefinitions,
		pkiInformers.Pki().V1().CABundleDefinitions(),
		input.PKIClient.PkiV1(),
		input.EventRecorder,
	)

	signingCertController := signingcertificate.NewSigningCertificateController(
		ControllerInstancePrefix,
		pkiInformers.Pki().V1().SigningCertificateDefinitions(),
		pkiInformers.Pki().V1().SigningCertificates(),
		// TODO: Watching all Secrets cluster-wide has scalability and memory
		// concerns on large clusters; revisit scoping this (e.g. per-namespace
		// or per-object informers driven by SigningCertificateDefinitions).
		kubeInformers.Core().V1().Secrets(),
		input.PKIClient.PkiV1(),
		input.EventRecorder,
	)

	return &ControllerSet{
		Informers: []InformerFactory{
			sharedInformerFactoryAdapter{delegate: kubeInformers},
			sharedInformerFactoryAdapter{delegate: pkiInformers},
		},
		Controllers: []factory.Controller{
			signingCertDefController,
			caBundleDefController,
			signingCertController,
		},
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
