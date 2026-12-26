package connectivitycheckcontroller

import (
	"reflect"
	"sort"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	discoveryv1listers "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"
)

func boolPtr(b bool) *bool       { return &b }
func int32Ptr(i int32) *int32    { return &i }
func stringPtr(s string) *string { return &s }

// apiEndpointSlice builds an EndpointSlice for the openshift-apiserver/api service,
// labeled for discovery.
func apiEndpointSlice(name string, ports []discoveryv1.EndpointPort, endpoints []discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "openshift-apiserver",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "api"},
		},
		Ports:     ports,
		Endpoints: endpoints,
	}
}

func TestListAddressesForOpenShiftAPIServerServiceEndpoints(t *testing.T) {
	port8443 := []discoveryv1.EndpointPort{{Port: int32Ptr(8443)}}

	tests := []struct {
		name      string
		slices    []*discoveryv1.EndpointSlice
		expected  []endpointInfo
		expectErr bool
	}{
		{
			name: "ready endpoint is included",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			expected: []endpointInfo{{hostName: "10.0.0.1", port: "8443", nodeName: "node-a"}},
		},
		{
			name: "nil Ready is treated as ready",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a")},
				}),
			},
			expected: []endpointInfo{{hostName: "10.0.0.1", port: "8443", nodeName: "node-a"}},
		},
		{
			name: "not-ready endpoint is excluded but no error (slice has a port)",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false)}},
				}),
			},
			expected: nil,
		},
		{
			name: "endpoint with nil NodeName is skipped",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			expected: nil,
		},
		{
			name: "dual-stack slices are aggregated",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-ipv4", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
				apiEndpointSlice("api-ipv6", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"fd00::1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			expected: []endpointInfo{
				{hostName: "10.0.0.1", port: "8443", nodeName: "node-a"},
				{hostName: "fd00::1", port: "8443", nodeName: "node-a"},
			},
		},
		{
			name:      "no slices yields an error",
			slices:    nil,
			expectErr: true,
		},
		{
			name: "slice without a usable port yields an error",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", []discoveryv1.EndpointPort{{Port: nil}}, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			expectErr: true,
		},
		{
			name: "slice without the service-name label is ignored (error, no usable slice)",
			slices: []*discoveryv1.EndpointSlice{
				func() *discoveryv1.EndpointSlice {
					s := apiEndpointSlice("other-abc", port8443, []discoveryv1.Endpoint{
						{Addresses: []string{"10.0.0.9"}, NodeName: stringPtr("node-x"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
					})
					s.Labels[discoveryv1.LabelServiceName] = "something-else"
					return s
				}(),
			},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, s := range tc.slices {
				if err := indexer.Add(s); err != nil {
					t.Fatal(err)
				}
			}
			c := &connectivityCheckTemplateProvider{
				endpointSliceLister: discoveryv1listers.NewEndpointSliceLister(indexer),
			}

			got, err := c.listAddressesForOpenShiftAPIServerServiceEndpoints(nil)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected an error, got nil (results=%+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			sortEndpointInfo(got)
			want := append([]endpointInfo(nil), tc.expected...)
			sortEndpointInfo(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestGetTemplatesForOpenShiftAPIServerEndpoints(t *testing.T) {
	port8443 := []discoveryv1.EndpointPort{{Port: int32Ptr(8443)}}

	tests := []struct {
		name   string
		slices []*discoveryv1.EndpointSlice
		// want maps each generated check name to its target endpoint.
		want map[string]string
	}{
		{
			name: "single-stack keeps the historical node-only name",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			want: map[string]string{
				"$(SOURCE)-to-openshift-apiserver-endpoint-node-a": "10.0.0.1:8443",
			},
		},
		{
			name: "dual-stack addresses on one node get distinct, family-suffixed names",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-ipv4", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
				apiEndpointSlice("api-ipv6", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"fd00::1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			want: map[string]string{
				"$(SOURCE)-to-openshift-apiserver-endpoint-node-a-ipv4": "10.0.0.1:8443",
				"$(SOURCE)-to-openshift-apiserver-endpoint-node-a-ipv6": "[fd00::1]:8443",
			},
		},
		{
			name: "identical targets across slices are deduplicated",
			slices: []*discoveryv1.EndpointSlice{
				apiEndpointSlice("api-abc", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
				apiEndpointSlice("api-def", port8443, []discoveryv1.Endpoint{
					{Addresses: []string{"10.0.0.1"}, NodeName: stringPtr("node-a"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				}),
			},
			want: map[string]string{
				"$(SOURCE)-to-openshift-apiserver-endpoint-node-a": "10.0.0.1:8443",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, s := range tc.slices {
				if err := indexer.Add(s); err != nil {
					t.Fatal(err)
				}
			}
			c := &connectivityCheckTemplateProvider{
				endpointSliceLister: discoveryv1listers.NewEndpointSliceLister(indexer),
			}

			templates, err := c.getTemplatesForOpenShiftAPIServerEndpoints(nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := map[string]string{}
			for _, tmpl := range templates {
				if _, exists := got[tmpl.Name]; exists {
					t.Errorf("duplicate check name generated: %q", tmpl.Name)
				}
				got[tmpl.Name] = tmpl.Spec.TargetEndpoint
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func sortEndpointInfo(s []endpointInfo) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].hostName != s[j].hostName {
			return s[i].hostName < s[j].hostName
		}
		if s[i].port != s[j].port {
			return s[i].port < s[j].port
		}
		return s[i].nodeName < s[j].nodeName
	})
}
