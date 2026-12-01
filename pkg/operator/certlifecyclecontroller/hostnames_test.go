package certlifecyclecontroller

import (
	"reflect"
	"sync"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newTestHostnames(t *testing.T, network *configv1.Network, infra *configv1.Infrastructure) Hostnames {
	t.Helper()
	factory := configinformers.NewSharedInformerFactory(nil, 0)
	networks := factory.Config().V1().Networks()
	infras := factory.Config().V1().Infrastructures()
	if network != nil {
		if err := networks.Informer().GetIndexer().Add(network); err != nil {
			t.Fatal(err)
		}
	}
	if infra != nil {
		if err := infras.Informer().GetIndexer().Add(infra); err != nil {
			t.Fatal(err)
		}
	}
	return NewHostnames(networks, infras)
}

func clusterNetwork(serviceNetwork ...string) *configv1.Network {
	return &configv1.Network{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.NetworkStatus{ServiceNetwork: serviceNetwork},
	}
}

func clusterInfra(apiServerURL, apiServerInternalURL string) *configv1.Infrastructure {
	return &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status: configv1.InfrastructureStatus{
			APIServerURL:         apiServerURL,
			APIServerInternalURL: apiServerInternalURL,
		},
	}
}

func TestNewHostnames(t *testing.T) {
	serviceDefaults := []string{
		"10.0.1.1",
		"kubernetes",
		"kubernetes.default",
		"kubernetes.default.svc",
		"kubernetes.default.svc.cluster.local",
		"openshift",
		"openshift.default",
		"openshift.default.svc",
		"openshift.default.svc.cluster.local",
	}

	testCases := []struct {
		name            string
		network         *configv1.Network
		infra           *configv1.Infrastructure
		source          func(Hostnames) func() ([]string, error)
		expectedNames   []string
		expectedError   string
		expectedNoNames bool
	}{
		{
			name:          "service network with no status is an error",
			network:       clusterNetwork(),
			source:        func(h Hostnames) func() ([]string, error) { return h.ServiceNetwork.Get },
			expectedError: "empty networkConfig ServiceNetwork, can't generate cert",
		},
		{
			name:          "service network with a status",
			network:       clusterNetwork("10.0.1.0/24"),
			source:        func(h Hostnames) func() ([]string, error) { return h.ServiceNetwork.Get },
			expectedNames: serviceDefaults,
		},
		{
			name:          "missing network is an error",
			network:       nil,
			source:        func(h Hostnames) func() ([]string, error) { return h.ServiceNetwork.Get },
			expectedError: `network.config.openshift.io "cluster" not found`,
		},
		{
			name:          "external load balancer strips scheme and port",
			infra:         clusterInfra("https://api.example.com:6443", "https://api-int.example.com:6443"),
			source:        func(h Hostnames) func() ([]string, error) { return h.ExternalLoadBalancer.Get },
			expectedNames: []string{"api.example.com"},
		},
		{
			name:            "external load balancer with empty URL has no hostnames",
			infra:           clusterInfra("", "https://api-int.example.com:6443"),
			source:          func(h Hostnames) func() ([]string, error) { return h.ExternalLoadBalancer.Get },
			expectedNoNames: true,
		},
		{
			name:          "internal load balancer strips scheme and port",
			infra:         clusterInfra("https://api.example.com:6443", "https://api-int.example.com:6443"),
			source:        func(h Hostnames) func() ([]string, error) { return h.InternalLoadBalancer.Get },
			expectedNames: []string{"api-int.example.com"},
		},
		{
			name:          "internal load balancer without a port strips the scheme",
			infra:         clusterInfra("https://api.example.com:6443", "https://api-int.example.com"),
			source:        func(h Hostnames) func() ([]string, error) { return h.InternalLoadBalancer.Get },
			expectedNames: []string{"api-int.example.com"},
		},
		{
			name:            "internal load balancer with empty URL has no hostnames",
			infra:           clusterInfra("https://api.example.com:6443", ""),
			source:          func(h Hostnames) func() ([]string, error) { return h.InternalLoadBalancer.Get },
			expectedNoNames: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHostnames(t, tc.network, tc.infra)
			names, err := tc.source(h)()
			if tc.expectedError != "" {
				if err == nil || err.Error() != tc.expectedError {
					t.Fatalf("expected error %q, got %v", tc.expectedError, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.expectedNoNames {
				if len(names) != 0 {
					t.Fatalf("expected no hostnames, got %v", names)
				}
				return
			}
			if !reflect.DeepEqual(names, tc.expectedNames) {
				t.Errorf("expected %v, got %v", tc.expectedNames, names)
			}
		})
	}
}

func TestNewHostnamesInputs(t *testing.T) {
	h := newTestHostnames(t, nil, nil)
	if got := len(h.ServiceNetwork.Inputs); got != 1 {
		t.Errorf("service network inputs: expected 1 (Network), got %d", got)
	}
	if got := len(h.ExternalLoadBalancer.Inputs); got != 1 {
		t.Errorf("external load balancer inputs: expected 1 (Infrastructure), got %d", got)
	}
	if got := len(h.InternalLoadBalancer.Inputs); got != 1 {
		t.Errorf("internal load balancer inputs: expected 1 (Infrastructure), got %d", got)
	}
}

// countingLog records each call of a hostname change log.
type countingLog struct {
	mu    sync.Mutex
	calls [][]string
}

func (c *countingLog) log(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, names)
}

func (c *countingLog) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func TestHostnameChanges(t *testing.T) {
	testCases := []struct {
		name          string
		resolutions   [][]string
		expectedCalls int
	}{
		{
			name:          "two identical resolutions log once",
			resolutions:   [][]string{{"api-int.example.com"}, {"api-int.example.com"}},
			expectedCalls: 1,
		},
		{
			name:          "a changed resolution logs again",
			resolutions:   [][]string{{"api-int.example.com"}, {"api-int.example.com"}, {"api-int.other.example.com"}},
			expectedCalls: 2,
		},
		{
			name:          "two empty resolutions log once",
			resolutions:   [][]string{nil, nil},
			expectedCalls: 1,
		},
		{
			name:          "empty after a hostname logs again",
			resolutions:   [][]string{{"api-int.example.com"}, nil, nil, {"api-int.example.com"}},
			expectedCalls: 3,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var recorded countingLog
			changes := &hostnameChanges{log: recorded.log}
			for _, names := range tc.resolutions {
				changes.observe(names)
			}
			if got := recorded.count(); got != tc.expectedCalls {
				t.Errorf("expected %d log calls, got %d: %v", tc.expectedCalls, got, recorded.calls)
			}
		})
	}
}

func TestHostnameChangesConcurrent(t *testing.T) {
	var recorded countingLog
	changes := &hostnameChanges{log: recorded.log}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { changes.observe([]string{"api-int.example.com"}) })
	}
	wg.Wait()
	if got := recorded.count(); got != 1 {
		t.Errorf("expected one log call from concurrent identical resolutions, got %d", got)
	}
}

// TestHostnamesLogOnlyOnChange calls each source's Get twice on unchanged
// inputs and once more after its input changes: only the first call and the
// change are logged.
func TestHostnamesLogOnlyOnChange(t *testing.T) {
	testCases := []struct {
		name    string
		source  func(Hostnames) func() ([]string, error)
		log     func(*hostnameLogs) *func([]string)
		changed func() (*configv1.Network, *configv1.Infrastructure)
	}{
		{
			name:   "service network",
			source: func(h Hostnames) func() ([]string, error) { return h.ServiceNetwork.Get },
			log:    func(l *hostnameLogs) *func([]string) { return &l.serviceNetwork },
			changed: func() (*configv1.Network, *configv1.Infrastructure) {
				return clusterNetwork("10.0.2.0/24"), nil
			},
		},
		{
			name:   "external load balancer",
			source: func(h Hostnames) func() ([]string, error) { return h.ExternalLoadBalancer.Get },
			log:    func(l *hostnameLogs) *func([]string) { return &l.externalLoadBalancer },
			changed: func() (*configv1.Network, *configv1.Infrastructure) {
				return nil, clusterInfra("", "https://api-int.example.com:6443")
			},
		},
		{
			name:   "internal load balancer",
			source: func(h Hostnames) func() ([]string, error) { return h.InternalLoadBalancer.Get },
			log:    func(l *hostnameLogs) *func([]string) { return &l.internalLoadBalancer },
			changed: func() (*configv1.Network, *configv1.Infrastructure) {
				return nil, clusterInfra("https://api.example.com:6443", "")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			factory := configinformers.NewSharedInformerFactory(nil, 0)
			networks := factory.Config().V1().Networks()
			infras := factory.Config().V1().Infrastructures()
			if err := networks.Informer().GetIndexer().Add(clusterNetwork("10.0.1.0/24")); err != nil {
				t.Fatal(err)
			}
			if err := infras.Informer().GetIndexer().Add(clusterInfra("https://api.example.com:6443", "https://api-int.example.com:6443")); err != nil {
				t.Fatal(err)
			}

			var recorded, others countingLog
			logs := hostnameLogs{
				serviceNetwork:       others.log,
				externalLoadBalancer: others.log,
				internalLoadBalancer: others.log,
			}
			*tc.log(&logs) = recorded.log
			get := tc.source(newHostnames(networks, infras, logs))

			for range 2 {
				if _, err := get(); err != nil {
					t.Fatal(err)
				}
			}
			if got := recorded.count(); got != 1 {
				t.Fatalf("expected one log call for two identical resolutions, got %d: %v", got, recorded.calls)
			}

			network, infra := tc.changed()
			if network != nil {
				if err := networks.Informer().GetIndexer().Update(network); err != nil {
					t.Fatal(err)
				}
			}
			if infra != nil {
				if err := infras.Informer().GetIndexer().Update(infra); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if _, err := get(); err != nil {
					t.Fatal(err)
				}
			}
			if got := recorded.count(); got != 2 {
				t.Errorf("expected a second log call after the change only, got %d: %v", got, recorded.calls)
			}
			if got := others.count(); got != 0 {
				t.Errorf("other sources logged %d times", got)
			}
		})
	}
}
