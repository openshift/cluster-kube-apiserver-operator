package index

import (
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiv1informers "github.com/openshift/client-go/pki/informers/externalversions/pki/v1"
)

const (
	// SigningCertificateByDefinition indexes SigningCertificates by their
	// spec.signingCertificateDefinition.name.
	SigningCertificateByDefinition = "pki.openshift.io/signing-certificate-by-definition"

	// CABundleByDefinition indexes CABundles by their
	// spec.caBundleDefinition.name.
	CABundleByDefinition = "pki.openshift.io/ca-bundle-by-definition"

	// LeafCertificateByDefinition indexes LeafCertificates by their
	// spec.leafCertificateDefinition.name.
	LeafCertificateByDefinition = "pki.openshift.io/leaf-certificate-by-definition"

	// CABundleDefinitionBySourceSigningCertDef indexes CABundleDefinitions by
	// each SigningCertificateDefinition source's name in spec.sources.
	CABundleDefinitionBySourceSigningCertDef = "pki.openshift.io/ca-bundle-definition-by-source-signing-cert-def"

	// CABundleDefinitionBySourceCABundleDef indexes CABundleDefinitions by each
	// CABundleDefinition source's name in spec.sources.
	CABundleDefinitionBySourceCABundleDef = "pki.openshift.io/ca-bundle-definition-by-source-ca-bundle-def"

	// CABundleDefinitionBySourceConfigMap indexes CABundleDefinitions by each
	// raw ConfigMap source's "namespace/name" in spec.sources.
	CABundleDefinitionBySourceConfigMap = "pki.openshift.io/ca-bundle-definition-by-source-configmap"

	// LeafCertificateDefinitionBySigningCertDef indexes
	// LeafCertificateDefinitions by spec.signingCertificateDefinition.name.
	LeafCertificateDefinitionBySigningCertDef = "pki.openshift.io/leaf-certificate-definition-by-signing-cert-def"

	// LeafCertificateDefinitionBySecret indexes LeafCertificateDefinitions by
	// spec.secret ("namespace/name").
	LeafCertificateDefinitionBySecret = "pki.openshift.io/leaf-certificate-definition-by-secret"

	// SigningCertificateDefinitionBySecret indexes
	// SigningCertificateDefinitions by spec.secret ("namespace/name").
	SigningCertificateDefinitionBySecret = "pki.openshift.io/signing-certificate-definition-by-secret"

	// SigningCertificateDefinitionByIssuer indexes
	// SigningCertificateDefinitions by spec.issuer.name.
	SigningCertificateDefinitionByIssuer = "pki.openshift.io/signing-certificate-definition-by-issuer"
)

// Index is a typed query handle bound to a registered informer index.
// A zero-value Index returns (nil, nil) from Get.
type Index[K, V any] struct {
	indexer cache.Indexer
	name    string
	keyFunc func(K) string
}

// Get returns all cached objects matching key.
func (idx Index[K, V]) Get(key K) ([]V, error) {
	if idx.indexer == nil || idx.keyFunc == nil {
		return nil, nil
	}
	encoded := idx.keyFunc(key)
	if encoded == "" {
		return nil, nil
	}
	objs, err := idx.indexer.ByIndex(idx.name, encoded)
	if err != nil {
		return nil, err
	}
	out := make([]V, 0, len(objs))
	for _, obj := range objs {
		typed, ok := obj.(V)
		if !ok {
			return nil, fmt.Errorf("unexpected object type %T in %s index", obj, idx.name)
		}
		out = append(out, typed)
	}
	return out, nil
}

// SigningCertificatesByDefinition registers (if absent) and returns an index
// querying SigningCertificates by spec.signingCertificateDefinition.name.
func SigningCertificatesByDefinition(informer pkiv1informers.SigningCertificateInformer) (Index[string, *pkiv1.SigningCertificate], error) {
	return register(
		informer.Informer(),
		SigningCertificateByDefinition,
		stringKey,
		func(cert *pkiv1.SigningCertificate) []string {
			if cert.Spec == nil || cert.Spec.SigningCertificateDefinition == nil {
				return nil
			}
			return []string{cert.Spec.SigningCertificateDefinition.Name}
		},
	)
}

// CABundlesByDefinition registers (if absent) and returns an index querying
// CABundles by spec.caBundleDefinition.name.
func CABundlesByDefinition(informer pkiv1informers.CABundleInformer) (Index[string, *pkiv1.CABundle], error) {
	return register(
		informer.Informer(),
		CABundleByDefinition,
		stringKey,
		func(bundle *pkiv1.CABundle) []string {
			if bundle.Spec == nil || bundle.Spec.CABundleDefinition == nil {
				return nil
			}
			return []string{bundle.Spec.CABundleDefinition.Name}
		},
	)
}

// LeafCertificatesByDefinition registers (if absent) and returns an index
// querying LeafCertificates by spec.leafCertificateDefinition.name.
func LeafCertificatesByDefinition(informer pkiv1informers.LeafCertificateInformer) (Index[string, *pkiv1.LeafCertificate], error) {
	return register(
		informer.Informer(),
		LeafCertificateByDefinition,
		stringKey,
		func(cert *pkiv1.LeafCertificate) []string {
			if cert.Spec == nil || cert.Spec.LeafCertificateDefinition == nil {
				return nil
			}
			return []string{cert.Spec.LeafCertificateDefinition.Name}
		},
	)
}

// CABundleDefinitionsBySourceSigningCertDef registers (if absent) and returns
// an index querying CABundleDefinitions by each SigningCertificateDefinition
// source name in spec.sources.
func CABundleDefinitionsBySourceSigningCertDef(informer pkiv1informers.CABundleDefinitionInformer) (Index[string, *pkiv1.CABundleDefinition], error) {
	return register(
		informer.Informer(),
		CABundleDefinitionBySourceSigningCertDef,
		stringKey,
		func(def *pkiv1.CABundleDefinition) []string {
			if def.Spec == nil {
				return nil
			}
			var keys []string
			for _, src := range def.Spec.Sources {
				if src.Type == pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition && src.SigningCertificateDefinition != nil {
					keys = append(keys, src.SigningCertificateDefinition.Name)
				}
			}
			return keys
		},
	)
}

// CABundleDefinitionsBySourceCABundleDef registers (if absent) and returns an
// index querying CABundleDefinitions by each nested CABundleDefinition source
// name in spec.sources.
func CABundleDefinitionsBySourceCABundleDef(informer pkiv1informers.CABundleDefinitionInformer) (Index[string, *pkiv1.CABundleDefinition], error) {
	return register(
		informer.Informer(),
		CABundleDefinitionBySourceCABundleDef,
		stringKey,
		func(def *pkiv1.CABundleDefinition) []string {
			if def.Spec == nil {
				return nil
			}
			var keys []string
			for _, src := range def.Spec.Sources {
				if src.Type == pkiv1.CABundleDefinitionSourceTypeCABundleDefinition && src.CABundleDefinition != nil {
					keys = append(keys, src.CABundleDefinition.Name)
				}
			}
			return keys
		},
	)
}

// CABundleDefinitionsBySourceConfigMap registers (if absent) and returns an
// index querying CABundleDefinitions by each raw ConfigMap source in
// spec.sources.
func CABundleDefinitionsBySourceConfigMap(informer pkiv1informers.CABundleDefinitionInformer) (Index[types.NamespacedName, *pkiv1.CABundleDefinition], error) {
	return register(
		informer.Informer(),
		CABundleDefinitionBySourceConfigMap,
		namespacedNameKey,
		func(def *pkiv1.CABundleDefinition) []types.NamespacedName {
			if def.Spec == nil {
				return nil
			}
			var keys []types.NamespacedName
			for _, src := range def.Spec.Sources {
				if src.Type == pkiv1.CABundleDefinitionSourceTypeConfigMap && src.ConfigMap != nil {
					keys = append(keys, types.NamespacedName{Namespace: src.ConfigMap.Namespace, Name: src.ConfigMap.Name})
				}
			}
			return keys
		},
	)
}

// LeafCertificateDefinitionsBySigningCertDef registers (if absent) and returns
// an index querying LeafCertificateDefinitions by
// spec.signingCertificateDefinition.name.
func LeafCertificateDefinitionsBySigningCertDef(informer pkiv1informers.LeafCertificateDefinitionInformer) (Index[string, *pkiv1.LeafCertificateDefinition], error) {
	return register(
		informer.Informer(),
		LeafCertificateDefinitionBySigningCertDef,
		stringKey,
		func(def *pkiv1.LeafCertificateDefinition) []string {
			if def.Spec == nil || def.Spec.SigningCertificateDefinition == nil {
				return nil
			}
			return []string{def.Spec.SigningCertificateDefinition.Name}
		},
	)
}

// LeafCertificateDefinitionsBySecret registers (if absent) and returns an index
// querying LeafCertificateDefinitions by spec.secret.
func LeafCertificateDefinitionsBySecret(informer pkiv1informers.LeafCertificateDefinitionInformer) (Index[types.NamespacedName, *pkiv1.LeafCertificateDefinition], error) {
	return register(
		informer.Informer(),
		LeafCertificateDefinitionBySecret,
		namespacedNameKey,
		func(def *pkiv1.LeafCertificateDefinition) []types.NamespacedName {
			if def.Spec == nil || def.Spec.Secret == nil {
				return nil
			}
			return []types.NamespacedName{{Namespace: def.Spec.Secret.Namespace, Name: def.Spec.Secret.Name}}
		},
	)
}

// SigningCertificateDefinitionsBySecret registers (if absent) and returns an
// index querying SigningCertificateDefinitions by spec.secret.
func SigningCertificateDefinitionsBySecret(informer pkiv1informers.SigningCertificateDefinitionInformer) (Index[types.NamespacedName, *pkiv1.SigningCertificateDefinition], error) {
	return register(
		informer.Informer(),
		SigningCertificateDefinitionBySecret,
		namespacedNameKey,
		func(def *pkiv1.SigningCertificateDefinition) []types.NamespacedName {
			if def.Spec == nil || def.Spec.Secret == nil {
				return nil
			}
			return []types.NamespacedName{{Namespace: def.Spec.Secret.Namespace, Name: def.Spec.Secret.Name}}
		},
	)
}

// SigningCertificateDefinitionsByIssuer registers (if absent) and returns an
// index querying SigningCertificateDefinitions by spec.issuer.name.
func SigningCertificateDefinitionsByIssuer(informer pkiv1informers.SigningCertificateDefinitionInformer) (Index[string, *pkiv1.SigningCertificateDefinition], error) {
	return register(
		informer.Informer(),
		SigningCertificateDefinitionByIssuer,
		stringKey,
		func(def *pkiv1.SigningCertificateDefinition) []string {
			if def.Spec == nil || def.Spec.Issuer == nil {
				return nil
			}
			return []string{def.Spec.Issuer.Name}
		},
	)
}

func register[K, V any](
	informer cache.SharedIndexInformer,
	name string,
	keyFunc func(K) string,
	extract func(V) []K,
) (Index[K, V], error) {
	if err := addIndexIfAbsent(informer, name, func(obj interface{}) ([]string, error) {
		v, ok := obj.(V)
		if !ok {
			return nil, fmt.Errorf("expected %T, got %T", *new(V), obj)
		}
		keys := sets.New[string]()
		for _, k := range extract(v) {
			if encoded := keyFunc(k); encoded != "" {
				keys.Insert(encoded)
			}
		}
		return sets.List(keys), nil
	}); err != nil {
		return Index[K, V]{}, err
	}
	return Index[K, V]{
		indexer: informer.GetIndexer(),
		name:    name,
		keyFunc: keyFunc,
	}, nil
}

func stringKey(s string) string {
	return s
}

func namespacedNameKey(k types.NamespacedName) string {
	if k.Namespace == "" || k.Name == "" {
		return ""
	}
	return k.Namespace + "/" + k.Name
}

func addIndexIfAbsent(informer cache.SharedIndexInformer, name string, fn cache.IndexFunc) error {
	if _, exists := informer.GetIndexer().GetIndexers()[name]; exists {
		return nil
	}
	return informer.AddIndexers(cache.Indexers{name: fn})
}
