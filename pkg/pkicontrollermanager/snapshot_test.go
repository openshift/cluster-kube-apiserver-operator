package pkicontrollermanager_test

import (
	"context"
	"path/filepath"
	"testing"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	pkiv1 "github.com/openshift/api/pki/v1"
	"github.com/openshift/library-go/pkg/controller/factory"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/cabundledefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/signingcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/signingcertificatedefinition"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/test/snapshotjournal"
)

// TestPKIControllerManagerSnapshots exercises each controller in
// pki-controller-manager through pkicontrollermanager.BuildControllers against
// frozen must-gather snapshots and verifies recorded mutation journals against
// checked-in golden expectations.
//
// To regenerate golden files after intentional changes:
//
//	go test ./pkg/pkicontrollermanager -update
func TestPKIControllerManagerSnapshots(t *testing.T) {
	suites := []struct {
		name           string
		testdataSubdir string
		controllers    []string
	}{
		{
			name:           "signing-certificate-definition",
			testdataSubdir: "signing-certificate-definition",
			controllers: []string{
				factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, signingcertificatedefinition.ControllerName),
			},
		},
		{
			name:           "ca-bundle-definition",
			testdataSubdir: "ca-bundle-definition",
			controllers: []string{
				factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, cabundledefinition.ControllerName),
			},
		},
		{
			name:           "signing-certificate",
			testdataSubdir: "signing-certificate",
			controllers: []string{
				factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, signingcertificate.ControllerName),
			},
		},
	}

	extraAPIGroups := pkiExtraAPIGroups()
	for _, suite := range suites {
		t.Run(suite.name, func(t *testing.T) {
			scenarios := snapshotjournal.DiscoverScenarios(t, filepath.Join("testdata", suite.testdataSubdir), assemblePKIControllerManager)
			for i := range scenarios {
				scenarios[i].ExtraAPIGroups = extraAPIGroups
				scenarios[i].Controllers = suite.controllers
			}
			snapshotjournal.RunScenarios(t, scenarios)
		})
	}
}

func assemblePKIControllerManager(ctx context.Context, env *snapshotjournal.Env) (*snapshotjournal.Assembly, error) {
	input, err := pkicontrollermanager.NewControllerInputFromRESTConfigAndClient(
		env.RESTConfig(),
		env.HTTPClient(),
		env.Clock,
		env.Recorder,
	)
	if err != nil {
		return nil, err
	}

	controllerSet, err := pkicontrollermanager.BuildControllers(ctx, input)
	if err != nil {
		return nil, err
	}

	informers := make([]snapshotjournal.InformerFactory, 0, len(controllerSet.Informers))
	for _, inf := range controllerSet.Informers {
		informers = append(informers, inf)
	}

	return &snapshotjournal.Assembly{
		Informers:   informers,
		Controllers: snapshotjournal.AdaptControllers(controllerSet.Controllers...),
	}, nil
}

// pkiExtraAPIGroups registers pki.openshift.io/v1 in manifestclient's /apis
// discovery document until library-go's embedded default discovery includes it.
func pkiExtraAPIGroups() []apidiscoveryv2.APIGroupDiscovery {
	resource := func(plural, kind string) apidiscoveryv2.APIResourceDiscovery {
		return apidiscoveryv2.APIResourceDiscovery{
			Resource: plural,
			ResponseKind: &metav1.GroupVersionKind{
				Group:   pkiv1.GroupName,
				Version: pkiv1.GroupVersion.Version,
				Kind:    kind,
			},
			Scope: apidiscoveryv2.ScopeCluster,
		}
	}

	return []apidiscoveryv2.APIGroupDiscovery{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: pkiv1.GroupName,
			},
			Versions: []apidiscoveryv2.APIVersionDiscovery{
				{
					Version: pkiv1.GroupVersion.Version,
					Resources: []apidiscoveryv2.APIResourceDiscovery{
						resource("signingcertificatedefinitions", "SigningCertificateDefinition"),
						resource("signingcertificates", "SigningCertificate"),
						resource("cabundledefinitions", "CABundleDefinition"),
						resource("cabundles", "CABundle"),
						resource("leafcertificatedefinitions", "LeafCertificateDefinition"),
						resource("leafcertificates", "LeafCertificate"),
					},
				},
			},
		},
	}
}
