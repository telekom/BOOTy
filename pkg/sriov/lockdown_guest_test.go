//go:build linux && kvm_guest

package sriov

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/firmware/nic"
)

// recordingCmd runs the real tools and keeps their command lines.
type recordingCmd struct {
	nic.OSCommander
	calls []string
}

func (c *recordingCmd) CombinedOutput(ctx context.Context, cmd string, args ...string) ([]byte, error) {
	c.calls = append(c.calls, cmd+" "+strings.Join(args, " "))
	return c.OSCommander.CombinedOutput(ctx, cmd, args...) //nolint:wrapcheck // test helper
}

// TestLockdownGuest runs as PID 1 in a BOOTy ramdisk, booted with Secure
// Boot by TestISOFirmwareSecureBootSRIOV (test/e2e/kvm). The kernel, its
// lockdown, the modules, mstconfig and mdadm are the real ones of the image.
// QEMU has no ConnectX NIC, so the devlink parameters come from the fake.
func TestLockdownGuest(t *testing.T) {
	if os.Getpid() != 1 { // it mounts over /run and /tmp, writes to disks and powers off
		t.Skip("runs only as PID 1 of the test guest")
	}
	mountGuest(t)
	loadGuestModules(t)
	lockdownFile = DefaultLockdownPath
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		t.Fatal(err)
	}
	t.Logf("guest kernel release=%s lockdown=%s", unix.ByteSliceToString(uts.Release[:]), KernelLockdown())

	ok := t.Run("PCI access", guestPCIAccess)
	ok = t.Run("devlink first", guestDevlinkFirst) && ok
	ok = t.Run("md superblock", guestMDSuperblock) && ok
	if ok {
		t.Log("guest checks passed")
	}
	// PID 1 must not exit: that panics the kernel.
	unix.Sync()
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}

func mountGuest(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", "/bin:/sbin:/usr/bin:/usr/sbin")
	for _, m := range [][2]string{{"proc", "/proc"}, {"sysfs", "/sys"}, {"devtmpfs", "/dev"}, {"tmpfs", "/run"},
		{"tmpfs", "/tmp"}, {"securityfs", "/sys/kernel/security"}} {
		if err := unix.Mount(m[0], m[1], m[0], 0, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			t.Fatalf("mount %s: %v", m[1], err)
		}
	}
}

// loadGuestModules loads /modules in passes, until a pass loads nothing new,
// and needs the modules of the checks below. A module without a valid
// signature would fail here with EPERM.
func loadGuestModules(t *testing.T) {
	t.Helper()
	files, err := filepath.Glob("/modules/*.ko")
	if err != nil || len(files) == 0 {
		t.Fatalf("no modules: %v", err)
	}
	failed := map[string]error{}
	for progress := true; progress; {
		progress = false
		for _, f := range files {
			if err, seen := failed[f]; seen && err == nil {
				continue
			}
			fd, err := unix.Open(f, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			err = unix.FinitModule(fd, "", 0)
			_ = unix.Close(fd)
			if errors.Is(err, unix.EEXIST) {
				err = nil
			}
			failed[f] = err
			progress = progress || err == nil
		}
	}
	for _, name := range []string{"mlx5_core", "raid1", "virtio_blk", "e1000e"} {
		if err, seen := failed["/modules/"+name+".ko"]; !seen || err != nil {
			t.Fatalf("module %s (in the image: %v): %v", name, seen, err)
		}
	}
}

// guestPCIAccess shows why mstconfig cannot work: the kernel refuses the PCI
// config writes and the BAR mappings that it needs.
func guestPCIAccess(t *testing.T) {
	bars, err := filepath.Glob("/sys/class/net/*/device/resource0")
	if err != nil || len(bars) == 0 {
		t.Fatalf("no NIC with a BAR: %v", err)
	}
	bar, err := os.OpenFile(bars[0], os.O_RDWR, 0)
	if err != nil && !errors.Is(err, unix.EPERM) {
		t.Fatal(err)
	}
	if err == nil {
		defer bar.Close()
		if _, err := unix.Mmap(int(bar.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); !errors.Is(err, unix.EPERM) {
			t.Fatalf("map %s: %v, want EPERM", bars[0], err)
		}
	}
	config, err := os.OpenFile(filepath.Join(filepath.Dir(bars[0]), "config"), os.O_RDWR, 0)
	if err == nil {
		defer config.Close()
		// PCI_CACHE_LINE_SIZE: harmless if the kernel did allow it.
		_, err = config.WriteAt([]byte{0}, 0x0c)
	}
	if !errors.Is(err, unix.EPERM) {
		t.Fatalf("PCI config write: %v, want EPERM", err)
	}
}

func guestDevlinkFirst(t *testing.T) {
	if KernelLockdown() == "" {
		t.Fatal("the kernel is not locked down")
	}
	if b := DefaultBackends(nil); b[0].Name() != "devlink" {
		t.Fatalf("first backend %s", b[0].Name())
	}
	// The real devlink family answers for a device that does not exist.
	if _, err := NewDevlinkParams().get("pci", "0000:3b:00.0", paramTotalVFs); !errors.Is(err, unix.ENODEV) || !paramMissing(err) {
		t.Fatalf("devlink query: %v, want ENODEV", err)
	}

	p0, p1 := mlx5Ports()
	p := Profile{Name: "cx6", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply,
		Firmware: FirmwareSettings{SRIOVEnabled: ptr(true), MaxVFs: ptr(64)}}
	n, cmd := newMlx5NIC(), &recordingCmd{}
	res, _, err := runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
	if err != nil || !res.Reboot || len(n.sets) == 0 || len(cmd.calls) != 0 {
		t.Fatalf("%v reboot %v devlink %v mstconfig %v", err, res.Reboot, n.sets, cmd.calls)
	}
	t.Logf("devlink wrote %v, mstconfig ran %d times", n.sets, len(cmd.calls))

	// The tool itself must run: under lockdown any failure of it looks blocked.
	if out, err := exec.Command("mstconfig", "--version").CombinedOutput(); err != nil {
		t.Fatalf("mstconfig --version: %v\n%s", err, out)
	}

	// A setting that only mstconfig has. The tool fails here anyway, because the
	// NIC does not exist; guestPCIAccess shows what the lockdown refuses. Nothing
	// is stored.
	p.Firmware.NVConfig = []Setting{{"FLEX_PARSER_PROFILE_ENABLE", "4"}}
	n = newMlx5NIC()
	_, _, err = runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
	if err == nil || !strings.Contains(err.Error(), lockdownCode) || len(n.sets) != 0 || len(cmd.calls) == 0 {
		t.Fatalf("%v devlink %v mstconfig %v", err, n.sets, cmd.calls)
	}
}

// guestMDSuperblock creates a mirror like BOOTy does and checks the bytes that
// Linux up to 6.18 wants to be zero (pad3 in struct mdp_superblock_1). Linux
// 6.19 and later stores the logical block size there, and the older kernel of
// an installed OS then refuses the array.
func guestMDSuperblock(t *testing.T) {
	out, err := exec.Command("mdadm", "--create", "/dev/md0", "--run", "--metadata=1.2", "--level=1",
		"--raid-devices=2", "--assume-clean", "/dev/vda", "/dev/vdb").CombinedOutput()
	if err != nil {
		t.Fatalf("mdadm: %v\n%s", err, out)
	}
	if out, err = exec.Command("mdadm", "--stop", "/dev/md0").CombinedOutput(); err != nil {
		t.Fatalf("mdadm --stop: %v\n%s", err, out)
	}
	for _, disk := range []string{"/dev/vda", "/dev/vdb"} {
		f, err := os.Open(disk)
		if err != nil {
			t.Fatal(err)
		}
		sb := make([]byte, 256)
		_, err = f.ReadAt(sb, 4096)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sb[:4], []byte{0xfc, 0x4e, 0x2b, 0xa9}) {
			t.Fatalf("%s: no md superblock: % x", disk, sb[:4])
		}
		if pad := sb[224:256]; !bytes.Equal(pad, make([]byte, 32)) {
			t.Fatalf("%s: kernels up to 6.18 refuse this array, pad3 % x", disk, pad)
		}
	}
}
