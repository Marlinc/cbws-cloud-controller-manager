package cbws

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	vpcpb "go.cbws.cloud/api/vpc/v1alpha1"
)

type computeClient struct {
	c computepb.ComputeServiceClient
}

func (c *computeClient) GetMachine(ctx context.Context, name string) (*computepb.Machine, error) {
	return c.c.GetMachine(ctx, &computepb.GetMachineRequest{Name: name})
}

type portClient struct {
	c vpcpb.VpcServiceClient
}

func (c *portClient) ListPorts(ctx context.Context, parent string) ([]*vpcpb.Port, error) {
	var all []*vpcpb.Port
	token := ""
	for {
		resp, err := c.c.ListPorts(ctx, &vpcpb.ListPortsRequest{Parent: parent, PageSize: 500, PageToken: token})
		if err != nil {
			return nil, err
		}
		all = append(all, resp.GetPorts()...)
		token = resp.GetNextPageToken()
		if token == "" {
			return all, nil
		}
	}
}

// metadataBase is the CBWS metadata service. See
// https://docs.cbws.cloud/compute/metadata/.
var metadataBase = "http://169.254.169.254"

func metadataProject(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataBase+"/cbws/core/project-name", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata service returned %s", resp.Status)
	}
	project := strings.TrimPrefix(strings.TrimSpace(string(body)), "projects/")
	if project == "" {
		return "", fmt.Errorf("metadata service returned an empty project name")
	}
	return project, nil
}
