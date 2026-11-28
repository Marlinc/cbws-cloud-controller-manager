//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
)

// kubeVersion splits a Kubernetes version such as v1.35.6 or v1.35.6+k3s1
// into 1.35.6 and its minor version 1.35.
func kubeVersion(t *testing.T, version string) (full, minor string) {
	t.Helper()
	v := strings.TrimPrefix(version, "v")
	if i := strings.IndexAny(v, "+-"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		t.Fatalf("unexpected Kubernetes version %q", version)
	}
	return v, parts[0] + "." + parts[1]
}

// kubeNodeSetup returns shell that prepares a machine for kubeadm. When the
// image lacks kubeadm or the kubelet, it installs containerd and the
// kubelet, kubeadm and kubectl of the given version.
func kubeNodeSetup(t *testing.T, version string) string {
	v, minor := kubeVersion(t, version)
	return fmt.Sprintf(`swapoff -a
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
curl -fsSL https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/Release.key | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v%[1]s/deb/ /' > /etc/apt/sources.list.d/kubernetes.list
apt-get update
apt-get install -y 'kubelet=%[2]s-*' 'kubeadm=%[2]s-*' 'kubectl=%[2]s-*'
fi
kubeadm version -o short
`, minor, v)
}

// kubeadmJoinUserdata joins a cluster with the given provider ID. Whatever
// creates the machine knows its provider ID, so the join does not have to
// wait for the metadata service at boot.
func kubeadmJoinUserdata(t *testing.T, providerID, version, endpoint, token, caHash string) string {
	return fmt.Sprintf(`#!/bin/bash
set -eux
PROVIDER_ID=%q

%s
cat > /root/join.yaml <<J
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: %s
    token: %s
    caCertHashes:
      - %s
nodeRegistration:
  kubeletExtraArgs:
    - name: cloud-provider
      value: external
    - name: provider-id
      value: $PROVIDER_ID
J
kubeadm join --config /root/join.yaml
`, providerID, kubeNodeSetup(t, version), endpoint, token, caHash)
}

// kubeadmInitUserdata creates a single control-plane cluster with the
// external cloud provider. It installs no CNI: the controller runs with host
// networking and initializes nodes whether or not they are Ready.
func kubeadmInitUserdata(t *testing.T, providerID, version string) string {
	v, _ := kubeVersion(t, version)
	return fmt.Sprintf(`#!/bin/bash
set -eux
PROVIDER_ID=%q

%s
cat > /root/init.yaml <<I
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  kubeletExtraArgs:
    - name: cloud-provider
      value: external
    - name: provider-id
      value: $PROVIDER_ID
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v%s
networking:
  podSubnet: 10.244.0.0/16
I
kubeadm init --config /root/init.yaml
`, providerID, kubeNodeSetup(t, version), v)
}
