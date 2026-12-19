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
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/informers"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/signingcertificatedefinition"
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

	controllers := make([]factory.Controller, 0, len(input.StaticSigningCertificateDefinitions))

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
			input.EventRecorder,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to construct %s for %q: %w", signingcertificatedefinition.ControllerName, def.Name, err)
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
