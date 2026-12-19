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
	ControllerName = "leaf-certificate-controller"
)

// leafCertificateController reconciles status.issuer on LeafCertificate
// objects. Its workqueue is keyed by individual LeafCertificate metadata.name.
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
}

// NewLeafCertificateController constructs a library-go controller that
// reconciles status.issuer on LeafCertificate objects, keyed by LeafCertificate
// name.
func NewLeafCertificateController(
	instanceName string,
	leafCertDefInformer pkiv1informers.LeafCertificateDefinitionInformer,
	leafCertInformer pkiv1informers.LeafCertificateInformer,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	secretInformer factory.Informer,
	secretLister corev1listers.SecretLister,
	pkiClient pkiv1client.PkiV1Interface,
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

	defName := lc.Spec.LeafCertificateDefinition.Name
	def, err := c.leafCertDefLister.Get(defName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get LeafCertificateDefinition %q for LeafCertificate %q: %w", defName, lc.Name, err)
	}
	if def.Spec == nil {
		return nil
	}

	issuerTP, err := c.resolveIssuerThumbprint(def, lc.Spec.Thumbprint)
	if err != nil {
		return err
	}
	// Preserve a previously-verified issuer thumbprint if the
	// backing Secret or signer Secret has since rotated or is
	// absent.
	if issuerTP == "" && lc.Status != nil && lc.Status.Issuer != nil {
		issuerTP = lc.Status.Issuer.Thumbprint
	}

	statusApply := applypkiv1.LeafCertificate(lc.Name)
	if issuerTP != "" {
		signerDefName := ""
		if def.Spec.SigningCertificateDefinition != nil {
			signerDefName = def.Spec.SigningCertificateDefinition.Name
		}
		issuerApply := applypkiv1.IssuerThumbprint().WithThumbprint(issuerTP)
		if scName := c.resolveSigningCertificateName(signerDefName, issuerTP); scName != "" {
			issuerApply.WithSigningCertificate(
				applypkiv1.SigningCertificateReference().WithName(scName),
			)
		}
		statusApply.WithStatus(
			applypkiv1.LeafCertificateStatus().
				WithIssuer(issuerApply),
		)
	}

	extracted, err := applypkiv1.ExtractLeafCertificateStatus(lc, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for LeafCertificate %q: %w", lc.Name, err)
	}
	if equality.Semantic.DeepEqual(extracted, statusApply) {
		return nil
	}

	statusApply.WithResourceVersion(lc.ResourceVersion)
	if _, err := c.pkiClient.LeafCertificates().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply status.issuer on LeafCertificate %q: %w", lc.Name, err)
	}
	syncCtx.Recorder().Eventf("LeafCertificateStatusApplied", "Applied status.issuer on LeafCertificate %q (issuerThumbprint=%s)", lc.Name, issuerTP)
	return nil
}

// resolveIssuerThumbprint reads the leaf Secret referenced by def.Spec.Secret;
// if its current tls.crt matches leafThumbprint, it cryptographically verifies
// the issuer from either the embedded certificate chain or the live signer
// Secret referenced by def.Spec.SigningCertificateDefinition.
func (c *leafCertificateController) resolveIssuerThumbprint(
	def *pkiv1.LeafCertificateDefinition,
	leafThumbprint pkiv1.SHA256Digest,
) (pkiv1.SHA256Digest, error) {
	if def.Spec == nil || def.Spec.Secret == nil || def.Spec.Secret.Namespace == "" || def.Spec.Secret.Name == "" {
		return "", nil
	}
	if c.secretLister == nil {
		return "", nil
	}

	leafSecret, err := c.secretLister.Secrets(def.Spec.Secret.Namespace).Get(def.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get leaf Secret %s/%s for LeafCertificateDefinition %q: %w", def.Spec.Secret.Namespace, def.Spec.Secret.Name, def.Name, err)
	}

	certs, ok, parseErr := certificates.FromSecret(leafSecret)
	if parseErr != nil || !ok {
		return "", nil
	}
	if certificates.Thumbprint(certs[0]) != leafThumbprint {
		return "", nil
	}

	return c.verifyIssuer(def, certs)
}

func (c *leafCertificateController) verifyIssuer(
	def *pkiv1.LeafCertificateDefinition,
	certs []*x509.Certificate,
) (pkiv1.SHA256Digest, error) {
	leaf := certs[0]

	// 1. Check embedded issuer certificates in the leaf Secret's tls.crt chain.
	for _, candidate := range certs[1:] {
		if certificates.IsIssuedBy(leaf, candidate) {
			return certificates.Thumbprint(candidate), nil
		}
	}

	// 2. Check the live signer Secret referenced by def.Spec.SigningCertificateDefinition.
	if def.Spec == nil || def.Spec.SigningCertificateDefinition == nil || def.Spec.SigningCertificateDefinition.Name == "" {
		return "", nil
	}
	if c.signingCertDefLister == nil || c.secretLister == nil {
		return "", nil
	}

	signerDefName := def.Spec.SigningCertificateDefinition.Name
	signerDef, err := c.signingCertDefLister.Get(signerDefName)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get SigningCertificateDefinition %q for LeafCertificateDefinition %q: %w", signerDefName, def.Name, err)
	}
	if signerDef.Spec == nil || signerDef.Spec.Secret == nil || signerDef.Spec.Secret.Namespace == "" || signerDef.Spec.Secret.Name == "" {
		return "", nil
	}

	signerSecret, err := c.secretLister.Secrets(signerDef.Spec.Secret.Namespace).Get(signerDef.Spec.Secret.Name)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get signer Secret %s/%s for LeafCertificateDefinition %q: %w", signerDef.Spec.Secret.Namespace, signerDef.Spec.Secret.Name, def.Name, err)
	}

	signerCerts, ok, parseErr := certificates.FromSecret(signerSecret)
	if parseErr != nil || !ok {
		return "", nil
	}
	for _, signerCert := range signerCerts {
		if certificates.IsIssuedBy(leaf, signerCert) {
			return certificates.Thumbprint(signerCert), nil
		}
	}

	return "", nil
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
