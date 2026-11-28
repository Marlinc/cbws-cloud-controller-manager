package cbws

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"
)

// Provider IDs have the form cbws://<project>/<machine>.
const providerIDPrefix = ProviderName + "://"

type instances struct {
	project string
	region  string
	// requireProviderID makes nodes without a provider ID an error instead of
	// looking them up by name. See Config.DisableNodeNameFallback.
	requireProviderID bool
	compute           ComputeAPI
	ports             PortAPI
}

// errNoProviderID is returned for a node without a provider ID when the
// node name fallback is off. It is an error, not "not found", so the node
// lifecycle controller never deletes such a node.
var errNoProviderID = errors.New("node has no provider ID and the node name fallback is disabled")

var _ cloudprovider.InstancesV2 = (*instances)(nil)

// ProviderID returns the provider ID of a machine.
func ProviderID(project, machine string) string {
	return providerIDPrefix + project + "/" + machine
}

// parseProviderID returns the machine resource name for a provider ID.
func parseProviderID(id string) (string, error) {
	rest, ok := strings.CutPrefix(id, providerIDPrefix)
	if !ok {
		return "", fmt.Errorf("provider ID %q does not start with %q", id, providerIDPrefix)
	}
	project, machine, ok := strings.Cut(rest, "/")
	if !ok || project == "" || machine == "" || strings.Contains(machine, "/") {
		return "", fmt.Errorf("provider ID %q is not of the form %s<project>/<machine>", id, providerIDPrefix)
	}
	return "projects/" + project + "/machines/" + machine, nil
}

// machineName returns the machine resource name for a node: from its provider
// ID when it has one, else the node name as a machine in the configured
// project, unless that fallback is disabled.
func (i *instances) machineName(node *v1.Node) (string, error) {
	if node.Spec.ProviderID != "" {
		return parseProviderID(node.Spec.ProviderID)
	}
	if i.requireProviderID {
		return "", fmt.Errorf("node %s: %w", node.Name, errNoProviderID)
	}
	return "projects/" + i.project + "/machines/" + node.Name, nil
}

func (i *instances) getMachine(ctx context.Context, node *v1.Node) (*computepb.Machine, error) {
	name, err := i.machineName(node)
	if err != nil {
		return nil, err
	}
	m, err := i.compute.GetMachine(ctx, name)
	if status.Code(err) == codes.NotFound {
		return nil, cloudprovider.InstanceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("getting machine %s: %w", name, err)
	}
	return m, nil
}

func (i *instances) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	_, err := i.getMachine(ctx, node)
	if err == cloudprovider.InstanceNotFound {
		return false, nil
	}
	return err == nil, err
}

func (i *instances) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	m, err := i.getMachine(ctx, node)
	if err != nil {
		return false, err
	}
	switch m.GetState() {
	case computepb.Machine_STATE_STOPPING,
		computepb.Machine_STATE_SUSPENDING,
		computepb.Machine_STATE_SUSPENDED,
		computepb.Machine_STATE_TERMINATED:
		return true, nil
	}
	return false, nil
}

func (i *instances) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	m, err := i.getMachine(ctx, node)
	if err != nil {
		return nil, err
	}

	project, machine, err := splitMachineName(m.GetName())
	if err != nil {
		return nil, err
	}

	zone, instanceType := parseMachineType(m.GetType())
	region := i.region
	if region == "" {
		region = regionFromZone(zone)
	}

	addrs, err := i.nodeAddresses(ctx, m)
	if err != nil {
		return nil, err
	}

	return &cloudprovider.InstanceMetadata{
		ProviderID:    ProviderID(project, machine),
		InstanceType:  instanceType,
		NodeAddresses: addrs,
		Zone:          zone,
		Region:        region,
	}, nil
}

// nodeAddresses returns the addresses of the machine's VPC ports as internal
// addresses, and the machine's own addresses that are not on a port as
// external addresses.
func (i *instances) nodeAddresses(ctx context.Context, m *computepb.Machine) ([]v1.NodeAddress, error) {
	project, _, err := splitMachineName(m.GetName())
	if err != nil {
		return nil, err
	}
	ports, err := i.ports.ListPorts(ctx, "projects/"+project)
	if err != nil {
		return nil, fmt.Errorf("listing ports of projects/%s: %w", project, err)
	}

	// Port addresses first, then the machine's own, without duplicates.
	owner := "//compute.cbws.cloud/" + m.GetName()
	var candidates []string
	for _, p := range ports {
		if p.GetOwner() == owner {
			candidates = append(candidates, p.GetIpv4Address(), p.GetIpv6Address())
		}
	}
	candidates = append(candidates, m.GetAddress(), m.GetIpv6Address())

	seen := map[netip.Addr]bool{}
	var addrs []v1.NodeAddress
	for _, s := range candidates {
		if s == "" {
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			klog.Warningf("machine %s: ignoring address %q: %v", m.GetName(), s, err)
			continue
		}
		a = a.Unmap()
		if seen[a] {
			continue
		}
		seen[a] = true
		addrs = append(addrs, v1.NodeAddress{Type: addressType(a), Address: a.String()})
	}
	if h := m.GetHostname(); h != "" {
		addrs = append(addrs, v1.NodeAddress{Type: v1.NodeHostName, Address: h})
	}

	return addrs, nil
}

// sharedAddressSpace is 100.64.0.0/10 (RFC 6598, carrier-grade NAT). It is
// not routable on the internet, but netip does not count it as private.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// addressType returns InternalIP for addresses that are not routable on the
// internet (RFC 1918, RFC 6598, IPv6 ULA, link-local, loopback) and
// ExternalIP for the rest. A global IPv6 address on a VPC port is external.
func addressType(a netip.Addr) v1.NodeAddressType {
	if a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback() || sharedAddressSpace.Contains(a) {
		return v1.NodeInternalIP
	}
	return v1.NodeExternalIP
}

func splitMachineName(name string) (project, machine string, err error) {
	parts := strings.Split(name, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "machines" {
		return "", "", fmt.Errorf("unexpected machine name %q", name)
	}
	return parts[1], parts[3], nil
}

// parseMachineType splits zones/nl-ein-1/types/g4.2 into nl-ein-1 and g4.2.
func parseMachineType(t string) (zone, instanceType string) {
	parts := strings.Split(t, "/")
	if len(parts) == 4 && parts[0] == "zones" && parts[2] == "types" {
		return parts[1], parts[3]
	}
	if i := strings.LastIndex(t, "/"); i >= 0 {
		return "", t[i+1:]
	}
	return "", t
}

// regionFromZone drops a trailing numeric segment: nl-ein-1 -> nl-ein.
func regionFromZone(zone string) string {
	i := strings.LastIndex(zone, "-")
	if i <= 0 {
		return zone
	}
	for _, r := range zone[i+1:] {
		if r < '0' || r > '9' {
			return zone
		}
	}
	return zone[:i]
}
