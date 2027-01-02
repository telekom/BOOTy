//go:build linux

package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
)

func TestKeepABNodeIdentity(t *testing.T) {
	const current = "/var/lib/kubelet/pki/kubelet-client-2027.pem"
	for _, tc := range []struct {
		name                  string
		confirm               string
		kubeconfig            string // "file", "empty", "link" or ""
		wantHost, wantKubelet bool
	}{
		{name: "joined", confirm: config.ABConfirmNodeReady, kubeconfig: "file", wantHost: true, wantKubelet: true},
		// kubeadm join refuses an existing ca.crt.
		{name: "not joined", confirm: config.ABConfirmNodeReady, wantHost: true},
		{name: "kubelet.conf is a link", confirm: config.ABConfirmNodeReady, kubeconfig: "link", wantHost: true},
		{name: "kubelet.conf is empty", confirm: config.ABConfirmNodeReady, kubeconfig: "empty", wantHost: true},
		{name: "without AB_CONFIRM", kubeconfig: "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := abSecureBootConfig(true)
			cfg.Provision.AB.Confirm = tc.confirm
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			o.targetDisk = "/dev/sda"
			active, root := t.TempDir(), o.config.rootDir
			written := fakeMounts(t, map[string]string{"/dev/sda2": active})
			put := func(base, rel, text string, mode os.FileMode) {
				t.Helper()
				mustMkdir(t, filepath.Dir(filepath.Join(base, rel)), 0o755)
				if err := os.WriteFile(filepath.Join(base, rel), []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			link := func(base, target, rel string) {
				t.Helper()
				mustMkdir(t, filepath.Dir(filepath.Join(base, rel)), 0o755)
				if err := os.Symlink(target, filepath.Join(base, rel)); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.kubeconfig {
			case "file":
				put(active, "etc/kubernetes/kubelet.conf", "config", 0o600)
			case "empty":
				put(active, "etc/kubernetes/kubelet.conf", "", 0o600)
			case "link":
				link(active, "/opt/kubelet.conf", "etc/kubernetes/kubelet.conf")
			}
			put(active, "etc/kubernetes/pki/ca.crt", "ca", 0o644)
			put(active, "etc/kubernetes/manifests/proxy.yaml", "old", 0o600)
			put(active, "var/lib/kubelet/pki/kubelet-client-2027.pem", "client", 0o600)
			link(active, current, "var/lib/kubelet/pki/kubelet-client-current.pem")
			put(active, "etc/machine-id", "aaaa\n", 0o444)
			put(active, "etc/ssh/ssh_host_ed25519_key", "old key", 0o600)
			put(active, "var/lib/kubelet/cpu_manager_state", "state", 0o600)
			put(active, "etc/booty/ab-node-joined", "", 0o644)
			// The image: a host key of its own, and what a node left in it.
			put(root, "etc/ssh/ssh_host_rsa_key", "image key", 0o600)
			put(root, "etc/booty/ab-node-joined", "", 0o644)
			put(root, "etc/machine-id", "", 0o444)
			mustMkdir(t, filepath.Join(root, "etc/cloud"), 0o755)
			put(root, "etc/kubernetes/manifests/proxy.yaml", "new", 0o600)
			ramdisk := t.TempDir()
			link(root, ramdisk, "etc/kubernetes/pki")

			if err := o.keepABNodeIdentity(context.Background()); err != nil {
				t.Fatal(err)
			}
			if written["/dev/sda2"] {
				t.Error("mounted the active slot writable")
			}
			exists := func(rel string) bool { _, err := os.Lstat(filepath.Join(root, rel)); return err == nil }
			for rel, want := range map[string]bool{
				"etc/booty/ab-node-joined":                    tc.wantKubelet,
				"etc/kubernetes/kubelet.conf":                 tc.wantKubelet,
				"etc/kubernetes/pki/ca.crt":                   tc.wantKubelet,
				"var/lib/kubelet/pki/kubelet-client-2027.pem": tc.wantKubelet,
				"etc/ssh/ssh_host_ed25519_key":                tc.wantHost,
				"etc/ssh/ssh_host_rsa_key":                    !tc.wantHost,
				abCloudInitConfig:                             tc.wantHost,
				"var/lib/kubelet/cpu_manager_state":           false,
			} {
				if exists(rel) != want {
					t.Errorf("%s exists: %v, want %v", rel, !want, want)
				}
			}
			requireESPFile(t, root, "etc/kubernetes/manifests/proxy.yaml", "new")
			if files, err := os.ReadDir(ramdisk); err != nil || len(files) > 0 {
				t.Errorf("the copy followed a link of the image: %v, %v", files, err)
			}
			if !tc.wantHost {
				return
			}
			requireESPFile(t, root, "etc/machine-id", "aaaa\n")
			if info, err := os.Stat(filepath.Join(root, "etc/ssh/ssh_host_ed25519_key")); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("host key: %v, %v", info, err)
			}
			if !tc.wantKubelet {
				return
			}
			if link, err := os.Readlink(filepath.Join(root, "var/lib/kubelet/pki/kubelet-client-current.pem")); err != nil || link != current {
				t.Errorf("link = %q, %v", link, err)
			}
		})
	}
}

// The active slot must not lead the copy out of it, also not to a directory
// without the files. A link instead of a file would bring another identity.
func TestKeepABNodeIdentityRefusesLinks(t *testing.T) {
	outside := t.TempDir()
	for _, tc := range []struct{ name, link, target string }{
		{"directory outside the slot", "var/lib/kubelet", outside},
		{"machine ID", "etc/machine-id", "../var/lib/dbus/machine-id"},
		{"Kubernetes directory outside the slot", "etc/kubernetes", filepath.Join(outside, "missing")},
		{"Kubernetes directory in the slot", "etc/kubernetes", "../var/lib/dbus"},
		{"SSH directory", "etc/ssh", outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, active := newKeepNodeOrchestrator(t)
			c := o.config
			mustMkdir(t, filepath.Join(active, "var/lib/dbus"), 0o755)
			mustMkdir(t, filepath.Join(active, "etc"), 0o755)
			writeFile(t, filepath.Join(active, "var/lib/dbus/machine-id"), "x")
			if tc.link != "etc/kubernetes" {
				mustMkdir(t, filepath.Join(active, "etc/kubernetes"), 0o755)
				writeFile(t, filepath.Join(active, abKubeletConfig), "x")
			}
			if err := os.Symlink(tc.target, filepath.Join(active, tc.link)); err != nil {
				t.Fatal(err)
			}
			requireNodeNotKept(t, o.checkABNodeIdentity(context.Background()))
			requireNodeNotKept(t, c.copyNodeIdentity(context.Background(), active))
			if _, err := os.Lstat(filepath.Join(c.rootDir, abNodeJoined)); !os.IsNotExist(err) {
				t.Fatalf("marker of a joined node: %v", err)
			}
		})
	}
}

func newKeepNodeOrchestrator(t *testing.T) (o *Orchestrator, active string) {
	t.Helper()
	cfg := abSecureBootConfig(true)
	cfg.Provision.AB.Confirm = config.ABConfirmNodeReady
	o = newTestOrchestrator(t, cfg, &mockProvider{})
	o.targetDisk, active = "/dev/sda", t.TempDir()
	fakeMounts(t, map[string]string{"/dev/sda2": active})
	return o, active
}

func requireNodeNotKept(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, errNodeNotKept) || !isPermanent(err) || codeFor("stream-image", err) != "BOOTY-OS-018" {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

// The new slot of a control plane node would have no etcd and no API server,
// but could be confirmed.
func TestCheckABNodeIdentityRefusesControlPlane(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		off        bool
		refused    bool
	}{
		{name: "worker", file: "etc/kubernetes/manifests/proxy.yaml"},
		{name: "etcd", file: "etc/kubernetes/manifests/etcd.yaml", refused: true},
		{name: "API server with an external etcd", file: "etc/kubernetes/manifests/kube-apiserver.yaml", refused: true},
		{name: "etcd data", file: "var/lib/etcd/member/wal/0.wal", refused: true},
		{name: "etcd without AB_CONFIRM", file: "etc/kubernetes/manifests/etcd.yaml", off: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, active := newKeepNodeOrchestrator(t)
			if tc.off {
				o.cfg.Provision.AB.Confirm = ""
			}
			mustMkdir(t, filepath.Dir(filepath.Join(active, tc.file)), 0o755)
			writeFile(t, filepath.Join(active, tc.file), "x")
			err := o.checkABNodeIdentity(context.Background())
			if tc.refused {
				requireNodeNotKept(t, err)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
