package pkicontrollermanager_test

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	pkiv1 "github.com/openshift/api/pki/v1"
	"github.com/openshift/library-go/pkg/controller/factory"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/cabundle"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/leafcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager/controller/signingcertificate"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/test/snapshotjournal"
)

// TestPKIControllerManagerSnapshots exercises pki-controller-manager through
// pkicontrollermanager.BuildControllers against frozen must-gather snapshots
// and verifies recorded mutation journals against checked-in scenario archives
// (*.mime). Each scenario controls which controllers run via "controllers:" in
// its scenario.yaml (omitting it runs all controllers).
//
// To regenerate expected mutations after intentional changes:
//
//	go test ./pkg/pkicontrollermanager -update
func TestPKIControllerManagerSnapshots(t *testing.T) {
	suites := []string{
		"signing-certificate-definition",
		"ca-bundle-definition",
		"leaf-certificate-definition",
		"signing-certificate",
		"signing-certificate-status",
		"ca-bundle",
		"ca-bundle-status",
		"leaf-certificate",
		"leaf-certificate-status",
		"all-controllers",
	}

	discovery := pkiDiscovery(t)
	for _, suite := range suites {
		t.Run(suite, func(t *testing.T) {
			t.Parallel()
			snapshotjournal.RunDir(t, filepath.Join("testdata", suite), func(t *testing.T, sc *snapshotjournal.Scenario) {
				t.Parallel()
				if strings.TrimSpace(sc.Description) == "" {
					t.Fatalf("scenario %q must specify a non-empty description", sc.Name)
				}
				sc.Assemble = assemblePKIControllerManager
				sc.Discovery = discovery
			})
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

	signingCertCtrlName := factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, signingcertificate.ControllerName)
	caBundleCtrlName := factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, cabundle.ControllerName)
	leafCertCtrlName := factory.ControllerInstanceName(pkicontrollermanager.ControllerInstancePrefix, leafcertificate.ControllerName)

	adapted := make([]snapshotjournal.NamedSync, 0, len(controllerSet.Controllers))
	for _, ctrl := range controllerSet.Controllers {
		switch snapshotjournal.ControllerName(ctrl) {
		case signingCertCtrlName:
			lister := controllerSet.PKIInformers.Pki().V1().SigningCertificates().Lister()
			adapted = append(adapted, snapshotjournal.AdaptKeyedController(ctrl, func() ([]string, error) {
				items, err := lister.List(labels.Everything())
				if err != nil {
					return nil, err
				}
				names := make([]string, 0, len(items))
				for _, item := range items {
					names = append(names, item.Name)
				}
				sort.Strings(names)
				return names, nil
			}))
		case caBundleCtrlName:
			lister := controllerSet.PKIInformers.Pki().V1().CABundles().Lister()
			adapted = append(adapted, snapshotjournal.AdaptKeyedController(ctrl, func() ([]string, error) {
				items, err := lister.List(labels.Everything())
				if err != nil {
					return nil, err
				}
				names := make([]string, 0, len(items))
				for _, item := range items {
					names = append(names, item.Name)
				}
				sort.Strings(names)
				return names, nil
			}))
		case leafCertCtrlName:
			lister := controllerSet.PKIInformers.Pki().V1().LeafCertificates().Lister()
			adapted = append(adapted, snapshotjournal.AdaptKeyedController(ctrl, func() ([]string, error) {
				items, err := lister.List(labels.Everything())
				if err != nil {
					return nil, err
				}
				names := make([]string, 0, len(items))
				for _, item := range items {
					names = append(names, item.Name)
				}
				sort.Strings(names)
				return names, nil
			}))
		default:
			adapted = append(adapted, snapshotjournal.AdaptController(ctrl))
		}
	}

	return &snapshotjournal.Assembly{
		Informers:   informers,
		Controllers: adapted,
	}, nil
}

// pkiDiscovery builds minimal /api and /apis aggregated discovery documents
// covering only the core (secrets, configmaps) and pki.openshift.io/v1
// resources exercised by pki-controller-manager.
func pkiDiscovery(t *testing.T) snapshotjournal.Discovery {
	t.Helper()

	coreResource := func(plural, kind string) apidiscoveryv2.APIResourceDiscovery {
		return apidiscoveryv2.APIResourceDiscovery{
			Resource: plural,
			ResponseKind: &metav1.GroupVersionKind{
				Version: "v1",
				Kind:    kind,
			},
			Scope: apidiscoveryv2.ScopeNamespace,
		}
	}
	pkiResource := func(plural, kind string) apidiscoveryv2.APIResourceDiscovery {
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

	apiBytes, err := snapshotjournal.MarshalAPIGroupDiscovery(apidiscoveryv2.APIGroupDiscovery{
		Versions: []apidiscoveryv2.APIVersionDiscovery{
			{
				Version: "v1",
				Resources: []apidiscoveryv2.APIResourceDiscovery{
					coreResource("configmaps", "ConfigMap"),
					coreResource("secrets", "Secret"),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal core /api discovery: %v", err)
	}

	apisBytes, err := snapshotjournal.MarshalAPIGroupDiscovery(apidiscoveryv2.APIGroupDiscovery{
		ObjectMeta: metav1.ObjectMeta{
			Name: pkiv1.GroupName,
		},
		Versions: []apidiscoveryv2.APIVersionDiscovery{
			{
				Version: pkiv1.GroupVersion.Version,
				Resources: []apidiscoveryv2.APIResourceDiscovery{
					pkiResource("signingcertificatedefinitions", "SigningCertificateDefinition"),
					pkiResource("signingcertificates", "SigningCertificate"),
					pkiResource("cabundledefinitions", "CABundleDefinition"),
					pkiResource("cabundles", "CABundle"),
					pkiResource("leafcertificatedefinitions", "LeafCertificateDefinition"),
					pkiResource("leafcertificates", "LeafCertificate"),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal pki /apis discovery: %v", err)
	}

	return snapshotjournal.Discovery{
		API:  apiBytes,
		APIs: apisBytes,
	}
}
