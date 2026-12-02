package certlifecyclecontroller

import (
	"strings"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/pki"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/certrotationcontroller"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
)

const (
	op  = operatorclient.OperatorNamespace
	tgt = operatorclient.TargetNamespace
	ocm = operatorclient.GlobalMachineSpecifiedConfigNamespace
)

type fakeKeys struct {
	profileName string
}

func (fakeKeys) Inputs() []factory.Informer { return nil }

func (fakeKeys) Resolve(pki.CertificateType) (crypto.KeyPairGenerator, error) { return nil, nil }

func newFakeKeys(profileName string) certlifecycle.KeySource {
	return fakeKeys{profileName: profileName}
}

func testHostnames() Hostnames {
	static := func(names ...string) certlifecycle.HostnameSource {
		return certlifecycle.StaticHostnames(names...)
	}
	return Hostnames{
		ServiceNetwork:       static("service-network"),
		ExternalLoadBalancer: static("external"),
		InternalLoadBalancer: static("internal"),
	}
}

func testDurations() certrotationcontroller.Durations {
	return certrotationcontroller.RotationDurations(nil)
}

func checkCertificate(t *testing.T, c certlifecycle.Certificate, namespace, secret string, validity, renewAfter time.Duration, profileName string) {
	t.Helper()
	if c.Secret != certlifecycle.Ref(namespace, secret) {
		t.Errorf("secret: expected %s/%s, got %v", namespace, secret, c.Secret)
	}
	if c.Lifetime.Validity != validity || c.Lifetime.RenewAfter != renewAfter {
		t.Errorf("lifetime: expected %v/%v, got %v/%v", validity, renewAfter, c.Lifetime.Validity, c.Lifetime.RenewAfter)
	}
	keys, ok := c.Keys.(fakeKeys)
	if !ok || keys.profileName != profileName {
		t.Errorf("profile name: expected %q, got %#v", profileName, c.Keys)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
	if c.Ownership.Component != "kube-apiserver" || c.Ownership.Description == "" || c.Ownership.TestName == "" || c.Ownership.AutoRegenerateAfterOfflineExpiry == "" {
		t.Errorf("incomplete ownership: %+v", c.Ownership)
	}
}

func TestSpecInventoryRoots(t *testing.T) {
	d := testDurations()

	testCases := []struct {
		name              string
		namespace         string
		secretOrConfigMap string
		validity          time.Duration
		renewAfter        time.Duration
		profileName       string
		bundleName        string
		bundleConfigMap   string
	}{
		{
			name:              "AggregatorClientSigner",
			namespace:         op,
			secretOrConfigMap: "aggregator-client-signer",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.aggregator-front-proxy-signer",
			bundleName:        "AggregatorClientSigner",
			bundleConfigMap:   ocm + "/kube-apiserver-aggregator-client-ca",
		},
		{
			name:              "KubeAPIServerToKubeletSigner",
			namespace:         op,
			secretOrConfigMap: "kube-apiserver-to-kubelet-signer",
			validity:          d.DevYear,
			renewAfter:        d.DevTenMonth,
			profileName:       "kube-apiserver.kubelet-client-signer",
			bundleName:        "KubeAPIServerToKubeletSigner",
			bundleConfigMap:   op + "/kube-apiserver-to-kubelet-client-ca",
		},
		{
			name:              "LocalhostServingSigner",
			namespace:         op,
			secretOrConfigMap: "localhost-serving-signer",
			validity:          d.Forever,
			renewAfter:        d.ForeverRefresh,
			profileName:       "kube-apiserver.localhost-serving-signer",
			bundleName:        "LocalhostServingSigner",
			bundleConfigMap:   op + "/localhost-serving-ca",
		},
		{
			name:              "ServiceNetworkServingSigner",
			namespace:         op,
			secretOrConfigMap: "service-network-serving-signer",
			validity:          d.Forever,
			renewAfter:        d.ForeverRefresh,
			profileName:       "kube-apiserver.service-network-serving-signer",
			bundleName:        "ServiceNetworkServingSigner",
			bundleConfigMap:   op + "/service-network-serving-ca",
		},
		{
			name:              "LoadBalancerServingSigner",
			namespace:         op,
			secretOrConfigMap: "loadbalancer-serving-signer",
			validity:          d.Forever,
			renewAfter:        d.ForeverRefresh,
			profileName:       "kube-apiserver.loadbalancer-serving-signer",
			bundleName:        "LoadBalancerServingSigner",
			bundleConfigMap:   op + "/loadbalancer-serving-ca",
		},
		{
			name:              "LocalhostRecoveryServingSigner",
			namespace:         op,
			secretOrConfigMap: "localhost-recovery-serving-signer",
			validity:          d.Forever,
			renewAfter:        d.ForeverRefresh,
			profileName:       "kube-apiserver.localhost-recovery-serving-signer",
			bundleName:        "LocalhostRecoveryServingSigner",
			bundleConfigMap:   op + "/localhost-recovery-serving-ca",
		},
		{
			name:              "KubeControlPlaneSigner",
			namespace:         op,
			secretOrConfigMap: "kube-control-plane-signer",
			validity:          2 * d.DevMonth,
			renewAfter:        d.DevMonth,
			profileName:       "kube-apiserver.control-plane-client-signer",
			bundleName:        "KubeControlPlaneSigner",
			bundleConfigMap:   op + "/kube-control-plane-signer-ca",
		},
		{
			name:              "NodeSystemAdminSigner",
			namespace:         op,
			secretOrConfigMap: "node-system-admin-signer",
			validity:          3 * d.DevYear,
			renewAfter:        3 * d.DevTenMonth,
			profileName:       "kube-apiserver.node-system-admin-signer",
			bundleName:        "NodeSystemAdminSigner",
			bundleConfigMap:   op + "/node-system-admin-ca",
		},
	}

	specs := Specs(Routine, d, newFakeKeys, testHostnames())
	if len(specs.Roots) != 8 || len(specs.Bundles) != 8 || len(specs.Leaves) != 12 {
		t.Fatalf("expected 8 roots, 8 bundles and 12 leaves, got %d, %d, %d", len(specs.Roots), len(specs.Bundles), len(specs.Leaves))
	}
	if len(testCases) != 8 {
		t.Fatalf("test table is incomplete")
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			root := specs.Roots[i]
			if root.Name != tc.name {
				t.Fatalf("name: expected %q, got %q", tc.name, root.Name)
			}
			checkCertificate(t, root, tc.namespace, tc.secretOrConfigMap, tc.validity, tc.renewAfter, tc.profileName)
			if _, ok := root.Template.(certlifecycle.CATemplate); !ok {
				t.Errorf("expected a CATemplate, got %T", root.Template)
			}
			if _, ok := root.IssuerRefs(); ok {
				t.Errorf("root must be self-signed")
			}

			bundle := specs.Bundles[i]
			if bundle.Name != tc.bundleName {
				t.Errorf("bundle name: expected %q, got %q", tc.bundleName, bundle.Name)
			}
			ns, name, _ := strings.Cut(tc.bundleConfigMap, "/")
			if bundle.ConfigMap != certlifecycle.Ref(ns, name) {
				t.Errorf("bundle configmap: expected %s, got %v", tc.bundleConfigMap, bundle.ConfigMap)
			}
			if len(bundle.Trusts) != 1 || bundle.Trusts[0].Name != tc.name {
				t.Errorf("bundle must trust exactly %s, got %v", tc.name, bundle.Trusts)
			}
			if bundle.Mode != certlifecycle.RoutineBundle {
				t.Errorf("expected RoutineBundle, got %v", bundle.Mode)
			}
			if err := bundle.Validate(); err != nil {
				t.Errorf("bundle Validate: %v", err)
			}
		})
	}
}

func TestSpecInventoryLeaves(t *testing.T) {
	d := testDurations()

	testCases := []struct {
		name              string
		namespace         string
		secretOrConfigMap string
		validity          time.Duration
		renewAfter        time.Duration
		profileName       string
		issuer            string
		trustedVia        string
	}{
		{
			name:              "AggregatorProxyClient",
			namespace:         tgt,
			secretOrConfigMap: "aggregator-client",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.aggregator-front-proxy-client",
			issuer:            "aggregator-client-signer",
			trustedVia:        ocm + "/kube-apiserver-aggregator-client-ca",
		},
		{
			name:              "KubeAPIServerToKubeletClient",
			namespace:         tgt,
			secretOrConfigMap: "kubelet-client",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.kubelet-client",
			issuer:            "kube-apiserver-to-kubelet-signer",
			trustedVia:        op + "/kube-apiserver-to-kubelet-client-ca",
		},
		{
			name:              "LocalhostServing",
			namespace:         tgt,
			secretOrConfigMap: "localhost-serving-cert-certkey",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.localhost-serving",
			issuer:            "localhost-serving-signer",
			trustedVia:        op + "/localhost-serving-ca",
		},
		{
			name:              "ServiceNetworkServing",
			namespace:         tgt,
			secretOrConfigMap: "service-network-serving-certkey",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.service-network-serving",
			issuer:            "service-network-serving-signer",
			trustedVia:        op + "/service-network-serving-ca",
		},
		{
			name:              "ExternalLoadBalancerServing",
			namespace:         tgt,
			secretOrConfigMap: "external-loadbalancer-serving-certkey",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.external-loadbalancer-serving",
			issuer:            "loadbalancer-serving-signer",
			trustedVia:        op + "/loadbalancer-serving-ca",
		},
		{
			name:              "InternalLoadBalancerServing",
			namespace:         tgt,
			secretOrConfigMap: "internal-loadbalancer-serving-certkey",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.internal-loadbalancer-serving",
			issuer:            "loadbalancer-serving-signer",
			trustedVia:        op + "/loadbalancer-serving-ca",
		},
		{
			name:              "LocalhostRecoveryServing",
			namespace:         tgt,
			secretOrConfigMap: "localhost-recovery-serving-certkey",
			validity:          d.Forever,
			renewAfter:        d.ForeverRefresh,
			profileName:       "kube-apiserver.localhost-recovery-serving",
			issuer:            "localhost-recovery-serving-signer",
			trustedVia:        op + "/localhost-recovery-serving-ca",
		},
		{
			name:              "KubeControllerManagerClient",
			namespace:         ocm,
			secretOrConfigMap: "kube-controller-manager-client-cert-key",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.kube-controller-manager-client",
			issuer:            "kube-control-plane-signer",
			trustedVia:        op + "/kube-control-plane-signer-ca",
		},
		{
			name:              "KubeSchedulerClient",
			namespace:         ocm,
			secretOrConfigMap: "kube-scheduler-client-cert-key",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.kube-scheduler-client",
			issuer:            "kube-control-plane-signer",
			trustedVia:        op + "/kube-control-plane-signer-ca",
		},
		{
			name:              "ControlPlaneNodeAdminClient",
			namespace:         tgt,
			secretOrConfigMap: "control-plane-node-admin-client-cert-key",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.control-plane-node-admin-client",
			issuer:            "kube-control-plane-signer",
			trustedVia:        op + "/kube-control-plane-signer-ca",
		},
		{
			name:              "CheckEndpointsClient",
			namespace:         tgt,
			secretOrConfigMap: "check-endpoints-client-cert-key",
			validity:          d.Month,
			renewAfter:        d.Month / 2,
			profileName:       "kube-apiserver.check-endpoints-client",
			issuer:            "kube-control-plane-signer",
			trustedVia:        op + "/kube-control-plane-signer-ca",
		},
		{
			name:              "NodeSystemAdminClient",
			namespace:         op,
			secretOrConfigMap: "node-system-admin-client",
			validity:          2 * d.DevYear,
			renewAfter:        d.Month,
			profileName:       "kube-apiserver.node-system-admin-client",
			issuer:            "node-system-admin-signer",
			trustedVia:        op + "/node-system-admin-ca",
		},
	}

	specs := Specs(Routine, d, newFakeKeys, testHostnames())
	if len(specs.Leaves) != 12 || len(testCases) != 12 {
		t.Fatalf("expected 12 leaves and 12 test cases, got %d and %d", len(specs.Leaves), len(testCases))
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			leaf := specs.Leaves[i]
			if leaf.Name != tc.name {
				t.Fatalf("name: expected %q, got %q", tc.name, leaf.Name)
			}
			checkCertificate(t, leaf, tc.namespace, tc.secretOrConfigMap, tc.validity, tc.renewAfter, tc.profileName)
			refs, ok := leaf.IssuerRefs()
			if !ok {
				t.Fatalf("expected an issuer")
			}
			if refs.Secret != certlifecycle.Ref(op, tc.issuer) {
				t.Errorf("issuer: expected %s, got %v", tc.issuer, refs.Secret)
			}
			ns, name, _ := strings.Cut(tc.trustedVia, "/")
			if refs.TrustedVia != certlifecycle.Ref(ns, name) {
				t.Errorf("trusted via: expected %s, got %v", tc.trustedVia, refs.TrustedVia)
			}
		})
	}
}

func TestSpecInventoryTemplates(t *testing.T) {
	specs := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	byName := map[string]certlifecycle.Certificate{}
	for _, leaf := range specs.Leaves {
		byName[leaf.Name] = leaf
	}

	hostnames := func(t *testing.T, c certlifecycle.Certificate) []string {
		t.Helper()
		serving, ok := c.Template.(certlifecycle.ServingTemplate)
		if !ok {
			t.Fatalf("expected a ServingTemplate, got %T", c.Template)
		}
		names, err := serving.Hostnames.Get()
		if err != nil {
			t.Fatal(err)
		}
		return names
	}

	testCases := []struct {
		name              string
		expectedHostnames []string
		expectedUser      string
		expectedGroups    []string
	}{
		{
			name:         "AggregatorProxyClient",
			expectedUser: "system:openshift-aggregator",
		},
		{
			name:           "KubeAPIServerToKubeletClient",
			expectedUser:   "system:kube-apiserver",
			expectedGroups: []string{"kube-master"},
		},
		{
			name:         "KubeControllerManagerClient",
			expectedUser: "system:kube-controller-manager",
		},
		{
			name:         "KubeSchedulerClient",
			expectedUser: "system:kube-scheduler",
		},
		{
			name:           "ControlPlaneNodeAdminClient",
			expectedUser:   "system:control-plane-node-admin",
			expectedGroups: []string{"system:masters"},
		},
		{
			name:         "CheckEndpointsClient",
			expectedUser: "system:serviceaccount:openshift-kube-apiserver:check-endpoints",
		},
		{
			name:           "NodeSystemAdminClient",
			expectedUser:   "system:admin",
			expectedGroups: []string{"system:masters"},
		},
		{
			name:              "LocalhostServing",
			expectedHostnames: []string{"localhost", "127.0.0.1"},
		},
		{
			name:              "LocalhostRecoveryServing",
			expectedHostnames: []string{"localhost-recovery"},
		},
		{
			name:              "ServiceNetworkServing",
			expectedHostnames: []string{"service-network"},
		},
		{
			name:              "ExternalLoadBalancerServing",
			expectedHostnames: []string{"external"},
		},
		{
			name:              "InternalLoadBalancerServing",
			expectedHostnames: []string{"internal"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := byName[tc.name]
			if !ok {
				t.Fatalf("no such leaf")
			}
			if tc.expectedUser != "" {
				client, ok := c.Template.(certlifecycle.ClientTemplate)
				if !ok {
					t.Fatalf("expected a ClientTemplate, got %T", c.Template)
				}
				if client.Identity.GetName() != tc.expectedUser {
					t.Errorf("user: expected %q, got %q", tc.expectedUser, client.Identity.GetName())
				}
				if strings.Join(client.Identity.GetGroups(), ",") != strings.Join(tc.expectedGroups, ",") {
					t.Errorf("groups: expected %v, got %v", tc.expectedGroups, client.Identity.GetGroups())
				}
				return
			}
			if got := strings.Join(hostnames(t, c), ","); got != strings.Join(tc.expectedHostnames, ",") {
				t.Errorf("hostnames: expected %v, got %v", tc.expectedHostnames, got)
			}
		})
	}
}

func TestSpecsRecoveryMode(t *testing.T) {
	routine := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	recovery := Specs(Recovery, testDurations(), newFakeKeys, testHostnames())

	if len(recovery.Roots) != 8 || len(recovery.Bundles) != 8 || len(recovery.Leaves) != 12 {
		t.Fatalf("unexpected spec counts: %d, %d, %d", len(recovery.Roots), len(recovery.Bundles), len(recovery.Leaves))
	}

	checkCertificates := func(t *testing.T, routine, recovery []certlifecycle.Certificate) {
		t.Helper()
		for i, c := range recovery {
			if c.Name != routine[i].Name+"Recovery" {
				t.Errorf("name: expected %q, got %q", routine[i].Name+"Recovery", c.Name)
			}
			if len(c.Policy.Triggers) != 0 || len(c.Policy.Gates) != 0 {
				t.Errorf("%s: recovery policy must have no triggers or gates", c.Name)
			}
			if c.Policy.Metadata != certlifecycle.Preserve {
				t.Errorf("%s: recovery policy must preserve metadata", c.Name)
			}
			if c.Secret != routine[i].Secret {
				t.Errorf("%s: secret changed: %v", c.Name, c.Secret)
			}
			if c.Keys.(fakeKeys).profileName != routine[i].Keys.(fakeKeys).profileName {
				t.Errorf("%s: profile name changed", c.Name)
			}
			if err := c.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
		}
	}
	t.Run("roots", func(t *testing.T) { checkCertificates(t, routine.Roots, recovery.Roots) })
	t.Run("leaves", func(t *testing.T) { checkCertificates(t, routine.Leaves, recovery.Leaves) })

	t.Run("bundles", func(t *testing.T) {
		for i, b := range recovery.Bundles {
			if b.Name != routine.Bundles[i].Name+"Recovery" {
				t.Errorf("name: expected %q, got %q", routine.Bundles[i].Name+"Recovery", b.Name)
			}
			if b.Mode != certlifecycle.RecoveryBundle {
				t.Errorf("%s: expected RecoveryBundle", b.Name)
			}
			if b.ConfigMap != routine.Bundles[i].ConfigMap {
				t.Errorf("%s: configmap changed", b.Name)
			}
			if len(b.Trusts) != 1 || !strings.HasSuffix(b.Trusts[0].Name, "Recovery") {
				t.Errorf("%s: must trust the recovery root", b.Name)
			}
			if err := b.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
		}
	})
}

func TestSpecsRoutineMode(t *testing.T) {
	specs := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	for _, c := range specs.Leaves {
		if len(c.Policy.Triggers) == 0 {
			t.Errorf("%s: routine leaves must use the routine policy", c.Name)
		}
	}
}
