//go:build e2e

package kvm

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/telekom/BOOTy/pkg/abconfirm"
)

// fakeAPI is the API server of the node. Its Node has the boot ID of the last
// report, as if the kubelet had registered this boot.
type fakeAPI struct {
	mu      sync.Mutex
	state   string // "ready", "not ready" or "down"
	reports []abconfirm.Report
}

func (a *fakeAPI) set(state string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state, a.reports = state, nil
}

func (a *fakeAPI) last() abconfirm.Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.reports) == 0 {
		return abconfirm.Report{}
	}
	return a.reports[len(a.reports)-1]
}

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == "down" {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/nodes/ab-node":
		boot, ready := "", "False"
		if len(a.reports) > 0 {
			boot = a.reports[len(a.reports)-1].BootID
		}
		if a.state == "ready" {
			ready = "True"
		}
		_, _ = fmt.Fprintf(w, `{"status":{"nodeInfo":{"bootID":%q},"conditions":[{"type":"Ready","status":%q}]}}`, boot, ready)
	case "GET /apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/ab-node":
		_, _ = fmt.Fprintf(w, `{"spec":{"renewTime":%q,"leaseDurationSeconds":40}}`, time.Now().UTC().Format(time.RFC3339Nano))
	case "PATCH /api/v1/nodes/ab-node":
		var patch struct {
			Metadata struct{ Annotations map[string]string }
		}
		var report abconfirm.Report
		body, _ := io.ReadAll(r.Body)
		if json.Unmarshal(body, &patch) != nil || json.Unmarshal([]byte(patch.Metadata.Annotations[abconfirm.Annotation]), &report) != nil {
			http.Error(w, "bad patch", http.StatusBadRequest)
			return
		}
		a.reports = append(a.reports, report)
		_, _ = io.WriteString(w, "{}")
	default:
		http.NotFound(w, r)
	}
}

// startFakeAPI returns the API server and the kubeconfig of the kubelet.
func startFakeAPI(t *testing.T) (api *fakeAPI, kubeconfig []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := func(name string) []byte {
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IPAddresses: []net.IP{net.IPv4(10, 0, 2, 2)},
			NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	b64 := func(kind string, der []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	serverCert := cert("api")
	api = &fakeAPI{state: "ready"}
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: api, ReadHeaderTimeout: 10 * time.Second}}
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return api, []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: e2e
  cluster:
    server: https://10.0.2.2:%d
    certificate-authority-data: %s
users:
- name: node
  user:
    client-certificate-data: %s
    client-key-data: %s
`, listener.Addr().(*net.TCPAddr).Port, b64("CERTIFICATE", serverCert), b64("CERTIFICATE", cert("system:node:ab-node")), b64("PRIVATE KEY", der)))
}

// checkReported starts the firmware, cuts the power when the service reported
// phase, and returns the report of the check script.
func (m *modSignVM) checkReported(api *fakeAPI, name, slot, version string, phase abconfirm.Phase, id string) string {
	t := m.t
	t.Helper()
	t.Logf("=== %s", name)
	done := fmt.Sprintf("reported the slot slot=%s phase=%s", strings.ToLower(slot), phase)
	out := runQEMUCutAt(t, name, m.args("-net", "nic,model=virtio", "-net", "user"), 8*time.Minute, done, "returning to the previous slot", "booty-ab-confirm failed")
	if !strings.Contains(out, done) {
		t.Fatalf("%s: no report %q:\n%s", name, done, readableSerial([]byte(out)))
	}
	if got := api.last(); got.Phase != phase || got.Slot != strings.ToLower(slot) || got.UpgradeID != id || got.BootID == "" {
		t.Fatalf("%s: report = %+v", name, got)
	}
	report := modCheckReport(t, name, []byte(out))
	requireLine(t, report, "SLOT=BOOTY-ROOT-"+slot)
	requireLine(t, report, "VERSION="+version)
	return report
}

// refuseUpgrade runs an upgrade that must end with code before the write.
func (m *modSignVM) refuseUpgrade(name, gzImage, code string, vars map[string]string) {
	m.t.Helper()
	out := runQEMUUntilReset(m.t, name, m.isoArgs(gzImage, vars), 6*time.Minute, code)
	if !bytes.Contains(out, []byte(code)) || bytes.Contains(out, []byte("streaming source partition to A/B target")) {
		m.t.Fatalf("%s was not refused before the write:\n%s", name, tail(out, 4000))
	}
}

// prepareConfirmImages makes the images of prepareABImages with a kubeconfig,
// or for a node that must join first (nil).
func prepareConfirmImages(t *testing.T, dir string, kubeconfig []byte, extra func(root string)) (v1, v2 string) {
	t.Helper()
	return prepareABImages(t, requireModSignHost(t), dir, func(root string) {
		if kubeconfig != nil {
			writeImageFile(t, root, "etc/kubernetes/kubelet.conf", kubeconfig)
		}
		writeImageFile(t, root, "etc/systemd/network/10-e2e.network", []byte("[Match]\nName=e*\n[Network]\nDHCP=yes\n"))
	}, extra)
}

func confirmedUpgrade(active, id string) map[string]string {
	return map[string]string{
		"AB_PRESERVE_EXISTING": "true", "AB_ACTIVE_SLOT": active, "AB_CONFIRM": "node-ready", "AB_UPGRADE_ID": id,
		"AB_CONFIRM_STABLE_SECONDS": "15", "AB_CONFIRM_TIMEOUT_SECONDS": "150",
	}
}

// TestABConfirmVM covers AB_CONFIRM=node-ready on a host that the firmware
// boots with Secure Boot on and off: a healthy slot becomes permanent, and the
// power cut follows directly. An unhealthy slot and one without an API server
// return to the slot before. An upgrade that would erase the confirmed slot
// is refused. Only the first slot joins the cluster: each later one has the
// kubeconfig, the machine ID and the SSH host key from an upgrade.
func TestABConfirmVM(t *testing.T) {
	dir := t.TempDir()
	api, kubeconfig := startFakeAPI(t)
	v1, v2 := prepareConfirmImages(t, dir, nil, func(string) {})
	m := newABSecureBootVM(t, dir)
	const machineID = "0123456789abcdef0123456789abcdef"

	upgrade := confirmedUpgrade
	requireKept := func(report string) {
		t.Helper()
		requireLine(t, report, "MACHINE_ID="+machineID)
		requireLine(t, report, "HOST_KEY=e2e host key")
		requireLine(t, report, "NODE_JOINED=/etc/booty/ab-node-joined")
	}
	// boot is checkReported, or runs until the service rebooted ("").
	boot := func(name, slot, version string, phase abconfirm.Phase, id string) {
		t.Helper()
		if phase != "" {
			report := m.checkReported(api, name, slot, version, phase, id)
			if id != "" {
				requireKept(report)
			}
			return
		}
		t.Logf("=== %s", name)
		out := string(runMirrorQEMU(t, name, m.args("-net", "nic,model=virtio", "-net", "user"), 8*time.Minute))
		if !strings.Contains(out, "the running slot is on trial") || !strings.Contains(out, "reboot: Restarting system") {
			t.Fatalf("%s: the service did not reboot", name)
		}
		report := modCheckReport(t, name, []byte(out))
		requireLine(t, report, "SLOT=BOOTY-ROOT-"+slot)
		requireLine(t, report, "VERSION="+version)
		requireKept(report)
	}
	// join is what the first boot of a node leaves in slot a.
	join := func() {
		t.Helper()
		withDiskPartition(t, m.disk, dir, "ext4", func(root string) {
			writeImageFile(t, root, "etc/kubernetes/kubelet.conf", kubeconfig)
			writeImageFile(t, root, "etc/ssh/ssh_host_ed25519_key", []byte("e2e host key\n"))
			if err := os.Remove(filepath.Join(root, "etc/machine-id")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			writeImageFile(t, root, "etc/machine-id", []byte(machineID+"\n"))
		})
	}

	m.installAB("install", v1, map[string]string{"AB_CONFIRM": "node-ready"})
	join()
	boot("first boot", "A", "1", abconfirm.PhaseConfirmed, "")
	join() // cloud-init replaces the host key in the first boot

	const etcd = "etc/kubernetes/manifests/etcd.yaml"
	withDiskPartition(t, m.disk, dir, "ext4", func(root string) { writeImageFile(t, root, etcd, nil) })
	m.refuseUpgrade("a control plane node", v1, "BOOTY-OS-018", upgrade("a", "again"))
	withDiskPartition(t, m.disk, dir, "ext4", func(root string) {
		if err := os.Remove(filepath.Join(root, etcd)); err != nil {
			t.Fatal(err)
		}
	})

	m.installAB("upgrade a to b", v2, upgrade("a", "u1"))
	boot("slot b becomes permanent", "B", "2", abconfirm.PhaseConfirmed, "u1")
	boot("firmware boot after the confirmation", "B", "2", abconfirm.PhaseConfirmed, "u1")
	m.refuseUpgrade("the medium of the finished upgrade again", v1, "BOOTY-EFI-018", upgrade("a", "again"))
	boot("firmware boot after the refusal", "B", "2", abconfirm.PhaseConfirmed, "u1")

	api.set("not ready")
	m.installAB("upgrade b to a", v1, upgrade("b", "u2"))
	boot("slot a is not healthy", "A", "1", "", "")
	if got := api.last(); got.Phase != abconfirm.PhaseFailed || got.Slot != "a" || got.UpgradeID != "u2" {
		t.Fatalf("report of the unhealthy slot = %+v", got)
	}
	boot("return to slot b", "B", "2", abconfirm.PhaseConfirmed, "u1")

	api.set("down")
	m.installAB("upgrade b to a, API server down", v1, upgrade("b", "u3"))
	boot("slot a without an API server", "A", "1", "", "")
	api.set("ready")
	boot("return to slot b after the API server was down", "B", "2", abconfirm.PhaseConfirmed, "u1")

	setSecureBoot(t, m.vars, false)
	out := runQEMUCutAt(t, "upgrade with secure boot off", m.isoArgs(v1, upgrade("b", "u4")), 15*time.Minute,
		"reported the slot slot=a phase=confirmed", "returning to the previous slot", "provisioning step failed")
	requireLine(t, modCheckReport(t, "kexec into the new slot", []byte(out)), "SLOT=BOOTY-ROOT-A")
	boot("firmware boot after the confirmation of a kexec", "A", "1", abconfirm.PhaseConfirmed, "u4")

	// A package update of GRUB in the installed system.
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		writeImageFile(t, esp, "EFI/ubuntu/grub.cfg", []byte("search --no-floppy --set=root --label BOOTY-ROOT-A\nset prefix=($root)/boot/grub\nconfigfile $prefix/grub.cfg\n"))
	})
	boot("another grub.cfg", "A", "1", abconfirm.PhaseFailed, "u4")
}

// TestABConfirmOldHostVM: slot a has no AB_CONFIRM, like on a host from an
// earlier BOOTy. The first upgrade with it is not healthy, so the host returns
// to slot a. The next upgrade has the wrong activeSlot b and would erase slot a,
// the only good slot.
func TestABConfirmOldHostVM(t *testing.T) {
	dir := t.TempDir()
	v1, v2 := prepareABImages(t, requireModSignHost(t), dir)
	m := newABSecureBootVM(t, dir)
	setSecureBoot(t, m.vars, false)
	upgrade := func(active, id string) map[string]string {
		return map[string]string{
			"AB_PRESERVE_EXISTING": "true", "AB_ACTIVE_SLOT": active, "AB_CONFIRM": "node-ready", "AB_UPGRADE_ID": id,
			"AB_CONFIRM_TIMEOUT_SECONDS": "60",
		}
	}
	boot := func(name, slot, version string) {
		t.Helper()
		report := modCheckReport(t, name, runMirrorQEMU(t, name, m.args(), 8*time.Minute))
		requireLine(t, report, "SLOT=BOOTY-ROOT-"+slot)
		requireLine(t, report, "VERSION="+version)
	}
	m.installAB("install", v1, nil)
	// The kexec starts slot b, which has no kubelet and reboots.
	out := runMirrorQEMU(t, "upgrade a to b", m.isoArgs(v2, upgrade("a", "u1")), 15*time.Minute)
	if !bytes.Contains(out, []byte("the running slot is on trial slot=b")) || !bytes.Contains(out, []byte("reboot: Restarting system")) {
		t.Fatal("slot b did not give up")
	}
	boot("return to slot a", "A", "1")

	m.refuseUpgrade("upgrade with activeSlot b", v2, "BOOTY-EFI-018", upgrade("b", "u2"))
	boot("slot a after the refusal", "A", "1")
}

// TestABConfirmUnsignedLoaderVM covers AB_CONFIRM=node-ready with the loader of
// BOOTy: the ESP of the image has no directory of its vendor, but the signed GRUB in
// EFI/BOOT, like after grub-install --removable. Then the host gets what a
// grub-install in the installed system writes.
func TestABConfirmUnsignedLoaderVM(t *testing.T) {
	dir := t.TempDir()
	api, kubeconfig := startFakeAPI(t)
	signed := map[string][]byte{}
	v1, v2 := prepareConfirmImages(t, dir, kubeconfig, func(root string) {
		loop := strings.TrimSuffix(strings.TrimSpace(string(runOutput(t, "find the image", "findmnt", "-no", "SOURCE", root))), "p1")
		esp := filepath.Join(dir, "mnt-esp")
		if err := os.MkdirAll(esp, 0o755); err != nil {
			t.Fatal(err)
		}
		run(t, "mount the ESP of the image", "mount", loop+"p15", esp)
		for _, name := range []string{"shimx64.efi", "grubx64.efi"} {
			data, err := os.ReadFile(filepath.Join(esp, "EFI/ubuntu", name))
			if err != nil {
				t.Fatal(err)
			}
			signed["EFI/ubuntu/"+name] = data
		}
		if err := os.RemoveAll(filepath.Join(esp, "EFI/ubuntu")); err != nil {
			t.Fatal(err)
		}
		writeImageFile(t, esp, "EFI/BOOT/grubx64.efi", signed["EFI/ubuntu/grubx64.efi"])
		run(t, "unmount the ESP of the image", "umount", esp)
	})
	m := newABSecureBootVM(t, dir)
	setSecureBoot(t, m.vars, false)

	m.installAB("install", v1, map[string]string{"AB_CONFIRM": "node-ready", "AB_CONFIRM_STABLE_SECONDS": "15", "DISABLE_KEXEC": "true"})
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		if _, err := os.Stat(filepath.Join(esp, "EFI/BOOT/grubx64.efi")); !os.IsNotExist(err) {
			t.Fatalf("the GRUB of the image is still in EFI/BOOT: %v", err)
		}
		// The check in docs/ab-partitioning.md that finds the loader of BOOTy.
		loader, err := os.ReadFile(filepath.Join(esp, "EFI/BOOT/BOOTX64.EFI"))
		if err != nil || !bytes.Contains(loader, []byte("set=esp --file /EFI/BOOT/grub.cfg")) {
			t.Fatalf("EFI/BOOT/BOOTX64.EFI is not the loader of BOOTy: %v", err)
		}
	})
	m.checkReported(api, "first boot", "A", "1", abconfirm.PhaseConfirmed, "")

	const confirmed = "reported the slot slot=b phase=confirmed"
	out := runQEMUCutAt(t, "upgrade a to b", m.isoArgs(v2, confirmedUpgrade("a", "u1")), 15*time.Minute,
		confirmed, "returning to the previous slot", "provisioning step failed")
	if !strings.Contains(out, confirmed) {
		t.Fatalf("slot b was not confirmed:\n%s", readableSerial([]byte(out)))
	}
	report := m.checkReported(api, "firmware boot after the confirmation", "B", "2", abconfirm.PhaseConfirmed, "u1")

	_, rest, _ := strings.Cut(report, "ROOT_UUID=")
	uuid, _, _ := strings.Cut(rest, "\n")
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		for path, data := range signed {
			writeImageFile(t, esp, path, data)
		}
		writeImageFile(t, esp, "EFI/ubuntu/grub.cfg", []byte("search.fs_uuid "+strings.TrimSpace(uuid)+" root hd0,gpt3 \nset prefix=($root)'/boot/grub'\nconfigfile $prefix/grub.cfg\n"))
	})
	m.checkReported(api, "grub-install in slot b", "B", "2", abconfirm.PhaseFailed, "u1")
	m.refuseUpgrade("upgrade with activeSlot a", v1, "BOOTY-EFI-018", confirmedUpgrade("a", "u2"))

	// What an installation by an earlier BOOTy left.
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		if err := os.RemoveAll(filepath.Join(esp, "EFI/ubuntu")); err != nil {
			t.Fatal(err)
		}
		writeImageFile(t, esp, "EFI/BOOT/grubx64.efi", signed["EFI/ubuntu/grubx64.efi"])
	})
	m.refuseUpgrade("upgrade with the GRUB of the image in EFI/BOOT", v1, "BOOTY-EFI-021", confirmedUpgrade("b", "u3"))
}
