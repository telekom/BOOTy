//go:build linux

package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

var errSameSlotUUID = errors.New("the image has the file system UUID of the active A/B slot, and BOOTy cannot change it; give the image its own UUID")

// separateABSlotUUID gives the file system of the target slot its own UUID
// when the active slot has the same one: images that were made from one base
// image share it. The grub.cfg of a slot finds its root by UUID, and GRUB
// then loads the kernel from the first match, which can be the other slot.
//
// It is a part of stream-image: if it fails, it clears the target slot,
// so that the active slot still boots, and a resumed run writes it again.
// active is from activeSlotUUID.
func (o *Orchestrator) separateABSlotUUID(ctx context.Context, active string) error {
	return o.clearFailedTarget(ctx, o.changeTargetSlotUUID(ctx, active))
}

// clearFailedTarget clears the target slot when err is not nil.
func (o *Orchestrator) clearFailedTarget(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	// Also after a canceled run.
	if wipeErr := o.prepareABTargetSlot(context.WithoutCancel(ctx)); wipeErr != nil {
		return errors.Join(err, wipeErr)
	}
	return err
}

func (o *Orchestrator) changeTargetSlotUUID(ctx context.Context, active string) error {
	if active == "" {
		return nil
	}
	target, err := o.slotUUID(ctx, o.rootPartition)
	if err != nil || target != active {
		return err
	}
	fsType, err := o.disk.FilesystemType(ctx, o.rootPartition)
	if err != nil {
		return fmt.Errorf("file system type of %s: %w", o.rootPartition, err)
	}
	if !strings.HasPrefix(fsType, "ext") {
		return &PermanentError{Err: fmt.Errorf("%s on %s: %w", fsType, o.rootPartition, errSameSlotUUID)}
	}
	// tune2fs writes the metadata checksums again and wants a checked file
	// system for that.
	if err := o.disk.CheckFilesystem(ctx, o.rootPartition); err != nil {
		return fmt.Errorf("check %s before its UUID changes: %w", o.rootPartition, err)
	}
	uuid := abSlotUUID(active)
	out, err := o.disk.Run(ctx, "tune2fs", "-U", uuid, o.rootPartition)
	if ctx.Err() != nil {
		return fmt.Errorf("tune2fs %s: %w", o.rootPartition, ctx.Err())
	}
	if err != nil {
		return &PermanentError{Err: fmt.Errorf("%w: tune2fs %s: %s: %w", errSameSlotUUID, o.rootPartition, strings.TrimSpace(string(out)), err)}
	}
	o.log.Info("gave the A/B target slot its own file system UUID", "device", o.rootPartition, "uuid", uuid)
	return nil
}

// replaceABSlotUUID puts the UUID of separateABSlotUUID into the grub.cfg of
// the image, for an image without update-grub (GRUB_CMDLINE_MODE=legacy).
// BOOTy generates /etc/fstab and root= with the partition label.
func (o *Orchestrator) replaceABSlotUUID(ctx context.Context) error {
	active, err := o.activeSlotUUID(ctx)
	if err != nil || active == "" {
		return err
	}
	target, err := o.slotUUID(ctx, o.rootPartition)
	if err != nil || target != abSlotUUID(active) {
		return err
	}
	path, info, err := o.config.targetFile("/boot/grub/grub.cfg")
	if os.IsNotExist(err) {
		return nil // update-grub writes it
	}
	if err != nil {
		return fmt.Errorf("grub.cfg of the target slot: %w", err)
	}
	text, err := os.ReadFile(path) //nolint:gosec // a regular file below the target root, checked above
	if err != nil {
		return fmt.Errorf("read grub.cfg of the target slot: %w", err)
	}
	if !bytes.Contains(text, []byte(active)) {
		return nil
	}
	if err := writeFileAtomic(path, bytes.ReplaceAll(text, []byte(active), []byte(target)), info.Mode().Perm()); err != nil {
		return fmt.Errorf("write grub.cfg of the target slot: %w", err)
	}
	return nil
}

// requireGRUBConfigInSlot refuses an upgrade whose grub.cfg is not in the
// target slot, because of a symlink in the image or a data partition at /boot.
// The ESP is mounted at /boot/efi and starts the active slot; update-grub, or
// BOOTy, would write the menu of the new slot there. It writes next to
// grub.cfg first, so the directory counts too.
func (o *Orchestrator) requireGRUBConfigInSlot() error {
	file, err := o.config.targetPath("/boot/grub/grub.cfg")
	if err != nil {
		return fmt.Errorf("grub.cfg of the target slot: %w", err)
	}
	paths := []string{filepath.Dir(file)}
	target, _, err := o.config.targetFile("/boot/grub/grub.cfg")
	if err == nil {
		paths = append(paths, target)
	} else if !os.IsNotExist(err) { // update-grub writes a missing one
		return fmt.Errorf("grub.cfg of the target slot: %w", err)
	}
	for _, path := range paths {
		same, err := sameMount(path, o.config.rootDir)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("%s is not on the mount of the target slot: check for a symlink in the image or a dataPartitions mountpoint at /boot or /boot/grub", path)
		}
	}
	return nil
}

// sameMount reports whether a and b are on the same mount. The device number
// does not tell: each Btrfs subvolume has its own. Tests replace it.
var sameMount = func(a, b string) (bool, error) {
	var ids [2]uint64
	for i, path := range []string{a, b} {
		var st unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_MNT_ID, &st); err != nil {
			return false, fmt.Errorf("mount of %s: %w", path, err)
		}
		if st.Mask&unix.STATX_MNT_ID == 0 {
			return false, fmt.Errorf("mount of %s: the kernel does not report it", path)
		}
		ids[i] = st.Mnt_id
	}
	return ids[0] == ids[1], nil
}

// targetFile returns the regular file below the target root that imagePath
// names. The kernel follows the symlinks like in a chroot. The error satisfies
// os.IsNotExist only when there is nothing at imagePath, not for a link that
// leads nowhere.
func (c *Configurator) targetFile(imagePath string) (path string, info os.FileInfo, err error) {
	entry, err := c.openInTarget(imagePath, unix.O_NOFOLLOW)
	if err != nil {
		return "", nil, err
	}
	_ = entry.Close()
	file, err := c.openInTarget(imagePath, 0)
	if err != nil {
		return "", nil, fmt.Errorf("broken symlink %s: %w", imagePath, err) // os.IsNotExist does not unwrap it
	}
	defer func() { _ = file.Close() }()
	info, err = file.Stat()
	if err != nil {
		return "", nil, fmt.Errorf("stat %s: %w", imagePath, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a file", imagePath)
	}
	path, err = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil {
		return "", nil, fmt.Errorf("path of %s: %w", imagePath, err)
	}
	return path, info, nil
}

// openInTarget opens only the path, so the file can not be read.
func (c *Configurator) openInTarget(imagePath string, flags uint64) (*os.File, error) {
	root, err := os.Open(c.rootDir)
	if err != nil {
		return nil, fmt.Errorf("open the target root: %w", err)
	}
	defer func() { _ = root.Close() }()
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC | flags, Resolve: unix.RESOLVE_IN_ROOT}
	fd, err := unix.Openat2(int(root.Fd()), imagePath, &how)
	// A rename or mount anywhere on the system can disturb the lookup of "..".
	for retry := 0; errors.Is(err, unix.EAGAIN) && retry < 100; retry++ {
		fd, err = unix.Openat2(int(root.Fd()), imagePath, &how)
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller checks for a missing file
	}
	return os.NewFile(uintptr(fd), imagePath), nil
}

// activeSlotUUID returns the file system UUID of the active slot, or "" when
// the run is not an A/B upgrade. An upgrade reads it before it erases the
// target slot.
func (o *Orchestrator) activeSlotUUID(ctx context.Context) (string, error) {
	if !o.isABImageMode() || !o.cfg.Provision.AB.PreserveExisting {
		return "", nil
	}
	device, err := o.activeSlotDevice()
	if err != nil {
		return "", err
	}
	return o.slotUUID(ctx, device)
}

// slotUUID returns the UUID of the file system on dev, "" for one without
// (squashfs).
func (o *Orchestrator) slotUUID(ctx context.Context, dev string) (string, error) {
	uuid, err := o.probeTag(ctx, dev, "UUID")
	if err != nil {
		return "", fmt.Errorf("compare the file system UUIDs of the A/B slots: %w", err)
	}
	return uuid, nil
}

// probeTag returns a blkid value of dev, or "" when dev has none.
func (o *Orchestrator) probeTag(ctx context.Context, dev, tag string) (string, error) {
	// -p reads the device and says so when it cannot; without it, blkid ends
	// with the same code 2 and no text in both cases.
	out, err := o.disk.Run(ctx, "blkid", "-p", "-s", tag, "-o", "value", dev)
	text := strings.TrimSpace(string(out))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 && text == "" {
		// Nothing found. A read error can end like that too.
		err = checkReadable(dev)
		if err == nil {
			return "", nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("blkid %s: %s: %w", dev, text, err)
	}
	return text, nil
}

// checkReadable reads the part of dev that has the file system headers. Tests
// replace it.
var checkReadable = func(dev string) error {
	f, err := os.Open(dev) //nolint:gosec // a partition of the target disk
	if err != nil {
		return err //nolint:wrapcheck // names the device
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(io.Discard, io.LimitReader(f, 1<<20))
	return err //nolint:wrapcheck // names the device
}

// abSlotUUID derives the UUID of a slot from the one of the other slot, so a
// resumed run finds out that it already set it.
func abSlotUUID(other string) string {
	sum := sha256.Sum256([]byte("BOOTy A/B slot " + other))
	sum[6] = sum[6]&0x0f | 0x80 // version 8, custom
	sum[8] = sum[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}
