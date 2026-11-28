package cbws

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	vpcpb "go.cbws.cloud/api/vpc/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cloudprovider "k8s.io/cloud-provider"
)

type fakeCompute map[string]*computepb.Machine

func (f fakeCompute) GetMachine(_ context.Context, name string) (*computepb.Machine, error) {
	if m, ok := f[name]; ok {
		return m, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

type fakePorts []*vpcpb.Port

func (f fakePorts) ListPorts(context.Context, string) ([]*vpcpb.Port, error) { return f, nil }

func newTestCloud() *Cloud {
	compute := fakeCompute{
		"projects/p/machines/server-1": {
			Name:        "projects/p/machines/server-1",
			Type:        "zones/nl-ein-1/types/g4.2",
			Hostname:    "server-1",
			Address:     "203.0.113.10",
			Ipv6Address: "2001:db8::5",
			State:       computepb.Machine_STATE_RUNNING,
		},
		"projects/p/machines/agent-1": {
			Name:  "projects/p/machines/agent-1",
			Type:  "zones/nl-ein-1/types/g4.1",
			State: computepb.Machine_STATE_TERMINATED,
		},
	}
	ports := fakePorts{
		{Owner: "//compute.cbws.cloud/projects/p/machines/server-1", Ipv4Address: "10.0.0.5", Ipv6Address: "fd00::5"},
		// A global IPv6 address on a port is external. The machine reports it too.
		{Owner: "//compute.cbws.cloud/projects/p/machines/server-1", Ipv6Address: "2001:db8::5"},
		{Owner: "//compute.cbws.cloud/projects/p/machines/other", Ipv4Address: "10.0.0.6"},
	}
	return NewWithAPIs(Config{Project: "p"}, compute, ports)
}

func newNode(name, providerID string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.NodeSpec{ProviderID: providerID}}
}

func TestInstanceMetadata(t *testing.T) {
	inst, _ := newTestCloud().InstancesV2()

	for _, n := range []*v1.Node{newNode("server-1", ""), newNode("whatever", "cbws://p/server-1")} {
		md, err := inst.InstanceMetadata(context.Background(), n)
		if err != nil {
			t.Fatal(err)
		}
		want := &cloudprovider.InstanceMetadata{
			ProviderID:   "cbws://p/server-1",
			InstanceType: "g4.2",
			Zone:         "nl-ein-1",
			Region:       "nl-ein",
			NodeAddresses: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.0.0.5"},
				{Type: v1.NodeInternalIP, Address: "fd00::5"},
				{Type: v1.NodeExternalIP, Address: "2001:db8::5"},
				{Type: v1.NodeExternalIP, Address: "203.0.113.10"},
				{Type: v1.NodeHostName, Address: "server-1"},
			},
		}
		if !reflect.DeepEqual(md, want) {
			t.Errorf("node %s:\n got %+v\nwant %+v", n.Name, md, want)
		}
	}
}

func TestInstanceExistsAndShutdown(t *testing.T) {
	inst, _ := newTestCloud().InstancesV2()
	ctx := context.Background()

	tests := []struct {
		node             *v1.Node
		exists, shutdown bool
	}{
		{newNode("server-1", ""), true, false},
		{newNode("x", "cbws://p/agent-1"), true, true},
		{newNode("gone", ""), false, false},
	}
	for _, tt := range tests {
		exists, err := inst.InstanceExists(ctx, tt.node)
		if err != nil || exists != tt.exists {
			t.Errorf("InstanceExists(%s) = %v, %v; want %v", tt.node.Name, exists, err, tt.exists)
		}
		if !tt.exists {
			continue
		}
		shutdown, err := inst.InstanceShutdown(ctx, tt.node)
		if err != nil || shutdown != tt.shutdown {
			t.Errorf("InstanceShutdown(%s) = %v, %v; want %v", tt.node.Name, shutdown, err, tt.shutdown)
		}
	}
}

func TestParseProviderID(t *testing.T) {
	for id, want := range map[string]string{
		"cbws://p/m":   "projects/p/machines/m",
		"cbws://p":     "",
		"cbws:///m":    "",
		"aws://p/m":    "",
		"cbws://p/m/x": "",
	} {
		got, err := parseProviderID(id)
		if (err == nil) != (want != "") || got != want {
			t.Errorf("parseProviderID(%q) = %q, %v; want %q", id, got, err, want)
		}
	}
}

func TestRegionFromZone(t *testing.T) {
	for zone, want := range map[string]string{"nl-ein-1": "nl-ein", "nl-ein": "nl-ein", "": "", "a-1b": "a-1b"} {
		if got := regionFromZone(zone); got != want {
			t.Errorf("regionFromZone(%q) = %q; want %q", zone, got, want)
		}
	}
}

func TestAddressType(t *testing.T) {
	for addr, want := range map[string]v1.NodeAddressType{
		"10.1.2.3":     v1.NodeInternalIP,
		"172.16.0.1":   v1.NodeInternalIP,
		"192.168.1.1":  v1.NodeInternalIP,
		"100.64.0.1":   v1.NodeInternalIP,
		"169.254.1.1":  v1.NodeInternalIP,
		"fd12:3456::1": v1.NodeInternalIP,
		"fe80::1":      v1.NodeInternalIP,
		"203.0.113.10": v1.NodeExternalIP,
		"100.128.0.1":  v1.NodeExternalIP,
		"2a02:1234::1": v1.NodeExternalIP,
	} {
		if got := addressType(netip.MustParseAddr(addr)); got != want {
			t.Errorf("addressType(%s) = %s; want %s", addr, got, want)
		}
	}
}

func TestDisableNodeNameFallback(t *testing.T) {
	c := newTestCloud()
	c.instances.requireProviderID = true
	inst, _ := c.InstancesV2()
	ctx := context.Background()

	// A node with a cbws provider ID still works.
	if ok, err := inst.InstanceExists(ctx, newNode("x", "cbws://p/server-1")); !ok || err != nil {
		t.Errorf("InstanceExists with provider ID = %v, %v; want true, nil", ok, err)
	}
	// A node without one is an error, never "does not exist": the lifecycle
	// controller deletes nodes that do not exist.
	ok, err := inst.InstanceExists(ctx, newNode("server-1", ""))
	if ok || !errors.Is(err, errNoProviderID) {
		t.Errorf("InstanceExists without provider ID = %v, %v; want false, errNoProviderID", ok, err)
	}
	if _, err := inst.InstanceMetadata(ctx, newNode("server-1", "")); !errors.Is(err, errNoProviderID) {
		t.Errorf("InstanceMetadata without provider ID: err = %v; want errNoProviderID", err)
	}
	// A node of another provider is an error too.
	if ok, err := inst.InstanceExists(ctx, newNode("other-1", "example://zone-a/vm-1")); ok || err == nil {
		t.Errorf("InstanceExists with another provider ID = %v, %v; want false, error", ok, err)
	}
}
