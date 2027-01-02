//go:build linux

package abconfirm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/abslot"
)

// rebootRecord is on the state partition, so both slots see it.
const rebootRecord = "ab-confirm-reboot"

// LinuxHost is the node that runs. Its mounts are private to the service
// (PrivateMounts=yes in the unit).
type LinuxHost struct {
	// Dir is an empty directory for the mounts.
	Dir string

	slot Slot
	id   string
	// state is the device of BOOTY-STATE on the disk of the root, or "".
	state string
}

func (h *LinuxHost) esp() string  { return filepath.Join(h.Dir, "esp") }
func (h *LinuxHost) root() string { return filepath.Join(h.Dir, "root") }

// Slot implements Host.
func (h *LinuxHost) Slot() (Slot, error) {
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return Slot{}, fmt.Errorf("read the boot ID: %w", err)
	}
	h.slot.BootID = strings.TrimSpace(string(bootID))
	var st unix.Stat_t
	if err := unix.Stat("/", &st); err != nil {
		return h.slot, fmt.Errorf("stat the root: %w", err)
	}
	name, parts, err := diskPartitions("/sys", uint64(st.Dev)) //nolint:unconvert // the type depends on the architecture
	if err != nil {
		return h.slot, err
	}
	switch name {
	case "BOOTY-ROOT-A":
		h.slot.Name = abslot.A
	case "BOOTY-ROOT-B":
		h.slot.Name = abslot.B
	default:
		return h.slot, fmt.Errorf("the root is on the partition %q, not on an A/B slot", name)
	}
	esp, ok := parts["BOOTY-EFI"]
	if !ok {
		return h.slot, errors.New("the disk of the root has no partition BOOTY-EFI")
	}
	if state, ok := parts["BOOTY-STATE"]; ok {
		h.state = "/dev/" + state.name
	}
	// A bind mount of the root, because /etc can be an overlay.
	if err := mount("/", h.root(), "", "", unix.MS_BIND); err != nil {
		return h.slot, err
	}
	if err := mount("/dev/"+esp.name, h.esp(), "vfat", "umask=0077", mountFlags); err != nil {
		return h.slot, err
	}
	if h.slot.UpgradeID, err = upgradeID(filepath.Join(h.root(), abslot.StateFile)); err != nil {
		return h.slot, err
	}
	h.id, h.slot.Selected, err = checkSelected(h.esp(), h.root(), h.slot.Name)
	return h.slot, err
}

// checkSelected is checkLoader and reports whether the firmware starts the
// running slot. It ends the trial of the other slot that GRUB could not start,
// because it could not clear booty_try: the next firmware boot would start it.
func checkSelected(esp, root, running string) (id string, selected bool, err error) {
	id, sel, err := checkLoader(esp, root, running)
	if err != nil || sel.Slot != running {
		return id, false, err
	}
	if sel.Try != "" {
		if err := abslot.WriteSelection(esp, id, abslot.Selection{Slot: running}); err != nil {
			return id, false, fmt.Errorf("%w: end the trial of the other slot: %w", ErrLoader, err)
		}
	}
	return id, true, nil
}

const mountFlags = unix.MS_NODEV | unix.MS_NOSUID | unix.MS_NOEXEC

func mount(source, target, fstype, data string, flags uintptr) error {
	if err := os.MkdirAll(target, 0o700); err != nil {
		return fmt.Errorf("create a mountpoint: %w", err)
	}
	if err := unix.Mount(source, target, fstype, flags, data); err != nil {
		return fmt.Errorf("mount %s: %w", source, err)
	}
	return nil
}

// Commit implements Host.
func (h *LinuxHost) Commit() error {
	if _, _, err := checkLoader(h.esp(), h.root(), h.slot.Name); err != nil {
		return err
	}
	if err := abslot.WriteSelection(h.esp(), h.id, abslot.Selection{Slot: h.slot.Name}); err != nil {
		return fmt.Errorf("select the running slot: %w", err)
	}
	return nil
}

// RebootOnce implements Host. It records the upgrade before the reboot and
// does not reboot without the record, so a boot loader that keeps starting
// this slot cannot cause a reboot loop.
func (h *LinuxHost) RebootOnce(ctx context.Context) error {
	if h.state == "" {
		return errors.New("the disk of the root has no partition BOOTY-STATE")
	}
	// Not the one at /var/lib/booty: fstab finds it by its label alone.
	dir := filepath.Join(h.Dir, "state")
	if err := mount(h.state, dir, "ext4", "", mountFlags); err != nil {
		return err
	}
	if err := recordReboot(filepath.Join(dir, rebootRecord), h.slot); err != nil {
		return err
	}
	out, err := rebootCommand(ctx).CombinedOutput()
	if err != nil {
		return fmt.Errorf("reboot: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// rebootCommand goes through the firmware. Without the variables systemd uses a
// loaded kexec kernel or /run/nextroot instead, which skips the slot selection.
func rebootCommand(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "systemctl", "--no-block", "reboot")
	cmd.Env = append(os.Environ(), "SYSTEMCTL_SKIP_AUTO_KEXEC=1", "SYSTEMCTL_SKIP_AUTO_SOFT_REBOOT=1")
	return cmd
}

func recordReboot(path string, slot Slot) error {
	record := []byte(slot.Name + " " + slot.UpgradeID + "\n")
	old, err := os.ReadFile(path) //nolint:gosec // a fixed name on the state partition
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the record of the last reboot: %w", err)
	}
	if bytes.Equal(old, record) {
		return ErrRebooted
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // as above
	if err != nil {
		return fmt.Errorf("record the reboot: %w", err)
	}
	_, err = f.Write(record)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("record the reboot: %w", err)
	}
	return nil
}

// checkLoader verifies that a firmware boot follows the selection: the
// grub.cfg files that the loader reads are the ones of BOOTy, the selection is
// valid and the running slot has its marker. It returns the installation and
// the selection.
func checkLoader(esp, root, running string) (id string, sel abslot.Selection, err error) {
	boot := filepath.Join(esp, "EFI", "BOOT")
	text, err := os.ReadFile(filepath.Join(boot, "grub.cfg")) //nolint:gosec // on the ESP, which has no symlinks
	if err != nil {
		return "", sel, fmt.Errorf("%w: %w", ErrLoader, err)
	}
	id = abslot.InstallationID(text)
	if id == "" || string(text) != abslot.GRUBConfig(id) {
		return "", sel, fmt.Errorf("%w: EFI/BOOT/grub.cfg is not the one of BOOTy", ErrLoader)
	}
	if err := checkVendorConfig(esp, text); err != nil {
		return "", sel, fmt.Errorf("%w: %w", ErrLoader, err)
	}
	sel, err = abslot.ReadSelection(esp, id)
	if err != nil {
		return "", sel, fmt.Errorf("%w: %w", ErrLoader, err)
	}
	marked, err := abslot.HasMarker(root, abslot.Marker(id, running))
	if err != nil {
		return "", sel, fmt.Errorf("%w: %w", ErrLoader, err)
	}
	if !marked {
		return "", sel, fmt.Errorf("%w: the running slot has no marker file", ErrLoader)
	}
	return id, sel, nil
}

// checkVendorConfig verifies the grub.cfg next to the shim and GRUB of a
// distribution. The firmware can start these through EFI/BOOT or, after
// grub-install in the installed system, through a boot entry or a shim in
// EFI/BOOT, also on a host with the unsigned loader of BOOTy. The signed GRUB in
// EFI/BOOT can read this file instead of the one next to it. BOOTy uses the
// directory of the first vendor that has both for this architecture.
func checkVendorConfig(esp string, want []byte) error {
	arch := map[string]string{"amd64": "x64", "arm64": "aa64"}[runtime.GOARCH]
	shimName, loader := "shim"+arch+".efi", "grub"+arch+".efi"
	for _, vendor := range []string{"ubuntu", "debian"} { // the order in which BOOTy looks for them
		dir := filepath.Join(esp, "EFI", vendor)
		shim, shimErr := abslot.Files(dir, shimName)
		grub, grubErr := abslot.Files(dir, loader)
		if err := errors.Join(shimErr, grubErr); err != nil {
			return err
		}
		if len(shim) == 0 || len(grub) == 0 {
			continue
		}
		text, err := os.ReadFile(filepath.Join(dir, "grub.cfg")) //nolint:gosec // on the ESP, which has no symlinks
		if err != nil {
			return fmt.Errorf("configuration of the GRUB of %s: %w", vendor, err)
		}
		if !bytes.Equal(text, want) {
			return fmt.Errorf("EFI/%s/grub.cfg is not the one of BOOTy", vendor)
		}
		return nil
	}
	signed, err := abslot.Files(filepath.Join(esp, "EFI", "BOOT"), loader)
	if err == nil && len(signed) > 0 {
		err = errors.New("no directory of the vendor of the signed GRUB in EFI/BOOT")
	}
	return err //nolint:wrapcheck // names the directory
}

func upgradeID(stateFile string) (string, error) {
	f, err := os.Open(stateFile) //nolint:gosec // a fixed path in the running root
	if err != nil {
		return "", fmt.Errorf("read the A/B slot state: %w", err)
	}
	defer func() { _ = f.Close() }()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if v, ok := strings.CutPrefix(lines.Text(), "BOOTY_AB_UPGRADE_ID="); ok {
			return v, nil
		}
	}
	if err := lines.Err(); err != nil {
		return "", fmt.Errorf("read the A/B slot state: %w", err)
	}
	return "", nil // the installation has no upgrade ID
}

type partition struct {
	name string
	dev  uint64
}

// diskPartitions returns the partition label of the device dev and, by label,
// all partitions of its disk. It does not search by label alone: another disk
// can have an old installation with the same labels.
func diskPartitions(sys string, dev uint64) (own string, parts map[string]partition, err error) {
	link := filepath.Join(sys, "dev", "block", fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
	dir, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", nil, fmt.Errorf("the root is not on a block device: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "partition")); err != nil {
		return "", nil, fmt.Errorf("the root is not on a partition: %w", err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "*", "partition"))
	if err != nil {
		return "", nil, fmt.Errorf("list the partitions: %w", err)
	}
	parts = map[string]partition{}
	for _, file := range files {
		label, part, err := readPartition(filepath.Dir(file))
		if err != nil {
			return "", nil, err
		}
		if _, double := parts[label]; double && label != "" {
			return "", nil, fmt.Errorf("the disk has two partitions %q", label)
		}
		parts[label] = part
		if part.dev == dev {
			own = label
		}
	}
	return own, parts, nil
}

func readPartition(dir string) (label string, p partition, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "uevent")) //nolint:gosec // sysfs
	if err != nil {
		return "", p, fmt.Errorf("read a partition: %w", err)
	}
	var major, minor uint32
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "MAJOR":
			_, err = fmt.Sscan(value, &major)
		case "MINOR":
			_, err = fmt.Sscan(value, &minor)
		case "DEVNAME":
			p.name = value
		case "PARTNAME":
			label = value
		}
		if err != nil {
			return "", p, fmt.Errorf("device number of %s: %w", dir, err)
		}
	}
	p.dev = unix.Mkdev(major, minor)
	return label, p, nil
}
