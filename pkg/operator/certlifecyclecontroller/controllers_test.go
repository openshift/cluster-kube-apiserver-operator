package certlifecyclecontroller

import (
	"context"
	"crypto/x509"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	clocktesting "k8s.io/utils/clock/testing"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/certlifecycle/controller"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/openshift/library-go/pkg/pki"
)

const (
	serverCAGate = "AnyOf(BridgeAvailable,RevisionRolledOut(kube-apiserver-server-ca))"
	clientGate   = "AnyOf(BridgeAvailable,TrustSettled)"
)

// testEpoch is a fixed, second-aligned time for tests that do not interoperate
// with today's CertRotationController, which reads the wall clock.
var testEpoch = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// recordingReporter records every outcome reported per controller name.
type recordingReporter struct {
	mu       sync.Mutex
	outcomes map[string][]controller.Outcome
}

func newRecordingReporter() *recordingReporter {
	return &recordingReporter{outcomes: map[string][]controller.Outcome{}}
}

func (r *recordingReporter) Report(_ context.Context, controllerName string, o controller.Outcome) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outcomes[controllerName] = append(r.outcomes[controllerName], o)
	return nil
}

func (r *recordingReporter) last(controllerName string) (controller.Outcome, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.outcomes[controllerName]
	if len(got) == 0 {
		return controller.Outcome{}, false
	}
	return got[len(got)-1], true
}

// testEnv holds the collaborators of controllers built in a test. Objects are
// added to both the fake clientset and the informer indexers, so listers see
// them without starting the informers.
type testEnv struct {
	client    *fake.Clientset
	informers v1helpers.KubeInformersForNamespaces
	reporter  *recordingReporter
	deps      controller.Dependencies
}

func newTestEnv(t *testing.T, now time.Time, objects ...runtime.Object) testEnv {
	t.Helper()
	client := fake.NewClientset(objects...)
	informers := v1helpers.NewKubeInformersForNamespaces(client, op, tgt, ocm)
	for _, obj := range objects {
		var err error
		switch o := obj.(type) {
		case *corev1.Secret:
			err = informers.InformersFor(o.Namespace).Core().V1().Secrets().Informer().GetIndexer().Add(o)
		case *corev1.ConfigMap:
			err = informers.InformersFor(o.Namespace).Core().V1().ConfigMaps().Informer().GetIndexer().Add(o)
		default:
			err = fmt.Errorf("unsupported object %T", obj)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	clock := clocktesting.NewFakePassiveClock(now)
	reporter := newRecordingReporter()
	return testEnv{
		client:    client,
		informers: informers,
		reporter:  reporter,
		deps: controller.Dependencies{
			Client:    client,
			Informers: informers,
			Clock:     clock,
			Recorder:  events.NewInMemoryRecorder("test", clock),
			Reporter:  reporter,
		},
	}
}

func newTestOperatorClient(revision int32, nodes ...string) v1helpers.StaticPodOperatorClient {
	status := &operatorv1.StaticPodOperatorStatus{}
	for _, node := range nodes {
		status.NodeStatuses = append(status.NodeStatuses, operatorv1.NodeStatus{NodeName: node, CurrentRevision: revision})
	}
	return v1helpers.NewFakeStaticPodOperatorClient(&operatorv1.StaticPodOperatorSpec{}, status, nil, nil)
}

func gateNames(gates []certlifecycle.Gate) []string {
	names := make([]string, 0, len(gates))
	for _, g := range gates {
		names = append(names, g.Name())
	}
	return names
}

func isServing(c certlifecycle.Certificate) bool {
	_, ok := c.Template.(certlifecycle.ServingTemplate)
	return ok
}

func TestNewControllersGates(t *testing.T) {
	routineServing := []string{
		"LocalhostServing",
		"ServiceNetworkServing",
		"ExternalLoadBalancerServing",
		"InternalLoadBalancerServing",
		"LocalhostRecoveryServing",
	}
	recoveryServing := make([]string, 0, len(routineServing))
	for _, name := range routineServing {
		recoveryServing = append(recoveryServing, name+"Recovery")
	}

	testCases := []struct {
		name             string
		mode             Mode
		wantServing      []string
		wantServingGates []string
		wantClientGates  []string
		wantRootGates    []string
	}{
		{
			name:             "routine gates serving leaves on the revisioned server CA",
			mode:             Routine,
			wantServing:      routineServing,
			wantServingGates: []string{serverCAGate},
			wantClientGates:  []string{clientGate},
			wantRootGates:    []string{clientGate},
		},
		{
			name:             "recovery adds no gates",
			mode:             Recovery,
			wantServing:      recoveryServing,
			wantServingGates: []string{},
			wantClientGates:  []string{},
			wantRootGates:    []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, testEpoch)
			operatorClient := newTestOperatorClient(1, "master-0")
			tgtConfigMaps := env.informers.InformersFor(tgt).Core().V1().ConfigMaps()

			input := Specs(tc.mode, testDurations(), newFakeKeys, testHostnames())
			gated := GatedSpecs(tc.mode, input, operatorClient, tgtConfigMaps)

			if len(gated.Roots) != len(input.Roots) || len(gated.Bundles) != len(input.Bundles) || len(gated.Leaves) != len(input.Leaves) {
				t.Fatalf("GatedSpecs changed the spec counts: roots %d->%d, bundles %d->%d, leaves %d->%d",
					len(input.Roots), len(gated.Roots), len(input.Bundles), len(gated.Bundles), len(input.Leaves), len(gated.Leaves))
			}

			for _, root := range gated.Roots {
				if got := gateNames(root.Policy.Gates); strings.Join(got, "|") != strings.Join(tc.wantRootGates, "|") {
					t.Errorf("root %s gates: expected %v, got %v", root.Name, tc.wantRootGates, got)
				}
			}

			var serving []string
			for _, leaf := range gated.Leaves {
				want := tc.wantClientGates
				if isServing(leaf) {
					serving = append(serving, leaf.Name)
					want = tc.wantServingGates
				}
				if got := gateNames(leaf.Policy.Gates); strings.Join(got, "|") != strings.Join(want, "|") {
					t.Errorf("leaf %s gates: expected %v, got %v", leaf.Name, want, got)
				}
				if err := leaf.Validate(); err != nil {
					t.Errorf("leaf %s: Validate: %v", leaf.Name, err)
				}
			}
			if !sets.New(serving...).Equal(sets.New(tc.wantServing...)) {
				t.Errorf("serving leaves: expected %v, got %v", tc.wantServing, serving)
			}

			// The input spec set is left untouched.
			fresh := Specs(tc.mode, testDurations(), newFakeKeys, testHostnames())
			for i, leaf := range input.Leaves {
				if got, want := gateNames(leaf.Policy.Gates), gateNames(fresh.Leaves[i].Policy.Gates); strings.Join(got, "|") != strings.Join(want, "|") {
					t.Errorf("input leaf %s was mutated: gates %v, expected %v", leaf.Name, got, want)
				}
			}

			controllers, err := NewControllers(tc.mode, input, env.deps, operatorClient, tgtConfigMaps)
			if err != nil {
				t.Fatalf("NewControllers: %v", err)
			}
			if len(controllers) != 28 {
				t.Errorf("expected 28 controllers, got %d", len(controllers))
			}
			names := sets.New[string]()
			for _, c := range controllers {
				names.Insert(c.Name())
			}
			if names.Len() != len(controllers) {
				t.Errorf("controller names are not unique: %v", sets.List(names))
			}
		})
	}
}

// TestGatedSpecsKeepsServingPolicy covers a serving leaf whose policy was
// customized before gating: GatedSpecs replaces only its gates, so the
// customized triggers survive.
func TestGatedSpecsKeepsServingPolicy(t *testing.T) {
	env := newTestEnv(t, testEpoch)
	operatorClient := newTestOperatorClient(1, "master-0")
	tgtConfigMaps := env.informers.InformersFor(tgt).Core().V1().ConfigMaps()

	input := Specs(Routine, testDurations(), newFakeKeys, testHostnames())
	for i := range input.Leaves {
		if input.Leaves[i].Name == "ServiceNetworkServing" {
			input.Leaves[i].Policy = input.Leaves[i].Policy.Without(certlifecycle.Due())
		}
	}

	leaf := findLeaf(t, GatedSpecs(Routine, input, operatorClient, tgtConfigMaps), "ServiceNetworkServing")
	for _, trigger := range leaf.Policy.Triggers {
		if trigger.Name() == certlifecycle.Due().Name() {
			t.Errorf("the Due trigger removed before gating is back after GatedSpecs")
		}
	}
	if len(leaf.Policy.Triggers) == 0 {
		t.Errorf("the remaining triggers were dropped")
	}
	if got := gateNames(leaf.Policy.Gates); strings.Join(got, "|") != serverCAGate {
		t.Errorf("gates: expected [%s], got %v", serverCAGate, got)
	}
}

func TestNewControllersError(t *testing.T) {
	env := newTestEnv(t, testEpoch)
	deps := env.deps
	deps.Reporter = nil

	_, err := NewControllers(Routine, Specs(Routine, testDurations(), newFakeKeys, testHostnames()), deps,
		newTestOperatorClient(1, "master-0"), env.informers.InformersFor(tgt).Core().V1().ConfigMaps())
	if err == nil {
		t.Fatal("expected an error for missing dependencies")
	}
	if !strings.Contains(err.Error(), "AggregatorClientSigner") || !strings.Contains(err.Error(), "Reporter is required") {
		t.Errorf("error should name the first spec and the cause, got %q", err)
	}
}

// p256Keys resolves every certificate to ECDSA P-256 keys.
type p256Keys struct{}

func (p256Keys) Inputs() []factory.Informer { return nil }

func (p256Keys) Resolve(pki.CertificateType) (crypto.KeyPairGenerator, error) {
	return crypto.ECDSAKeyPairGenerator{Curve: crypto.P256}, nil
}

func at(t time.Time) crypto.CertificateOption {
	return crypto.WithNow(t)
}

func newTestCA(t *testing.T, name string, notBefore time.Time) *crypto.CA {
	t.Helper()
	cfg, err := crypto.NewSigningCertificate(name, crypto.ECDSAKeyPairGenerator{Curve: crypto.P256},
		crypto.WithLifetime(365*24*time.Hour), at(notBefore))
	if err != nil {
		t.Fatal(err)
	}
	return &crypto.CA{Config: cfg, SerialGenerator: &crypto.RandomSerialGenerator{}}
}

func pemCerts(t *testing.T, certs ...*x509.Certificate) []byte {
	t.Helper()
	out, err := crypto.EncodeCertificates(certs...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tlsSecret(t *testing.T, ref certlifecycle.ObjectRef, certs []*x509.Certificate, key any) *corev1.Secret {
	t.Helper()
	keyPEM, err := crypto.EncodeKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pemCerts(t, certs...),
			corev1.TLSPrivateKeyKey: keyPEM,
		},
	}
}

func bundleConfigMap(t *testing.T, namespace, name string, certs ...*x509.Certificate) *corev1.ConfigMap {
	t.Helper()
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       map[string]string{"ca-bundle.crt": string(pemCerts(t, certs...))},
	}
}

func findLeaf(t *testing.T, set SpecSet, name string) certlifecycle.Certificate {
	t.Helper()
	for _, leaf := range set.Leaves {
		if leaf.Name == name {
			return leaf
		}
	}
	t.Fatalf("no leaf named %q", name)
	return certlifecycle.Certificate{}
}

// TestServingLeafWaitsOnStuckRevision covers a service network signer that
// was just rotated: its trust bundle already holds the new signer, but the
// kube-apiserver still runs revision 4, whose copy of kube-apiserver-server-ca
// does not. The serving leaf must wait until either the revision rolls out or
// the issuer carries a bridge consumers already trust.
func TestServingLeafWaitsOnStuckRevision(t *testing.T) {
	now := testEpoch
	nodes := []string{"master-0", "master-1", "master-2"}

	oldSigner := newTestCA(t, "service-network-signer-old", now.Add(-60*24*time.Hour))
	// The new signer is minutes old, so the client gate (TrustSettled after a
	// tenth of RenewAfter) would still be closed: only the serving gate lets
	// the leaf issue once the revision rolls out.
	rotatedAt := now.Add(-5 * time.Minute)
	newSigner := newTestCA(t, "service-network-signer-new", rotatedAt)
	bridge, err := crypto.CrossSignCA(newSigner.Config, oldSigner, crypto.WithLifetime(30*24*time.Hour), at(rotatedAt))
	if err != nil {
		t.Fatal(err)
	}
	oldLeaf, err := oldSigner.NewServerCertificate(sets.New("service-network"), crypto.ECDSAKeyPairGenerator{Curve: crypto.P256},
		crypto.WithLifetime(30*24*time.Hour), at(now.Add(-24*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	oldAnchor, newAnchor := oldSigner.Config.Certs[0], newSigner.Config.Certs[0]

	testCases := []struct {
		name            string
		issuerChain     []*x509.Certificate
		revision        int32
		revisionBundle  []*x509.Certificate
		wantAction      certlifecycle.Action
		wantWaitingGate string
		wantReason      []string
	}{
		{
			name:            "no bridge and a revision without the new anchor waits",
			issuerChain:     []*x509.Certificate{newAnchor},
			revision:        4,
			revisionBundle:  []*x509.Certificate{oldAnchor},
			wantAction:      certlifecycle.ActionWait,
			wantWaitingGate: serverCAGate,
			wantReason: []string{
				"RevisionRolledOut(kube-apiserver-server-ca)",
				"master-0 (revision 4)",
				"master-1 (revision 4)",
				"master-2 (revision 4)",
			},
		},
		{
			name:           "a usable bridge in the issuer chain issues",
			issuerChain:    []*x509.Certificate{newAnchor, bridge},
			revision:       4,
			revisionBundle: []*x509.Certificate{oldAnchor},
			wantAction:     certlifecycle.ActionIssue,
		},
		{
			name:           "a rolled out revision trusting the new anchor issues",
			issuerChain:    []*x509.Certificate{newAnchor},
			revision:       5,
			revisionBundle: []*x509.Certificate{oldAnchor, newAnchor},
			wantAction:     certlifecycle.ActionIssue,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			routine := Specs(Routine, testDurations(), func(string) certlifecycle.KeySource { return p256Keys{} }, testHostnames())
			plain := findLeaf(t, routine, "ServiceNetworkServing")
			refs, _ := plain.IssuerRefs()

			leafSecret := tlsSecret(t, plain.Secret, oldLeaf.Certs, oldLeaf.Key)
			issuerSecret := tlsSecret(t, refs.Secret, tc.issuerChain, newSigner.Config.Key)
			trustedVia := bundleConfigMap(t, refs.TrustedVia.Namespace, refs.TrustedVia.Name, oldAnchor, newAnchor)
			revisioned := bundleConfigMap(t, tgt, fmt.Sprintf("kube-apiserver-server-ca-%d", tc.revision), tc.revisionBundle...)

			env := newTestEnv(t, now, leafSecret, issuerSecret, trustedVia, revisioned)
			operatorClient := newTestOperatorClient(tc.revision, nodes...)
			tgtConfigMaps := env.informers.InformersFor(tgt).Core().V1().ConfigMaps()
			spec := findLeaf(t, GatedSpecs(Routine, routine, operatorClient, tgtConfigMaps), "ServiceNetworkServing")

			// The planning layer: what the controller observes, planned.
			gen, keyErr := spec.Keys.Resolve(spec.CertificateType())
			names, hostErr := spec.Template.(certlifecycle.ServingTemplate).Hostnames.Get()
			obs := certlifecycle.ObservedCertificate{
				Secret:       leafSecret,
				IssuerSecret: issuerSecret,
				TrustedVia:   trustedVia,
				Keys:         certlifecycle.KeyResolution{Generator: gen, Err: keyErr},
				Hostnames:    certlifecycle.HostnameResolution{Names: names, Err: hostErr},
				Gates:        certlifecycle.ObserveGates(ctx, spec.Policy.Gates),
			}
			plan := certlifecycle.PlanCertificate(spec, obs, now)
			if plan.Action != tc.wantAction {
				t.Fatalf("expected %v, got %v (reasons %v, waiting %+v, problem %v)", tc.wantAction, plan.Action, plan.Reasons, plan.Waiting, plan.Problem)
			}
			if tc.wantAction == certlifecycle.ActionWait {
				if len(plan.Waiting) != 1 || plan.Waiting[0].Gate != tc.wantWaitingGate {
					t.Fatalf("expected one closed gate %q, got %+v", tc.wantWaitingGate, plan.Waiting)
				}
				for _, want := range tc.wantReason {
					if !strings.Contains(plan.Waiting[0].Reason, want) {
						t.Errorf("waiting reason %q does not contain %q", plan.Waiting[0].Reason, want)
					}
				}
			}

			// The controller: one sync reports a waiting outcome, never a
			// degraded one, or issues from the new signer.
			c, err := controller.NewCertificateController(spec, env.deps)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Sync(ctx, factory.NewSyncContext(c.Name(), env.deps.Recorder)); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			outcome, ok := env.reporter.last(c.Name())
			if !ok {
				t.Fatalf("no outcome reported for %s", c.Name())
			}
			if outcome.Degraded != nil {
				t.Fatalf("expected no degraded outcome, got %v", outcome.Degraded)
			}
			written, err := env.client.CoreV1().Secrets(spec.Secret.Namespace).Get(ctx, spec.Secret.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			chain, err := certlifecycle.ParseChain(written.Data[corev1.TLSCertKey])
			if err != nil {
				t.Fatal(err)
			}
			signedByNew := chain[0].CheckSignatureFrom(newAnchor) == nil
			switch tc.wantAction {
			case certlifecycle.ActionWait:
				if len(outcome.Waiting) != 1 || outcome.Waiting[0].Gate != tc.wantWaitingGate {
					t.Errorf("expected a waiting outcome on %q, got %+v", tc.wantWaitingGate, outcome.Waiting)
				}
				if signedByNew {
					t.Errorf("the leaf was reissued from the new signer while waiting")
				}
			case certlifecycle.ActionIssue:
				if len(outcome.Waiting) != 0 {
					t.Errorf("expected no waiting gates, got %+v", outcome.Waiting)
				}
				if !signedByNew {
					t.Errorf("expected the leaf to be reissued from the new signer")
				}
			}
		})
	}
}
