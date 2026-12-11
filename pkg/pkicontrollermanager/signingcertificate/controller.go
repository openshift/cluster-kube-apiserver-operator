package signingcertificate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corev1informers "k8s.io/client-go/informers/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/cert"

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
	ControllerName = "signing-certificate-controller"
)

// signingCertificateController observes Secrets referenced by
// SigningCertificateDefinition resources and creates a new immutable
// SigningCertificate whenever no SigningCertificate exists yet or the Secret's
// certificate thumbprint differs from the latest SigningCertificate.
type signingCertificateController struct {
	signingCertDefLister pkiv1listers.SigningCertificateDefinitionLister
	signingCertLister    pkiv1listers.SigningCertificateLister
	secretLister         corev1listers.SecretLister
	pkiClient            pkiv1client.PkiV1Interface
}

// NewSigningCertificateController constructs a conventional library-go
// controller that snapshots signing certificate Secrets referenced by
// SigningCertificateDefinitions into SigningCertificate resources.
func NewSigningCertificateController(
	instanceName string,
	signingCertDefInformer pkiv1informers.SigningCertificateDefinitionInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	secretInformer corev1informers.SecretInformer,
	pkiClient pkiv1client.PkiV1Interface,
	eventRecorder events.Recorder,
) factory.Controller {
	c := &signingCertificateController{
		signingCertDefLister: signingCertDefInformer.Lister(),
		signingCertLister:    signingCertInformer.Lister(),
		secretLister:         secretInformer.Lister(),
		pkiClient:            pkiClient,
	}

	return factory.New().
		WithInformers(
			signingCertDefInformer.Informer(),
			signingCertInformer.Informer(),
			secretInformer.Informer(),
		).
		WithSync(c.sync).
		ResyncEvery(10*time.Minute).
		WithControllerInstanceName(factory.ControllerInstanceName(instanceName, ControllerName)).
		ToController(ControllerName, eventRecorder.WithComponentSuffix(ControllerName))
}

func (c *signingCertificateController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	defs, err := c.signingCertDefLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list SigningCertificateDefinitions: %w", err)
	}
	slices.SortFunc(defs, func(a, b *pkiv1.SigningCertificateDefinition) int {
		return strings.Compare(a.Name, b.Name)
	})

	allSigningCerts, err := c.signingCertLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list SigningCertificates: %w", err)
	}

	var errs []error
	for _, def := range defs {
		if err := c.syncDefinition(ctx, syncCtx, def, allSigningCerts); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *signingCertificateController) syncDefinition(
	ctx context.Context,
	syncCtx factory.SyncContext,
	def *pkiv1.SigningCertificateDefinition,
	allSigningCerts []*pkiv1.SigningCertificate,
) error {
	secretRef := def.Spec.Secret
	if secretRef.Namespace == "" || secretRef.Name == "" {
		return fmt.Errorf("SigningCertificateDefinition %q has incomplete secret reference %s/%s", def.Name, secretRef.Namespace, secretRef.Name)
	}

	latest, latestOrdinal := findLatestSigningCertificate(def.Name, allSigningCerts)

	secret, err := c.secretLister.Secrets(secretRef.Namespace).Get(secretRef.Name)
	if apierrors.IsNotFound(err) {
		return c.ensureNextOrdinalAbove(ctx, def, latest, latestOrdinal)
	}
	if err != nil {
		return fmt.Errorf("failed to get Secret %s/%s for SigningCertificateDefinition %q: %w", secretRef.Namespace, secretRef.Name, def.Name, err)
	}

	thumbprint, ok, err := certThumbprintFromSecret(secret)
	if err != nil {
		return fmt.Errorf("failed to parse certificate from Secret %s/%s for SigningCertificateDefinition %q: %w", secretRef.Namespace, secretRef.Name, def.Name, err)
	}
	if !ok {
		return c.ensureNextOrdinalAbove(ctx, def, latest, latestOrdinal)
	}

	if latest != nil && latest.Spec.Thumbprint == thumbprint {
		return c.ensureNextOrdinalAbove(ctx, def, latest, latestOrdinal)
	}

	ordinal := def.Status.NextSigningCertOrdinal
	if latest != nil && ordinal <= latestOrdinal {
		ordinal = latestOrdinal + 1
	}
	certName := fmt.Sprintf("%s-%d", def.Name, ordinal)
	newCert := &pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{
			Name: certName,
		},
		Spec: pkiv1.SigningCertificateSpec{
			SigningCertificateDefinition: pkiv1.SigningCertificateDefinitionReference{
				Name: def.Name,
			},
			Thumbprint: thumbprint,
		},
	}

	_, createErr := c.pkiClient.SigningCertificates().Create(ctx, newCert, metav1.CreateOptions{})
	if createErr != nil && !apierrors.IsAlreadyExists(createErr) {
		return fmt.Errorf("failed to create SigningCertificate %q: %w", certName, createErr)
	}

	if err := c.applyNextOrdinal(ctx, def.Name, ordinal+1); err != nil {
		return err
	}

	if createErr != nil {
		// SigningCertificate already existed; return error after advancing
		// nextSigningCertOrdinal so the workqueue retries with the next ordinal.
		return fmt.Errorf("SigningCertificate %q already exists; advanced nextSigningCertOrdinal to %d: %w", certName, ordinal+1, createErr)
	}

	syncCtx.Recorder().Eventf("SigningCertificateCreated", "Created SigningCertificate %q for Secret %s/%s (thumbprint=%s)", certName, secretRef.Namespace, secretRef.Name, thumbprint)
	return nil
}

func (c *signingCertificateController) ensureNextOrdinalAbove(
	ctx context.Context,
	def *pkiv1.SigningCertificateDefinition,
	latest *pkiv1.SigningCertificate,
	latestOrdinal int64,
) error {
	if latest == nil || def.Status.NextSigningCertOrdinal > latestOrdinal {
		return nil
	}
	return c.applyNextOrdinal(ctx, def.Name, latestOrdinal+1)
}

func (c *signingCertificateController) applyNextOrdinal(ctx context.Context, defName string, nextOrdinal int64) error {
	statusApply := applypkiv1.SigningCertificateDefinition(defName).
		WithStatus(
			applypkiv1.SigningCertificateDefinitionStatus().
				WithNextSigningCertOrdinal(nextOrdinal),
		)
	if _, err := c.pkiClient.SigningCertificateDefinitions().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to update status.nextSigningCertOrdinal on SigningCertificateDefinition %q: %w", defName, err)
	}
	return nil
}

// certThumbprintFromSecret parses the PEM certificate stored under tls.crt in
// secret and returns the lowercase 64-char hex SHA-256 digest of its DER bytes.
// Returns ("", false, nil) when tls.crt is absent or empty.
func certThumbprintFromSecret(secret *corev1.Secret) (string, bool, error) {
	certPEM := secret.Data[corev1.TLSCertKey]
	if len(certPEM) == 0 {
		return "", false, nil
	}
	certs, err := cert.ParseCertsPEM(certPEM)
	if err != nil {
		return "", false, err
	}
	if len(certs) == 0 {
		return "", false, nil
	}
	sum := sha256.Sum256(certs[0].Raw)
	return hex.EncodeToString(sum[:]), true, nil
}

// findLatestSigningCertificate returns the SigningCertificate named
// "{definitionName}-{N}" with the highest non-negative integer ordinal N (and
// its ordinal), or (nil, -1) if none match.
func findLatestSigningCertificate(definitionName string, candidates []*pkiv1.SigningCertificate) (*pkiv1.SigningCertificate, int64) {
	var latest *pkiv1.SigningCertificate
	var highestOrdinal int64 = -1

	for _, candidate := range candidates {
		ordinal, ok := parseSigningCertOrdinal(definitionName, candidate.Name)
		if !ok {
			continue
		}
		if latest == nil || ordinal > highestOrdinal {
			latest = candidate
			highestOrdinal = ordinal
		}
	}
	return latest, highestOrdinal
}

// parseSigningCertOrdinal checks whether certName has the exact form
// "{definitionName}-{N}" where N is a canonical non-negative base-10 integer.
func parseSigningCertOrdinal(definitionName, certName string) (int64, bool) {
	prefix := definitionName + "-"
	if !strings.HasPrefix(certName, prefix) {
		return 0, false
	}
	suffix := strings.TrimPrefix(certName, prefix)
	if suffix == "" {
		return 0, false
	}
	ordinal, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || ordinal < 0 {
		return 0, false
	}
	// Reject non-canonical forms like "01" or "+1".
	if strconv.FormatInt(ordinal, 10) != suffix {
		return 0, false
	}
	return ordinal, true
}
