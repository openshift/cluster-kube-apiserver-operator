package pkicontrollermanager

import (
	"context"

	"github.com/spf13/cobra"
	"k8s.io/utils/clock"

	"github.com/openshift/library-go/pkg/controller/controllercmd"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/pkicontrollermanager"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/version"
)

// NewPKIControllerManagerCommand constructs the cobra subcommand that runs the
// kube-apiserver PKI controller manager.
func NewPKIControllerManagerCommand(ctx context.Context) *cobra.Command {
	ccc := controllercmd.NewControllerCommandConfig(
		"kube-apiserver-pki-controller-manager",
		version.Get(),
		pkicontrollermanager.Run,
		clock.RealClock{},
	)
	// This subcommand runs as a sidecar container in the kube-apiserver-operator
	// pod, where the primary operator container already serves HTTPS on :8443.
	// Disable serving here to avoid port collisions and keep manifest/networkpolicy
	// changes minimal until dedicated metrics/health serving is needed.
	ccc.DisableServing = true
	ccc.UserAgentSuffix = "pki-controller-manager"

	cmd := ccc.NewCommandWithContext(ctx)
	cmd.Use = "pki-controller-manager"
	cmd.Short = "Start the kube-apiserver PKI controller manager"

	return cmd
}
