package cabundle

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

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
)

const (
	// ControllerName is the library-go controller name and SSA field manager.
	ControllerName = "ca-bundle-controller"

	// maxCABundleSourceReferences matches the MaxItems=64 CRD validation limit
	// on CABundleCertificateThumbprint.References.
	maxCABundleSourceReferences = 64
)

// caBundleController reconciles status.sources and status.conditions on
// CABundle objects. Its workqueue is keyed by individual CABundle metadata.name.
type caBundleController struct {
	caBundleDefLister     pkiv1listers.CABundleDefinitionLister
	caBundleLister        pkiv1listers.CABundleLister
	caBundlesByDef        index.Index[string, *pkiv1.CABundle]
	signingCertsByDef     index.Index[string, *pkiv1.SigningCertificate]
	defsBySourceSignerDef index.Index[string, *pkiv1.CABundleDefinition]
	defsBySourceBundleDef index.Index[string, *pkiv1.CABundleDefinition]
	defsBySourceConfigMap index.Index[types.NamespacedName, *pkiv1.CABundleDefinition]
	configMapLister       corev1listers.ConfigMapLister
	pkiClient             pkiv1client.PkiV1Interface
	clock                 clock.PassiveClock
}

// NewCABundleController constructs a library-go controller that reconciles
// status.sources and status.conditions on CABundle objects, keyed by CABundle
// name.
func NewCABundleController(
	instanceName string,
	caBundleDefInformer pkiv1informers.CABundleDefinitionInformer,
	caBundleInformer pkiv1informers.CABundleInformer,
	signingCertInformer pkiv1informers.SigningCertificateInformer,
	configMapInformer factory.Informer,
	configMapLister corev1listers.ConfigMapLister,
	pkiClient pkiv1client.PkiV1Interface,
	clk clock.PassiveClock,
	eventRecorder events.Recorder,
) (factory.Controller, error) {
	caBundlesByDef, err := index.CABundlesByDefinition(caBundleInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register CABundle definition index: %w", err)
	}
	signingCertsByDef, err := index.SigningCertificatesByDefinition(signingCertInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register SigningCertificate definition index: %w", err)
	}
	defsBySourceSignerDef, err := index.CABundleDefinitionsBySourceSigningCertDef(caBundleDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register CABundleDefinition signing-cert source index: %w", err)
	}
	defsBySourceBundleDef, err := index.CABundleDefinitionsBySourceCABundleDef(caBundleDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register CABundleDefinition ca-bundle source index: %w", err)
	}
	defsBySourceConfigMap, err := index.CABundleDefinitionsBySourceConfigMap(caBundleDefInformer)
	if err != nil {
		return nil, fmt.Errorf("failed to register CABundleDefinition configmap source index: %w", err)
	}

	c := &caBundleController{
		caBundleDefLister:     caBundleDefInformer.Lister(),
		caBundleLister:        caBundleInformer.Lister(),
		caBundlesByDef:        caBundlesByDef,
		signingCertsByDef:     signingCertsByDef,
		defsBySourceSignerDef: defsBySourceSignerDef,
		defsBySourceBundleDef: defsBySourceBundleDef,
		defsBySourceConfigMap: defsBySourceConfigMap,
		configMapLister:       configMapLister,
		pkiClient:             pkiClient,
		clock:                 clk,
	}

	controllerInstanceName := factory.ControllerInstanceName(instanceName, ControllerName)
	controllerRecorder := eventRecorder.WithComponentSuffix(ControllerName)

	return factory.New().
		WithInformersQueueKeysFunc(
			c.queueKeysForCABundle,
			caBundleInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForCABundleDefinition,
			caBundleDefInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForSigningCertificate,
			signingCertInformer.Informer(),
		).
		WithInformersQueueKeysFunc(
			c.queueKeysForSourceConfigMap,
			configMapInformer,
		).
		WithSync(c.sync).
		WithControllerInstanceName(controllerInstanceName).
		ToController(ControllerName, controllerRecorder), nil
}

func (c *caBundleController) queueKeysForCABundle(obj runtime.Object) []string {
	bundle, ok := obj.(*pkiv1.CABundle)
	if !ok || bundle.Spec == nil || bundle.Spec.CABundleDefinition == nil {
		return nil
	}
	keys := sets.New(bundle.Name)
	downstreamDefs, err := c.defsBySourceBundleDef.Get(bundle.Spec.CABundleDefinition.Name)
	if err == nil {
		for _, def := range downstreamDefs {
			c.insertBundleNamesForDefinition(keys, def.Name)
		}
	}
	return sets.List(keys)
}

func (c *caBundleController) queueKeysForCABundleDefinition(obj runtime.Object) []string {
	def, ok := obj.(*pkiv1.CABundleDefinition)
	if !ok {
		return nil
	}
	keys := sets.New[string]()
	c.insertBundleNamesForDefinition(keys, def.Name)
	return sets.List(keys)
}

func (c *caBundleController) queueKeysForSigningCertificate(obj runtime.Object) []string {
	sc, ok := obj.(*pkiv1.SigningCertificate)
	if !ok || sc.Spec == nil || sc.Spec.SigningCertificateDefinition == nil {
		return nil
	}
	defs, err := c.defsBySourceSignerDef.Get(sc.Spec.SigningCertificateDefinition.Name)
	if err != nil {
		return nil
	}
	keys := sets.New[string]()
	for _, def := range defs {
		c.insertBundleNamesForDefinition(keys, def.Name)
	}
	return sets.List(keys)
}

func (c *caBundleController) queueKeysForSourceConfigMap(obj runtime.Object) []string {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return nil
	}
	defs, err := c.defsBySourceConfigMap.Get(types.NamespacedName{Namespace: cm.Namespace, Name: cm.Name})
	if err != nil {
		return nil
	}
	keys := sets.New[string]()
	for _, def := range defs {
		c.insertBundleNamesForDefinition(keys, def.Name)
	}
	return sets.List(keys)
}

func (c *caBundleController) insertBundleNamesForDefinition(keys sets.Set[string], defName string) {
	bundles, err := c.caBundlesByDef.Get(defName)
	if err != nil {
		return
	}
	for _, b := range bundles {
		keys.Insert(b.Name)
	}
}

type invalidSourceConfigMap struct {
	key types.NamespacedName
	err error
}

func (c *caBundleController) sync(ctx context.Context, syncCtx factory.SyncContext) error {
	bundleName := syncCtx.QueueKey()

	bundle, err := c.caBundleLister.Get(bundleName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get CABundle %q: %w", bundleName, err)
	}
	if bundle.Spec == nil || bundle.Spec.CABundleDefinition == nil || bundle.Spec.CABundleDefinition.Name == "" {
		return nil
	}

	var existingConditions []metav1.Condition
	if bundle.Status != nil {
		existingConditions = bundle.Status.Conditions
	}

	defName := bundle.Spec.CABundleDefinition.Name
	def, err := c.caBundleDefLister.Get(defName)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get CABundleDefinition %q for CABundle %q: %w", defName, bundle.Name, err)
	}

	var (
		sourceApplyConfigs []*applypkiv1.CABundleCertificateThumbprintApplyConfiguration
		resolvedCond       metav1.Condition
	)

	if apierrors.IsNotFound(err) {
		resolvedCond = metav1.Condition{
			Type:    conditions.CertificatesResolved,
			Status:  metav1.ConditionFalse,
			Reason:  conditions.ReasonDefinitionNotFound,
			Message: fmt.Sprintf("CABundleDefinition %q not found", defName),
		}
	} else {
		if def.Spec == nil {
			return nil
		}

		sourceConfigMapThumbprints, invalidConfigMaps, err := c.loadSourceConfigMapThumbprints(def)
		if err != nil {
			return err
		}

		sourceApplyConfigs = make([]*applypkiv1.CABundleCertificateThumbprintApplyConfiguration, 0, len(bundle.Spec.CertificateThumbprints))
		var (
			unresolved []string
			overflowed []string
		)
		for _, tp := range bundle.Spec.CertificateThumbprints {
			refs := c.resolveThumbprintSources(def, tp, sourceConfigMapThumbprints)
			if len(refs) == 0 {
				unresolved = append(unresolved, string(tp))
				continue
			}
			if len(refs) > maxCABundleSourceReferences {
				overflowed = append(overflowed, fmt.Sprintf("%s (%d)", tp, len(refs)))
				refs = refs[:maxCABundleSourceReferences]
			}
			refConfigs := make([]*applypkiv1.CABundleCertificateSourceApplyConfiguration, 0, len(refs))
			for _, ref := range refs {
				refConfigs = append(refConfigs, buildCertificateSourceApplyConfig(ref))
			}
			sourceApplyConfigs = append(sourceApplyConfigs,
				applypkiv1.CABundleCertificateThumbprint().
					WithThumbprint(tp).
					WithReferences(refConfigs...),
			)
		}

		switch {
		case len(bundle.Spec.CertificateThumbprints) == 0:
			resolvedCond = metav1.Condition{
				Type:    conditions.CertificatesResolved,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonEmpty,
				Message: "CA bundle contains no certificates",
			}
		case len(invalidConfigMaps) == 0 && len(overflowed) == 0 && len(unresolved) == 0:
			resolvedCond = metav1.Condition{
				Type:    conditions.CertificatesResolved,
				Status:  metav1.ConditionTrue,
				Reason:  conditions.ReasonResolved,
				Message: "all certificates in the CA bundle were resolved to declared sources",
			}
		default:
			reason := conditions.ReasonUnresolvedCertificates
			if len(overflowed) > 0 {
				reason = conditions.ReasonTooManySourceReferences
			}
			if len(invalidConfigMaps) > 0 {
				reason = conditions.ReasonInvalidSourceConfigMap
			}

			var parts []string
			if len(invalidConfigMaps) > 0 {
				cmParts := make([]string, 0, len(invalidConfigMaps))
				for _, icm := range invalidConfigMaps {
					cmParts = append(cmParts, fmt.Sprintf("%s: %v", icm.key, icm.err))
				}
				parts = append(parts, fmt.Sprintf("failed to parse source ConfigMap(s): %s", strings.Join(cmParts, ", ")))
			}
			if len(overflowed) > 0 {
				parts = append(parts, fmt.Sprintf("%d certificate(s) exceeded maximum of %d source references: %s", len(overflowed), maxCABundleSourceReferences, strings.Join(overflowed, ", ")))
			}
			if len(unresolved) > 0 {
				parts = append(parts, fmt.Sprintf("%d of %d certificate(s) could not be resolved to any declared source: %s", len(unresolved), len(bundle.Spec.CertificateThumbprints), strings.Join(unresolved, ", ")))
			}
			resolvedCond = metav1.Condition{
				Type:    conditions.CertificatesResolved,
				Status:  metav1.ConditionFalse,
				Reason:  reason,
				Message: strings.Join(parts, "; "),
			}
		}
	}

	statusSpec := applypkiv1.CABundleStatus().WithConditions(
		conditions.ApplyConfiguration(existingConditions, resolvedCond, c.clock.Now()),
	)
	if len(sourceApplyConfigs) > 0 {
		statusSpec.WithSources(sourceApplyConfigs...)
	}
	statusApply := applypkiv1.CABundle(bundle.Name).WithStatus(statusSpec)

	extracted, err := applypkiv1.ExtractCABundleStatus(bundle, ControllerName)
	if err != nil {
		return fmt.Errorf("failed to extract status managed fields for CABundle %q: %w", bundle.Name, err)
	}
	if equality.Semantic.DeepEqual(extracted, statusApply) {
		return nil
	}

	if bundle.ResourceVersion != "" {
		statusApply.WithResourceVersion(bundle.ResourceVersion)
	}
	if _, err := c.pkiClient.CABundles().ApplyStatus(
		ctx,
		statusApply,
		metav1.ApplyOptions{
			FieldManager: ControllerName,
			Force:        true,
		},
	); err != nil {
		return fmt.Errorf("failed to apply status on CABundle %q: %w", bundle.Name, err)
	}
	return nil
}

// loadSourceConfigMapThumbprints reads all raw ConfigMap sources declared in
// def.Spec.Sources from configMapLister once and returns their parsed
// certificate thumbprint sets along with any raw ConfigMap sources that failed
// PEM parsing.
func (c *caBundleController) loadSourceConfigMapThumbprints(
	def *pkiv1.CABundleDefinition,
) (map[types.NamespacedName]sets.Set[pkiv1.SHA256Digest], []invalidSourceConfigMap, error) {
	if def.Spec == nil {
		return nil, nil, nil
	}
	var (
		result  map[types.NamespacedName]sets.Set[pkiv1.SHA256Digest]
		invalid []invalidSourceConfigMap
		seen    sets.Set[types.NamespacedName]
	)
	for _, src := range def.Spec.Sources {
		if src.Type != pkiv1.CABundleDefinitionSourceTypeConfigMap || src.ConfigMap == nil {
			continue
		}
		key := types.NamespacedName{Namespace: src.ConfigMap.Namespace, Name: src.ConfigMap.Name}
		if key.Namespace == "" || key.Name == "" {
			continue
		}
		if seen == nil {
			seen = sets.New[types.NamespacedName]()
		}
		if seen.Has(key) {
			continue
		}
		seen.Insert(key)
		cm, err := c.configMapLister.ConfigMaps(key.Namespace).Get(key.Name)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get source ConfigMap %s for CABundleDefinition %q: %w", key, def.Name, err)
		}
		tps, ok, parseErr := thumbprintsFromConfigMap(cm)
		if parseErr != nil {
			invalid = append(invalid, invalidSourceConfigMap{key: key, err: parseErr})
			continue
		}
		if !ok {
			continue
		}
		if result == nil {
			result = make(map[types.NamespacedName]sets.Set[pkiv1.SHA256Digest])
		}
		result[key] = tps
	}
	slices.SortFunc(invalid, func(a, b invalidSourceConfigMap) int {
		if c := cmp.Compare(a.key.Namespace, b.key.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(a.key.Name, b.key.Name)
	})
	return result, invalid, nil
}

// resolveThumbprintSources finds all upstream sources declared in
// def.Spec.Sources that contain thumbprint, deduplicated while preserving
// source declaration order.
func (c *caBundleController) resolveThumbprintSources(
	def *pkiv1.CABundleDefinition,
	thumbprint pkiv1.SHA256Digest,
	sourceConfigMapThumbprints map[types.NamespacedName]sets.Set[pkiv1.SHA256Digest],
) []pkiv1.CABundleCertificateSource {
	if def.Spec == nil {
		return nil
	}
	var (
		out  []pkiv1.CABundleCertificateSource
		seen sets.Set[string]
	)
	addUnique := func(dedupKey string, src pkiv1.CABundleCertificateSource) {
		if seen == nil {
			seen = sets.New[string]()
		}
		if seen.Has(dedupKey) {
			return
		}
		seen.Insert(dedupKey)
		out = append(out, src)
	}

	for _, src := range def.Spec.Sources {
		switch src.Type {
		case pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition:
			if src.SigningCertificateDefinition == nil {
				continue
			}
			certs, err := c.signingCertsByDef.Get(src.SigningCertificateDefinition.Name)
			if err != nil {
				continue
			}
			var matching []*pkiv1.SigningCertificate
			for _, candidate := range certs {
				if candidate.Spec != nil && candidate.Spec.Thumbprint == thumbprint {
					matching = append(matching, candidate)
				}
			}
			slices.SortFunc(matching, func(a, b *pkiv1.SigningCertificate) int {
				return cmp.Compare(a.Name, b.Name)
			})
			for _, match := range matching {
				addUnique(
					fmt.Sprintf("%s:%s", pkiv1.CABundleSourceTypeSigningCertificate, match.Name),
					pkiv1.CABundleCertificateSource{
						Type: pkiv1.CABundleSourceTypeSigningCertificate,
						SigningCertificate: &pkiv1.SigningCertificateReference{
							Name: match.Name,
						},
					},
				)
			}
		case pkiv1.CABundleDefinitionSourceTypeCABundleDefinition:
			if src.CABundleDefinition == nil {
				continue
			}
			bundles, err := c.caBundlesByDef.Get(src.CABundleDefinition.Name)
			if err != nil {
				continue
			}
			var matching []*pkiv1.CABundle
			for _, candidate := range bundles {
				if bundleContainsThumbprint(candidate, thumbprint) {
					matching = append(matching, candidate)
				}
			}
			slices.SortFunc(matching, func(a, b *pkiv1.CABundle) int {
				return cmp.Compare(a.Name, b.Name)
			})
			for _, match := range matching {
				addUnique(
					fmt.Sprintf("%s:%s", pkiv1.CABundleSourceTypeCABundle, match.Name),
					pkiv1.CABundleCertificateSource{
						Type: pkiv1.CABundleSourceTypeCABundle,
						CABundle: &pkiv1.CABundleReference{
							Name: match.Name,
						},
					},
				)
			}
		case pkiv1.CABundleDefinitionSourceTypeConfigMap:
			if src.ConfigMap == nil {
				continue
			}
			key := types.NamespacedName{Namespace: src.ConfigMap.Namespace, Name: src.ConfigMap.Name}
			if sourceConfigMapThumbprints[key].Has(thumbprint) {
				addUnique(
					fmt.Sprintf("%s:%s/%s", pkiv1.CABundleSourceTypeConfigMap, key.Namespace, key.Name),
					pkiv1.CABundleCertificateSource{
						Type:      pkiv1.CABundleSourceTypeConfigMap,
						ConfigMap: src.ConfigMap.DeepCopy(),
					},
				)
			}
		}
	}
	return out
}

func buildCertificateSourceApplyConfig(src pkiv1.CABundleCertificateSource) *applypkiv1.CABundleCertificateSourceApplyConfiguration {
	cfg := applypkiv1.CABundleCertificateSource().WithType(src.Type)
	switch src.Type {
	case pkiv1.CABundleSourceTypeSigningCertificate:
		if src.SigningCertificate != nil {
			cfg.WithSigningCertificate(
				applypkiv1.SigningCertificateReference().WithName(src.SigningCertificate.Name),
			)
		}
	case pkiv1.CABundleSourceTypeCABundle:
		if src.CABundle != nil {
			cfg.WithCABundle(
				applypkiv1.CABundleReference().WithName(src.CABundle.Name),
			)
		}
	case pkiv1.CABundleSourceTypeConfigMap:
		if src.ConfigMap != nil {
			cfg.WithConfigMap(
				applypkiv1.ConfigMapReference().
					WithNamespace(src.ConfigMap.Namespace).
					WithName(src.ConfigMap.Name),
			)
		}
	}
	return cfg
}

func bundleContainsThumbprint(bundle *pkiv1.CABundle, thumbprint pkiv1.SHA256Digest) bool {
	if bundle == nil || bundle.Spec == nil {
		return false
	}
	return slices.Contains(bundle.Spec.CertificateThumbprints, thumbprint)
}

func thumbprintsFromConfigMap(cm *corev1.ConfigMap) (sets.Set[pkiv1.SHA256Digest], bool, error) {
	certs, ok, err := certificates.FromConfigMap(cm)
	if err != nil || !ok || len(certs) == 0 {
		return nil, false, err
	}
	unique := sets.New[pkiv1.SHA256Digest]()
	for _, c := range certs {
		unique.Insert(certificates.Thumbprint(c))
	}
	return unique, true, nil
}
