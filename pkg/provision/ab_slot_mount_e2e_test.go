//go:build linux && linux_e2e

package provision

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestUpgradeGRUBConfigOnBtrfs mounts a real Btrfs slot with an ESP. Btrfs
// gives each subvolume its own device number, so a /boot/grub that is a nested
// subvolume looks like another file system, but it is in the slot.
func TestUpgradeGRUBConfigOnBtrfs(t *testing.T) {
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %q: %v: %s", name, args, err, out)
		}
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	mount := func(mkfs, size, mountpoint string) {
		t.Helper()
		img := filepath.Join(dir, mkfs+".img")
		run("truncate", "-s", size, img)
		run(mkfs, img)
		mustMkdir(t, mountpoint, 0o755)
		run("mount", "-o", "loop", img, mountpoint)
		t.Cleanup(func() {
			if out, err := exec.Command("umount", mountpoint).CombinedOutput(); err != nil {
				t.Errorf("umount %s: %v: %s", mountpoint, err, out)
			}
		})
	}
	mount("mkfs.btrfs", "256M", root)
	mount("mkfs.vfat", "64M", filepath.Join(root, "boot/efi"))
	run("btrfs", "subvolume", "create", filepath.Join(root, "boot/grub"))
	grubCfg := filepath.Join(root, "boot/grub/grub.cfg")
	writeFile(t, grubCfg, "menu\n")
	writeFile(t, filepath.Join(root, "boot/efi/grub.cfg"), "menu\n")

	o := newTestOrchestrator(t, abSecureBootConfig(true), &mockProvider{})
	o.config.rootDir = root
	if err := o.requireGRUBConfigInSlot(); err != nil {
		t.Fatalf("nested subvolume of the slot: %v", err)
	}
	if err := os.Remove(grubCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../efi/grub.cfg", grubCfg); err != nil {
		t.Fatal(err)
	}
	if err := o.requireGRUBConfigInSlot(); err == nil {
		t.Fatal("a grub.cfg on the ESP was accepted")
	}
}
