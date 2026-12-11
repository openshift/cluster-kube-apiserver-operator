package signingcertificatedefinition

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	ControllerName = "signing-certificate-definition-controller"
)

// signingCertificateDefinitionController ensures that a static set of
// SigningCertificateDefinition objects exist with the desired secret reference.
type signingCertificateDefinitionController struct {
	definitions []pkiv1.SecretReference
	client      pkiv1client.SigningCertificateDefinitionsGetter
	lister      pkiv1listers.SigningCertificateDefinitionLister
}

// DefinitionName returns the canonical cluster-scoped SigningCertificateDefinition
// name for a SecretReference ("{namespace}-{name}").
func DefinitionName(secret pkiv1.SecretReference) string {
	return fmt.Sprintf("%s-%s", secret.Namespace, secret.Name)
}

// NewSigningCertificateDefinitionController constructs a conventional library-go
// controller that reconciles the static set of SigningCertificateDefinition
// objects for the given signer secrets.
func NewSigningCertificateDefinitionController(
	instanceName string,
	signerSecrets []pkiv1.SecretReference,
	informer pkiv1informers.SigningCertificateDefinitionInformer,
	client pkiv1client.SigningCertificateDefinitionsGetter,
	eventRecorder events.Recorder,
) factory.Controller {
	definitions := make([]pkiv1.SecretReference, len(signerSecrets))
	copy(definitions, signerSecrets)

	expectedNames := make([]string, 0, len(definitions))
	for _, secret := range definitions {
		expectedNames = append(expectedNames, DefinitionName(secret))
	}

	c := &signingCertificateDefinitionController{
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

func (c *signingCertificateDefinitionController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	var errs []error
	for _, secret := range c.definitions {
		if err := c.ensureDefinition(ctx, syncCtx, secret); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *signingCertificateDefinitionController) ensureDefinition(
	ctx context.Context,
	syncCtx factory.SyncContext,
	secret pkiv1.SecretReference,
) error {
	name := DefinitionName(secret)
	desiredSpec := pkiv1.SigningCertificateDefinitionSpec{
		Secret: secret,
	}

	existing, err := c.lister.Get(name)
	switch {
	case err == nil:
		if existing.Spec == desiredSpec {
			return nil
		}
	case apierrors.IsNotFound(err):
		// Missing; apply below.
	default:
		return fmt.Errorf("failed to get SigningCertificateDefinition %q: %w", name, err)
	}

	applyConfig := applypkiv1.SigningCertificateDefinition(name).
		WithSpec(
			applypkiv1.SigningCertificateDefinitionSpec().
				WithSecret(
					applypkiv1.SecretReference().
						WithNamespace(secret.Namespace).
						WithName(secret.Name),
				),
		)

	if _, err := c.client.SigningCertificateDefinitions().Apply(
		ctx,
		applyConfig,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply SigningCertificateDefinition %q: %w", name, err)
	}

	syncCtx.Recorder().Eventf("SigningCertificateDefinitionApplied", "Applied SigningCertificateDefinition %q for Secret %s/%s", name, secret.Namespace, secret.Name)
	return nil
}
