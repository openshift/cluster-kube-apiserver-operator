package cabundledefinition

import (
	"context"
	"fmt"
	"time"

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
	ControllerName = "ca-bundle-definition-controller"

	// maxCABundleCertificates matches the MaxItems=64 CRD validation limit on
	// CABundleSpec.CertificateThumbprints.
	maxCABundleCertificates = 64
)

// caBundleDefinitionController reconciles a single static CABundleDefinition:
//  1. Ensures the CABundleDefinition exists with its desired spec.configMap and
//     spec.sources via Server-Side Apply.
//  2. Observes its backing ConfigMap via a static single-ConfigMap informer and
//     creates a new immutable CABundle whenever none exists yet or the bundle's
//     canonical digest differs from the latest CABundle.
//  3. Maintains status.nextCABundleOrdinal and status.conditions on the
//     CABundleDefinition.
type caBundleDefinitionController struct {
	defName           string
	spec              pkiv1.CABundleDefinitionSpec
	caBundleDefLister pkiv1listers.CABundleDefinitionLister
	instanceLister    pkiv1listers.CABundleLister
	caBundlesByDef    index.Index[string, *pkiv1.CABundle]
	targetCMLister    corev1listers.ConfigMapLister
	pkiClient         pkiv1client.PkiV1Interface
	clock             clock.PassiveClock
}

// NewCABundleDefinitionController constructs a library-go controller scoped to
// a single static CABundleDefinition.
func NewCABundleDefinitionController(
	instanceName string,
	defName string,
	spec pkiv1.CABundleDefinitionSpec,
	caBundleDefInformer pkiv1informers.CABundleDefinitionInformer,
	caBundleInformer pkiv1informers.CABundleInformer,
	kubeInformers informers.SingleObjectKubeInformers,
	pkiClient pkiv1client.PkiV1Interface,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (factory.Controller, error) {
	if defName == "" {
		return nil, fmt.Errorf("CABundleDefinition name must not be empty")
	}
	if spec.ConfigMap == nil {
		return nil, fmt.Errorf("CABundleDefinition %q has incomplete configMap reference <nil>", defName)
	}
	if spec.ConfigMap.Namespace == "" || spec.ConfigMap.Name == "" {
		return nil, fmt.Errorf("CABundleDefinition %q has incomplete configMap reference %s/%s", defName, spec.ConfigMap.Namespace, spec.ConfigMap.Name)
	}

	if _, err := buildApplyConfiguration(defName, spec); err != nil {
		return nil, fmt.Errorf("invalid CABundleDefinition %q: %w", defName, err)
	}

	caBundlesByDef, err := index.CABundlesByDefinition(caBundleInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register CABundle definition index: %w", err)
	}

	targetCMInformer := kubeInformers.ConfigMapInformer(spec.ConfigMap.Namespace, spec.ConfigMap.Name)
	for _, src := range spec.Sources {
		if src.Type != pkiv1.CABundleDefinitionSourceTypeConfigMap {
			continue
		}
		if src.ConfigMap == nil || src.ConfigMap.Namespace == "" || src.ConfigMap.Name == "" {
			continue
		}
		_ = kubeInformers.ConfigMapInformer(src.ConfigMap.Namespace, src.ConfigMap.Name)
	}

	c := &caBundleDefinitionController{
		defName:           defName,
		spec:              *spec.DeepCopy(),
		caBundleDefLister: caBundleDefInformer.Lister(),
		instanceLister:    caBundleInformer.Lister(),
		caBundlesByDef:    caBundlesByDef,
		targetCMLister:    targetCMInformer.Lister(),
		pkiClient:         pkiClient,
		clock:             clk,
	}

	controllerName := fmt.Sprintf("%s-%s", ControllerName, defName)
	controllerInstanceName := factory.ControllerInstanceName(instanceName, controllerName)
	controllerRecorder := eventRecorder.WithComponentSuffix(controllerName)

	return factory.New().
		WithFilteredEventsInformers(
			definitionNameFilter(defName),
			caBundleDefInformer.Informer(),
		).
		WithFilteredEventsInformers(
			caBundleByDefinitionFilter(defName),
			caBundleInformer.Informer(),
		).
		WithInformers(
			targetCMInformer.Informer(),
		).
		ResyncEvery(10*time.Minute).
		WithSync(c.sync).
		WithControllerInstanceName(controllerInstanceName).
		ToController(controllerName, controllerRecorder), nil
}

func definitionNameFilter(defName string) factory.EventFilterFunc {
	return func(obj interface{}) bool {
		def, ok := extractObject[*pkiv1.CABundleDefinition](obj)
		return ok && def.Name == defName
	}
}

func caBundleByDefinitionFilter(defName string) factory.EventFilterFunc {
	return func(obj interface{}) bool {
		bundle, ok := extractObject[*pkiv1.CABundle](obj)
		return ok && bundle.Spec != nil && bundle.Spec.CABundleDefinition != nil && bundle.Spec.CABundleDefinition.Name == defName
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

func (c *caBundleDefinitionController) sync(ctx context.Context, _ factory.SyncContext) error {
	specApply, err := buildApplyConfiguration(c.defName, c.spec)
	if err != nil {
		return fmt.Errorf("failed to build apply configuration for CABundleDefinition %q: %w", c.defName, err)
	}

	var extracted *applypkiv1.CABundleDefinitionApplyConfiguration
	def, err := c.caBundleDefLister.Get(c.defName)
	switch {
	case apierrors.IsNotFound(err):
		extracted = applypkiv1.CABundleDefinition(c.defName)
	case err != nil:
		return fmt.Errorf("failed to get CABundleDefinition %q: %w", c.defName, err)
	default:
		extracted, err = applypkiv1.ExtractCABundleDefinition(def, ControllerName)
		if err != nil {
			return fmt.Errorf("failed to extract managed fields for CABundleDefinition %q: %w", c.defName, err)
		}
	}

	if !equality.Semantic.DeepEqual(extracted, specApply) {
		if _, err := c.pkiClient.CABundleDefinitions().Apply(
			ctx,
			specApply,
			metav1.ApplyOptions{
				FieldManager: ControllerName,
				Force:        true,
			},
		); err != nil {
			return fmt.Errorf("failed to apply CABundleDefinition %q: %w", c.defName, err)
		}
		return nil
	}

	bundles, err := c.caBundlesByDef.Get(c.defName)
	if err != nil {
		return fmt.Errorf("failed to look up CABundles for CABundleDefinition %q: %w", c.defName, err)
	}
	latest, latestOrdinal := ordinal.FindLatest(c.defName, bundles)

	nextOrdinal := nextCABundleOrdinal(def)
	observedNext := latestOrdinal + 1
	desiredNext := max(nextOrdinal, observedNext)

	bundleThumbprint, certThumbprints, valid, cmCond, err := c.observeConfigMap()
	if err != nil {
		return err
	}

	var existingConditions []metav1.Condition
	if def.Status != nil {
		existingConditions = def.Status.Conditions
	}
	statusSpec := applypkiv1.CABundleDefinitionStatus().
		WithConditions(conditions.ApplyConfiguration(existingConditions, cmCond, c.clock.Now()))
	if desiredNext > 0 {
		statusSpec.WithNextCABundleOrdinal(desiredNext)
	}
	statusApply := applypkiv1.CABundleDefinition(c.defName).WithStatus(statusSpec)

	extractedStatus, err := applypkiv1.ExtractCABundleDefinitionStatus(def, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for CABundleDefinition %q: %w", c.defName, err)
	}
	if !equality.Semantic.DeepEqual(extractedStatus, statusApply) {
		if def.ResourceVersion != "" {
			statusApply.WithResourceVersion(def.ResourceVersion)
		}
		if _, err := c.pkiClient.CABundleDefinitions().ApplyStatus(
			ctx,
			statusApply,
			metav1.ApplyOptions{
				FieldManager: ControllerName,
				Force:        true,
			},
		); err != nil {
			return fmt.Errorf("failed to apply status on CABundleDefinition %q: %w", c.defName, err)
		}
	}

	// Advance the high-water mark only from the informer cache. Until the
	// create is observed, every retry must target the same instance name.
	if observedNext > nextOrdinal {
		return nil
	}

	if !valid {
		return nil
	}

	newBundle := c.desiredCABundle(bundleThumbprint, certThumbprints, latest, nextOrdinal)
	if newBundle == nil {
		return nil
	}
	if _, err := c.pkiClient.CABundles().Create(ctx, newBundle, metav1.CreateOptions{}); err != nil {
		return ordinal.CreateError(fmt.Errorf("failed to create CABundle %q: %w", newBundle.Name, err), newBundle.Name, c.defName, c.instanceLister.Get, definitionNameOf)
	}
	return nil
}

func definitionNameOf(bundle *pkiv1.CABundle) string {
	if bundle == nil || bundle.Spec == nil || bundle.Spec.CABundleDefinition == nil {
		return ""
	}
	return bundle.Spec.CABundleDefinition.Name
}

func (c *caBundleDefinitionController) observeConfigMap() (pkiv1.SHA256Digest, []pkiv1.SHA256Digest, bool, metav1.Condition, error) {
	cmRef := c.spec.ConfigMap
	cm, err := c.targetCMLister.ConfigMaps(cmRef.Namespace).Get(cmRef.Name)
	if apierrors.IsNotFound(err) {
		return "", nil, false, metav1.Condition{
			Type:    conditions.ConfigMapValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonConfigMapNotFound,
			Message: fmt.Sprintf("ConfigMap %s/%s not found", cmRef.Namespace, cmRef.Name),
		}, nil
	}
	if err != nil {
		return "", nil, false, metav1.Condition{}, fmt.Errorf("failed to get ConfigMap %s/%s for CABundleDefinition %q: %w", cmRef.Namespace, cmRef.Name, c.defName, err)
	}

	certs, ok, parseErr := certificates.FromConfigMap(cm)
	if parseErr != nil {
		return "", nil, false, metav1.Condition{
			Type:    conditions.ConfigMapValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonInvalidCertificateData,
			Message: fmt.Sprintf("failed to parse CA bundle from ConfigMap %s/%s: %v", cmRef.Namespace, cmRef.Name, parseErr),
		}, nil
	}
	if !ok {
		return "", nil, false, metav1.Condition{
			Type:    conditions.ConfigMapValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonMissingCertificateData,
			Message: fmt.Sprintf("ConfigMap %s/%s does not contain key %s", cmRef.Namespace, cmRef.Name, certificates.CABundleDataKey),
		}, nil
	}

	bundleThumbprint, certThumbprints := certificates.BundleThumbprints(certs)
	if len(certThumbprints) > maxCABundleCertificates {
		return "", nil, false, metav1.Condition{
			Type:    conditions.ConfigMapValid,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonTooManyCertificates,
			Message: fmt.Sprintf("ConfigMap %s/%s contains %d unique certificates in %s, exceeding maximum of %d", cmRef.Namespace, cmRef.Name, len(certThumbprints), certificates.CABundleDataKey, maxCABundleCertificates),
		}, nil
	}
	if len(certThumbprints) == 0 {
		return bundleThumbprint, certThumbprints, true, metav1.Condition{
			Type:    conditions.ConfigMapValid,
			Status:  metav1.ConditionTrue,
			Reason:  conditions.ReasonEmpty,
			Message: fmt.Sprintf("ConfigMap %s/%s contains an empty CA bundle in %s", cmRef.Namespace, cmRef.Name, certificates.CABundleDataKey),
		}, nil
	}

	return bundleThumbprint, certThumbprints, true, metav1.Condition{
		Type:    conditions.ConfigMapValid,
		Status:  metav1.ConditionTrue,
		Reason:  conditions.ReasonValid,
		Message: fmt.Sprintf("ConfigMap %s/%s contains valid CA bundle data in %s", cmRef.Namespace, cmRef.Name, certificates.CABundleDataKey),
	}, nil
}

func (c *caBundleDefinitionController) desiredCABundle(
	bundleThumbprint pkiv1.SHA256Digest,
	certThumbprints []pkiv1.SHA256Digest,
	latest *pkiv1.CABundle,
	ordinal int64,
) *pkiv1.CABundle {
	if latest != nil && latest.Spec != nil && latest.Spec.Thumbprint == bundleThumbprint {
		return nil
	}

	return &pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", c.defName, ordinal),
		},
		Spec: &pkiv1.CABundleSpec{
			CABundleDefinition: &pkiv1.CABundleDefinitionReference{
				Name: c.defName,
			},
			CertificateThumbprints: certThumbprints,
			Thumbprint:             bundleThumbprint,
		},
	}
}

func nextCABundleOrdinal(def *pkiv1.CABundleDefinition) int64 {
	if def == nil || def.Status == nil {
		return 0
	}
	return def.Status.NextCABundleOrdinal
}

func buildApplyConfiguration(name string, spec pkiv1.CABundleDefinitionSpec) (*applypkiv1.CABundleDefinitionApplyConfiguration, error) {
	if spec.ConfigMap == nil {
		return nil, fmt.Errorf("CABundleDefinition %q has nil configMap reference", name)
	}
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
		if src.SigningCertificateDefinition == nil {
			return nil, fmt.Errorf("CABundleDefinitionSource of type %q missing signingCertificateDefinition", src.Type)
		}
		cfg.WithSigningCertificateDefinition(
			applypkiv1.SigningCertificateDefinitionReference().
				WithName(src.SigningCertificateDefinition.Name),
		)
	case pkiv1.CABundleDefinitionSourceTypeCABundleDefinition:
		if src.CABundleDefinition == nil {
			return nil, fmt.Errorf("CABundleDefinitionSource of type %q missing caBundleDefinition", src.Type)
		}
		cfg.WithCABundleDefinition(
			applypkiv1.CABundleDefinitionReference().
				WithName(src.CABundleDefinition.Name),
		)
	case pkiv1.CABundleDefinitionSourceTypeConfigMap:
		cmCfg := applypkiv1.ConfigMapReference()
		if src.ConfigMap != nil {
			if src.ConfigMap.Namespace != "" {
				cmCfg.WithNamespace(src.ConfigMap.Namespace)
			}
			if src.ConfigMap.Name != "" {
				cmCfg.WithName(src.ConfigMap.Name)
			}
		}
		cfg.WithConfigMap(cmCfg)
	default:
		return nil, fmt.Errorf("unsupported CABundleDefinitionSource type %q", src.Type)
	}
	return cfg, nil
}
