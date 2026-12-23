package signingcertificatedefinition

import (
	"context"
	"crypto/x509"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	pkiv1 "github.com/openshift/api/pki/v1"
	applypkiv1 "github.com/openshift/client-go/pki/applyconfigurations/pki/v1"
	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	pkiv1informers "github.com/openshift/client-go/pki/informers/externalversions/pki/v1"
	pkiv1listers "github.com/openshift/client-go/pki/listers/pki/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/certificates"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/conditions"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/informers"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/ordinal"
)

const (
	// ControllerName is the base library-go controller name and SSA field manager.
	ControllerName = "signing-certificate-definition-controller"
)

// signingCertificateDefinitionController reconciles a single static
// SigningCertificateDefinition:
//  1. Ensures the SigningCertificateDefinition exists with its desired
//     spec.secret (and optional spec.issuer) via Server-Side Apply.
//  2. Observes its backing Secret via a static single-Secret informer and
//     creates a new immutable SigningCertificate whenever none exists yet or
//     the Secret's tls.crt thumbprint differs from the latest SigningCertificate.
//  3. Maintains status.nextSigningCertificateOrdinal on the
//     SigningCertificateDefinition.
type signingCertificateDefinitionController struct {
	defName              string
	spec                 pkiv1.SigningCertificateDefinitionSpec
	signingCertDefLister pkiv1listers.SigningCertificateDefinitionLister
	instanceLister       pkiv1listers.SigningCertificateLister
	signingCertsByDef    index.Index[string, *pkiv1.SigningCertificate]
	secretLister         corev1listers.SecretLister
	pkiClient            pkiv1client.PkiV1Interface
	clock                clock.PassiveClock
}

// NewSigningCertificateDefinitionController constructs a library-go controller
// scoped to a single static SigningCertificateDefinition.
func NewSigningCertificateDefinitionController(
	instanceName string,
	defName string,
	spec pkiv1.SigningCertificateDefinitionSpec,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	kubeInformers informers.SingleObjectKubeInformers,
	pkiClient pkiv1client.PkiV1Interface,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (factory.Controller, error) {
	if defName == "" {
		return nil, fmt.Errorf("SigningCertificateDefinition name must not be empty")
	}
	if spec.Secret == nil {
		return nil, fmt.Errorf("SigningCertificateDefinition %q has incomplete secret reference <nil>", defName)
	}
	if spec.Secret.Namespace == "" || spec.Secret.Name == "" {
		return nil, fmt.Errorf("SigningCertificateDefinition %q has incomplete secret reference %s/%s", defName, spec.Secret.Namespace, spec.Secret.Name)
	}
	signingCertsByDef, err := index.SigningCertificatesByDefinition(signingCertInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificate definition index: %w", err)
	}

	secretInformer := kubeInformers.SecretInformer(spec.Secret.Namespace, spec.Secret.Name)

	c := &signingCertificateDefinitionController{
		defName:              defName,
		spec:                 *spec.DeepCopy(),
		signingCertDefLister: signingCertDefInformer.Lister(),
		instanceLister:       signingCertInformer.Lister(),
		signingCertsByDef:    signingCertsByDef,
		secretLister:         secretInformer.Lister(),
		pkiClient:            pkiClient,
		clock:                clk,
	}

	controllerName := fmt.Sprintf("%s-%s", ControllerName, defName)
	controllerInstanceName := factory.ControllerInstanceName(instanceName, controllerName)
	controllerRecorder := eventRecorder.WithComponentSuffix(controllerName)

	return factory.New().
		WithFilteredEventsInformers(
			definitionNameFilter(defName),
			signingCertDefInformer.Informer(),
		).
		WithFilteredEventsInformers(
			signingCertificateByDefinitionFilter(defName),
			signingCertInformer.Informer(),
		).
		WithInformers(
			secretInformer.Informer(),
		).
		ResyncEvery(10*time.Minute).
		WithSync(c.sync).
		WithControllerInstanceName(controllerInstanceName).
		ToController(controllerName, controllerRecorder), nil
}

func definitionNameFilter(defName string) factory.EventFilterFunc {
	return func(obj interface{}) bool {
		def, ok := extractObject[*pkiv1.SigningCertificateDefinition](obj)
		return ok && def.Name == defName
	}
}

func signingCertificateByDefinitionFilter(defName string) factory.EventFilterFunc {
	return func(obj interface{}) bool {
		sc, ok := extractObject[*pkiv1.SigningCertificate](obj)
		return ok && sc.Spec != nil && sc.Spec.SigningCertificateDefinition != nil && sc.Spec.SigningCertificateDefinition.Name == defName
	}
}

func extractObject[T any](obj any) (T, bool) {
	if typed, ok := obj.(T); ok {
		return typed, true
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		typed, ok := tombstone.Obj.(T)
		return typed, ok
	}
	var zero T
	return zero, false
}

func (c *signingCertificateDefinitionController) sync(ctx context.Context, _ factory.SyncContext) error {
	specApplySpec := applypkiv1.SigningCertificateDefinitionSpec().
		WithSecret(applypkiv1.SecretReference().
			WithNamespace(c.spec.Secret.Namespace).
			WithName(c.spec.Secret.Name),
		)
	if c.spec.Issuer != nil {
		specApplySpec.WithIssuer(
			applypkiv1.SigningCertificateDefinitionReference().
				WithName(c.spec.Issuer.Name),
		)
	}
	specApply := applypkiv1.SigningCertificateDefinition(c.defName).
		WithSpec(specApplySpec)

	var extracted *applypkiv1.SigningCertificateDefinitionApplyConfiguration
	def, err := c.signingCertDefLister.Get(c.defName)
	switch {
	case apierrors.IsNotFound(err):
		extracted = applypkiv1.SigningCertificateDefinition(c.defName)
	case err != nil:
		return fmt.Errorf("failed to get SigningCertificateDefinition %q: %w", c.defName, err)
	default:
		extracted, err = applypkiv1.ExtractSigningCertificateDefinition(def, ControllerName)
		if err != nil {
			return fmt.Errorf("failed to extract managed fields for SigningCertificateDefinition %q: %w", c.defName, err)
		}
	}

	if !equality.Semantic.DeepEqual(extracted, specApply) {
		if _, err := c.pkiClient.SigningCertificateDefinitions().Apply(
			ctx,
			specApply,
			metav1.ApplyOptions{
				FieldManager: ControllerName,
				Force:        true,
			},
		); err != nil {
			return fmt.Errorf("failed to apply SigningCertificateDefinition %q: %w", c.defName, err)
		}
		return nil
	}

	certs, err := c.signingCertsByDef.Get(c.defName)
	if err != nil {
		return fmt.Errorf("failed to look up SigningCertificates for SigningCertificateDefinition %q: %w", c.defName, err)
	}
	latest, latestOrdinal := ordinal.FindLatest(c.defName, certs)

	nextOrdinal := nextSigningCertificateOrdinal(def)
	observedNext := latestOrdinal + 1
	desiredNext := max(nextOrdinal, observedNext)

	observedCerts, secretCond, err := c.observeSecret()
	if err != nil {
		return err
	}

	var existingConditions []metav1.Condition
	if def.Status != nil {
		existingConditions = def.Status.Conditions
	}
	statusSpec := applypkiv1.SigningCertificateDefinitionStatus().
		WithConditions(conditions.ApplyConfiguration(existingConditions, secretCond, c.clock.Now()))
	if desiredNext > 0 {
		statusSpec.WithNextSigningCertificateOrdinal(desiredNext)
	}
	statusApply := applypkiv1.SigningCertificateDefinition(c.defName).WithStatus(statusSpec)

	extractedStatus, err := applypkiv1.ExtractSigningCertificateDefinitionStatus(def, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for SigningCertificateDefinition %q: %w", c.defName, err)
	}
	if !equality.Semantic.DeepEqual(extractedStatus, statusApply) {
		if def.ResourceVersion != "" {
			statusApply.WithResourceVersion(def.ResourceVersion)
		}
		if _, err := c.pkiClient.SigningCertificateDefinitions().ApplyStatus(
			ctx,
			statusApply,
			metav1.ApplyOptions{
				FieldManager: ControllerName,
				Force:        true,
			},
		); err != nil {
			return fmt.Errorf("failed to apply status on SigningCertificateDefinition %q: %w", c.defName, err)
		}
	}

	// Advance the high-water mark only from the informer cache. Until the
	// create is observed, every retry must target the same instance name.
	if observedNext > nextOrdinal {
		return nil
	}

	if len(observedCerts) == 0 {
		return nil
	}

	newCert := c.desiredSigningCertificate(observedCerts[0], latest, nextOrdinal)
	if newCert == nil {
		return nil
	}
	if _, err := c.pkiClient.SigningCertificates().Create(ctx, newCert, metav1.CreateOptions{}); err != nil {
		return ordinal.CreateError(fmt.Errorf("failed to create SigningCertificate %q: %w", newCert.Name, err), newCert.Name, c.defName, c.instanceLister.Get, definitionNameOf)
	}
	return nil
}

func definitionNameOf(cert *pkiv1.SigningCertificate) string {
	if cert == nil || cert.Spec == nil || cert.Spec.SigningCertificateDefinition == nil {
		return ""
	}
	return cert.Spec.SigningCertificateDefinition.Name
}

func (c *signingCertificateDefinitionController) observeSecret() ([]*x509.Certificate, metav1.Condition, error) {
	secretRef := c.spec.Secret
	secret, err := c.secretLister.Secrets(secretRef.Namespace).Get(secretRef.Name)
	if apierrors.IsNotFound(err) {
		return nil, metav1.Condition{
			Type:    conditions.SecretValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonSecretNotFound,
			Message: fmt.Sprintf("Secret %s/%s not found", secretRef.Namespace, secretRef.Name),
		}, nil
	}
	if err != nil {
		return nil, metav1.Condition{}, fmt.Errorf("failed to get Secret %s/%s for SigningCertificateDefinition %q: %w", secretRef.Namespace, secretRef.Name, c.defName, err)
	}

	certs, ok, parseErr := certificates.FromSecret(secret)
	if parseErr != nil {
		return nil, metav1.Condition{
			Type:    conditions.SecretValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonInvalidCertificateData,
			Message: fmt.Sprintf("failed to parse certificate from Secret %s/%s: %v", secretRef.Namespace, secretRef.Name, parseErr),
		}, nil
	}
	if !ok {
		return nil, metav1.Condition{
			Type:    conditions.SecretValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonMissingCertificateData,
			Message: fmt.Sprintf("Secret %s/%s does not contain certificate data in %s", secretRef.Namespace, secretRef.Name, corev1.TLSCertKey),
		}, nil
	}

	return certs, metav1.Condition{
		Type:    conditions.SecretValid,
		Status:  metav1.ConditionTrue,
		Reason:  conditions.ReasonValid,
		Message: fmt.Sprintf("Secret %s/%s contains valid certificate data in %s", secretRef.Namespace, secretRef.Name, corev1.TLSCertKey),
	}, nil
}

func (c *signingCertificateDefinitionController) desiredSigningCertificate(
	cert *x509.Certificate,
	latest *pkiv1.SigningCertificate,
	ordinal int64,
) *pkiv1.SigningCertificate {
	thumbprint := certificates.Thumbprint(cert)
	if latest != nil && latest.Spec != nil && latest.Spec.Thumbprint == thumbprint {
		return nil
	}

	return &pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", c.defName, ordinal),
		},
		Spec: &pkiv1.SigningCertificateSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{
				Name: c.defName,
			},
			Algorithm:  certificates.Algorithm(cert),
			Thumbprint: thumbprint,
		},
	}
}

func nextSigningCertificateOrdinal(def *pkiv1.SigningCertificateDefinition) int64 {
	if def == nil || def.Status == nil {
		return 0
	}
	return def.Status.NextSigningCertificateOrdinal
}
