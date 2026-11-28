//go:build e2e

package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	computepb "go.cbws.cloud/api/compute/v1alpha1"
	computesdk "go.cbws.cloud/sdk/cbws/compute/v1alpha1"
)

// TestKubeadm is TestK3s with a kubeadm cluster: a control-plane machine
// created with kubeadm init and a worker that joins with a bootstrap token.
// It takes the settings of TestK3s, plus:
//
//	KUBEADM_VERSION      Kubernetes version, default v1.35.6
//	CBWS_KUBEADM_IMAGE   optional image with kubeadm and the kubelet
//	                     installed; {version} is replaced by KUBEADM_VERSION.
//	                     Without it, CBWS_E2E_IMAGE is used and the userdata
//	                     installs them.
func TestKubeadm(t *testing.T) {
	cfg := loadConfig(t)
	version := env("KUBEADM_VERSION", "v1.35.6")
	image := strings.ReplaceAll(env("CBWS_KUBEADM_IMAGE", cfg.image), "{version}", version)
	const admin = "/etc/kubernetes/admin.conf"
	kubectl := "sudo kubectl --kubeconfig " + admin

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	client, err := computesdk.NewClient(ctx, cfg.project)
	if err != nil {
		t.Fatal(err)
	}
	ms := &machines{t: t, project: cfg.project, client: client}
	key := newSSHKey(t)
	serverID, agentID := cfg.prefix+"-cp", cfg.prefix+"-worker"
	providerID := func(id string) string { return "cbws://" + cfg.project + "/" + id }
	t.Logf("Kubernetes %s, image %s", version, image)

	// Control plane, running as the service account the controller uses.
	server := ms.create(ctx, serverID, &computepb.Machine{
		Type:           cfg.machineType,
		Image:          image,
		SshKeys:        []string{key.authorize},
		ServiceAccount: cfg.serviceAccount,
		Userdata:       withSSHKey(t, kubeadmInitUserdata(t, providerID(serverID), version), key.authorize),
	})
	sshCtx, sshCancel := context.WithTimeout(ctx, 20*time.Minute)
	defer sshCancel()
	sc := dialSSH(sshCtx, t, server.GetAddress(), sshUser, key)
	t.Logf("connected to %s over SSH", server.GetAddress())

	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, cmd := range []string{
			"cloud-init status --long",
			"sudo tail -n 60 /var/log/cloud-init-output.log",
			kubectl + " get nodes -o yaml",
			kubectl + " get pods -A -o wide",
			kubectl + " -n kube-system describe deploy/cbws-cloud-controller-manager",
			kubectl + " -n kube-system logs deploy/cbws-cloud-controller-manager --tail=200",
			"sudo journalctl -u kubelet --no-pager -n 60",
		} {
			out, err := run(sc, cmd, nil)
			t.Logf("$ %s [%d bytes, err=%v]\n%s", cmd, len(out), errOrEmpty(err), out)
		}
	})

	runUntil(sshCtx, t, sc, kubectl+" get --raw /readyz")
	t.Log("control plane is ready")

	// Load the controller image into containerd and deploy it.
	tar, err := os.Open(cfg.imageTar)
	if err != nil {
		t.Fatal(err)
	}
	defer tar.Close()
	if _, err := run(sc, "sudo ctr -n k8s.io images import -", tar); err != nil {
		t.Fatal(err)
	}
	manifest := testManifest(t)
	if _, err := run(sc, kubectl+" apply -f -", strings.NewReader(manifest)); err != nil {
		t.Fatal(err)
	}

	kube := kubeClient(sshCtx, t, sc, admin)
	endpoint, caHash := clusterInfo(ctx, t, kube)
	token := bootstrapToken(ctx, t, kube)

	// Worker, with no service account.
	agent := ms.create(ctx, agentID, &computepb.Machine{
		Type:     cfg.machineType,
		Image:    image,
		SshKeys:  []string{key.authorize},
		Userdata: withSSHKey(t, kubeadmJoinUserdata(t, providerID(agentID), version, endpoint, token, caHash), key.authorize),
	})

	for _, m := range []*computepb.Machine{server, agent} {
		waitInitialized(ctx, t, kube, cfg.project, m)
	}

	ms.delete(ctx, agentID)
	waitNodeGone(ctx, t, kube, agent.GetHostname())
}
