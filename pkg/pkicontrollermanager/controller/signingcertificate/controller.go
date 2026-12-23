package signingcertificate

import (
	"context"
	"crypto/x509"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1listers "k8s.io/client-go/listers/core/v1"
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
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/ordinal"
)

const (
	// ControllerName is the library-go controller name and SSA field manager.
	ControllerName = "signing-certificate-controller"
)

// signingCertificateController reconciles status.issuer and status.conditions
// on SigningCertificate objects (leaving self-signed signing certificates with
// status.issuer unset). Its workqueue is keyed by individual SigningCertificate
// metadata.name.
type signingCertificateController struct {
	signingCertDefLister pkiv1listers.SigningCertificateDefinitionLister
	signingCertLister    pkiv1listers.SigningCertificateLister
	signingCertsByDef    index.Index[string, *pkiv1.SigningCertificate]
	defsByIssuer         index.Index[string, *pkiv1.SigningCertificateDefinition]
	defsBySecret         index.Index[types.NamespacedName, *pkiv1.SigningCertificateDefinition]
	secretLister         corev1listers.SecretLister
	pkiClient            pkiv1client.PkiV1Interface
	clock                clock.PassiveClock
}

// NewSigningCertificateController constructs a library-go controller that
// reconciles status.issuer and status.conditions on SigningCertificate objects,
// keyed by SigningCertificate name.
func NewSigningCertificateController(
	instanceName string,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	secretInformer factory.Informer,
	secretLister corev1listers.SecretLister,
	pkiClient pkiv1client.PkiV1Interface,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (factory.Controller, error) {
	signingCertsByDef, err := index.SigningCertificatesByDefinition(signingCertInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificate definition index: %w", err)
	}
	defsByIssuer, err := index.SigningCertificateDefinitionsByIssuer(signingCertDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificateDefinition issuer index: %w", err)
	}
	defsBySecret, err := index.SigningCertificateDefinitionsBySecret(signingCertDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificateDefinition secret index: %w", err)
	}

	c := &signingCertificateController{
		signingCertDefLister: signingCertDefInformer.Lister(),
		signingCertLister:    signingCertInformer.Lister(),
		signingCertsByDef:    signingCertsByDef,
		defsByIssuer:         defsByIssuer,
		defsBySecret:         defsBySecret,
		secretLister:         secretLister,
		pkiClient:            pkiClient,
		clock:                clk,
	}

	controllerInstanceName := factory.ControllerInstanceName(instanceName, ControllerName)
	controllerRecorder := eventRecorder.WithComponentSuffix(ControllerName)

	return factory.New().
		WithInformersQueueKeysFunc(
			c.queueKeysForSigningCertificate,
			signingCertInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForSigningCertificateDefinition,
			signingCertDefInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForSecret,
			secretInformer,
		).
		WithSync(c.sync).
		WithControllerInstanceName(controllerInstanceName).
		ToController(ControllerName, controllerRecorder), nil
}

func (c *signingCertificateController) queueKeysForSigningCertificate(obj runtime.Object) []string {
	sc, ok := obj.(*pkiv1.SigningCertificate)
	if !ok || sc.Spec == nil || sc.Spec.SigningCertificateDefinition == nil || sc.Spec.SigningCertificateDefinition.Name == "" {
		return nil
	}
	keys := sets.New(sc.Name)
	c.insertSigningCertNamesForIssuerDef(keys, sc.Spec.SigningCertificateDefinition.Name)
	return sets.List(keys)
}

func (c *signingCertificateController) queueKeysForSigningCertificateDefinition(obj runtime.Object) []string {
	def, ok := obj.(*pkiv1.SigningCertificateDefinition)
	if !ok {
		return nil
	}
	keys := sets.New[string]()
	c.insertSigningCertNamesForDefinition(keys, def.Name)
	c.insertSigningCertNamesForIssuerDef(keys, def.Name)
	return sets.List(keys)
}

func (c *signingCertificateController) queueKeysForSecret(obj runtime.Object) []string {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}
	keys := sets.New[string]()
	defs, err := c.defsBySecret.Get(types.NamespacedName{Namespace: secret.Namespace, Name: secret.Name})
	if err != nil {
		return nil
	}
	for _, def := range defs {
		c.insertSigningCertNamesForDefinition(keys, def.Name)
		c.insertSigningCertNamesForIssuerDef(keys, def.Name)
	}
	return sets.List(keys)
}

func (c *signingCertificateController) insertSigningCertNamesForIssuerDef(keys sets.Set[string], issuerDefName string) {
	defs, err := c.defsByIssuer.Get(issuerDefName)
	if err != nil {
		return
	}
	for _, def := range defs {
		c.insertSigningCertNamesForDefinition(keys, def.Name)
	}
}

func (c *signingCertificateController) insertSigningCertNamesForDefinition(keys sets.Set[string], defName string) {
	certs, err := c.signingCertsByDef.Get(defName)
	if err != nil {
		return
	}
	for _, sc := range certs {
		keys.Insert(sc.Name)
	}
}

type issuerVerification struct {
	verified   bool
	selfSigned bool
	thumbprint pkiv1.SHA256Digest
	reason     string
	message    string
}

func (c *signingCertificateController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	certName := syncCtx.QueueKey()
	if certName == "" {
		return nil
	}

	sc, err := c.signingCertLister.Get(certName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get SigningCertificate %q: %w", certName, err)
	}
	if sc.Spec == nil || sc.Spec.SigningCertificateDefinition == nil || sc.Spec.SigningCertificateDefinition.Name == "" {
		return nil
	}

	var existingConditions []metav1.Condition
	var priorThumbprint pkiv1.SHA256Digest
	if sc.Status != nil {
		existingConditions = sc.Status.Conditions
		if sc.Status.Issuer != nil {
			priorThumbprint = sc.Status.Issuer.Thumbprint
		}
	}
	previouslySelfSigned := conditions.HasWithReason(existingConditions, conditions.IssuerVerified, metav1.ConditionTrue, conditions.ReasonSelfSigned)

	defName := sc.Spec.SigningCertificateDefinition.Name
	def, err := c.signingCertDefLister.Get(defName)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get SigningCertificateDefinition %q for SigningCertificate %q: %w", defName, sc.Name, err)
	}

	var (
		issuerApply  *applypkiv1.IssuerThumbprintApplyConfiguration
		verifiedCond metav1.Condition
		resolvedCond metav1.Condition
	)

	if apierrors.IsNotFound(err) {
		switch {
		case previouslySelfSigned:
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonSelfSigned,
				Message: "signing certificate is self-signed",
			}
		case priorThumbprint != "":
			issuerApply = applypkiv1.IssuerThumbprint().WithThumbprint(priorThumbprint)
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonVerified,
				Message: fmt.Sprintf("signing certificate issuer %s verified", priorThumbprint),
			}
		default:
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionFalse,
				Reason:  conditions.ReasonDefinitionNotFound,
				Message: fmt.Sprintf("SigningCertificateDefinition %q not found", defName),
			}
		}
		resolvedCond = metav1.Condition{
			Type:    conditions.IssuerResolved,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonDefinitionNotFound,
			Message: fmt.Sprintf("SigningCertificateDefinition %q not found", defName),
		}
	} else {
		if def.Spec == nil {
			return nil
		}

		res, err := c.resolveIssuer(def, sc.Spec.Thumbprint)
		if err != nil {
			return err
		}

		// Preserve previously cryptographically verified state (self-signed or
		// intermediate issuer thumbprint) if the backing Secret or upstream
		// issuer Secret has since rotated or is absent. Self-signed signing
		// certificates must never have status.issuer set.
		if !res.verified {
			switch {
			case previouslySelfSigned:
				res = issuerVerification{verified: true, selfSigned: true}
			case priorThumbprint != "":
				res = issuerVerification{verified: true, thumbprint: priorThumbprint}
			}
		}

		switch {
		case !res.verified:
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionFalse,
				Reason:  res.reason,
				Message: res.message,
			}
			resolvedCond = metav1.Condition{
				Type:    conditions.IssuerResolved,
				Status:  metav1.ConditionFalse,
				Reason:  conditions.ReasonIssuerNotVerified,
				Message: "signing certificate issuer has not been verified",
			}
		case res.selfSigned:
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonSelfSigned,
				Message: "signing certificate is self-signed",
			}
			if def.Spec.Issuer == nil || def.Spec.Issuer.Name == "" {
				resolvedCond = metav1.Condition{
					Type:    conditions.IssuerResolved,
					Status:  metav1.ConditionTrue,
					Reason:  conditions.ReasonSelfSigned,
					Message: "self-signed signing certificate matches definition without declared issuer",
				}
			} else {
				resolvedCond = metav1.Condition{
					Type:    conditions.IssuerResolved,
					Status:  metav1.ConditionFalse,
					Reason:  conditions.ReasonIssuerMismatch,
					Message: fmt.Sprintf("signing certificate is self-signed, but SigningCertificateDefinition %q specifies issuer %q", def.Name, def.Spec.Issuer.Name),
				}
			}
		default:
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonVerified,
				Message: fmt.Sprintf("signing certificate issuer %s verified", res.thumbprint),
			}
			issuerApply = applypkiv1.IssuerThumbprint().WithThumbprint(res.thumbprint)
			if def.Spec.Issuer == nil || def.Spec.Issuer.Name == "" {
				resolvedCond = metav1.Condition{
					Type:    conditions.IssuerResolved,
					Status:  metav1.ConditionFalse,
					Reason:  conditions.ReasonIssuerUnspecified,
					Message: fmt.Sprintf("signing certificate was issued by %s, but SigningCertificateDefinition %q does not specify an issuer", res.thumbprint, def.Name),
				}
			} else if scName := c.resolveSigningCertificateName(def.Spec.Issuer.Name, res.thumbprint); scName != "" {
				issuerApply.WithSigningCertificate(
					applypkiv1.SigningCertificateReference().WithName(scName),
				)
				resolvedCond = metav1.Condition{
					Type:    conditions.IssuerResolved,
					Status:  metav1.ConditionTrue,
					Reason:  conditions.ReasonSigningCertificateFound,
					Message: fmt.Sprintf("resolved issuer to SigningCertificate %q", scName),
				}
			} else {
				resolvedCond = metav1.Condition{
					Type:    conditions.IssuerResolved,
					Status:  metav1.ConditionFalse,
					Reason:  conditions.ReasonSigningCertificateNotFound,
					Message: fmt.Sprintf("no SigningCertificate found for SigningCertificateDefinition %q with thumbprint %s", def.Spec.Issuer.Name, res.thumbprint),
				}
			}
		}
	}

	now := c.clock.Now()
	statusSpec := applypkiv1.SigningCertificateStatus().WithConditions(
		conditions.ApplyConfiguration(existingConditions, verifiedCond, now),
		conditions.ApplyConfiguration(existingConditions, resolvedCond, now),
	)
	if issuerApply != nil {
		statusSpec.WithIssuer(issuerApply)
	}
	statusApply := applypkiv1.SigningCertificate(sc.Name).WithStatus(statusSpec)

	extracted, err := applypkiv1.ExtractSigningCertificateStatus(sc, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for SigningCertificate %q: %w", sc.Name, err)
	}
	if equality.Semantic.DeepEqual(extracted, statusApply) {
		return nil
	}

	if sc.ResourceVersion != "" {
		statusApply.WithResourceVersion(sc.ResourceVersion)
	}
	if _, err := c.pkiClient.SigningCertificates().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply status on SigningCertificate %q: %w", sc.Name, err)
	}
	return nil
}

// resolveIssuer reads the Secret referenced by def.Spec.Secret; if its current
// tls.crt matches targetThumbprint, it reports whether the signer is
// self-signed or verifies the intermediate issuer from either the embedded
// certificate chain or the live upstream signer Secret referenced by
// def.Spec.Issuer.
func (c *signingCertificateController) resolveIssuer(
	def *pkiv1.SigningCertificateDefinition,
	targetThumbprint pkiv1.SHA256Digest,
) (issuerVerification, error) {
	if def.Spec == nil || def.Spec.Secret == nil || def.Spec.Secret.Namespace == "" || def.Spec.Secret.Name == "" {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("SigningCertificateDefinition %q has incomplete secret reference", def.Name),
		}, nil
	}
	if c.secretLister == nil {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("Secret %s/%s not found", def.Spec.Secret.Namespace, def.Spec.Secret.Name),
		}, nil
	}

	secret, err := c.secretLister.Secrets(def.Spec.Secret.Namespace).Get(def.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("Secret %s/%s not found", def.Spec.Secret.Namespace, def.Spec.Secret.Name),
		}, nil
	}
	if err != nil {
		return issuerVerification{}, fmt.Errorf("failed to get Secret %s/%s for SigningCertificateDefinition %q: %w", def.Spec.Secret.Namespace, def.Spec.Secret.Name, def.Name, err)
	}

	certs, ok, parseErr := certificates.FromSecret(secret)
	if parseErr != nil {
		return issuerVerification{
			reason:  conditions.ReasonInvalidCertificateData,
			message: fmt.Sprintf("failed to parse certificate from Secret %s/%s: %v", def.Spec.Secret.Namespace, def.Spec.Secret.Name, parseErr),
		}, nil
	}
	if !ok {
		return issuerVerification{
			reason:  conditions.ReasonMissingCertificateData,
			message: fmt.Sprintf("Secret %s/%s does not contain certificate data in %s", def.Spec.Secret.Namespace, def.Spec.Secret.Name, corev1.TLSCertKey),
		}, nil
	}
	if certificates.Thumbprint(certs[0]) != targetThumbprint {
		return issuerVerification{
			reason:  conditions.ReasonCertificateRotated,
			message: fmt.Sprintf("Secret %s/%s contains a different certificate thumbprint than %s", def.Spec.Secret.Namespace, def.Spec.Secret.Name, targetThumbprint),
		}, nil
	}
	if certificates.IsIssuedBy(certs[0], certs[0]) {
		return issuerVerification{verified: true, selfSigned: true}, nil
	}

	return c.verifyIssuer(def, certs)
}

func (c *signingCertificateController) verifyIssuer(
	def *pkiv1.SigningCertificateDefinition,
	certs []*x509.Certificate,
) (issuerVerification, error) {
	signer := certs[0]

	// 1. Check embedded issuer certificates in the signer Secret's tls.crt chain.
	for _, candidate := range certs[1:] {
		if certificates.IsIssuedBy(signer, candidate) {
			return issuerVerification{verified: true, thumbprint: certificates.Thumbprint(candidate)}, nil
		}
	}

	// 2. Check the live upstream signer Secret referenced by def.Spec.Issuer.
	if def.Spec == nil || def.Spec.Issuer == nil || def.Spec.Issuer.Name == "" {
		return issuerVerification{
			reason:  conditions.ReasonIssuerUnspecified,
			message: fmt.Sprintf("signing certificate is not self-signed, no issuer was found in the embedded chain, and SigningCertificateDefinition %q does not specify an issuer", def.Name),
		}, nil
	}

	issuerDefName := def.Spec.Issuer.Name
	if c.signingCertDefLister == nil {
		return issuerVerification{
			reason:  conditions.ReasonIssuerDefinitionNotFound,
			message: fmt.Sprintf("issuer SigningCertificateDefinition %q not found", issuerDefName),
		}, nil
	}

	issuerDef, err := c.signingCertDefLister.Get(issuerDefName)
	if apierrors.IsNotFound(err) {
		return issuerVerification{
			reason:  conditions.ReasonIssuerDefinitionNotFound,
			message: fmt.Sprintf("issuer SigningCertificateDefinition %q not found", issuerDefName),
		}, nil
	}
	if err != nil {
		return issuerVerification{}, fmt.Errorf("failed to get issuer SigningCertificateDefinition %q for SigningCertificateDefinition %q: %w", issuerDefName, def.Name, err)
	}
	if issuerDef.Spec == nil || issuerDef.Spec.Secret == nil || issuerDef.Spec.Secret.Namespace == "" || issuerDef.Spec.Secret.Name == "" {
		return issuerVerification{
			reason:  conditions.ReasonIssuerSecretNotFound,
			message: fmt.Sprintf("issuer SigningCertificateDefinition %q has incomplete secret reference", issuerDefName),
		}, nil
	}
	if c.secretLister == nil {
		return issuerVerification{
			reason:  conditions.ReasonIssuerSecretNotFound,
			message: fmt.Sprintf("issuer Secret %s/%s not found", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name),
		}, nil
	}

	issuerSecret, err := c.secretLister.Secrets(issuerDef.Spec.Secret.Namespace).Get(issuerDef.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return issuerVerification{
			reason:  conditions.ReasonIssuerSecretNotFound,
			message: fmt.Sprintf("issuer Secret %s/%s not found", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name),
		}, nil
	}
	if err != nil {
		return issuerVerification{}, fmt.Errorf("failed to get issuer Secret %s/%s for SigningCertificateDefinition %q: %w", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name, def.Name, err)
	}

	issuerCerts, ok, parseErr := certificates.FromSecret(issuerSecret)
	if parseErr != nil {
		return issuerVerification{
			reason:  conditions.ReasonIssuerSecretInvalidCertificateData,
			message: fmt.Sprintf("failed to parse certificate from issuer Secret %s/%s: %v", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name, parseErr),
		}, nil
	}
	if !ok {
		return issuerVerification{
			reason:  conditions.ReasonIssuerSecretMissingCertificateData,
			message: fmt.Sprintf("issuer Secret %s/%s does not contain certificate data in %s", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name, corev1.TLSCertKey),
		}, nil
	}
	for _, issuerCert := range issuerCerts {
		if certificates.IsIssuedBy(signer, issuerCert) {
			return issuerVerification{verified: true, thumbprint: certificates.Thumbprint(issuerCert)}, nil
		}
	}

	return issuerVerification{
		reason:  conditions.ReasonSignatureVerificationFailed,
		message: fmt.Sprintf("signing certificate signature could not be verified against embedded chain or issuer Secret %s/%s", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name),
	}, nil
}

func (c *signingCertificateController) resolveSigningCertificateName(issuerDefName string, issuerThumbprint pkiv1.SHA256Digest) string {
	if issuerDefName == "" {
		return ""
	}
	candidates, err := c.signingCertsByDef.Get(issuerDefName)
	if err != nil {
		return ""
	}
	// TODO: limit "{definition}-{ordinal}" name construction to the definition
	// controllers that create these instances and add a validated spec.ordinal
	// field that consumers can use for ordering without parsing metadata.name.
	if match, _ := ordinal.FindLatestMatching(issuerDefName, candidates, func(candidate *pkiv1.SigningCertificate) bool {
		return candidate.Spec != nil && candidate.Spec.Thumbprint == issuerThumbprint
	}); match != nil {
		return match.Name
	}
	return ""
}
