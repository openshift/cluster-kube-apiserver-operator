package cabundledefinition

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	pkiv1 "github.com/openshift/api/pki/v1"
	applypkiv1 "github.com/openshift/client-go/pki/applyconfigurations/pki/v1"
	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	pkiv1informers "github.com/openshift/client-go/pki/informers/externalversions/pki/v1"
	pkiv1listers "github.com/openshift/client-go/pki/listers/pki/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
)

const (
	// ControllerName is the library-go controller name and SSA field manager.
	ControllerName = "ca-bundle-definition-controller"
)

// caBundleDefinitionController ensures that a static set of CABundleDefinition
// objects exist with the desired ConfigMap reference and upstream trust sources.
type caBundleDefinitionController struct {
	definitions []pkiv1.CABundleDefinitionSpec
	client      pkiv1client.CABundleDefinitionsGetter
	lister      pkiv1listers.CABundleDefinitionLister
}

// DefinitionName returns the canonical cluster-scoped CABundleDefinition name
// for a ConfigMapReference ("{namespace}-{name}").
func DefinitionName(cm pkiv1.ConfigMapReference) string {
	return fmt.Sprintf("%s-%s", cm.Namespace, cm.Name)
}

// NewCABundleDefinitionController constructs a conventional library-go
// controller that reconciles the static set of CABundleDefinition objects.
func NewCABundleDefinitionController(
	instanceName string,
	specs []pkiv1.CABundleDefinitionSpec,
	informer pkiv1informers.CABundleDefinitionInformer,
	client pkiv1client.CABundleDefinitionsGetter,
	eventRecorder events.Recorder,
) factory.Controller {
	definitions := make([]pkiv1.CABundleDefinitionSpec, len(specs))
	expectedNames := make([]string, 0, len(specs))
	for i, spec := range specs {
		definitions[i] = *spec.DeepCopy()
		expectedNames = append(expectedNames, DefinitionName(spec.ConfigMap))
	}

	c := &caBundleDefinitionController{
		definitions: definitions,
		client:      client,
		lister:      informer.Lister(),
	}

	return factory.New().
		WithFilteredEventsInformers(
			factory.NamesFilter(expectedNames...),
			informer.Informer(),
		).
		WithSync(c.sync).
		ResyncEvery(10*time.Minute).
		WithControllerInstanceName(factory.ControllerInstanceName(instanceName, ControllerName)).
		ToController(ControllerName, eventRecorder.WithComponentSuffix(ControllerName))
}

func (c *caBundleDefinitionController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	var errs []error
	for _, spec := range c.definitions {
		if err := c.ensureDefinition(ctx, syncCtx, spec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *caBundleDefinitionController) ensureDefinition(
	ctx context.Context,
	syncCtx factory.SyncContext,
	desiredSpec pkiv1.CABundleDefinitionSpec,
) error {
	name := DefinitionName(desiredSpec.ConfigMap)

	existing, err := c.lister.Get(name)
	switch {
	case err == nil:
		if equality.Semantic.DeepEqual(existing.Spec, desiredSpec) {
			return nil
		}
	case apierrors.IsNotFound(err):
		// Missing; apply below.
	default:
		return fmt.Errorf("failed to get CABundleDefinition %q: %w", name, err)
	}

	applyConfig, err := buildApplyConfiguration(name, desiredSpec)
	if err != nil {
		return fmt.Errorf("failed to build apply configuration for CABundleDefinition %q: %w", name, err)
	}

	if _, err := c.client.CABundleDefinitions().Apply(
		ctx,
		applyConfig,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply CABundleDefinition %q: %w", name, err)
	}

	syncCtx.Recorder().Eventf("CABundleDefinitionApplied", "Applied CABundleDefinition %q for ConfigMap %s/%s", name, desiredSpec.ConfigMap.Namespace, desiredSpec.ConfigMap.Name)
	return nil
}

func buildApplyConfiguration(name string, spec pkiv1.CABundleDefinitionSpec) (*applypkiv1.CABundleDefinitionApplyConfiguration, error) {
	sourceConfigs := make([]*applypkiv1.CABundleDefinitionSourceApplyConfiguration, 0, len(spec.Sources))
	for _, src := range spec.Sources {
		srcConfig, err := buildSourceApplyConfig(src)
		if err != nil {
			return nil, err
		}
		sourceConfigs = append(sourceConfigs, srcConfig)
	}

	return applypkiv1.CABundleDefinition(name).
		WithSpec(
			applypkiv1.CABundleDefinitionSpec().
				WithConfigMap(
					applypkiv1.ConfigMapReference().
						WithNamespace(spec.ConfigMap.Namespace).
						WithName(spec.ConfigMap.Name),
				).
				WithSources(sourceConfigs...),
		), nil
}

func buildSourceApplyConfig(src pkiv1.CABundleDefinitionSource) (*applypkiv1.CABundleDefinitionSourceApplyConfiguration, error) {
	cfg := applypkiv1.CABundleDefinitionSource().WithType(src.Type)
	switch src.Type {
	case pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition:
		cfg.WithSigningCertificateDefinition(
			applypkiv1.SigningCertificateDefinitionReference().
				WithName(src.SigningCertificateDefinition.Name),
		)
	case pkiv1.CABundleDefinitionSourceTypeCABundleDefinition:
		cfg.WithCABundleDefinition(
			applypkiv1.CABundleDefinitionReference().
				WithName(src.CABundleDefinition.Name),
		)
	case pkiv1.CABundleDefinitionSourceTypeConfigMap:
		cfg.WithConfigMap(
			applypkiv1.ConfigMapReference().
				WithNamespace(src.ConfigMap.Namespace).
				WithName(src.ConfigMap.Name),
		)
	default:
		return nil, fmt.Errorf("unsupported CABundleDefinitionSource type %q", src.Type)
	}
	return cfg, nil
}
