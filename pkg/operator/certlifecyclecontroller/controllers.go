package certlifecyclecontroller

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"
	corev1informers "k8s.io/client-go/informers/core/v1"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
	"github.com/openshift/library-go/pkg/operator/certlifecycle/controller"
	"github.com/openshift/library-go/pkg/operator/staticpod/trustgates"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
)

// servingLeaves are the leaves whose consumers trust them through the
// revisioned combined kube-apiserver-server-ca bundle rather than the
// signer's own bundle.
var servingLeaves = sets.New(
	"LocalhostServing",
	"ServiceNetworkServing",
	"ExternalLoadBalancerServing",
	"InternalLoadBalancerServing",
	"LocalhostRecoveryServing",
)

// serverCABundle is the revisioned bundle the kube-apiserver serves its
// serving certificates' trust from.
var serverCABundle = trustgates.RevisionedBundle{
	Namespace: operatorclient.TargetNamespace,
	Name:      "kube-apiserver-server-ca",
	Key:       "ca-bundle.crt",
}

// GatedSpecs returns a copy of set with the per-certificate gates attached.
// In Routine mode the serving leaves wait until a bridge is available or
// every node runs a revision whose kube-apiserver-server-ca trusts the new
// anchor; only their gates are replaced, so their triggers and metadata mode
// are kept. Client leaves keep their Routine gates: their bundles are
// cert-synced and have no observable rollout signal. Roots and Recovery mode
// specs are unchanged. set is not modified.
func GatedSpecs(mode Mode, set SpecSet, operatorClient v1helpers.StaticPodOperatorClient, tgtConfigMaps corev1informers.ConfigMapInformer) SpecSet {
	out := SpecSet{
		Roots:   append([]certlifecycle.Certificate(nil), set.Roots...),
		Bundles: append([]certlifecycle.TrustBundle(nil), set.Bundles...),
		Leaves:  append([]certlifecycle.Certificate(nil), set.Leaves...),
	}
	if mode != Routine {
		return out
	}
	gate := certlifecycle.AnyOf(
		certlifecycle.BridgeAvailable(),
		trustgates.RevisionRolledOut(operatorClient, tgtConfigMaps, serverCABundle),
	)
	for i := range out.Leaves {
		if servingLeaves.Has(out.Leaves[i].Name) {
			out.Leaves[i].Policy = out.Leaves[i].Policy.GatedBy(gate)
		}
	}
	return out
}

// NewControllers returns one controller per root, trust bundle and leaf of
// set, with the gates of GatedSpecs attached. It returns the first
// construction error, naming the spec that caused it.
func NewControllers(mode Mode, set SpecSet, deps controller.Dependencies, operatorClient v1helpers.StaticPodOperatorClient, tgtConfigMaps corev1informers.ConfigMapInformer) ([]factory.Controller, error) {
	gated := GatedSpecs(mode, set, operatorClient, tgtConfigMaps)
	controllers := make([]factory.Controller, 0, len(gated.Roots)+len(gated.Bundles)+len(gated.Leaves))
	for _, spec := range gated.Roots {
		c, err := controller.NewCertificateController(spec, deps)
		if err != nil {
			return nil, fmt.Errorf("certificate %s: %w", spec.Name, err)
		}
		controllers = append(controllers, c)
	}
	for _, spec := range gated.Bundles {
		c, err := controller.NewTrustBundleController(spec, deps)
		if err != nil {
			return nil, fmt.Errorf("trust bundle %s: %w", spec.Name, err)
		}
		controllers = append(controllers, c)
	}
	for _, spec := range gated.Leaves {
		c, err := controller.NewCertificateController(spec, deps)
		if err != nil {
			return nil, fmt.Errorf("certificate %s: %w", spec.Name, err)
		}
		controllers = append(controllers, c)
	}
	return controllers, nil
}
