//go:build e2e

package kvm

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// abCheckScript runs in the installed OS on every boot and names the slot.
// It uses the markers and the unit of the module signing check.
const abCheckScript = `#!/bin/sh
exec >/dev/ttyS0 2>&1
echo "` + modCheckBegin + `"
echo "SECUREBOOT=$(od -An -tu1 -j4 -N1 /sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c | tr -d ' ')"
echo "LOCKDOWN=$(cat /sys/kernel/security/lockdown)"
echo "SLOT=$(lsblk -no PARTLABEL "$(findmnt -no SOURCE /)")"
echo "VERSION=$(cat /etc/booty-e2e-version)"
echo "CMDLINE=$(cat /proc/cmdline)"
echo "` + modCheckEnd + `"
systemctl poweroff --no-block
`

// prepareABImages turns the Ubuntu cloud image into images like a node image
// build makes them: /boot in the root file system, the shim and GRUB of the
// distribution on the ESP. It returns the gzipped versions 1 and 2.
func prepareABImages(t *testing.T, osImage, dir string) (v1, v2 string) {
	t.Helper()
	raw := filepath.Join(dir, "os.raw")
	run(t, "convert OS image to raw", "qemu-img", "convert", "-O", "raw", osImage, raw)
	pack := func(version string, edit func(root, loop string)) string {
		loop := strings.TrimSpace(string(runOutput(t, "attach image", "losetup", "-P", "--show", "-f", raw)))
		mnt := filepath.Join(dir, "mnt-image")
		// Best effort on failure; the success path below unmounts and detaches.
		defer func() { _ = exec.CommandContext(context.Background(), "losetup", "-d", loop).Run() }()
		defer func() { _ = exec.CommandContext(context.Background(), "umount", mnt).Run() }()
		if err := os.MkdirAll(mnt, 0o755); err != nil {
			t.Fatal(err)
		}
		waitForDevice(t, loop+"p1", 5*time.Second)
		run(t, "mount image root", "mount", loop+"p1", mnt)
		edit(mnt, loop)
		writeImageFile(t, mnt, "etc/booty-e2e-version", []byte(version+"\n"))
		run(t, "unmount image root", "umount", mnt)
		run(t, "detach image", "losetup", "-d", loop)
		gz := filepath.Join(dir, "v"+version+".raw.gz")
		if err := os.Rename(compressGzip(t, raw), gz); err != nil {
			t.Fatal(err)
		}
		return gz
	}
	v1 = pack("1", func(root, loop string) {
		// The image keeps /boot on partition 16; an A/B slot has none.
		boot := filepath.Join(dir, "mnt-boot")
		if err := os.MkdirAll(boot, 0o755); err != nil {
			t.Fatal(err)
		}
		run(t, "mount image boot", "mount", "-o", "ro", loop+"p16", boot)
		run(t, "copy /boot into the root", "cp", "-a", boot+"/.", filepath.Join(root, "boot"))
		run(t, "unmount image boot", "umount", boot)
		fstab, err := os.ReadFile(filepath.Join(root, "etc/fstab"))
		if err != nil {
			t.Fatal(err)
		}
		var keep []string
		for _, line := range strings.Split(string(fstab), "\n") {
			if f := strings.Fields(line); len(f) < 2 || f[1] != "/boot" {
				keep = append(keep, line)
			}
		}
		writeImageFile(t, root, "etc/fstab", []byte(strings.Join(keep, "\n")))
		// Names the partition of the unmodified cloud image.
		_ = os.Remove(filepath.Join(root, "etc/default/grub.d/40-force-partuuid.cfg"))
		writeImageFile(t, root, "usr/local/lib/booty-modsign-check.sh", []byte(abCheckScript))
		writeImageFile(t, root, "etc/systemd/system/booty-modsign-check.service", []byte(modCheckUnit))
		if err := os.Symlink("/etc/systemd/system/booty-modsign-check.service",
			filepath.Join(root, "etc/systemd/system/multi-user.target.wants/booty-modsign-check.service")); err != nil {
			t.Fatal(err)
		}
		maskUnattendedUpgrades(t, root)
	})
	v2 = pack("2", func(string, string) {})
	if err := os.Remove(raw); err != nil {
		t.Fatal(err)
	}
	return v1, v2
}

// newABSecureBootVM is a module signing VM without its ramdisk: BOOTy boots
// from the ISO (BOOTY_ISO), so its own shim, GRUB and Debian kernel run with
// Secure Boot on, as from virtual media.
func newABSecureBootVM(t *testing.T, dir string) *modSignVM {
	t.Helper()
	m := &modSignVM{
		t: t, dir: dir,
		code: envOrDefault("OVMF_CODE", "/usr/share/OVMF/OVMF_CODE_4M.secboot.fd"),
		vars: filepath.Join(dir, "OVMF_VARS.fd"),
		disk: filepath.Join(dir, "disk.raw"),
	}
	copyBinary(t, envOrDefault("OVMF_VARS_MS", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"), m.vars)
	setSecureBoot(t, m.vars, true)
	run(t, "create disk", "qemu-img", "create", "-f", "raw", m.disk, "10G")
	return m
}

// isoArgs boots the BOOTy ISO with a deploy.cpio like CAPRF adds it.
func (m *modSignVM) isoArgs(gzImage string, vars map[string]string) []string {
	t := m.t
	t.Helper()
	all := map[string]string{
		"MODE": "provision", "PROVISION_TARGET_OS": "linux", "HOSTNAME": "ab-secureboot",
		"IMAGE": startImageServer(t, gzImage) + "/image.gz", "IMAGE_ALLOW_INSECURE_HTTP": "true",
		"DISK_DEVICE": "/dev/vda", "MIN_DISK_SIZE_GB": "1", "IMAGE_MODE": "ab",
		"AB_BOOT_SIZE_MB": "256", "AB_ROOT_SIZE_MB": "4096", "AB_STATE_SIZE_MB": "256",
	}
	for k, v := range vars {
		all[k] = v
	}
	work := t.TempDir()
	initrd, iso := filepath.Join(work, "initrd.img"), filepath.Join(work, "booty.iso")
	run(t, "extract the ramdisk", "xorriso", "-osirrox", "on", "-indev", bootyISO(t), "-extract", "/boot/initrd.img", initrd)
	run(t, "repack the ISO", "xorriso", "-indev", bootyISO(t), "-outdev", iso, "-boot_image", "any", "replay",
		"-map", flavorInitramfsWithVars(t, initrd, all, nil), "/boot/initrd.img")
	return m.args(append([]string{"-m", "4096", "-net", "nic,model=virtio", "-net", "user"}, isoCDArgs(iso)...)...)
}

// installAB runs BOOTy from the ISO and returns its console output, with the
// output of the installed OS when BOOTy starts it with kexec.
func (m *modSignVM) installAB(phase, gzImage string, vars map[string]string) string {
	m.t.Helper()
	out := string(runMirrorQEMU(m.t, phase, m.isoArgs(gzImage, vars), 10*time.Minute))
	if !strings.Contains(out, "step=report-success") || strings.Contains(out, "provisioning step failed") {
		m.t.Fatalf("%s did not succeed", phase)
	}
	run(m.t, "sync after "+phase, "sync")
	return out
}

func requireSlot(t *testing.T, report, secureBoot, slot, version string) {
	t.Helper()
	requireLine(t, report, "SECUREBOOT="+secureBoot)
	if secureBoot == "1" && !strings.Contains(report, "[integrity]") {
		t.Fatalf("Secure Boot is on, but the kernel is not locked down:\n%s", report)
	}
	requireLine(t, report, "SLOT=BOOTY-ROOT-"+slot)
	requireLine(t, report, "VERSION="+version)
}

// TestABSecureBootVM covers the life of an A/B host with Secure Boot on:
// installation, first boot, upgrade into slot B, one boot of slot B and the
// return to slot A. Then the same upgrade with Secure Boot off, which uses
// kexec, and the upgrade of a host whose ESP still has the unsigned loader
// of an earlier BOOTy.
func TestABSecureBootVM(t *testing.T) {
	dir := t.TempDir()
	v1, v2 := prepareABImages(t, requireModSignHost(t), dir)
	m := newABSecureBootVM(t, dir)
	upgrade := map[string]string{"AB_PRESERVE_EXISTING": "true", "AB_ACTIVE_SLOT": "a", "AB_TARGET_SLOT": "inactive"}

	m.installAB("install", v1, nil)
	requireSlot(t, m.check("first boot"), "1", "A", "1")

	out := m.installAB("upgrade", v2, upgrade)
	if !strings.Contains(out, "the firmware starts the new A/B slot; skipping kexec") {
		t.Fatal("the upgrade with Secure Boot on did not leave the new slot to the firmware")
	}
	requireSlot(t, m.check("first boot of the new slot"), "1", "B", "2")
	requireSlot(t, m.check("rollback"), "1", "A", "1")

	setSecureBoot(t, m.vars, false)
	requireSlot(t, m.check("secure boot off"), "0", "A", "1")
	out = m.installAB("upgrade with secure boot off", v2, upgrade)
	requireSlot(t, modCheckReport(t, "kexec into the new slot", []byte(out)), "0", "B", "2")
	requireSlot(t, m.check("rollback with secure boot off"), "0", "A", "1")

	withDiskPartition(t, m.disk, dir, "vfat", func(esp string) {
		writeImageFile(t, esp, "EFI/BOOT/BOOTX64.EFI", []byte(testEFIFallbackPayload))
		for _, f := range []string{"EFI/BOOT/grubx64.efi", "EFI/ubuntu/grub.cfg"} {
			if err := os.Remove(filepath.Join(esp, f)); err != nil {
				t.Fatal(err)
			}
		}
	})
	setSecureBoot(t, m.vars, true)
	m.installAB("upgrade of a host with the unsigned loader", v2, upgrade)
	requireSlot(t, m.check("first boot of the new slot, former unsigned loader"), "1", "B", "2")
	requireSlot(t, m.check("rollback, former unsigned loader"), "1", "A", "1")

	for _, v := range efiVariables(t, m.vars) {
		if strings.HasPrefix(v.Name, "Boot0") && strings.Contains(v.Data, hex.EncodeToString(utf16le("shimx64.efi"))) {
			t.Fatalf("an A/B installation created the boot entry %s", v.Name)
		}
	}
}

// TestABSecureBootRefusesUnsignedImageVM installs an image without a signed
// boot loader with Secure Boot on. BOOTy must stop before it touches the disk.
func TestABSecureBootRefusesUnsignedImageVM(t *testing.T) {
	requireModSignHost(t)
	dir := t.TempDir()
	gzImage := compressGzip(t, createChrootCapableTestDiskImage(t, 512))
	m := newABSecureBootVM(t, dir)
	before := bytes.Repeat([]byte("customer data\n"), 1024)
	f, err := os.OpenFile(m.disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(before); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	const refusal = "no signed boot loader"
	out := runQEMUUntilReset(t, "install an unsigned image", m.isoArgs(gzImage, map[string]string{"AB_SOURCE_ROOT_PARTITION": "2"}),
		6*time.Minute, refusal)
	if !bytes.Contains(out, []byte(refusal)) || bytes.Contains(out, []byte("step=wipe-disks")) {
		t.Fatalf("BOOTy did not refuse the image before the wipe:\n%s", tail(out, 4000))
	}
	after := make([]byte, len(before))
	d, err := os.Open(m.disk)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Read(after); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the disk changed")
	}
}
