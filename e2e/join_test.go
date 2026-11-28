//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// TestManagedJoin joins a CBWS compute machine to an existing cluster whose
// other nodes are initialized by another cloud controller manager. It runs
// this controller locally with disableNodeNameFallback and checks that it
// initializes and removes the new node and leaves the other nodes alone.
//
// It is skipped unless CBWS_JOIN_PROJECT is set. Other settings:
//
//	CBWS_JOIN_KUBECONFIG       kubeconfig for the cluster, with cluster-admin
//	CBWS_JOIN_CREATE_METADATA  key=value[,key=value] sent with CreateMachine,
//	                           for example to put the machine on the cluster's
//	                           private network
//	CBWS_JOIN_MACHINE_TYPE     default zones/nl-ein-1/types/g4.2
//	CBWS_JOIN_IMAGE            image with kubeadm and the kubelet installed;
//	                           {version} is replaced by the cluster version,
//	                           such as v1.35.6
//	CBWS_E2E_IMAGE             Ubuntu image or image family, used without
//	                           CBWS_JOIN_IMAGE; the userdata then installs
//	                           containerd, the kubelet and kubeadm
//	CBWS_JOIN_PREFIX           machine name prefix
//	CBWS_JOIN_SSH_KEY          optional public key for the default user, to
//	                           debug a machine that does not join
func TestManagedJoin(t *testing.T) {
	project := strings.TrimPrefix(os.Getenv("CBWS_JOIN_PROJECT"), "projects/")
	if project == "" {
		t.Skip("CBWS_JOIN_PROJECT is not set")
	}
	kubeconfig := os.Getenv("CBWS_JOIN_KUBECONFIG")
	imageTemplate := env("CBWS_JOIN_IMAGE", os.Getenv("CBWS_E2E_IMAGE"))
	if kubeconfig == "" || imageTemplate == "" {
		t.Fatal("CBWS_JOIN_KUBECONFIG and CBWS_JOIN_IMAGE or CBWS_E2E_IMAGE are required")
	}
	machineType := env("CBWS_JOIN_MACHINE_TYPE", "zones/nl-ein-1/types/g4.2")
	prefix := env("CBWS_JOIN_PREFIX", "ccm-join-"+randomHex(t, 3))
	createMD := parseMetadata(t, os.Getenv("CBWS_JOIN_CREATE_METADATA"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	rc, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	version, err := kube.Discovery().ServerVersion()
	if err != nil {
		t.Fatalf("reaching the cluster: %v", err)
	}
	image := strings.ReplaceAll(imageTemplate, "{version}", version.GitVersion)
	t.Logf("cluster version %s, image %s", version.GitVersion, image)

	// Nodes of the other provider, to check later that they are untouched.
	others := otherNodes(ctx, t, kube)
	t.Logf("%d nodes of other providers", len(others))

	endpoint, caHash := clusterInfo(ctx, t, kube)
	token := bootstrapToken(ctx, t, kube)

	startCCM(ctx, t, kubeconfig, project)

	client, err := computesdk.NewClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	ms := &machines{t: t, project: project, client: client, createMetadata: createMD}
	id := prefix + "-node"
	t.Cleanup(func() {
		// The node is gone when the test passes. This catches a failure.
		_ = kube.CoreV1().Nodes().Delete(context.Background(), id, metav1.DeleteOptions{})
	})

	m := ms.create(ctx, id, &computepb.Machine{
		Type:     machineType,
		Image:    image,
		Userdata: withSSHKey(t, kubeadmJoinUserdata(t, "cbws://"+project+"/"+id, version.GitVersion, endpoint, token, caHash), os.Getenv("CBWS_JOIN_SSH_KEY")),
	})

	waitInitialized(ctx, t, kube, project, m)
	n, err := kube.CoreV1().Nodes().Get(ctx, m.GetHostname(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !hasAddress(n, v1.NodeInternalIP) {
		t.Errorf("node %s has no InternalIP: %v", n.Name, n.Status.Addresses)
	}

	ms.delete(ctx, id)
	waitNodeGone(ctx, t, kube, m.GetHostname())

	for name, providerID := range others {
		n, err := kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue // scaled down meanwhile, not our doing
		}
		if err != nil {
			t.Errorf("reading node %s: %v", name, err)
			continue
		}
		if n.Spec.ProviderID != providerID {
			t.Errorf("node %s provider ID changed from %q to %q", name, providerID, n.Spec.ProviderID)
		}
	}
}

func parseMetadata(t *testing.T, s string) []string {
	var kv []string
	for _, pair := range strings.Split(s, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" {
			t.Fatalf("CBWS_JOIN_CREATE_METADATA: %q is not key=value", pair)
		}
		kv = append(kv, strings.ToLower(k), v)
	}
	return kv
}

func otherNodes(ctx context.Context, t *testing.T, kube kubernetes.Interface) map[string]string {
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	others := map[string]string{}
	for _, n := range nodes.Items {
		if !strings.HasPrefix(n.Spec.ProviderID, "cbws://") {
			others[n.Name] = n.Spec.ProviderID
		}
	}
	return others
}

// clusterInfo returns the API server endpoint and the CA public key hash that
// kubeadm uses for discovery, from the public cluster-info config map.
func clusterInfo(ctx context.Context, t *testing.T, kube kubernetes.Interface) (endpoint, caHash string) {
	cm, err := kube.CoreV1().ConfigMaps("kube-public").Get(ctx, "cluster-info", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading cluster-info (is this a kubeadm cluster?): %v", err)
	}
	cfg, err := clientcmd.Load([]byte(cm.Data["kubeconfig"]))
	if err != nil {
		t.Fatalf("parsing cluster-info: %v", err)
	}
	for _, c := range cfg.Clusters {
		u, err := url.Parse(c.Server)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(c.CertificateAuthorityData)
		if block == nil {
			t.Fatal("cluster-info has no CA certificate")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		return u.Host, "sha256:" + hex.EncodeToString(sum[:])
	}
	t.Fatal("cluster-info has no cluster")
	return "", ""
}

// bootstrapToken creates a kubeadm bootstrap token that expires in an hour
// and is deleted at the end of the test.
func bootstrapToken(ctx context.Context, t *testing.T, kube kubernetes.Interface) string {
	id, secret := randomToken(t, 6), randomToken(t, 16)
	name := "bootstrap-token-" + id
	_, err := kube.CoreV1().Secrets("kube-system").Create(ctx, &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Type:       v1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"description":                    "cbws-cloud-controller-manager e2e",
			"token-id":                       id,
			"token-secret":                   secret,
			"expiration":                     time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating bootstrap token: %v", err)
	}
	t.Cleanup(func() {
		if err := kube.CoreV1().Secrets("kube-system").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("deleting %s, delete it by hand: %v", name, err)
		}
	})
	return id + "." + secret
}

func randomToken(t *testing.T, n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := []byte(randomHex(t, n))
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b[:n])
}

// startCCM builds the controller and runs it against the cluster until the
// test ends. It uses the CBWS credentials of the test.
func startCCM(ctx context.Context, t *testing.T, kubeconfig, project string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "ccm")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../cmd/cbws-cloud-controller-manager").CombinedOutput(); err != nil {
		t.Fatalf("building the controller: %v\n%s", err, out)
	}
	cfg := filepath.Join(dir, "cloud.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("project: %s\ndisableNodeNameFallback: true\n", project)), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "ccm.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin,
		"--kubeconfig="+kubeconfig,
		"--cloud-provider=cbws",
		"--cloud-config="+cfg,
		"--controllers=cloud-node,cloud-node-lifecycle",
		"--leader-elect=false",
		"--secure-port=0",
		"--authentication-skip-lookup=true",
		"-v=2",
	)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Logf("controller running, pid %d", cmd.Process.Pid)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		logFile.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logPath)
			lines := strings.Split(string(b), "\n")
			if len(lines) > 200 {
				lines = lines[len(lines)-200:]
			}
			t.Logf("controller log (last %d lines):\n%s", len(lines), strings.Join(lines, "\n"))
		}
	})
}

// kubeadmJoinUserdata installs containerd and the kubelet and kubeadm of the
// cluster's minor version when the image lacks them, and joins with the given
// provider ID. Whatever creates the machine knows its provider ID, so the
// join does not have to wait for the metadata service at boot.
func kubeadmJoinUserdata(t *testing.T, providerID, version, endpoint, token, caHash string) string {
	v := strings.TrimPrefix(version, "v")
	if i := strings.IndexAny(v, "+-"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		t.Fatalf("unexpected cluster version %q", version)
	}
	minor := parts[0] + "." + parts[1]

	return fmt.Sprintf(`#!/bin/bash
set -eux
PROVIDER_ID=%q

swapoff -a
modprobe overlay
modprobe br_netfilter
printf 'net.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\n' > /etc/sysctl.d/99-k8s.conf
sysctl --system

# Images built for Kubernetes nodes have all of this already.
if ! command -v kubeadm >/dev/null || ! command -v kubelet >/dev/null; then
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y containerd apt-transport-https ca-certificates curl gpg
mkdir -p /etc/containerd
containerd config default > /etc/containerd/config.toml
sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
systemctl restart containerd

mkdir -p /etc/apt/keyrings
curl -fsSL https://pkgs.k8s.io/core:/stable:/v%[2]s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%[2]s/deb/ /' > /etc/apt/sources.list.d/kubernetes.list
apt-get update
apt-get install -y 'kubelet=%[3]s-*' 'kubeadm=%[3]s-*'
fi
kubeadm version -o short

cat > /root/join.yaml <<J
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: %[4]s
    token: %[5]s
    caCertHashes:
      - %[6]s
nodeRegistration:
  kubeletExtraArgs:
    - name: cloud-provider
      value: external
    - name: provider-id
      value: $PROVIDER_ID
J
kubeadm join --config /root/join.yaml
`, providerID, minor, v, endpoint, token, caHash)
}

func hasAddress(n *v1.Node, typ v1.NodeAddressType) bool {
	for _, a := range n.Status.Addresses {
		if a.Type == typ {
			return true
		}
	}
	return false
}
