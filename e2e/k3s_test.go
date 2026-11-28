//go:build e2e

// Package e2e creates a k3s cluster on CBWS machines, deploys the cloud
// controller manager, and checks that it initializes and removes nodes.
//
// It creates real machines in $CBWS_PROJECT and deletes them at the end. Run
// it with:
//
//	docker build -t ghcr.io/marlinc/cbws-cloud-controller-manager:e2e .
//	docker save -o ccm.tar ghcr.io/marlinc/cbws-cloud-controller-manager:e2e
//	CBWS_PROJECT=... CBWS_E2E_SERVICE_ACCOUNT=... CCM_IMAGE_TAR=$PWD/ccm.tar \
//	  CBWS_E2E_IMAGE=projects/<project>/families/<ubuntu-family> \
//	  go test -tags e2e -timeout 45m -v ./e2e/
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net"
	"net/textproto"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	"golang.org/x/crypto/ssh"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	ccmImage = "ghcr.io/marlinc/cbws-cloud-controller-manager:e2e"
	sshUser  = "ubuntu"
)

type config struct {
	project        string
	serviceAccount string // the server machine runs as it; the CCM uses its token
	machineType    string
	image          string
	k3sVersion     string
	imageTar       string
	prefix         string
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig(t *testing.T) config {
	c := config{
		project:        strings.TrimPrefix(os.Getenv("CBWS_PROJECT"), "projects/"),
		serviceAccount: os.Getenv("CBWS_E2E_SERVICE_ACCOUNT"),
		machineType:    env("CBWS_E2E_MACHINE_TYPE", "zones/nl-ein-2/types/s2.4"),
		image:          os.Getenv("CBWS_E2E_IMAGE"),
		k3sVersion:     env("K3S_VERSION", "v1.37.2+k3s1"),
		imageTar:       os.Getenv("CCM_IMAGE_TAR"),
		prefix:         os.Getenv("CBWS_E2E_PREFIX"),
	}
	for k, v := range map[string]string{"CBWS_PROJECT": c.project, "CBWS_E2E_SERVICE_ACCOUNT": c.serviceAccount, "CBWS_E2E_IMAGE": c.image, "CCM_IMAGE_TAR": c.imageTar} {
		if v == "" {
			t.Fatalf("%s is required", k)
		}
	}
	if c.prefix == "" {
		c.prefix = "ccm-e2e-" + randomHex(t, 4)
	}
	return c
}

func randomHex(t *testing.T, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func readFile(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// k3sUserdata installs k3s with the external cloud provider and the provider
// ID from the metadata service.
func k3sUserdata(t *testing.T, cfg config, token, role, serverURL string) string {
	args := "--kubelet-arg=cloud-provider=external --kubelet-arg=provider-id=$(/usr/local/bin/cbws-provider-id)"
	if role == "server" {
		args = "server --disable-cloud-controller --disable=servicelb,traefik,metrics-server " + args
	} else {
		args = "agent " + args
	}
	env := fmt.Sprintf("INSTALL_K3S_VERSION=%q K3S_TOKEN=%q", cfg.k3sVersion, token)
	if serverURL != "" {
		env += fmt.Sprintf(" K3S_URL=%q", serverURL)
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eux
cat > /usr/local/bin/cbws-provider-id <<'EOF'
%s
EOF
chmod +x /usr/local/bin/cbws-provider-id
curl -sfL https://get.k3s.io | %s sh -s - %s
`, readFile(t, "../deploy/provider-id.sh"), env, args)
	return script
}

// withSSHKey wraps userdata in a multipart MIME message with a cloud-config
// part that installs the SSH key. With custom userdata, the machine's ssh_keys
// field alone does not install the key. The Packer plugin does the same.
func withSSHKey(t *testing.T, script, authorizedKey string) string {
	t.Helper()
	// Without a key the cloud-config part is empty. The userdata stays
	// multipart either way, so both cases take the same path.
	cloudConfig := "#cloud-config\n"
	if authorizedKey != "" {
		cloudConfig = fmt.Sprintf("#cloud-config\nssh_authorized_keys:\n  - %q\nmerge_how: %q\n",
			authorizedKey, "list(append)+dict(no_replace,recurse_list)+str()")
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\nMIME-Version: 1.0\n\n", w.Boundary())
	for _, part := range []struct{ contentType, body string }{
		{"text/x-shellscript", script},
		{"text/cloud-config", cloudConfig},
	} {
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", part.contentType+`; charset="utf-8"`)
		h.Set("MIME-Version", "1.0")
		pw, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pw.Write([]byte(part.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestK3s(t *testing.T) {
	cfg := loadConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	client, err := computesdk.NewClient(ctx, cfg.project)
	if err != nil {
		t.Fatal(err)
	}
	ms := &machines{t: t, project: cfg.project, client: client}
	key := newSSHKey(t)
	token := randomHex(t, 24)
	serverID, agentID := cfg.prefix+"-server", cfg.prefix+"-agent"

	// Server, running as the service account the CCM authenticates with.
	server := ms.create(ctx, serverID, &computepb.Machine{
		Type:           cfg.machineType,
		Image:          cfg.image,
		SshKeys:        []string{key.authorize},
		ServiceAccount: cfg.serviceAccount,
		Userdata:       withSSHKey(t, k3sUserdata(t, cfg, token, "server", ""), key.authorize),
	})
	if server.GetAddress() == "" {
		t.Fatalf("server %s has no IPv4 address", server.GetName())
	}
	sshCtx, sshCancel := context.WithTimeout(ctx, 10*time.Minute)
	defer sshCancel()
	sc := dialSSH(sshCtx, t, server.GetAddress(), sshUser, key)
	t.Logf("connected to %s over SSH", server.GetAddress())

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, cmd := range []string{
			"cloud-init status --long",
			"sudo ls -la /var/log/cloud-init-output.log /etc/rancher/k3s/",
			"sudo tail -n 60 /var/log/cloud-init-output.log",
			"sudo k3s kubectl get nodes -o yaml",
			"sudo k3s kubectl get pods -A -o wide",
			"sudo k3s kubectl -n kube-system describe deploy/cbws-cloud-controller-manager",
			"sudo k3s kubectl -n kube-system logs deploy/cbws-cloud-controller-manager --tail=200",
			"sudo journalctl -u k3s --no-pager -n 100",
		} {
			out, err := run(sc, cmd, nil)
			t.Logf("$ %s [%d bytes, err=%v]\n%s", cmd, len(out), errOrEmpty(err), out)
		}
	})

	runUntil(sshCtx, t, sc, "sudo k3s kubectl get --raw /readyz")
	t.Log("k3s server is ready")

	// Load the CCM image and deploy it.
	tar, err := os.Open(cfg.imageTar)
	if err != nil {
		t.Fatal(err)
	}
	defer tar.Close()
	if _, err := run(sc, "sudo k3s ctr -n k8s.io images import -", tar); err != nil {
		t.Fatal(err)
	}
	manifest := testManifest(t)
	if _, err := run(sc, "sudo k3s kubectl apply -f -", strings.NewReader(manifest)); err != nil {
		t.Fatal(err)
	}

	kube := kubeClient(sshCtx, t, sc, "/etc/rancher/k3s/k3s.yaml")

	// Agent, with no service account.
	agent := ms.create(ctx, agentID, &computepb.Machine{
		Type:     cfg.machineType,
		Image:    cfg.image,
		SshKeys:  []string{key.authorize},
		Userdata: withSSHKey(t, k3sUserdata(t, cfg, token, "agent", "https://"+net.JoinHostPort(server.GetAddress(), "6443")), key.authorize),
	})

	for _, m := range []*computepb.Machine{server, agent} {
		waitInitialized(ctx, t, kube, cfg.project, m)
	}

	// Deleting the agent machine must remove its node.
	ms.delete(ctx, agentID)
	waitNodeGone(ctx, t, kube, agent.GetHostname())
}

func errOrEmpty(err error) any {
	if err == nil {
		return ""
	}
	return err
}

// kubeClient returns a client that reaches the API server through the SSH
// connection, so the test does not depend on 6443 being reachable or on the
// certificate's SANs.
func kubeClient(ctx context.Context, t *testing.T, sc *ssh.Client, path string) kubernetes.Interface {
	t.Helper()
	// Retry until the kubeconfig parses: an empty read is not an answer.
	cmd := "sudo cat " + path
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p := newProgress(t, "reading kubeconfig")
	var rc *rest.Config
	for {
		out, err := run(sc, cmd, nil)
		if err == nil {
			rc, err = clientcmd.RESTConfigFromKubeConfig([]byte(out))
		}
		if err == nil {
			break
		}
		err = fmt.Errorf("%d bytes: %w", len(out), err)
		p.log(err)
		select {
		case <-ctx.Done():
			t.Fatalf("reading kubeconfig: %v", err)
		case <-time.After(5 * time.Second):
		}
	}
	rc.Dial = func(_ context.Context, network, addr string) (net.Conn, error) { return sc.Dial(network, addr) }
	kc, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	return kc
}

// waitInitialized waits until the CCM has initialized the node of a machine.
func waitInitialized(ctx context.Context, t *testing.T, kube kubernetes.Interface, project string, m *computepb.Machine) {
	t.Helper()
	nodeName := m.GetHostname()
	machineID := m.GetName()[strings.LastIndex(m.GetName(), "/")+1:]
	wantID := "cbws://" + project + "/" + machineID
	zone, instanceType := "", m.GetType()
	if p := strings.Split(m.GetType(), "/"); len(p) == 4 {
		zone, instanceType = p[1], p[3]
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	var problem string
	p := newProgress(t, "waiting for node "+nodeName+" to be initialized")
	for {
		n, err := kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			problem = "not registered yet"
		case err != nil:
			problem = err.Error()
		default:
			problem = checkNode(n, wantID, zone, instanceType)
		}
		if problem == "" {
			t.Logf("node %s is initialized after %s: %s %v", nodeName, time.Since(p.start).Round(time.Second), n.Spec.ProviderID, n.Status.Addresses)
			return
		}
		p.state(problem)
		select {
		case <-ctx.Done():
			t.Fatalf("node %s not initialized: %s", nodeName, problem)
		case <-time.After(5 * time.Second):
		}
	}
}

func checkNode(n *v1.Node, wantID, zone, instanceType string) string {
	for _, taint := range n.Spec.Taints {
		if taint.Key == "node.cloudprovider.kubernetes.io/uninitialized" {
			return "still has the uninitialized taint"
		}
	}
	if n.Spec.ProviderID != wantID {
		return fmt.Sprintf("provider ID %q, want %q", n.Spec.ProviderID, wantID)
	}
	labels := map[string]string{
		v1.LabelInstanceTypeStable: instanceType,
		v1.LabelTopologyZone:       zone,
	}
	for k, want := range labels {
		if got := n.Labels[k]; got != want {
			return fmt.Sprintf("label %s=%q, want %q", k, got, want)
		}
	}
	if n.Labels[v1.LabelTopologyRegion] == "" {
		return "no region label"
	}
	if len(n.Status.Addresses) == 0 {
		return "no addresses"
	}
	return ""
}

func waitNodeGone(ctx context.Context, t *testing.T, kube kubernetes.Interface, nodeName string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	p := newProgress(t, "waiting for node "+nodeName+" to be removed")
	for {
		n, err := kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			t.Logf("node %s was removed after %s", nodeName, time.Since(p.start).Round(time.Second))
			return
		}
		if err != nil {
			p.log(err)
		} else {
			p.state("still present, Ready=" + readyStatus(n))
		}
		select {
		case <-ctx.Done():
			t.Fatalf("node %s still exists after its machine was deleted (last error: %v)", nodeName, err)
		case <-time.After(5 * time.Second):
		}
	}
}

func readyStatus(n *v1.Node) string {
	for _, c := range n.Status.Conditions {
		if c.Type == v1.NodeReady {
			return string(c.Status)
		}
	}
	return "unknown"
}

// manifestImageLine matches the controller's image in the install manifest.
var manifestImageLine = regexp.MustCompile(`(?m)^(\s+image: ).*cbws-cloud-controller-manager:.*$`)

// testManifest returns the install manifest with the image the test loaded
// into the cluster, whatever released image the manifest names.
func testManifest(t *testing.T) string {
	t.Helper()
	m := readFile(t, "../deploy/cbws-cloud-controller-manager.yaml")
	if n := len(manifestImageLine.FindAllString(m, -1)); n != 1 {
		t.Fatalf("the manifest has %d controller image lines, want 1", n)
	}
	return manifestImageLine.ReplaceAllString(m, "${1}"+ccmImage)
}
