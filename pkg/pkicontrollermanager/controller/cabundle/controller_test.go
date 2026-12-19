package cabundle

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/index"
)

func TestResolveThumbprintSources(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	scInformer := pkiInformers.Pki().V1().SigningCertificates()
	bundleInformer := pkiInformers.Pki().V1().CABundles()
	signingCertsByDef, err := index.SigningCertificatesByDefinition(scInformer)
	if err != nil {
		t.Fatalf("SigningCertificatesByDefinition failed: %v", err)
	}
	caBundlesByDef, err := index.CABundlesByDefinition(bundleInformer)
	if err != nil {
		t.Fatalf("CABundlesByDefinition failed: %v", err)
	}

	tpSigner := pkiv1.SHA256Digest(strings.Repeat("a", 64))
	tpNested := pkiv1.SHA256Digest(strings.Repeat("b", 64))
	tpUserCM := pkiv1.SHA256Digest(strings.Repeat("c", 64))
	tpShared := pkiv1.SHA256Digest(strings.Repeat("e", 64))
	tpUnknown := pkiv1.SHA256Digest(strings.Repeat("d", 64))

	for _, sc := range []*pkiv1.SigningCertificate{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "signer-def-0"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
				Thumbprint:                   tpSigner,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "signer-def-2"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
				Thumbprint:                   tpSigner,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "signer-def-3"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
				Thumbprint:                   tpShared,
			},
		},
	} {
		if err := scInformer.Informer().GetIndexer().Add(sc); err != nil {
			t.Fatalf("failed to add SigningCertificate: %v", err)
		}
	}

	if err := bundleInformer.Informer().GetIndexer().Add(&pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-ca-def-1"},
		Spec: &pkiv1.CABundleSpec{
			CABundleDefinition:     &pkiv1.CABundleDefinitionReference{Name: "nested-ca-def"},
			CertificateThumbprints: []pkiv1.SHA256Digest{tpNested, tpShared},
		},
	}); err != nil {
		t.Fatalf("failed to add CABundle: %v", err)
	}

	c := &caBundleController{
		signingCertsByDef: signingCertsByDef,
		caBundlesByDef:    caBundlesByDef,
	}

	def := &pkiv1.CABundleDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "agg-ca"},
		Spec: &pkiv1.CABundleDefinitionSpec{
			Sources: []pkiv1.CABundleDefinitionSource{
				{
					Type:                         pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition,
					SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-def"},
				},
				{
					Type:               pkiv1.CABundleDefinitionSourceTypeCABundleDefinition,
					CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "nested-ca-def"},
				},
				{
					Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
					ConfigMap: &pkiv1.ConfigMapReference{Namespace: "openshift-config", Name: "user-ca-bundle"},
				},
				// Duplicate ConfigMap entry should be deduplicated.
				{
					Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
					ConfigMap: &pkiv1.ConfigMapReference{Namespace: "openshift-config", Name: "user-ca-bundle"},
				},
			},
		},
	}

	sourceConfigMaps := map[types.NamespacedName]sets.Set[pkiv1.SHA256Digest]{
		{Namespace: "openshift-config", Name: "user-ca-bundle"}: sets.New(tpUserCM, tpShared),
	}

	gotSigner := c.resolveThumbprintSources(def, tpSigner, sourceConfigMaps)
	if len(gotSigner) != 2 ||
		gotSigner[0].Type != pkiv1.CABundleSourceTypeSigningCertificate || gotSigner[0].SigningCertificate == nil || gotSigner[0].SigningCertificate.Name != "signer-def-0" ||
		gotSigner[1].Type != pkiv1.CABundleSourceTypeSigningCertificate || gotSigner[1].SigningCertificate == nil || gotSigner[1].SigningCertificate.Name != "signer-def-2" {
		t.Fatalf("expected [SigningCertificate signer-def-0, SigningCertificate signer-def-2], got %+v", gotSigner)
	}

	gotNested := c.resolveThumbprintSources(def, tpNested, sourceConfigMaps)
	if len(gotNested) != 1 || gotNested[0].Type != pkiv1.CABundleSourceTypeCABundle || gotNested[0].CABundle == nil || gotNested[0].CABundle.Name != "nested-ca-def-1" {
		t.Fatalf("expected [CABundle nested-ca-def-1], got %+v", gotNested)
	}

	gotUserCM := c.resolveThumbprintSources(def, tpUserCM, sourceConfigMaps)
	if len(gotUserCM) != 1 || gotUserCM[0].Type != pkiv1.CABundleSourceTypeConfigMap || gotUserCM[0].ConfigMap == nil || *gotUserCM[0].ConfigMap != (pkiv1.ConfigMapReference{Namespace: "openshift-config", Name: "user-ca-bundle"}) {
		t.Fatalf("expected [ConfigMap openshift-config/user-ca-bundle], got %+v", gotUserCM)
	}

	// Shared thumbprint matching all three sources must record all three references once each.
	gotShared := c.resolveThumbprintSources(def, tpShared, sourceConfigMaps)
	if len(gotShared) != 3 {
		t.Fatalf("expected 3 references for shared thumbprint, got %d: %+v", len(gotShared), gotShared)
	}
	if gotShared[0].Type != pkiv1.CABundleSourceTypeSigningCertificate || gotShared[0].SigningCertificate.Name != "signer-def-3" {
		t.Fatalf("unexpected first shared ref: %+v", gotShared[0])
	}
	if gotShared[1].Type != pkiv1.CABundleSourceTypeCABundle || gotShared[1].CABundle.Name != "nested-ca-def-1" {
		t.Fatalf("unexpected second shared ref: %+v", gotShared[1])
	}
	if gotShared[2].Type != pkiv1.CABundleSourceTypeConfigMap || *gotShared[2].ConfigMap != (pkiv1.ConfigMapReference{Namespace: "openshift-config", Name: "user-ca-bundle"}) {
		t.Fatalf("unexpected third shared ref: %+v", gotShared[2])
	}

	gotUnknown := c.resolveThumbprintSources(def, tpUnknown, sourceConfigMaps)
	if len(gotUnknown) != 0 {
		t.Fatalf("expected no sources for unknown thumbprint, got %+v", gotUnknown)
	}
}

func TestQueueKeyFunctions(t *testing.T) {
	pkiInformers := pkiinformers.NewSharedInformerFactory(nil, 0)
	defInformer := pkiInformers.Pki().V1().CABundleDefinitions()
	bundleInformer := pkiInformers.Pki().V1().CABundles()
	caBundlesByDef, err := index.CABundlesByDefinition(bundleInformer)
	if err != nil {
		t.Fatalf("CABundlesByDefinition failed: %v", err)
	}
	defsBySourceSignerDef, err := index.CABundleDefinitionsBySourceSigningCertDef(defInformer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceSigningCertDef failed: %v", err)
	}
	defsBySourceBundleDef, err := index.CABundleDefinitionsBySourceCABundleDef(defInformer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceCABundleDef failed: %v", err)
	}
	defsBySourceConfigMap, err := index.CABundleDefinitionsBySourceConfigMap(defInformer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceConfigMap failed: %v", err)
	}

	for _, def := range []*pkiv1.CABundleDefinition{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "nested-ca"},
			Spec: &pkiv1.CABundleDefinitionSpec{
				Sources: []pkiv1.CABundleDefinitionSource{
					{
						Type:                         pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition,
						SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "agg-ca"},
			Spec: &pkiv1.CABundleDefinitionSpec{
				Sources: []pkiv1.CABundleDefinitionSource{
					{
						Type:               pkiv1.CABundleDefinitionSourceTypeCABundleDefinition,
						CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "nested-ca"},
					},
					{
						Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
						ConfigMap: &pkiv1.ConfigMapReference{Namespace: "openshift-config", Name: "user-ca"},
					},
				},
			},
		},
	} {
		if err := defInformer.Informer().GetIndexer().Add(def); err != nil {
			t.Fatalf("failed to add CABundleDefinition: %v", err)
		}
	}

	for _, bundle := range []*pkiv1.CABundle{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "nested-ca-0"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "nested-ca"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "agg-ca-0"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "agg-ca"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "other-ca-0"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "other-ca"},
			},
		},
	} {
		if err := bundleInformer.Informer().GetIndexer().Add(bundle); err != nil {
			t.Fatalf("failed to add CABundle: %v", err)
		}
	}

	c := &caBundleController{
		caBundleDefLister:     defInformer.Lister(),
		caBundleLister:        bundleInformer.Lister(),
		caBundlesByDef:        caBundlesByDef,
		defsBySourceSignerDef: defsBySourceSignerDef,
		defsBySourceBundleDef: defsBySourceBundleDef,
		defsBySourceConfigMap: defsBySourceConfigMap,
	}

	// Updating nested-ca-0 enqueues itself and downstream agg-ca-0.
	if got := c.queueKeysForCABundle(&pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{Name: "nested-ca-0"},
		Spec:       &pkiv1.CABundleSpec{CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "nested-ca"}},
	}); !slices.Equal(got, []string{"agg-ca-0", "nested-ca-0"}) {
		t.Fatalf("queueKeysForCABundle(nested-ca-0) = %v, want [agg-ca-0 nested-ca-0]", got)
	}

	// A CABundle with no downstream dependents enqueues only itself.
	if got := c.queueKeysForCABundle(&pkiv1.CABundle{
		ObjectMeta: metav1.ObjectMeta{Name: "other-ca-0"},
		Spec:       &pkiv1.CABundleSpec{CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "other-ca"}},
	}); !slices.Equal(got, []string{"other-ca-0"}) {
		t.Fatalf("queueKeysForCABundle(other-ca-0) = %v, want [other-ca-0]", got)
	}

	// Updating signer-a enqueues nested-ca-0.
	if got := c.queueKeysForSigningCertificate(&pkiv1.SigningCertificate{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-a-0"},
		Spec:       &pkiv1.SigningCertificateSpec{SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"}},
	}); !slices.Equal(got, []string{"nested-ca-0"}) {
		t.Fatalf("queueKeysForSigningCertificate(signer-a-0) = %v, want [nested-ca-0]", got)
	}

	// Updating raw ConfigMap openshift-config/user-ca enqueues agg-ca-0.
	if got := c.queueKeysForSourceConfigMap(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-config", Name: "user-ca"},
	}); !slices.Equal(got, []string{"agg-ca-0"}) {
		t.Fatalf("queueKeysForSourceConfigMap(user-ca) = %v, want [agg-ca-0]", got)
	}

	// Updating CABundleDefinition agg-ca enqueues agg-ca-0.
	if got := c.queueKeysForCABundleDefinition(&pkiv1.CABundleDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "agg-ca"},
	}); !slices.Equal(got, []string{"agg-ca-0"}) {
		t.Fatalf("queueKeysForCABundleDefinition(agg-ca) = %v, want [agg-ca-0]", got)
	}
}
