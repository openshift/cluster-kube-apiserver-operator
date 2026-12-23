package leafcertificate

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
	ControllerName = "leaf-certificate-controller"
)

// leafCertificateController reconciles status.issuer and status.conditions on
// LeafCertificate objects. Its workqueue is keyed by individual LeafCertificate
// metadata.name.
type leafCertificateController struct {
	leafCertDefLister    pkiv1listers.LeafCertificateDefinitionLister
	leafCertLister       pkiv1listers.LeafCertificateLister
	signingCertDefLister pkiv1listers.SigningCertificateDefinitionLister
	leafCertsByDef       index.Index[string, *pkiv1.LeafCertificate]
	signingCertsByDef    index.Index[string, *pkiv1.SigningCertificate]
	leafDefsBySignerDef  index.Index[string, *pkiv1.LeafCertificateDefinition]
	leafDefsBySecret     index.Index[types.NamespacedName, *pkiv1.LeafCertificateDefinition]
	signerDefsBySecret   index.Index[types.NamespacedName, *pkiv1.SigningCertificateDefinition]
	secretLister         corev1listers.SecretLister
	pkiClient            pkiv1client.PkiV1Interface
	clock                clock.PassiveClock
}

// NewLeafCertificateController constructs a library-go controller that
// reconciles status.issuer and status.conditions on LeafCertificate objects,
// keyed by LeafCertificate name.
func NewLeafCertificateController(
	instanceName string,
	leafCertDefInformer pkiv1informers.LeafCertificateDefinitionInformer,
	leafCertInformer pkiv1informers.LeafCertificateInformer,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	secretInformer factory.Informer,
	secretLister corev1listers.SecretLister,
	pkiClient pkiv1client.PkiV1Interface,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (factory.Controller, error) {
	leafCertsByDef, err := index.LeafCertificatesByDefinition(leafCertInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register LeafCertificate definition index: %w", err)
	}
	signingCertsByDef, err := index.SigningCertificatesByDefinition(signingCertInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificate definition index: %w", err)
	}
	leafDefsBySignerDef, err := index.LeafCertificateDefinitionsBySigningCertDef(leafCertDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register LeafCertificateDefinition signing-cert index: %w", err)
	}
	leafDefsBySecret, err := index.LeafCertificateDefinitionsBySecret(leafCertDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register LeafCertificateDefinition secret index: %w", err)
	}
	signerDefsBySecret, err := index.SigningCertificateDefinitionsBySecret(signingCertDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificateDefinition secret index: %w", err)
	}

	c := &leafCertificateController{
		leafCertDefLister:    leafCertDefInformer.Lister(),
		leafCertLister:       leafCertInformer.Lister(),
		signingCertDefLister: signingCertDefInformer.Lister(),
		leafCertsByDef:       leafCertsByDef,
		signingCertsByDef:    signingCertsByDef,
		leafDefsBySignerDef:  leafDefsBySignerDef,
		leafDefsBySecret:     leafDefsBySecret,
		signerDefsBySecret:   signerDefsBySecret,
		secretLister:         secretLister,
		pkiClient:            pkiClient,
		clock:                clk,
	}

	controllerInstanceName := factory.ControllerInstanceName(instanceName, ControllerName)
	controllerRecorder := eventRecorder.WithComponentSuffix(ControllerName)

	return factory.New().
		WithInformersQueueKeysFunc(
			c.queueKeysForLeafCertificate,
			leafCertInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForLeafCertificateDefinition,
			leafCertDefInformer.Informer(),
		).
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

func (c *leafCertificateController) queueKeysForLeafCertificate(obj runtime.Object) []string {
	lc, ok := obj.(*pkiv1.LeafCertificate)
	if !ok || lc.Spec == nil || lc.Spec.LeafCertificateDefinition == nil || lc.Spec.LeafCertificateDefinition.Name == "" {
		return nil
	}
	return []string{lc.Name}
}

func (c *leafCertificateController) queueKeysForLeafCertificateDefinition(obj runtime.Object) []string {
	def, ok := obj.(*pkiv1.LeafCertificateDefinition)
	if !ok {
		return nil
	}
	keys := sets.New[string]()
	c.insertLeafNamesForDefinition(keys, def.Name)
	return sets.List(keys)
}

func (c *leafCertificateController) queueKeysForSigningCertificate(obj runtime.Object) []string {
	sc, ok := obj.(*pkiv1.SigningCertificate)
	if !ok || sc.Spec == nil || sc.Spec.SigningCertificateDefinition == nil {
		return nil
	}
	return c.leafNamesForSignerDef(sc.Spec.SigningCertificateDefinition.Name)
}

func (c *leafCertificateController) queueKeysForSigningCertificateDefinition(obj runtime.Object) []string {
	def, ok := obj.(*pkiv1.SigningCertificateDefinition)
	if !ok {
		return nil
	}
	return c.leafNamesForSignerDef(def.Name)
}

func (c *leafCertificateController) queueKeysForSecret(obj runtime.Object) []string {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}
	secretKey := types.NamespacedName{Namespace: secret.Namespace, Name: secret.Name}
	keys := sets.New[string]()
	if leafDefs, err := c.leafDefsBySecret.Get(secretKey); err == nil {
		for _, def := range leafDefs {
			c.insertLeafNamesForDefinition(keys, def.Name)
		}
	}
	if signerDefs, err := c.signerDefsBySecret.Get(secretKey); err == nil {
		for _, signerDef := range signerDefs {
			c.insertLeafNamesForSignerDef(keys, signerDef.Name)
		}
	}
	return sets.List(keys)
}

func (c *leafCertificateController) leafNamesForSignerDef(signerDefName string) []string {
	keys := sets.New[string]()
	c.insertLeafNamesForSignerDef(keys, signerDefName)
	return sets.List(keys)
}

func (c *leafCertificateController) insertLeafNamesForSignerDef(keys sets.Set[string], signerDefName string) {
	defs, err := c.leafDefsBySignerDef.Get(signerDefName)
	if err != nil {
		return
	}
	for _, def := range defs {
		c.insertLeafNamesForDefinition(keys, def.Name)
	}
}

func (c *leafCertificateController) insertLeafNamesForDefinition(keys sets.Set[string], defName string) {
	certs, err := c.leafCertsByDef.Get(defName)
	if err != nil {
		return
	}
	for _, lc := range certs {
		keys.Insert(lc.Name)
	}
}

type issuerVerification struct {
	verified   bool
	thumbprint pkiv1.SHA256Digest
	reason     string
	message    string
}

func (c *leafCertificateController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	leafName := syncCtx.QueueKey()

	lc, err := c.leafCertLister.Get(leafName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get LeafCertificate %q: %w", leafName, err)
	}
	if lc.Spec == nil || lc.Spec.LeafCertificateDefinition == nil || lc.Spec.LeafCertificateDefinition.Name == "" {
		return nil
	}

	var existingConditions []metav1.Condition
	var priorThumbprint pkiv1.SHA256Digest
	if lc.Status != nil {
		existingConditions = lc.Status.Conditions
		if lc.Status.Issuer != nil {
			priorThumbprint = lc.Status.Issuer.Thumbprint
		}
	}

	defName := lc.Spec.LeafCertificateDefinition.Name
	def, err := c.leafCertDefLister.Get(defName)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get LeafCertificateDefinition %q for LeafCertificate %q: %w", defName, lc.Name, err)
	}

	var (
		issuerApply  *applypkiv1.IssuerThumbprintApplyConfiguration
		verifiedCond metav1.Condition
		resolvedCond metav1.Condition
	)

	if apierrors.IsNotFound(err) {
		if priorThumbprint != "" {
			issuerApply = applypkiv1.IssuerThumbprint().WithThumbprint(priorThumbprint)
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonVerified,
				Message: fmt.Sprintf("leaf certificate issuer %s verified", priorThumbprint),
			}
		} else {
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionFalse,
				Reason:  conditions.ReasonDefinitionNotFound,
				Message: fmt.Sprintf("LeafCertificateDefinition %q not found", defName),
			}
		}
		resolvedCond = metav1.Condition{
			Type:    conditions.IssuerResolved,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonDefinitionNotFound,
			Message: fmt.Sprintf("LeafCertificateDefinition %q not found", defName),
		}
	} else {
		if def.Spec == nil {
			return nil
		}

		res, err := c.resolveIssuer(def, lc.Spec.Thumbprint)
		if err != nil {
			return err
		}

		// Preserve a previously-verified issuer thumbprint if the backing Secret
		// or signer Secret has since rotated or is absent.
		if !res.verified && priorThumbprint != "" {
			res = issuerVerification{verified: true, thumbprint: priorThumbprint}
		}

		if !res.verified {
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
				Message: "leaf certificate issuer has not been verified",
			}
		} else {
			verifiedCond = metav1.Condition{
				Type:    conditions.IssuerVerified,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonVerified,
				Message: fmt.Sprintf("leaf certificate issuer %s verified", res.thumbprint),
			}
			issuerApply = applypkiv1.IssuerThumbprint().WithThumbprint(res.thumbprint)
			signerDefName := ""
			if def.Spec.SigningCertificateDefinition != nil {
				signerDefName = def.Spec.SigningCertificateDefinition.Name
			}
			if scName := c.resolveSigningCertificateName(signerDefName, res.thumbprint); scName != "" {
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
					Message: fmt.Sprintf("no SigningCertificate found for SigningCertificateDefinition %q with thumbprint %s", signerDefName, res.thumbprint),
				}
			}
		}
	}

	now := c.clock.Now()
	statusSpec := applypkiv1.LeafCertificateStatus().WithConditions(
		conditions.ApplyConfiguration(existingConditions, verifiedCond, now),
		conditions.ApplyConfiguration(existingConditions, resolvedCond, now),
	)
	if issuerApply != nil {
		statusSpec.WithIssuer(issuerApply)
	}
	statusApply := applypkiv1.LeafCertificate(lc.Name).WithStatus(statusSpec)

	extracted, err := applypkiv1.ExtractLeafCertificateStatus(lc, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for LeafCertificate %q: %w", lc.Name, err)
	}
	if equality.Semantic.DeepEqual(extracted, statusApply) {
		return nil
	}

	if lc.ResourceVersion != "" {
		statusApply.WithResourceVersion(lc.ResourceVersion)
	}
	if _, err := c.pkiClient.LeafCertificates().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply status on LeafCertificate %q: %w", lc.Name, err)
	}
	return nil
}

// resolveIssuer reads the leaf Secret referenced by def.Spec.Secret; if its
// current tls.crt matches leafThumbprint, it cryptographically verifies the
// issuer from either the embedded certificate chain or the live signer Secret
// referenced by def.Spec.SigningCertificateDefinition.
func (c *leafCertificateController) resolveIssuer(
	def *pkiv1.LeafCertificateDefinition,
	leafThumbprint pkiv1.SHA256Digest,
) (issuerVerification, error) {
	if def.Spec == nil || def.Spec.Secret == nil || def.Spec.Secret.Namespace == "" || def.Spec.Secret.Name == "" {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("LeafCertificateDefinition %q has incomplete secret reference", def.Name),
		}, nil
	}
	if c.secretLister == nil {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("Secret %s/%s not found", def.Spec.Secret.Namespace, def.Spec.Secret.Name),
		}, nil
	}

	leafSecret, err := c.secretLister.Secrets(def.Spec.Secret.Namespace).Get(def.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return issuerVerification{
			reason:  conditions.ReasonSecretNotFound,
			message: fmt.Sprintf("Secret %s/%s not found", def.Spec.Secret.Namespace, def.Spec.Secret.Name),
		}, nil
	}
	if err != nil {
		return issuerVerification{}, fmt.Errorf("failed to get leaf Secret %s/%s for LeafCertificateDefinition %q: %w", def.Spec.Secret.Namespace, def.Spec.Secret.Name, def.Name, err)
	}

	certs, ok, parseErr := certificates.FromSecret(leafSecret)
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
	if certificates.Thumbprint(certs[0]) != leafThumbprint {
		return issuerVerification{
			reason:  conditions.ReasonCertificateRotated,
			message: fmt.Sprintf("Secret %s/%s contains a different certificate thumbprint than %s", def.Spec.Secret.Namespace, def.Spec.Secret.Name, leafThumbprint),
		}, nil
	}

	return c.verifyIssuer(def, certs)
}

func (c *leafCertificateController) verifyIssuer(
	def *pkiv1.LeafCertificateDefinition,
	certs []*x509.Certificate,
) (issuerVerification, error) {
	leaf := certs[0]

	// 1. Check embedded issuer certificates in the leaf Secret's tls.crt chain.
	for _, candidate := range certs[1:] {
		if certificates.IsIssuedBy(leaf, candidate) {
			return issuerVerification{verified: true, thumbprint: certificates.Thumbprint(candidate)}, nil
		}
	}

	// 2. Check the live signer Secret referenced by def.Spec.SigningCertificateDefinition.
	failure := issuerVerification{}
	if def.Spec == nil || def.Spec.SigningCertificateDefinition == nil || def.Spec.SigningCertificateDefinition.Name == "" {
		failure = issuerVerification{
			reason:  conditions.ReasonSignerDefinitionNotFound,
			message: fmt.Sprintf("LeafCertificateDefinition %q does not specify a signingCertificateDefinition", def.Name),
		}
	} else {
		signerDefName := def.Spec.SigningCertificateDefinition.Name
		if c.signingCertDefLister == nil {
			failure = issuerVerification{
				reason:  conditions.ReasonSignerDefinitionNotFound,
				message: fmt.Sprintf("signer SigningCertificateDefinition %q not found", signerDefName),
			}
		} else {
			signerDef, err := c.signingCertDefLister.Get(signerDefName)
			switch {
			case apierrors.IsNotFound(err):
				failure = issuerVerification{
					reason:  conditions.ReasonSignerDefinitionNotFound,
					message: fmt.Sprintf("signer SigningCertificateDefinition %q not found", signerDefName),
				}
			case err != nil:
				return issuerVerification{}, fmt.Errorf("failed to get SigningCertificateDefinition %q for LeafCertificateDefinition %q: %w", signerDefName, def.Name, err)
			case signerDef.Spec == nil || signerDef.Spec.Secret == nil || signerDef.Spec.Secret.Namespace == "" || signerDef.Spec.Secret.Name == "":
				failure = issuerVerification{
					reason:  conditions.ReasonSignerSecretNotFound,
					message: fmt.Sprintf("signer SigningCertificateDefinition %q has incomplete secret reference", signerDefName),
				}
			case c.secretLister == nil:
				failure = issuerVerification{
					reason:  conditions.ReasonSignerSecretNotFound,
					message: fmt.Sprintf("signer Secret %s/%s not found", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name),
				}
			default:
				signerSecret, err := c.secretLister.Secrets(signerDef.Spec.Secret.Namespace).Get(signerDef.Spec.Secret.Name)
				switch {
				case apierrors.IsNotFound(err):
					failure = issuerVerification{
						reason:  conditions.ReasonSignerSecretNotFound,
						message: fmt.Sprintf("signer Secret %s/%s not found", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name),
					}
				case err != nil:
					return issuerVerification{}, fmt.Errorf("failed to get signer Secret %s/%s for LeafCertificateDefinition %q: %w", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name, def.Name, err)
				default:
					signerCerts, ok, parseErr := certificates.FromSecret(signerSecret)
					switch {
					case parseErr != nil:
						failure = issuerVerification{
							reason:  conditions.ReasonSignerSecretInvalidCertificateData,
							message: fmt.Sprintf("failed to parse certificate from signer Secret %s/%s: %v", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name, parseErr),
						}
					case !ok:
						failure = issuerVerification{
							reason:  conditions.ReasonSignerSecretMissingCertificateData,
							message: fmt.Sprintf("signer Secret %s/%s does not contain certificate data in %s", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name, corev1.TLSCertKey),
						}
					default:
						for _, signerCert := range signerCerts {
							if certificates.IsIssuedBy(leaf, signerCert) {
								return issuerVerification{verified: true, thumbprint: certificates.Thumbprint(signerCert)}, nil
							}
						}
						failure = issuerVerification{
							reason:  conditions.ReasonSignatureVerificationFailed,
							message: fmt.Sprintf("leaf certificate signature could not be verified against embedded chain or signer Secret %s/%s", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name),
						}
					}
				}
			}
		}
	}

	if certificates.IsIssuedBy(leaf, leaf) {
		return issuerVerification{
			reason:  conditions.ReasonSelfSigned,
			message: "leaf certificate is self-signed",
		}, nil
	}
	return failure, nil
}

func (c *leafCertificateController) resolveSigningCertificateName(signerDefName string, issuerThumbprint pkiv1.SHA256Digest) string {
	if signerDefName == "" {
		return ""
	}
	candidates, err := c.signingCertsByDef.Get(signerDefName)
	if err != nil {
		return ""
	}
	// TODO: limit "{definition}-{ordinal}" name construction to the definition
	// controllers that create these instances and add a validated spec.ordinal
	// field that consumers can use for ordering without parsing metadata.name.
	if match, _ := ordinal.FindLatestMatching(signerDefName, candidates, func(candidate *pkiv1.SigningCertificate) bool {
		return candidate.Spec != nil && candidate.Spec.Thumbprint == issuerThumbprint
	}); match != nil {
		return match.Name
	}
	return ""
}
