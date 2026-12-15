// Package proxycredentials implements the kube-apiserver operator side of
// the secret-based proxy credentials feature.
//
// When Proxy.status.credentialsSecret is set, the cluster-network-operator
// publishes the validated proxy configuration to a managed Secret in
// openshift-config-managed. This package
//   - observes that selection and records it in observedConfig, and
//   - maintains the always-present, fixed-name "proxy-credentials" Secret in
//     the target namespace (openshift-kube-apiserver): a copy of the managed
//     snapshot in Secret-backed mode, or an empty Secret in legacy mode.
//
// Static pods cannot use valueFrom.secretKeyRef, so the snapshot is delivered
// through the revision machinery instead: the fixed-name Secret is registered
// as a required revision resource, the revision controller snapshots it into
// "proxy-credentials-<rev>", and the installer writes the keys (mode 0600)
// into the revision directory on each node for the entrypoint to consume.
//
// Credentials are never copied into observedConfig. The observedConfig only
// records the name of the managed Secret selected by Proxy.status, and the
// pod manifest records the selected mode so the entrypoint does not infer it
// from file presence.
package proxycredentials

const (
	// TargetSecretName is the fixed name of the local copy of the managed
	// proxy credentials Secret in the operator's target namespace. It is
	// always present: in Secret-backed mode it mirrors the managed snapshot,
	// in legacy mode it is empty.
	TargetSecretName = "proxy-credentials"

	// managedSecretKeys are the keys the managed Secret must carry. All
	// three are required, even when a value is empty.
	ManagedHTTPProxyKey  = "httpProxy"
	ManagedHTTPSProxyKey = "httpsProxy"
	ManagedNoProxyKey    = "noProxy"

	// ObservedConfigModePath is the observedConfig path holding the name of
	// the managed Secret selected by Proxy.status when Secret-backed mode is
	// active. Its presence marks Secret-backed mode.
	ObservedConfigModePath = "targetconfigcontroller"
	ObservedConfigModeKey  = "proxyCredentialsSecret"
)
