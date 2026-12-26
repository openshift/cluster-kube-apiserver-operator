package node

import (
	"github.com/openshift/library-go/pkg/operator/configobserver"
	"github.com/openshift/library-go/pkg/operator/events"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// There are scopes authorizer tests that fail if this order is changed.
// So this should not be sorted
var defaultAuthenticationModes = []string{
	"Scope",
	"SystemMasters",
	"RBAC",
	"Node",
}

var (
	authModeFlag  = "authorization-mode"
	apiServerArgs = "apiServerArguments"
	authModePath  = []string{apiServerArgs, authModeFlag}
)

func NewAuthorizationModeObserver() configobserver.ObserveConfigFunc {
	return func(_ configobserver.Listers, _ events.Recorder, existingConfig map[string]interface{}) (ret map[string]interface{}, errs []error) {
		defer func() {
			// Prune the observed config so that it only contains the authorization-mode field.
			ret = configobserver.Pruned(ret, authModePath)
		}()

		ret = map[string]interface{}{}
		if err := AddAuthorizationModes(ret); err != nil {
			return existingConfig, append(errs, err)
		}
		return ret, nil
	}
}

// AddAuthorizationModes sets the hardcoded "authorization-mode" list in the passed in config.
func AddAuthorizationModes(observedConfig map[string]interface{}) error {
	unstructured.RemoveNestedField(observedConfig, authModePath...)
	return unstructured.SetNestedStringSlice(observedConfig, defaultAuthenticationModes, authModePath...)
}
