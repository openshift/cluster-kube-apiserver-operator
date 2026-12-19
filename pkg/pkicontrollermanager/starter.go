package pkicontrollermanager

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"

	pkiclient "github.com/openshift/client-go/pki/clientset/versioned"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
)

const (
	// ControllerInstancePrefix scopes controller instance names for this subcommand.
	ControllerInstancePrefix = "KubeAPIServerPKI"
)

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
	PKIClient     pkiclient.Interface
	EventRecorder events.Recorder
	Clock         clock.PassiveClock
}

// NewControllerInputFromControllerContext builds ControllerInput from a live
// controllercmd.ControllerContext.
func NewControllerInputFromControllerContext(controllerContext *controllercmd.ControllerContext) (*ControllerInput, error) {
	pkiClient, err := pkiclient.NewForConfig(controllerContext.KubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create pki client: %w", err)
	}
	return &ControllerInput{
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
	pkiClient, err := pkiclient.NewForConfigAndClient(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create pki client: %w", err)
	}
	return &ControllerInput{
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

	return &ControllerSet{
		Informers: []InformerFactory{
			sharedInformerFactoryAdapter{delegate: pkiInformers},
		},
		PKIInformers: pkiInformers,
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
