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

	pkiv1 "github.com/openshift/api/pki/v1"
	applypkiv1 "github.com/openshift/client-go/pki/applyconfigurations/pki/v1"
	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	pkiv1informers "github.com/openshift/client-go/pki/informers/externalversions/pki/v1"
	pkiv1listers "github.com/openshift/client-go/pki/listers/pki/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/certificates"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/ordinal"
)

const (
	// ControllerName is the library-go controller name and SSA field manager.
	ControllerName = "signing-certificate-controller"
)

// signingCertificateController reconciles status.issuer on SigningCertificate
// objects (leaving self-signed signing certificates with status.issuer unset).
// Its workqueue is keyed by individual SigningCertificate metadata.name.
type signingCertificateController struct {
	signingCertDefLister pkiv1listers.SigningCertificateDefinitionLister
	signingCertLister    pkiv1listers.SigningCertificateLister
	signingCertsByDef    index.Index[string, *pkiv1.SigningCertificate]
	defsByIssuer         index.Index[string, *pkiv1.SigningCertificateDefinition]
	defsBySecret         index.Index[types.NamespacedName, *pkiv1.SigningCertificateDefinition]
	secretLister         corev1listers.SecretLister
	pkiClient            pkiv1client.PkiV1Interface
}

// NewSigningCertificateController constructs a library-go controller that
// reconciles status.issuer on SigningCertificate objects, keyed by
// SigningCertificate name.
func NewSigningCertificateController(
	instanceName string,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	secretInformer factory.Informer,
	secretLister corev1listers.SecretLister,
	pkiClient pkiv1client.PkiV1Interface,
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

	defName := sc.Spec.SigningCertificateDefinition.Name
	def, err := c.signingCertDefLister.Get(defName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get SigningCertificateDefinition %q for SigningCertificate %q: %w", defName, sc.Name, err)
	}
	if def.Spec == nil {
		return nil
	}

	issuerTP, selfSigned, err := c.resolveIssuerThumbprint(def, sc.Spec.Thumbprint)
	if err != nil {
		return err
	}
	// Preserve a previously cryptographically verified issuer thumbprint if the
	// backing Secret or upstream issuer Secret has since rotated or is absent.
	// Self-signed signing certificates must never have status.issuer set.
	if !selfSigned && issuerTP == "" && sc.Status != nil && sc.Status.Issuer != nil {
		issuerTP = sc.Status.Issuer.Thumbprint
	}

	statusApply := applypkiv1.SigningCertificate(sc.Name)
	if issuerTP != "" {
		issuerDefName := ""
		if def.Spec.Issuer != nil {
			issuerDefName = def.Spec.Issuer.Name
		}
		issuerApply := applypkiv1.IssuerThumbprint().WithThumbprint(issuerTP)
		if scName := c.resolveSigningCertificateName(issuerDefName, issuerTP); scName != "" {
			issuerApply.WithSigningCertificate(
				applypkiv1.SigningCertificateReference().WithName(scName),
			)
		}
		statusApply.WithStatus(
			applypkiv1.SigningCertificateStatus().
				WithIssuer(issuerApply),
		)
	}

	extracted, err := applypkiv1.ExtractSigningCertificateStatus(sc, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for SigningCertificate %q: %w", sc.Name, err)
	}
	if equality.Semantic.DeepEqual(extracted, statusApply) {
		return nil
	}

	statusApply.WithResourceVersion(sc.ResourceVersion)
	if _, err := c.pkiClient.SigningCertificates().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply status.issuer on SigningCertificate %q: %w", sc.Name, err)
	}
	syncCtx.Recorder().Eventf("SigningCertificateStatusApplied", "Applied status.issuer on SigningCertificate %q (issuerThumbprint=%s)", sc.Name, issuerTP)
	return nil
}

// resolveIssuerThumbprint reads the Secret referenced by def.Spec.Secret; if
// its current tls.crt matches certThumbprint, it reports whether the signer is
// self-signed (selfSigned=true, issuerTP="") or verifies the intermediate
// issuer from either the embedded certificate chain or the live upstream signer
// Secret referenced by def.Spec.Issuer.
func (c *signingCertificateController) resolveIssuerThumbprint(
	def *pkiv1.SigningCertificateDefinition,
	targetThumbprint pkiv1.SHA256Digest,
) (pkiv1.SHA256Digest, bool, error) {
	if def.Spec == nil || def.Spec.Secret == nil || def.Spec.Secret.Namespace == "" || def.Spec.Secret.Name == "" {
		return "", false, nil
	}
	if c.secretLister == nil {
		return "", false, nil
	}

	secret, err := c.secretLister.Secrets(def.Spec.Secret.Namespace).Get(def.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get Secret %s/%s for SigningCertificateDefinition %q: %w", def.Spec.Secret.Namespace, def.Spec.Secret.Name, def.Name, err)
	}

	certs, ok, parseErr := certificates.FromSecret(secret)
	if parseErr != nil || !ok {
		return "", false, nil
	}
	if certificates.Thumbprint(certs[0]) != targetThumbprint {
		return "", false, nil
	}
	if certificates.IsIssuedBy(certs[0], certs[0]) {
		// Issuer is blank for self-signed certificates per
		// the API definition.

		// TODO: Do clients need to be able to distinguish
		// between "issuer is blank because it's self-signed"
		// and "issuer is blank because it hasn't been
		// verified yet"?
		return "", true, nil
	}

	issuerTP, err := c.verifyIssuer(def, certs)
	return issuerTP, false, err
}

func (c *signingCertificateController) verifyIssuer(
	def *pkiv1.SigningCertificateDefinition,
	certs []*x509.Certificate,
) (pkiv1.SHA256Digest, error) {
	signer := certs[0]

	// 1. Check embedded issuer certificates in the signer Secret's tls.crt chain.
	for _, candidate := range certs[1:] {
		if certificates.IsIssuedBy(signer, candidate) {
			return certificates.Thumbprint(candidate), nil
		}
	}

	// 2. Check the live upstream signer Secret referenced by def.Spec.Issuer.
	if def.Spec == nil || def.Spec.Issuer == nil || def.Spec.Issuer.Name == "" {
		return "", nil
	}
	if c.signingCertDefLister == nil || c.secretLister == nil {
		return "", nil
	}

	issuerDefName := def.Spec.Issuer.Name
	issuerDef, err := c.signingCertDefLister.Get(issuerDefName)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get issuer SigningCertificateDefinition %q for SigningCertificateDefinition %q: %w", issuerDefName, def.Name, err)
	}
	if issuerDef.Spec == nil || issuerDef.Spec.Secret == nil || issuerDef.Spec.Secret.Namespace == "" || issuerDef.Spec.Secret.Name == "" {
		return "", nil
	}

	issuerSecret, err := c.secretLister.Secrets(issuerDef.Spec.Secret.Namespace).Get(issuerDef.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get issuer Secret %s/%s for SigningCertificateDefinition %q: %w", issuerDef.Spec.Secret.Namespace, issuerDef.Spec.Secret.Name, def.Name, err)
	}

	issuerCerts, ok, parseErr := certificates.FromSecret(issuerSecret)
	if parseErr != nil || !ok {
		return "", nil
	}
	for _, issuerCert := range issuerCerts {
		if certificates.IsIssuedBy(signer, issuerCert) {
			return certificates.Thumbprint(issuerCert), nil
		}
	}

	return "", nil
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
