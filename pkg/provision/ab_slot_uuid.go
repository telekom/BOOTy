//go:build linux

package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/telekom/BOOTy/pkg/executil"
)

// separateABSlotUUID gives the file system of the target slot its own UUID
// when the active slot has the same one: images that were made from one base
// image share it. The grub.cfg of a slot finds its root by UUID, and GRUB
// then loads the kernel from the first match, which can be the other slot.
func (o *Orchestrator) separateABSlotUUID(ctx context.Context) error {
	target, active, err := o.abSlotUUIDs(ctx)
	if err != nil || target == "" || target != active {
		return err
	}
	fsType, err := o.disk.FilesystemType(ctx, o.rootPartition)
	if err != nil {
		return fmt.Errorf("file system type of %s: %w", o.rootPartition, err)
	}
	if !strings.HasPrefix(fsType, "ext") {
		o.log.Warn("both A/B slots have the same file system UUID, GRUB can load the kernel of the other slot", "fstype", fsType, "uuid", target)
		return nil
	}
	// check-filesystem ran e2fsck before: tune2fs wants that, because it
	// writes the metadata checksums again.
	uuid := abSlotUUID(active)
	out, err := o.disk.Run(ctx, "tune2fs", "-U", uuid, o.rootPartition)
	if errors.Is(err, executil.ErrNotFound) {
		o.log.Warn("tune2fs not found, both A/B slots keep the same file system UUID", "uuid", target)
		return nil
	}
	if err != nil {
		return fmt.Errorf("set the file system UUID of %s: %s: %w", o.rootPartition, strings.TrimSpace(string(out)), err)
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
	path, err := o.config.targetPath("/boot/grub/grub.cfg")
	if err != nil {
		return fmt.Errorf("grub.cfg of the target slot: %w", err)
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || (err == nil && !info.Mode().IsRegular()) {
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

// abSlotUUIDs returns the file system UUIDs of the two slots, or "" when the
// run is not an A/B upgrade.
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
		out, err := o.disk.Run(ctx, "blkid", "-c", "/dev/null", "-s", "UUID", "-o", "value", dev)
		if err != nil {
			// Some file systems, such as squashfs, have none.
			o.log.Warn("cannot compare the file system UUIDs of the A/B slots", "device", dev, "error", err)
			return "", "", nil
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
