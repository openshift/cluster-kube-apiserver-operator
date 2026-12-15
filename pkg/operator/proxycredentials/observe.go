package proxycredentials

import (
	"github.com/openshift/api/config/v1"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/configobservation"
	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/operatorclient"
	"github.com/openshift/library-go/pkg/operator/configobserver"
	"github.com/openshift/library-go/pkg/operator/configobserver/proxy"
	"github.com/openshift/library-go/pkg/operator/events"
)

// NewObserveFunc wraps the library-go proxy observer. It observes the
// credential-free proxy URLs and noProxy from Proxy.status as usual, and in
// addition records the name of the managed Secret referenced by
// Proxy.status.credentialsSecret under targetconfigcontroller.proxyCredentialsSecret.
// The Secret's contents (and the reference's namespace) never appear in
// observedConfig; presence of the key selects Secret-backed mode.
func NewObserveFunc() configobserver.ObserveConfigFunc {
	delegate := proxy.NewProxyObserveFunc([]string{"targetconfigcontroller", "proxy"})
	return func(genericListers configobserver.Listers, recorder events.Recorder, existingConfig map[string]interface{}) (map[string]interface{}, []error) {
		observedConfig, errs := delegate(genericListers, recorder, existingConfig)

		proxyLister := genericListers.(configobservation.Listers).ProxyLister()
		proxyObj, err := proxyLister.Get("cluster")
		if errors.IsNotFound(err) {
			return observedConfig, errs
		}
		if err != nil {
			return existingConfig, append(errs, err)
		}

		if ref := proxyObj.Status.CredentialsSecret; ref.Name != "" {
			if err := unstructured.SetNestedField(observedConfig, ref.Name, ObservedConfigModePath, ObservedConfigModeKey); err != nil {
				return existingConfig, append(errs, err)
			}
			return observedConfig, errs
		}

		// status no longer selects a managed Secret: make sure the observed
		// config does not keep a stale reference. The merged observed config is
		// built from observer outputs, so removing the key here is enough.
		unstructured.RemoveNestedField(observedConfig, ObservedConfigModePath, ObservedConfigModeKey)
		return observedConfig, errs
	}
}

// SelectedSecretName returns the managed Secret name selected in observedConfig,
// or "" if Secret-backed mode is not active.
func SelectedSecretName(observedConfig map[string]interface{}) (string, error) {
	name, found, err := unstructured.NestedString(observedConfig, ObservedConfigModePath, ObservedConfigModeKey)
	if err != nil || !found {
		return "", err
	}
	return name, nil
}

// SourceSecretLocation returns the location of the managed Secret referenced by the
// cluster Proxy status. It is used by the sync controller, which reads the
// Proxy object directly rather than observedConfig.
func SourceSecretLocation(proxyObj *v1.Proxy) (namespace, name string, ok bool) {
	if proxyObj == nil {
		return "", "", false
	}
	if proxyObj.Status.CredentialsSecret.Name == "" {
		return "", "", false
	}
	return operatorclient.GlobalMachineSpecifiedConfigNamespace, proxyObj.Status.CredentialsSecret.Name, true
}
