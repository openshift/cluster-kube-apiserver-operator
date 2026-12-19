package index

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiinformers "github.com/openshift/client-go/pki/informers/externalversions"
)

func TestSigningCertificateByDefinitionIndex(t *testing.T) {
	factory := pkiinformers.NewSharedInformerFactory(nil, 0)
	informer := factory.Pki().V1().SigningCertificates()

	idx, err := SigningCertificatesByDefinition(informer)
	if err != nil {
		t.Fatalf("SigningCertificatesByDefinition failed: %v", err)
	}
	// Idempotent registration should not error.
	if _, err := SigningCertificatesByDefinition(informer); err != nil {
		t.Fatalf("second SigningCertificatesByDefinition failed: %v", err)
	}

	indexer := informer.Informer().GetIndexer()
	for _, cert := range []*pkiv1.SigningCertificate{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "def-a-0"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "def-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "def-a-1"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "def-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "def-b-0"},
			Spec: &pkiv1.SigningCertificateSpec{
				SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "def-b"},
			},
		},
	} {
		if err := indexer.Add(cert); err != nil {
			t.Fatalf("failed to add cert %q: %v", cert.Name, err)
		}
	}

	got, err := idx.Get("def-a")
	if err != nil {
		t.Fatalf("idx.Get(def-a) failed: %v", err)
	}
	gotNames := make([]string, 0, len(got))
	for _, c := range got {
		gotNames = append(gotNames, c.Name)
	}
	slices.Sort(gotNames)
	if !slices.Equal(gotNames, []string{"def-a-0", "def-a-1"}) {
		t.Fatalf("got cert names %v, want [def-a-0 def-a-1]", gotNames)
	}

	empty, err := idx.Get("def-missing")
	if err != nil {
		t.Fatalf("lookup for missing definition failed: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected no certs for def-missing, got %v", empty)
	}

	// Zero-value Index is safely a no-op.
	var zero Index[string, *pkiv1.SigningCertificate]
	if got, err := zero.Get("def-a"); err != nil || len(got) != 0 {
		t.Fatalf("expected zero Index.Get to return (nil, nil), got (%v, %v)", got, err)
	}
}

func TestCABundleByDefinitionIndex(t *testing.T) {
	factory := pkiinformers.NewSharedInformerFactory(nil, 0)
	informer := factory.Pki().V1().CABundles()

	idx, err := CABundlesByDefinition(informer)
	if err != nil {
		t.Fatalf("CABundlesByDefinition failed: %v", err)
	}
	if _, err := CABundlesByDefinition(informer); err != nil {
		t.Fatalf("second CABundlesByDefinition failed: %v", err)
	}

	indexer := informer.Informer().GetIndexer()
	for _, bundle := range []*pkiv1.CABundle{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-a-0"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ca-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-a-1"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ca-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-b-0"},
			Spec: &pkiv1.CABundleSpec{
				CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ca-b"},
			},
		},
	} {
		if err := indexer.Add(bundle); err != nil {
			t.Fatalf("failed to add CABundle %q: %v", bundle.Name, err)
		}
	}

	got, err := idx.Get("ca-a")
	if err != nil {
		t.Fatalf("idx.Get(ca-a) failed: %v", err)
	}
	gotNames := make([]string, 0, len(got))
	for _, b := range got {
		gotNames = append(gotNames, b.Name)
	}
	slices.Sort(gotNames)
	if !slices.Equal(gotNames, []string{"ca-a-0", "ca-a-1"}) {
		t.Fatalf("got bundle names %v, want [ca-a-0 ca-a-1]", gotNames)
	}
}

func TestLeafCertificateByDefinitionIndex(t *testing.T) {
	factory := pkiinformers.NewSharedInformerFactory(nil, 0)
	informer := factory.Pki().V1().LeafCertificates()

	idx, err := LeafCertificatesByDefinition(informer)
	if err != nil {
		t.Fatalf("LeafCertificatesByDefinition failed: %v", err)
	}
	if _, err := LeafCertificatesByDefinition(informer); err != nil {
		t.Fatalf("second LeafCertificatesByDefinition failed: %v", err)
	}

	indexer := informer.Informer().GetIndexer()
	for _, cert := range []*pkiv1.LeafCertificate{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf-a-0"},
			Spec: &pkiv1.LeafCertificateSpec{
				LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "leaf-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf-a-1"},
			Spec: &pkiv1.LeafCertificateSpec{
				LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "leaf-a"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf-b-0"},
			Spec: &pkiv1.LeafCertificateSpec{
				LeafCertificateDefinition: &pkiv1.LeafCertificateDefinitionReference{Name: "leaf-b"},
			},
		},
	} {
		if err := indexer.Add(cert); err != nil {
			t.Fatalf("failed to add LeafCertificate %q: %v", cert.Name, err)
		}
	}

	got, err := idx.Get("leaf-a")
	if err != nil {
		t.Fatalf("idx.Get(leaf-a) failed: %v", err)
	}
	gotNames := make([]string, 0, len(got))
	for _, c := range got {
		gotNames = append(gotNames, c.Name)
	}
	slices.Sort(gotNames)
	if !slices.Equal(gotNames, []string{"leaf-a-0", "leaf-a-1"}) {
		t.Fatalf("got cert names %v, want [leaf-a-0 leaf-a-1]", gotNames)
	}
}

func TestCABundleDefinitionSourceIndexes(t *testing.T) {
	factory := pkiinformers.NewSharedInformerFactory(nil, 0)
	informer := factory.Pki().V1().CABundleDefinitions()

	bySignerIdx, err := CABundleDefinitionsBySourceSigningCertDef(informer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceSigningCertDef failed: %v", err)
	}
	if _, err := CABundleDefinitionsBySourceSigningCertDef(informer); err != nil {
		t.Fatalf("second CABundleDefinitionsBySourceSigningCertDef failed: %v", err)
	}
	byBundleIdx, err := CABundleDefinitionsBySourceCABundleDef(informer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceCABundleDef failed: %v", err)
	}
	byCMIdx, err := CABundleDefinitionsBySourceConfigMap(informer)
	if err != nil {
		t.Fatalf("CABundleDefinitionsBySourceConfigMap failed: %v", err)
	}

	indexer := informer.Informer().GetIndexer()
	for _, def := range []*pkiv1.CABundleDefinition{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-1"},
			Spec: &pkiv1.CABundleDefinitionSpec{
				Sources: []pkiv1.CABundleDefinitionSource{
					{
						Type:                         pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition,
						SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"},
					},
					{
						Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
						ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "raw-ca"},
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-2"},
			Spec: &pkiv1.CABundleDefinitionSpec{
				Sources: []pkiv1.CABundleDefinitionSource{
					{
						Type:               pkiv1.CABundleDefinitionSourceTypeCABundleDefinition,
						CABundleDefinition: &pkiv1.CABundleDefinitionReference{Name: "ca-1"},
					},
					{
						Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
						ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "raw-ca"},
					},
					// Duplicate ConfigMap source should be deduplicated.
					{
						Type:      pkiv1.CABundleDefinitionSourceTypeConfigMap,
						ConfigMap: &pkiv1.ConfigMapReference{Namespace: "ns-a", Name: "raw-ca"},
					},
				},
			},
		},
	} {
		if err := indexer.Add(def); err != nil {
			t.Fatalf("failed to add CABundleDefinition %q: %v", def.Name, err)
		}
	}

	bySigner, err := bySignerIdx.Get("signer-a")
	if err != nil || len(bySigner) != 1 || bySigner[0].Name != "ca-1" {
		t.Fatalf("bySignerIdx.Get(signer-a) = (%v, %v), want [ca-1]", bySigner, err)
	}

	byBundle, err := byBundleIdx.Get("ca-1")
	if err != nil || len(byBundle) != 1 || byBundle[0].Name != "ca-2" {
		t.Fatalf("byBundleIdx.Get(ca-1) = (%v, %v), want [ca-2]", byBundle, err)
	}

	byCM, err := byCMIdx.Get(types.NamespacedName{Namespace: "ns-a", Name: "raw-ca"})
	if err != nil {
		t.Fatalf("byCMIdx.Get(ns-a/raw-ca) failed: %v", err)
	}
	cmNames := make([]string, 0, len(byCM))
	for _, d := range byCM {
		cmNames = append(cmNames, d.Name)
	}
	slices.Sort(cmNames)
	if !slices.Equal(cmNames, []string{"ca-1", "ca-2"}) {
		t.Fatalf("byCMIdx.Get(ns-a/raw-ca) = %v, want [ca-1 ca-2]", cmNames)
	}
}

func TestLeafAndSigningCertificateDefinitionIndexes(t *testing.T) {
	factory := pkiinformers.NewSharedInformerFactory(nil, 0)
	leafDefInf := factory.Pki().V1().LeafCertificateDefinitions()
	signerDefInf := factory.Pki().V1().SigningCertificateDefinitions()

	leafDefsBySignerIdx, err := LeafCertificateDefinitionsBySigningCertDef(leafDefInf)
	if err != nil {
		t.Fatalf("LeafCertificateDefinitionsBySigningCertDef failed: %v", err)
	}
	leafDefsBySecretIdx, err := LeafCertificateDefinitionsBySecret(leafDefInf)
	if err != nil {
		t.Fatalf("LeafCertificateDefinitionsBySecret failed: %v", err)
	}
	signerDefsBySecretIdx, err := SigningCertificateDefinitionsBySecret(signerDefInf)
	if err != nil {
		t.Fatalf("SigningCertificateDefinitionsBySecret failed: %v", err)
	}
	signerDefsByIssuerIdx, err := SigningCertificateDefinitionsByIssuer(signerDefInf)
	if err != nil {
		t.Fatalf("SigningCertificateDefinitionsByIssuer failed: %v", err)
	}

	if err := leafDefInf.Informer().GetIndexer().Add(&pkiv1.LeafCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-a"},
		Spec: &pkiv1.LeafCertificateDefinitionSpec{
			SigningCertificateDefinition: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"},
			Secret:                       &pkiv1.SecretReference{Namespace: "ns-a", Name: "leaf-secret"},
		},
	}); err != nil {
		t.Fatalf("failed to add LeafCertificateDefinition: %v", err)
	}
	if err := signerDefInf.Informer().GetIndexer().Add(&pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "signer-a"},
		Spec: &pkiv1.SigningCertificateDefinitionSpec{
			Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "signer-secret"},
		},
	}); err != nil {
		t.Fatalf("failed to add SigningCertificateDefinition: %v", err)
	}
	if err := signerDefInf.Informer().GetIndexer().Add(&pkiv1.SigningCertificateDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "intermediate-a"},
		Spec: &pkiv1.SigningCertificateDefinitionSpec{
			Issuer: &pkiv1.SigningCertificateDefinitionReference{Name: "signer-a"},
			Secret: &pkiv1.SecretReference{Namespace: "ns-a", Name: "intermediate-secret"},
		},
	}); err != nil {
		t.Fatalf("failed to add intermediate SigningCertificateDefinition: %v", err)
	}

	bySigner, err := leafDefsBySignerIdx.Get("signer-a")
	if err != nil || len(bySigner) != 1 || bySigner[0].Name != "leaf-a" {
		t.Fatalf("leafDefsBySignerIdx.Get(signer-a) = (%v, %v), want [leaf-a]", bySigner, err)
	}
	byLeafSecret, err := leafDefsBySecretIdx.Get(types.NamespacedName{Namespace: "ns-a", Name: "leaf-secret"})
	if err != nil || len(byLeafSecret) != 1 || byLeafSecret[0].Name != "leaf-a" {
		t.Fatalf("leafDefsBySecretIdx.Get(ns-a/leaf-secret) = (%v, %v), want [leaf-a]", byLeafSecret, err)
	}
	bySignerSecret, err := signerDefsBySecretIdx.Get(types.NamespacedName{Namespace: "ns-a", Name: "signer-secret"})
	if err != nil || len(bySignerSecret) != 1 || bySignerSecret[0].Name != "signer-a" {
		t.Fatalf("signerDefsBySecretIdx.Get(ns-a/signer-secret) = (%v, %v), want [signer-a]", bySignerSecret, err)
	}
	byIssuer, err := signerDefsByIssuerIdx.Get("signer-a")
	if err != nil || len(byIssuer) != 1 || byIssuer[0].Name != "intermediate-a" {
		t.Fatalf("signerDefsByIssuerIdx.Get(signer-a) = (%v, %v), want [intermediate-a]", byIssuer, err)
	}
}
