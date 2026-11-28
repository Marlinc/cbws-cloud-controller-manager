// Package cbws implements the Kubernetes cloud provider interface for CBWS.
//
// Only InstancesV2 is implemented. CBWS has no public load balancer or route
// API, so the service and route controllers have nothing to do.
package cbws

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	vpcpb "go.cbws.cloud/api/vpc/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	vpcsdk "go.cbws.cloud/sdk/cbws/vpc/v1alpha1"
	"go.cbws.cloud/sdk/option"
	"gopkg.in/yaml.v3"
	cloudprovider "k8s.io/cloud-provider"
)

// ProviderName is the name passed to --cloud-provider and the scheme of
// provider IDs.
const ProviderName = "cbws"

// Version is set at build time.
var Version = "dev"

// Config is read from the file given with --cloud-config. Every field is
// optional.
type Config struct {
	// Project is the CBWS project that holds the cluster's machines, without
	// the "projects/" prefix. Defaults to $CBWS_PROJECT, then to the project
	// of the machine the controller runs on (from the metadata service).
	Project string `yaml:"project"`
	// Region is reported as topology.kubernetes.io/region. CBWS has no region
	// concept, so by default it is derived from the zone: nl-ein-1 -> nl-ein.
	Region string `yaml:"region"`
	// DisableNodeNameFallback ignores nodes without a cbws:// provider ID
	// instead of looking them up as a machine with the node's name. Set it
	// when another cloud controller manager initializes some of the nodes,
	// so that the two do not race for the nodes that have no provider ID yet.
	DisableNodeNameFallback bool `yaml:"disableNodeNameFallback"`
	// CredentialsFile is a service account key. Defaults to the SDK's default
	// credentials: $CBWS_CREDENTIALS, $CBWS_ACCESS_TOKEN, or the metadata
	// service of the machine the controller runs on.
	CredentialsFile string `yaml:"credentialsFile"`
	// ComputeEndpoint and VPCEndpoint override the API endpoints.
	ComputeEndpoint string `yaml:"computeEndpoint"`
	VPCEndpoint     string `yaml:"vpcEndpoint"`
}

func init() {
	cloudprovider.RegisterCloudProvider(ProviderName, func(r io.Reader) (cloudprovider.Interface, error) {
		cfg, err := readConfig(r)
		if err != nil {
			return nil, err
		}
		return New(context.Background(), cfg)
	})
}

func readConfig(r io.Reader) (Config, error) {
	var cfg Config
	if r != nil {
		data, err := io.ReadAll(r)
		if err != nil {
			return cfg, fmt.Errorf("reading cloud config: %w", err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing cloud config: %w", err)
		}
	}
	if cfg.Project == "" {
		cfg.Project = os.Getenv("CBWS_PROJECT")
	}
	cfg.Project = strings.TrimPrefix(cfg.Project, "projects/")
	return cfg, nil
}

// ComputeAPI is the part of the compute API the provider uses.
type ComputeAPI interface {
	GetMachine(ctx context.Context, name string) (*computepb.Machine, error)
}

// PortAPI is the part of the VPC API the provider uses.
type PortAPI interface {
	ListPorts(ctx context.Context, parent string) ([]*vpcpb.Port, error)
}

// Cloud is the CBWS cloud provider.
type Cloud struct {
	instances *instances
}

var _ cloudprovider.Interface = (*Cloud)(nil)

// New builds the provider with real API clients.
func New(ctx context.Context, cfg Config) (*Cloud, error) {
	if cfg.Project == "" {
		p, err := metadataProject(ctx)
		if err != nil {
			return nil, fmt.Errorf("no project configured and none from the metadata service: %w", err)
		}
		cfg.Project = p
	}

	opts := []option.ClientOption{option.WithUserAgent("cbws-cloud-controller-manager/" + Version)}
	if cfg.CredentialsFile != "" {
		opts = append(opts, option.WithCredentialsFile(cfg.CredentialsFile))
	}

	computeOpts := opts
	if cfg.ComputeEndpoint != "" {
		computeOpts = append(computeOpts, option.WithEndpoint(cfg.ComputeEndpoint))
	}
	compute, err := computesdk.NewClient(ctx, cfg.Project, computeOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating compute client: %w", err)
	}

	vpcOpts := opts
	if cfg.VPCEndpoint != "" {
		vpcOpts = append(vpcOpts, option.WithEndpoint(cfg.VPCEndpoint))
	}
	vpc, err := vpcsdk.NewClient(ctx, cfg.Project, vpcOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating vpc client: %w", err)
	}

	return NewWithAPIs(cfg, &computeClient{c: compute.UnderlyingClient()}, &portClient{c: vpc.UnderlyingClient()}), nil
}

// NewWithAPIs builds the provider on the given APIs. Tests use it with fakes.
func NewWithAPIs(cfg Config, compute ComputeAPI, ports PortAPI) *Cloud {
	return &Cloud{instances: &instances{
		project:           cfg.Project,
		region:            cfg.Region,
		requireProviderID: cfg.DisableNodeNameFallback,
		compute:           compute,
		ports:             ports,
	}}
}

func (c *Cloud) Initialize(cloudprovider.ControllerClientBuilder, <-chan struct{}) {}

func (c *Cloud) InstancesV2() (cloudprovider.InstancesV2, bool) { return c.instances, true }

func (c *Cloud) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return nil, false }
func (c *Cloud) Instances() (cloudprovider.Instances, bool)       { return nil, false }
func (c *Cloud) Zones() (cloudprovider.Zones, bool)               { return nil, false }
func (c *Cloud) Clusters() (cloudprovider.Clusters, bool)         { return nil, false }
func (c *Cloud) Routes() (cloudprovider.Routes, bool)             { return nil, false }
func (c *Cloud) ProviderName() string                             { return ProviderName }

// HasClusterID returns true. CBWS machines have no labels, so the provider
// cannot tag resources with a cluster ID. Use a project per cluster.
func (c *Cloud) HasClusterID() bool { return true }
