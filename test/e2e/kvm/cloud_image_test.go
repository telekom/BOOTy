//go:build e2e

package kvm

import (
	"path/filepath"
	"strings"
	"testing"
)

// unchangedCloudImage returns the Ubuntu cloud image as raw.gz. Its /boot is on
// partition 16. Nothing in it is changed: the check script comes through the
// machine files, like the configuration of a real node.
func unchangedCloudImage(t *testing.T, m *modSignVM, osImage string) string {
	t.Helper()
	raw := filepath.Join(m.dir, "cloud.raw")
	run(t, "convert the cloud image to raw", "qemu-img", "convert", "-O", "raw", osImage, raw)
	m.files = map[string]string{
		"deploy/machine-files/usr/local/lib/booty-modsign-check.sh":           abCheckScript,
		"deploy/machine-files/etc/systemd/system/booty-modsign-check.service": modCheckUnit,
		"deploy/machine-commands/0":                                           "systemctl enable booty-modsign-check.service",
		"deploy/machine-commands/1":                                           "systemctl mask unattended-upgrades.service",
	}
	return compressGzip(t, raw)
}

// requireMergedBoot checks that GRUB loaded the kernel from /boot in the root.
// With a separate /boot the path is /vmlinuz-....
func requireMergedBoot(t *testing.T, report string) {
	t.Helper()
	_, kernel, _ := strings.Cut(report, "BOOT_IMAGE=")
	kernel, _, _ = strings.Cut(kernel, " ")
	if !strings.Contains(kernel, "/boot/vmlinuz-") {
		t.Fatalf("the kernel is %q, not from /boot in the root", kernel)
	}
}

// TestCloudImageABVM installs and upgrades an A/B host with the unchanged cloud
// image and Secure Boot on. Both slots start from their own /boot.
func TestCloudImageABVM(t *testing.T) {
	osImage := requireModSignHost(t)
	m := newABSecureBootVM(t, t.TempDir())
	gzImage := unchangedCloudImage(t, m, osImage)
	version := func(v string) { m.files["deploy/machine-files/etc/booty-e2e-version"] = v + "\n" }
	check := func(phase, slot, version string) {
		t.Helper()
		report := m.check(phase)
		requireRunningSlot(t, report, "1", slot, version)
		requireLine(t, report, "ROOT_FSTAB=PARTLABEL=BOOTY-ROOT-"+slot)
		requireMergedBoot(t, report)
	}

	version("1")
	m.installAB("install the cloud image", gzImage, nil)
	check("first boot of the cloud image", "A", "1")
	version("2")
	m.installAB("upgrade with the cloud image", gzImage, map[string]string{"AB_PRESERVE_EXISTING": "true", "AB_ACTIVE_SLOT": "a", "AB_TARGET_SLOT": "inactive"})
	check("first boot of slot b", "B", "2")
	check("return to slot a", "A", "1")
}

// TestCloudImagePartitionLayoutVM installs the unchanged cloud image with a
// PARTITION_LAYOUT and Secure Boot on.
func TestCloudImagePartitionLayoutVM(t *testing.T) {
	osImage := requireModSignHost(t)
	m := newABSecureBootVM(t, t.TempDir())
	gzImage := unchangedCloudImage(t, m, osImage)
	m.installAB("install the cloud image with a partition layout", gzImage, map[string]string{
		"IMAGE_MODE": "",
		"PARTITION_LAYOUT": `{"partitions":[{"label":"EFI","sizeMB":256,"filesystem":"vfat","mountpoint":"/boot/efi"},` +
			`{"label":"layout-root","filesystem":"ext4","mountpoint":"/"}]}`,
	})
	report := m.check("first boot of the cloud image with a partition layout")
	requireLine(t, report, "SECUREBOOT=1")
	requireLine(t, report, "SLOT=layout-root")
	requireMergedBoot(t, report)
}
