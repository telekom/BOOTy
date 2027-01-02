//go:build e2e

package kvm

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telekom/BOOTy/pkg/abconfirm"
)

// grubInstallUnit runs grub-install like an update of the GRUB package.
const grubInstallUnit = `[Unit]
Description=BOOTy e2e grub-install
RequiresMountsFor=/boot/efi

[Service]
Type=oneshot
StandardOutput=tty
StandardError=tty
TTYPath=/dev/ttyS0
ExecStart=/bin/sh -c 'grub-install --target=x86_64-efi --efi-directory=/boot/efi --bootloader-id=ubuntu && sync && echo "e2e grub-install ended well." || echo "e2e grub-install failed"'
`

// TestABConfirmRepairsVM damages the boot loader files of an A/B host with Secure
// Boot on, and the next upgrade must repair them: first a real grub-install in
// the installed slot, which replaces the grub.cfg next to shim and GRUB, then a
// damaged environment file while a failed upgrade left slot a without a file
// system.
func TestABConfirmRepairsVM(t *testing.T) {
	dir := t.TempDir()
	api, kubeconfig := startFakeAPI(t)
	v1, v2 := prepareConfirmImages(t, dir, kubeconfig, func(string) {})
	m := newABSecureBootVM(t, dir)

	m.installAB("install", v1, map[string]string{"AB_CONFIRM": "node-ready", "AB_CONFIRM_STABLE_SECONDS": "15"})
	requireLine(t, m.checkReported(api, "first boot", "A", "1", abconfirm.PhaseConfirmed, ""), "SECUREBOOT=1")

	const unit = "etc/systemd/system/booty-e2e-grub-install.service"
	wanted := filepath.Join("etc/systemd/system/multi-user.target.wants", filepath.Base(unit))
	withDiskPartition(t, m.disk, dir, "ext4", func(root string) { // slot a is the first one
		writeImageFile(t, root, unit, []byte(grubInstallUnit))
		if err := os.Symlink("/"+unit, filepath.Join(root, wanted)); err != nil {
			t.Fatal(err)
		}
	})
	const installed = "e2e grub-install ended well."
	out := runQEMUCutAt(t, "grub-install in slot a", m.args("-net", "nic,model=virtio", "-net", "user"), 8*time.Minute, installed, "e2e grub-install failed")
	if !strings.Contains(out, installed) {
		t.Fatalf("grub-install failed:\n%s", tail([]byte(out), 4000))
	}
	withDiskPartition(t, m.disk, dir, "ext4", func(root string) {
		if err := os.Remove(filepath.Join(root, wanted)); err != nil {
			t.Fatal(err)
		}
	})
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		text, err := os.ReadFile(filepath.Join(esp, "EFI/ubuntu/grub.cfg"))
		if err != nil || bytes.Contains(text, []byte("booty")) {
			t.Fatalf("grub-install did not replace the grub.cfg: %v\n%s", err, text)
		}
		t.Logf("grub.cfg of grub-install:\n%s", text)
	})
	m.checkReported(api, "boot after grub-install", "A", "1", abconfirm.PhaseFailed, "")

	m.installAB("upgrade a to b repairs the grub.cfg", v2, confirmedUpgrade("a", "u1"))
	m.checkReported(api, "slot b becomes permanent", "B", "2", abconfirm.PhaseConfirmed, "u1")
	m.checkReported(api, "firmware boot after the confirmation", "B", "2", abconfirm.PhaseConfirmed, "u1")

	m.failAB("failed upgrade b to a", v1, confirmedUpgrade("b", "u2"))
	withDiskPartition(t, m.disk, dir, "ext4", func(root string) {
		if version, err := os.ReadFile(filepath.Join(root, "etc/booty-e2e-version")); err != nil || string(version) != "2\n" {
			t.Fatalf("slot a still has a file system: version %q, %v", version, err)
		}
	})
	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		files, err := filepath.Glob(filepath.Join(esp, "EFI/BOOT/booty-ab-*.env"))
		if err != nil || len(files) != 1 {
			t.Fatalf("environment files %v, %v", files, err)
		}
		if err := os.WriteFile(files[0], bytes.Repeat([]byte("x"), 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	m.checkReported(api, "boot with a damaged environment file", "B", "2", abconfirm.PhaseFailed, "u1")
	m.installAB("upgrade b to a repairs the environment file", v1, confirmedUpgrade("b", "u3"))
	m.checkReported(api, "slot a becomes permanent", "A", "1", abconfirm.PhaseConfirmed, "u3")
	requireLine(t, m.checkReported(api, "firmware boot after the repair", "A", "1", abconfirm.PhaseConfirmed, "u3"), "SECUREBOOT=1")
}
