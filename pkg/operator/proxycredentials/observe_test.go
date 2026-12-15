package proxycredentials

import (
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	configlistersv1 "github.com/openshift/client-go/config/listers/config/v1"

	"github.com/openshift/cluster-kube-apiserver-operator/pkg/operator/configobservation"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/openshift/library-go/pkg/operator/events"
	clocktesting "k8s.io/utils/clock/testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func proxyListerFrom(proxy *configv1.Proxy) configlistersv1.ProxyLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if proxy != nil {
		_ = indexer.Add(proxy)
	}
	return configlistersv1.NewProxyLister(indexer)
}

func TestObserveProxyCredentials(t *testing.T) {
	tests := []struct {
		name                  string
		proxy                 *configv1.Proxy
		expectedModeReference string
		expectedHTTPProxy     string
	}{
		{
			name: "legacy mode: no credentialsSecret in status",
			proxy: &configv1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Status: configv1.ProxyStatus{
					HTTPProxy: "http://proxy.example.com:3128",
				},
			},
			expectedModeReference: "",
			expectedHTTPProxy:     "http://proxy.example.com:3128",
		},
		{
			name: "secret-backed mode: status references managed secret",
			proxy: &configv1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Status: configv1.ProxyStatus{
					HTTPProxy:         "http://proxy.example.com:3128",
					HTTPSProxy:        "https://proxy.example.com:3128",
					NoProxy:           ".cluster.local",
					CredentialsSecret: configv1.SecretNameReference{Name: "proxy-credentials"},
				},
			},
			expectedModeReference: "proxy-credentials",
			expectedHTTPProxy:     "http://proxy.example.com:3128",
		},
		{
			name:                  "proxy not found",
			proxy:                 nil,
			expectedModeReference: "",
			expectedHTTPProxy:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listers := configobservation.Listers{ProxyLister_: proxyListerFrom(tc.proxy)}
			observed, errs := NewObserveFunc()(listers, events.NewInMemoryRecorder("test", clocktesting.NewFakePassiveClock(time.Now())), map[string]interface{}{})
			if tc.proxy == nil {
				// proxy not found is tolerated with a warning, no errors
				if len(errs) != 0 {
					t.Fatalf("expected no errors, got %v", errs)
				}
				return
			}
			if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
			gotRef, found, err := unstructured.NestedString(observed, ObservedConfigModePath, ObservedConfigModeKey)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.expectedModeReference == "" {
				if found {
					t.Fatalf("expected no proxyCredentialsSecret in observedConfig, got %q", gotRef)
				}
			} else {
				if !found || gotRef != tc.expectedModeReference {
					t.Fatalf("expected proxyCredentialsSecret=%q, got %q (found=%v)", tc.expectedModeReference, gotRef, found)
				}
			}
			// the proxy URLs are still observed as before
			gotHTTP, _, err := unstructured.NestedString(observed, "targetconfigcontroller", "proxy", "HTTP_PROXY")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.expectedHTTPProxy != "" && gotHTTP != tc.expectedHTTPProxy {
				t.Fatalf("expected HTTP_PROXY=%q, got %q", tc.expectedHTTPProxy, gotHTTP)
			}
		})
	}
}

func TestSelectedSecretName(t *testing.T) {
	observed := map[string]interface{}{
		"targetconfigcontroller": map[string]interface{}{
			"proxyCredentialsSecret": "proxy-credentials",
		},
	}
	name, err := SelectedSecretName(observed)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "proxy-credentials" {
		t.Fatalf("expected proxy-credentials, got %q", name)
	}

	name, err = SelectedSecretName(map[string]interface{}{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "" {
		t.Fatalf("expected empty selection, got %q", name)
	}
}
