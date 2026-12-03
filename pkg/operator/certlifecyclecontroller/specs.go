package certlifecyclecontroller

import (
	"time"

	"k8s.io/apiserver/pkg/authentication/user"

	"github.com/openshift/library-go/pkg/operator/certlifecycle"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/certrotationcontroller"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
)

// Mode selects between the routine controllers and the recovery controllers.
type Mode int

const (
	// Routine specs rotate certificates on schedule. Rollout gates are
	// added by the code that starts the controllers.
	Routine Mode = iota
	// Recovery specs only replace unusable certificates and carry a
	// Recovery name suffix. Their controllers write their own conditions,
	// <Name>RecoveryCertificateDegraded and <Name>RecoveryTrustBundleDegraded,
	// apart from the routine controllers'.
	Recovery
)

const (
	component      = "kube-apiserver"
	autoRegenerate = "https://github.com/openshift/cluster-kube-apiserver-operator/pull/1631"
)

// SpecSet is every certificate and trust bundle the operator manages.
type SpecSet struct {
	// Roots are the self-signed signers.
	Roots []certlifecycle.Certificate
	// Bundles are the trust bundles; Bundles[i] trusts Roots[i].
	Bundles []certlifecycle.TrustBundle
	// Leaves are the certificates issued by the roots.
	Leaves []certlifecycle.Certificate
}

// specBuilder holds what differs between routine and recovery mode.
type specBuilder struct {
	suffix     string
	policy     certlifecycle.Policy
	bundleMode certlifecycle.BundleMode
	keys       func(profileName string) certlifecycle.KeySource
}

func (b specBuilder) root(name string, secret certlifecycle.ObjectRef, validity, renewAfter time.Duration, profileName string, ownership certlifecycle.Ownership) certlifecycle.Certificate {
	return certlifecycle.Certificate{
		Name:      name + b.suffix,
		Secret:    secret,
		Template:  certlifecycle.CATemplate{},
		Issuer:    certlifecycle.SelfSigned(),
		Lifetime:  certlifecycle.Lifetime{Validity: validity, RenewAfter: renewAfter},
		Keys:      b.keys(profileName),
		Policy:    b.policy,
		Ownership: ownership,
	}
}

func (b specBuilder) bundle(name string, configMap certlifecycle.ObjectRef, root certlifecycle.Certificate, ownership certlifecycle.Ownership) certlifecycle.TrustBundle {
	return certlifecycle.TrustBundle{
		Name:      name + b.suffix,
		ConfigMap: configMap,
		Trusts:    []certlifecycle.Certificate{root},
		Mode:      b.bundleMode,
		Ownership: ownership,
	}
}

func (b specBuilder) leaf(name string, secret certlifecycle.ObjectRef, template certlifecycle.Template, validity, renewAfter time.Duration, profileName string, issuer certlifecycle.Issuer, ownership certlifecycle.Ownership) certlifecycle.Certificate {
	return certlifecycle.Certificate{
		Name:      name + b.suffix,
		Secret:    secret,
		Template:  template,
		Issuer:    issuer,
		Lifetime:  certlifecycle.Lifetime{Validity: validity, RenewAfter: renewAfter},
		Keys:      b.keys(profileName),
		Policy:    b.policy,
		Ownership: ownership,
	}
}

func client(identity *user.DefaultInfo) certlifecycle.Template {
	return certlifecycle.ClientTemplate{Identity: identity}
}

func serving(hostnames certlifecycle.HostnameSource) certlifecycle.Template {
	return certlifecycle.ServingTemplate{Hostnames: hostnames}
}

// Specs declares every certificate and trust bundle the operator manages.
// keys resolves the key parameters for a certificate from its PKI profile
// name. Shared signers and bundles are declared once and referenced by each
// certificate they issue.
func Specs(mode Mode, d certrotationcontroller.Durations, keys func(profileName string) certlifecycle.KeySource, h Hostnames) SpecSet {
	b := specBuilder{
		policy:     certlifecycle.Routine(),
		bundleMode: certlifecycle.RoutineBundle,
		keys:       keys,
	}
	if mode == Recovery {
		b.suffix = "Recovery"
		b.policy = certlifecycle.Recovery()
		b.bundleMode = certlifecycle.RecoveryBundle
	}

	// Roots and bundles.
	aggregatorClientSigner := b.root("AggregatorClientSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "aggregator-client-signer"), d.Month, d.Month/2, "kube-apiserver.aggregator-front-proxy-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer for the kube-apiserver to create client certificates for aggregated apiservers to recognize as a front-proxy",
			TestName:                         "[sig-cli] oc adm new-project [apigroup:project.openshift.io][apigroup:authorization.openshift.io] [Suite:openshift/conformance/parallel]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	aggregatorClientCA := b.bundle("AggregatorClientSigner", certlifecycle.Ref(operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-apiserver-aggregator-client-ca"), aggregatorClientSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for aggregated apiservers to recognize kube-apiserver as front-proxy.",
			TestName:                         "[sig-cli] oc adm new-project [apigroup:project.openshift.io][apigroup:authorization.openshift.io] [Suite:openshift/conformance/parallel]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeletSigner := b.root("KubeAPIServerToKubeletSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-signer"), d.DevYear, d.DevTenMonth, "kube-apiserver.kubelet-client-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer for the kube-apiserver-to-kubelet-client so kubelets can recognize the kube-apiserver.",
			TestName:                         "[sig-cli] Kubectl logs logs should be able to retrieve and filter logs  [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeletClientCA := b.bundle("KubeAPIServerToKubeletSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "kube-apiserver-to-kubelet-client-ca"), kubeletSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for the kubelet to recognize the kube-apiserver client certificate.",
			TestName:                         "[sig-cli] Kubectl logs logs should be able to retrieve and filter logs  [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostServingSigner := b.root("LocalhostServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "localhost-serving-signer"), d.Forever, d.ForeverRefresh, "kube-apiserver.localhost-serving-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer used by the kube-apiserver to create serving certificates for the kube-apiserver via localhost.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostServingCA := b.bundle("LocalhostServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "localhost-serving-ca"), localhostServingSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for recognizing the kube-apiserver when connecting via localhost.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	serviceNetworkServingSigner := b.root("ServiceNetworkServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "service-network-serving-signer"), d.Forever, d.ForeverRefresh, "kube-apiserver.service-network-serving-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer used by the kube-apiserver to create serving certificates for the kube-apiserver via the service network.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via service network endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	serviceNetworkServingCA := b.bundle("ServiceNetworkServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "service-network-serving-ca"), serviceNetworkServingSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for recognizing the kube-apiserver when connecting via the service network (kubernetes.default.svc).",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via service network endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	loadBalancerServingSigner := b.root("LoadBalancerServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "loadbalancer-serving-signer"), d.Forever, d.ForeverRefresh, "kube-apiserver.loadbalancer-serving-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer used by the kube-apiserver operator to create serving certificates for the kube-apiserver via internal and external load balancers.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via api-int endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	loadBalancerServingCA := b.bundle("LoadBalancerServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "loadbalancer-serving-ca"), loadBalancerServingSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for recognizing the kube-apiserver when connecting via the internal or external load balancers.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via api-int endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostRecoveryServingSigner := b.root("LocalhostRecoveryServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "localhost-recovery-serving-signer"), d.Forever, d.ForeverRefresh, "kube-apiserver.localhost-recovery-serving-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer used by the kube-apiserver to create serving certificates for the kube-apiserver via the service network.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostRecoveryServingCA := b.bundle("LocalhostRecoveryServingSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "localhost-recovery-serving-ca"), localhostRecoveryServingSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for recognizing the kube-apiserver when connecting via the localhost recovery SNI ServerName.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeControlPlaneSigner := b.root("KubeControlPlaneSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "kube-control-plane-signer"), 2*d.DevMonth, d.DevMonth, "kube-apiserver.control-plane-client-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer for kube-controller-manager and kube-scheduler client certificates.",
			TestName:                         "[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeControlPlaneSignerCA := b.bundle("KubeControlPlaneSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "kube-control-plane-signer-ca"), kubeControlPlaneSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for kube-apiserver to recognize the kube-controller-manager and kube-scheduler client certificates.",
			TestName:                         "[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	nodeSystemAdminSigner := b.root("NodeSystemAdminSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "node-system-admin-signer"), 3*d.DevYear, 3*d.DevTenMonth, "kube-apiserver.node-system-admin-signer",
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Signer for the per-master-debugging-client.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	nodeSystemAdminCA := b.bundle("NodeSystemAdminSigner", certlifecycle.Ref(operatorclient.OperatorNamespace, "node-system-admin-ca"), nodeSystemAdminSigner,
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "CA for kube-apiserver to recognize local system:masters rendered to each master.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})

	// Leaves.
	aggregatorProxyClientCert := b.leaf("AggregatorProxyClient", certlifecycle.Ref(operatorclient.TargetNamespace, "aggregator-client"), client(&user.DefaultInfo{Name: "system:openshift-aggregator"}),
		d.Month, d.Month/2, "kube-apiserver.aggregator-front-proxy-client", certlifecycle.IssuedBy(aggregatorClientSigner, aggregatorClientCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate used by the kube-apiserver to communicate to aggregated apiservers.",
			TestName:                         "[sig-cli] oc adm new-project [apigroup:project.openshift.io][apigroup:authorization.openshift.io] [Suite:openshift/conformance/parallel]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeAPIServerToKubeletClientCert := b.leaf("KubeAPIServerToKubeletClient", certlifecycle.Ref(operatorclient.TargetNamespace, "kubelet-client"), client(&user.DefaultInfo{Name: "system:kube-apiserver", Groups: []string{"kube-master"}}),
		d.Month, d.Month/2, "kube-apiserver.kubelet-client", certlifecycle.IssuedBy(kubeletSigner, kubeletClientCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate used by the kube-apiserver to authenticate to the kubelet for requests like exec and logs.",
			TestName:                         "[sig-cli] Kubectl logs logs should be able to retrieve and filter logs  [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostServing := b.leaf("LocalhostServing", certlifecycle.Ref(operatorclient.TargetNamespace, "localhost-serving-cert-certkey"), serving(certlifecycle.StaticHostnames("localhost", "127.0.0.1")),
		d.Month, d.Month/2, "kube-apiserver.localhost-serving", certlifecycle.IssuedBy(localhostServingSigner, localhostServingCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Serving certificate used by the kube-apiserver to terminate requests via localhost.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	serviceNetworkServing := b.leaf("ServiceNetworkServing", certlifecycle.Ref(operatorclient.TargetNamespace, "service-network-serving-certkey"), serving(h.ServiceNetwork),
		d.Month, d.Month/2, "kube-apiserver.service-network-serving", certlifecycle.IssuedBy(serviceNetworkServingSigner, serviceNetworkServingCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Serving certificate used by the kube-apiserver to terminate requests via the service network.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via service network endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	externalLoadBalancerServing := b.leaf("ExternalLoadBalancerServing", certlifecycle.Ref(operatorclient.TargetNamespace, "external-loadbalancer-serving-certkey"), serving(h.ExternalLoadBalancer),
		d.Month, d.Month/2, "kube-apiserver.external-loadbalancer-serving", certlifecycle.IssuedBy(loadBalancerServingSigner, loadBalancerServingCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Serving certificate used by the kube-apiserver to terminate requests via the external load balancer.",
			TestName:                         "[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	internalLoadBalancerServing := b.leaf("InternalLoadBalancerServing", certlifecycle.Ref(operatorclient.TargetNamespace, "internal-loadbalancer-serving-certkey"), serving(h.InternalLoadBalancer),
		d.Month, d.Month/2, "kube-apiserver.internal-loadbalancer-serving", certlifecycle.IssuedBy(loadBalancerServingSigner, loadBalancerServingCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Serving certificate used by the kube-apiserver to terminate requests via the internal load balancer.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] kube-apiserver should be accessible via api-int endpoint [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	localhostRecoveryServing := b.leaf("LocalhostRecoveryServing", certlifecycle.Ref(operatorclient.TargetNamespace, "localhost-recovery-serving-certkey"), serving(certlifecycle.StaticHostnames("localhost-recovery")),
		d.Forever, d.ForeverRefresh, "kube-apiserver.localhost-recovery-serving", certlifecycle.IssuedBy(localhostRecoveryServingSigner, localhostRecoveryServingCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Serving certificate used by the kube-apiserver to terminate requests via the localhost recovery SNI ServerName.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeControllerManagerClient := b.leaf("KubeControllerManagerClient", certlifecycle.Ref(operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-controller-manager-client-cert-key"), client(&user.DefaultInfo{Name: "system:kube-controller-manager"}),
		d.Month, d.Month/2, "kube-apiserver.kube-controller-manager-client", certlifecycle.IssuedBy(kubeControlPlaneSigner, kubeControlPlaneSignerCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate used by the kube-controller-manager to authenticate to the kube-apiserver.",
			TestName:                         "[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	kubeSchedulerClient := b.leaf("KubeSchedulerClient", certlifecycle.Ref(operatorclient.GlobalMachineSpecifiedConfigNamespace, "kube-scheduler-client-cert-key"), client(&user.DefaultInfo{Name: "system:kube-scheduler"}),
		d.Month, d.Month/2, "kube-apiserver.kube-scheduler-client", certlifecycle.IssuedBy(kubeControlPlaneSigner, kubeControlPlaneSignerCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate used by the kube-scheduler to authenticate to the kube-apiserver.",
			TestName:                         "[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance] [Suite:openshift/conformance/parallel/minimal] [Suite:k8s]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	controlPlaneNodeAdminClient := b.leaf("ControlPlaneNodeAdminClient", certlifecycle.Ref(operatorclient.TargetNamespace, "control-plane-node-admin-client-cert-key"), client(&user.DefaultInfo{Name: "system:control-plane-node-admin", Groups: []string{"system:masters"}}),
		d.Month, d.Month/2, "kube-apiserver.control-plane-node-admin-client", certlifecycle.IssuedBy(kubeControlPlaneSigner, kubeControlPlaneSignerCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate and key for the control plane node kubeconfig",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"control-plane-node.kubeconfig\" should be present in all kube-apiserver containers [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	checkEndpointsClient := b.leaf("CheckEndpointsClient", certlifecycle.Ref(operatorclient.TargetNamespace, "check-endpoints-client-cert-key"), client(&user.DefaultInfo{Name: "system:serviceaccount:openshift-kube-apiserver:check-endpoints"}),
		d.Month, d.Month/2, "kube-apiserver.check-endpoints-client", certlifecycle.IssuedBy(kubeControlPlaneSigner, kubeControlPlaneSignerCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate used by the network connectivity checker of the kube-apiserver.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"check-endpoints.kubeconfig\" should be present in all kube-apiserver containers [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})
	nodeSystemAdminClient := b.leaf("NodeSystemAdminClient", certlifecycle.Ref(operatorclient.OperatorNamespace, "node-system-admin-client"), client(&user.DefaultInfo{Name: "system:admin", Groups: []string{"system:masters"}}),
		2*d.DevYear, d.Month, "kube-apiserver.node-system-admin-client", certlifecycle.IssuedBy(nodeSystemAdminSigner, nodeSystemAdminCA),
		certlifecycle.Ownership{
			Component:                        component,
			Description:                      "Client certificate (system:masters) placed on each master to allow communication to kube-apiserver for debugging.",
			TestName:                         "[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig \"localhost-recovery.kubeconfig\" should be present on all masters and work [apigroup:config.openshift.io] [Suite:openshift/conformance/parallel/minimal]",
			AutoRegenerateAfterOfflineExpiry: autoRegenerate,
		})

	return SpecSet{
		Roots: []certlifecycle.Certificate{
			aggregatorClientSigner,
			kubeletSigner,
			localhostServingSigner,
			serviceNetworkServingSigner,
			loadBalancerServingSigner,
			localhostRecoveryServingSigner,
			kubeControlPlaneSigner,
			nodeSystemAdminSigner,
		},
		Bundles: []certlifecycle.TrustBundle{
			aggregatorClientCA,
			kubeletClientCA,
			localhostServingCA,
			serviceNetworkServingCA,
			loadBalancerServingCA,
			localhostRecoveryServingCA,
			kubeControlPlaneSignerCA,
			nodeSystemAdminCA,
		},
		Leaves: []certlifecycle.Certificate{
			aggregatorProxyClientCert,
			kubeAPIServerToKubeletClientCert,
			localhostServing,
			serviceNetworkServing,
			externalLoadBalancerServing,
			internalLoadBalancerServing,
			localhostRecoveryServing,
			kubeControllerManagerClient,
			kubeSchedulerClient,
			controlPlaneNodeAdminClient,
			checkEndpointsClient,
			nodeSystemAdminClient,
		},
	}
}
