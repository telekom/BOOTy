//go:build e2e

package kvm

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// abImageUUID is the UUID of the root file system in every image version, like
// in images that were made from one base image.
const abImageUUID = "9a3e62be-0000-4000-8000-000000000001"

// createABBootImage returns a gzipped image whose GRUB menu names version.
// The firmware boot of the test stops at that menu; no kernel starts. Like the
// grub.cfg of a distribution, it finds its root by the file system UUID.
func createABBootImage(t *testing.T, version int, features ...string) string {
	t.Helper()
	raw := createChrootCapableTestDiskImage(t, 512)
	loop := strings.TrimSpace(string(runOutput(t, "attach image", "losetup", "--find", "--show", "--partscan", raw)))
	defer func() { _ = exec.CommandContext(context.Background(), "losetup", "-d", loop).Run() }()
	waitForDevice(t, loop+"p2", 5*time.Second)
	mnt := t.TempDir()
	mountWithRetry(t, "mount image root", loop+"p2", mnt)
	defer func() { _ = exec.CommandContext(context.Background(), "umount", mnt).Run() }()
	writeFile(t, filepath.Join(mnt, "usr/sbin/update-grub"), "#!/bin/sh\n") // keeps the grub.cfg of the image
	writeFile(t, filepath.Join(mnt, "boot/grub/grub.cfg"), "search --no-floppy --fs-uuid --set=root "+abImageUUID+"\nconfigfile /boot/grub/version.cfg\n")
	writeFile(t, filepath.Join(mnt, "boot/grub/version.cfg"), fmt.Sprintf("set timeout=-1\nmenuentry 'e2e image version %d.' {\n true\n}\n", version))
	run(t, "unmount image root", "umount", mnt)
	run(t, "check image root", "e2fsck", "-f", "-y", loop+"p2")
	run(t, "set the root file system UUID", "tune2fs", "-U", abImageUUID, loop+"p2")
	for _, feature := range features {
		run(t, "set file system feature "+feature, "tune2fs", "-O", feature, loop+"p2")
	}
	return compressGzip(t, raw)
}

// startStallingImageServer serves the first half of the image and then
// nothing, so a test can cut the power while BOOTy writes.
func startStallingImageServer(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data[:len(data)/2])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { close(stop); _ = srv.Close() })
	return fmt.Sprintf("http://10.0.2.2:%d", listener.Addr().(*net.TCPAddr).Port)
}

// runQEMUCutAt stops QEMU, like a power cut, when the console shows one of
// the texts, and returns the console output.
func runQEMUCutAt(t *testing.T, phase string, args []string, timeout time.Duration, texts ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out syncBuffer
	cmd := exec.CommandContext(ctx, "qemu-system-x86_64", append(args, splitExtraArgs(os.Getenv("QEMU_EXTRA_ARGS"))...)...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("QEMU %s: %v", phase, err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-exited:
			t.Fatalf("QEMU %s ended before it showed one of %q:\n%s", phase, texts, readableSerial(out.Bytes()))
		case <-tick.C:
			for _, text := range texts {
				if bytes.Contains(out.Bytes(), []byte(text)) {
					_ = cmd.Process.Kill()
					<-exited
					return string(out.Bytes())
				}
			}
		}
	}
}

// TestABFirmwareBootReturnsToActiveSlotVM updates an A/B host from slot a to
// slot b. Then each case starts from a copy of that disk. After an update, a
// firmware boot (no kexec) must start the slot that the update did not write,
// with BOOTy's own loader (BOOTY_EFI_FALLBACK).
func TestABFirmwareBootReturnsToActiveSlotVM(t *testing.T) {
	requireRoot(t)
	qemuAvailable(t)
	requireProvisionTools(t)
	loader, err := os.ReadFile(os.Getenv("BOOTY_EFI_FALLBACK"))
	if err != nil {
		failOrSkipUnsupportedHost(t, "BOOTY_EFI_FALLBACK is required: %v", err)
	}
	dir := t.TempDir()
	disk := filepath.Join(dir, "disk.raw")
	run(t, "create disk", "truncate", "-s", "2G", disk)
	ovmfVars := filepath.Join(dir, "OVMF_VARS.fd")
	blank := filepath.Join(dir, "blank.raw")
	run(t, "create second disk", "truncate", "-s", "64M", blank)
	copyFile(t, findOVMF("/usr/share/OVMF/OVMF_VARS_4M.fd", "/usr/share/OVMF/OVMF_VARS.fd"), ovmfVars)

	booty := func(t *testing.T, version int, baseURL, activeSlot string) []string {
		vars := map[string]string{
			"HOSTNAME": "ab-firmware", "MODE": "provision", "DISK_DEVICE": "/dev/vda",
			"STATIC_IP": "10.0.2.15/24", "STATIC_GATEWAY": "10.0.2.2", "STATIC_IFACE": "eth0",
			"IMAGE": baseURL + "/image.gz", "IMAGE_ALLOW_INSECURE_HTTP": "true", "IMAGE_MODE": "ab",
			"AB_SOURCE_ROOT_PARTITION": "2", "AB_BOOT_SIZE_MB": "64", "AB_ROOT_SIZE_MB": "768", "AB_STATE_SIZE_MB": "64",
		}
		if activeSlot != "" {
			vars["AB_ACTIVE_SLOT"], vars["AB_PRESERVE_EXISTING"] = activeSlot, "true"
		}
		t.Logf("BOOTy writes version %d, active slot %q", version, activeSlot)
		initramfs := buildProvisionInitramfsWithFiles(t, vars, map[string]string{"usr/lib/booty/efi/BOOTX64.EFI": string(loader)})
		return []string{
			"-m", "1024", "-nographic", "-no-reboot", "-kernel", findKernel(t), "-initrd", initramfs,
			"-drive", "file=" + disk + ",format=raw,if=virtio",
			"-net", "nic,model=virtio,macaddr=52:54:00:12:34:56", "-net", "user",
			"-append", runnerKernelCmdline + " net.ifnames=0",
		}
	}
	write := func(t *testing.T, version int, activeSlot string) {
		t.Helper()
		args := booty(t, version, startImageServer(t, createABBootImage(t, version)), activeSlot)
		out := runMirrorQEMU(t, fmt.Sprintf("write version %d", version), append(args, splitExtraArgs(os.Getenv("QEMU_EXTRA_ARGS"))...), 7*time.Minute)
		assertProvisionSucceeded(t, out)
	}
	firmwareBoot := func(t *testing.T, phase string, version int) {
		t.Helper()
		out := runQEMUCutAt(t, phase, []string{
			"-m", "512", "-nographic", "-no-reboot", "-net", "none",
			"-drive", "if=pflash,format=raw,readonly=on,file=" + findOVMF("/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_CODE.fd"),
			"-drive", "if=pflash,format=raw,file=" + ovmfVars,
			"-drive", "file=" + blank + ",format=raw,if=virtio", // GRUB numbers it first
			"-drive", "file=" + disk + ",format=raw,if=virtio",
		}, 3*time.Minute, "image version 1.", "image version 2.", "image version 3.", "grub>")
		if !strings.Contains(out, fmt.Sprintf("e2e image version %d.", version)) {
			t.Fatalf("%s: the firmware did not start version %d:\n%s", phase, version, readableSerial([]byte(out)))
		}
	}

	write(t, 1, "")
	firmwareBoot(t, "after the installation", 1)
	write(t, 2, "a")
	firmwareBoot(t, "after the update of slot b", 1)

	const espConfig = "EFI/BOOT/grub.cfg"
	base := disk
	from := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			disk = filepath.Join(dir, "case.raw")
			run(t, "copy disk", "cp", "--sparse=always", base, disk)
			f(t)
		})
	}
	espFile := func(t *testing.T) (text string) {
		t.Helper()
		withDiskPartition(t, disk, dir, "vfat", func(esp string) {
			data, err := os.ReadFile(filepath.Join(esp, espConfig))
			if err != nil {
				t.Fatal(err)
			}
			text = string(data)
		})
		return text
	}

	from("update back into slot a", func(t *testing.T) {
		before := espFile(t)
		write(t, 3, "b")
		firmwareBoot(t, "after the update back into slot a", 2)
		if after := espFile(t); after != before {
			t.Errorf("the update changed %s:\n%s", espConfig, after)
		}
	})
	// What an earlier BOOTy left after an update back into slot a: the ESP
	// names a marker that no slot has any more.
	from("repair of a broken host", func(t *testing.T) {
		withDiskPartition(t, disk, dir, "vfat", func(esp string) {
			writeFile(t, filepath.Join(esp, espConfig), "search --no-floppy --set=booty_root --file /etc/booty/grub-target-00000000000000000000000000000000\n"+
				"set prefix=($booty_root)/boot/grub\nconfigfile ($booty_root)/boot/grub/grub.cfg\n")
		})
		write(t, 3, "a")
		firmwareBoot(t, "after the update that repairs the host", 1)
	})
	from("repair of an empty grub.cfg", func(t *testing.T) {
		withDiskPartition(t, disk, dir, "vfat", func(esp string) { writeFile(t, filepath.Join(esp, espConfig), "") })
		write(t, 3, "a")
		firmwareBoot(t, "after the update that repairs the ESP", 1)
	})
	// tune2fs does not change the UUID of a file system with stable_inodes.
	// Slot b then has the UUID of the active slot a.
	from("update whose UUID cannot change", func(t *testing.T) {
		out := runQEMUCutAt(t, "update that must fail",
			booty(t, 3, startImageServer(t, createABBootImage(t, 3, "stable_inodes")), "a"), 7*time.Minute, "stable_inodes", "step=report-success")
		firmwareBoot(t, "after the failed update", 1)
		if !strings.Contains(out, "stable_inodes") || strings.Contains(out, "step=check-filesystem") {
			t.Errorf("the update did not fail in stream-image, output:\n%s", readableSerial([]byte(out)))
		}
	})
	from("power cut", func(t *testing.T) {
		runQEMUCutAt(t, "power cut during the update of slot a",
			booty(t, 3, startStallingImageServer(t, createABBootImage(t, 3)), "b"), 5*time.Minute, "streaming source partition to A/B target")
		firmwareBoot(t, "after the power cut", 2)
	})
}
