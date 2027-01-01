//go:build linux

package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var errSameSlotUUID = errors.New("the image has the file system UUID of the active A/B slot, and BOOTy cannot change it; give the image its own UUID")

// separateABSlotUUID gives the file system of the target slot its own UUID
// when the active slot has the same one: images that were made from one base
// image share it. The grub.cfg of a slot finds its root by UUID, and GRUB
// then loads the kernel from the first match, which can be the other slot.
//
// It is the last part of stream-image: if it fails, it clears the target slot,
// so that the active slot still boots, and a resumed run writes it again.
func (o *Orchestrator) separateABSlotUUID(ctx context.Context) error {
	err := o.changeTargetSlotUUID(ctx)
	if err == nil {
		return nil
	}
	// Also after a canceled run.
	if wipeErr := o.prepareABTargetSlot(context.WithoutCancel(ctx)); wipeErr != nil {
		return errors.Join(err, wipeErr)
	}
	return err
}

func (o *Orchestrator) changeTargetSlotUUID(ctx context.Context) error {
	target, active, err := o.abSlotUUIDs(ctx)
	if err != nil || target == "" || target != active {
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
	target, active, err := o.abSlotUUIDs(ctx)
	if err != nil || active == "" || target != abSlotUUID(active) {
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
	if err := writeFileAtomic(path, bytes.ReplaceAll(text, []byte(active), []byte(target)), info.Mode().Perm()); err != nil {
		return fmt.Errorf("write grub.cfg of the target slot: %w", err)
	}
	return nil
}

// targetFile returns the regular file below the target root that imagePath
// names. It follows symlinks of the file like a chroot.
func (c *Configurator) targetFile(imagePath string) (path string, info os.FileInfo, err error) {
	for range 10 {
		path, err = c.targetPath(imagePath)
		if err != nil {
			return "", nil, err
		}
		info, err = os.Lstat(path)
		if err != nil {
			return "", nil, err //nolint:wrapcheck // the caller checks for a missing file
		}
		if info.Mode().IsRegular() {
			return path, info, nil
		}
		link, err := os.Readlink(path)
		if err != nil {
			return "", nil, fmt.Errorf("%s is not a file: %w", imagePath, err)
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(imagePath), link)
		}
		imagePath = link
	}
	return "", nil, fmt.Errorf("too many symlinks at %s", imagePath)
}

// abSlotUUIDs returns the file system UUIDs of the two slots, "" for a file
// system without one (squashfs), or "" for both when the run is not an A/B
// upgrade.
func (o *Orchestrator) abSlotUUIDs(ctx context.Context) (target, active string, err error) {
	if !o.isABImageMode() || !o.cfg.Provision.AB.PreserveExisting {
		return "", "", nil
	}
	device, err := abSlotPartitionDevice(o.targetDisk, o.cfg.Provision.AB.WithDefaults().ActiveSlot)
	if err != nil {
		return "", "", err
	}
	uuids := make([]string, 0, 2)
	for _, dev := range []string{o.rootPartition, device} {
		// -p reads the device and says so when it cannot; without it, blkid
		// ends with the same code 2 and no text in both cases.
		out, err := o.disk.Run(ctx, "blkid", "-p", "-s", "UUID", "-o", "value", dev)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 2 && len(bytes.TrimSpace(out)) == 0 {
			err = nil // nothing found
		}
		if err != nil {
			return "", "", fmt.Errorf("compare the file system UUIDs of the A/B slots: blkid %s: %s: %w", dev, strings.TrimSpace(string(out)), err)
		}
		uuids = append(uuids, strings.TrimSpace(string(out)))
	}
	return uuids[0], uuids[1], nil
}

// abSlotUUID derives the UUID of a slot from the one of the other slot, so a
// resumed run finds out that it already set it.
func abSlotUUID(other string) string {
	sum := sha256.Sum256([]byte("BOOTy A/B slot " + other))
	sum[6] = sum[6]&0x0f | 0x80 // version 8, custom
	sum[8] = sum[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}
