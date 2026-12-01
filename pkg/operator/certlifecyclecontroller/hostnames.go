package certlifecyclecontroller

import (
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/apparentlymart/go-cidr/cidr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	configinformers "github.com/openshift/client-go/config/informers/externalversions/config/v1"

	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/certlifecycle"
)

// Hostnames are the dynamic hostname sources of the serving certificates.
type Hostnames struct {
	ServiceNetwork       certlifecycle.HostnameSource
	ExternalLoadBalancer certlifecycle.HostnameSource
	InternalLoadBalancer certlifecycle.HostnameSource
}

// NewHostnames returns hostname sources that read the cluster Network and
// Infrastructure through the informers' listers. The informers are the
// sources' inputs, so a change to either one re-evaluates the certificates
// that depend on it. Each source logs its hostnames only when they differ
// from its previous resolution.
func NewHostnames(network configinformers.NetworkInformer, infra configinformers.InfrastructureInformer) Hostnames {
	return newHostnames(network, infra, hostnameLogs{
		serviceNetwork: func(names []string) {
			klog.V(2).Infof("servicenetwork hostnames: %v", names)
		},
		externalLoadBalancer: loadBalancerLog("external", "APIServerURL"),
		internalLoadBalancer: loadBalancerLog("internal", "APIServerInternalURL"),
	})
}

// hostnameLogs are the functions that log a change in each source's
// hostnames.
type hostnameLogs struct {
	serviceNetwork       func(names []string)
	externalLoadBalancer func(names []string)
	internalLoadBalancer func(names []string)
}

func newHostnames(network configinformers.NetworkInformer, infra configinformers.InfrastructureInformer, logs hostnameLogs) Hostnames {
	networkInputs := []factory.Informer{network.Informer()}
	infraInputs := []factory.Informer{infra.Informer()}
	serviceNetwork := &hostnameChanges{log: logs.serviceNetwork}
	externalLoadBalancer := &hostnameChanges{log: logs.externalLoadBalancer}
	internalLoadBalancer := &hostnameChanges{log: logs.internalLoadBalancer}
	return Hostnames{
		ServiceNetwork: certlifecycle.HostnameSource{
			Inputs: networkInputs,
			Get:    serviceNetwork.get(func() ([]string, error) { return serviceNetworkHostnames(network) }),
		},
		ExternalLoadBalancer: certlifecycle.HostnameSource{
			Inputs: infraInputs,
			Get:    externalLoadBalancer.get(func() ([]string, error) { return externalLoadBalancerHostnames(infra) }),
		},
		InternalLoadBalancer: certlifecycle.HostnameSource{
			Inputs: infraInputs,
			Get:    internalLoadBalancer.get(func() ([]string, error) { return internalLoadBalancerHostnames(infra) }),
		},
	}
}

// loadBalancerLog returns the change log of a load balancer source whose
// hostname comes from the Infrastructure status field urlField. An unset
// field is a warning: the controller keeps the existing serving certificate
// and cannot issue a new one until the field is set.
func loadBalancerLog(kind, urlField string) func(names []string) {
	return func(names []string) {
		if len(names) == 0 {
			klog.Warningf("%s loadbalancer: %s is not set: the existing serving certificate is kept and issuance is blocked until it is set", kind, urlField)
			return
		}
		klog.V(2).Infof("%s loadbalancer hostnames: %v", kind, names)
	}
}

// hostnameChanges calls log with the hostnames a source resolves only when
// they differ from its previous successful resolution. Get may be called from
// several controller workers, so the previous resolution is guarded by mu.
type hostnameChanges struct {
	log func(names []string)

	mu       sync.Mutex
	resolved bool
	previous []string
}

// get wraps resolve so that each successful resolution is observed.
func (c *hostnameChanges) get(resolve func() ([]string, error)) func() ([]string, error) {
	return func() ([]string, error) {
		names, err := resolve()
		if err != nil {
			return nil, err
		}
		c.observe(names)
		return names, nil
	}
}

// observe records names and logs them when they differ from the previous
// resolution, or when there was none.
func (c *hostnameChanges) observe(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resolved && slices.Equal(c.previous, names) {
		return
	}
	c.resolved = true
	c.previous = slices.Clone(names)
	c.log(names)
}

func serviceNetworkHostnames(network configinformers.NetworkInformer) ([]string, error) {
	hostnames := sets.NewString("kubernetes", "kubernetes.default", "kubernetes.default.svc")
	hostnames.Insert("openshift", "openshift.default", "openshift.default.svc")
	// our DNS operator doesn't allow this to change and doesn't expose this value anywhere.
	hostnames.Insert("kubernetes.default.svc." + "cluster.local")
	hostnames.Insert("openshift.default.svc." + "cluster.local")

	networkConfig, err := network.Lister().Get("cluster")
	if err != nil {
		return nil, err
	}

	// skip when the status.serviceNetwork is nil
	if len(networkConfig.Status.ServiceNetwork) == 0 {
		return nil, fmt.Errorf("empty networkConfig ServiceNetwork, can't generate cert")
	}

	for _, cidrString := range networkConfig.Status.ServiceNetwork {
		_, serviceCIDR, err := net.ParseCIDR(cidrString)
		if err != nil {
			return nil, err
		}
		ip, err := cidr.Host(serviceCIDR, 1)
		if err != nil {
			return nil, err
		}
		hostnames.Insert(ip.String())
	}

	return hostnames.List(), nil
}

func externalLoadBalancerHostnames(infra configinformers.InfrastructureInformer) ([]string, error) {
	infrastructureConfig, err := infra.Lister().Get("cluster")
	if err != nil {
		return nil, err
	}
	hostname := infrastructureConfig.Status.APIServerURL
	if len(hostname) == 0 {
		return nil, nil
	}
	hostname = strings.Replace(hostname, "https://", "", 1)
	hostname = strings.Split(hostname, ":")[0]

	return []string{hostname}, nil
}

func internalLoadBalancerHostnames(infra configinformers.InfrastructureInformer) ([]string, error) {
	infrastructureConfig, err := infra.Lister().Get("cluster")
	if err != nil {
		return nil, err
	}
	hostname := infrastructureConfig.Status.APIServerInternalURL
	// if hostname is not set do not panic with slice bounds out of range
	if len(hostname) == 0 {
		return nil, nil
	}
	hostname = strings.Replace(hostname, "https://", "", 1)
	if i := strings.LastIndex(hostname, ":"); i >= 0 {
		hostname = hostname[:i]
	}

	return []string{hostname}, nil
}
