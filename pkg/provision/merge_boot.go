//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/image"
)

// errBootSpace is the refusal of an image whose /boot does not fit into the root.
var errBootSpace = errors.New("the new root partition is too small to take in the separate /boot partition of the image (AB_ROOT_SIZE_MB or sizeMB in PARTITION_LAYOUT)")

// Tests replace the second read of the image and the loop mount.
var (
	readImageBoot = image.ReadBoot
	mountBootCopy = image.MountBootCopy
)

// checkSeparateBoot fails before the wipe when mergeSeparateBoot could not merge
// the /boot partition of the image into the new root.
func (o *Orchestrator) checkSeparateBoot(parts image.Partitions) error {
	if !parts.SeparateBoot {
		return nil
	}
	name := image.RedactURL(o.bestImageURL)
	if parts.Boot == nil || o.encryptionEnabled() || o.cfg.Provision.Disk.PartitionLayoutImagePath != "" {
		return &PermanentError{Err: fmt.Errorf("image %s: %w", name, image.ErrSeparateBoot)}
	}
	// The root holds the copy of the partition and the merged files at the same
	// time. Five percent are for the metadata of the larger file system.
	need := parts.Boot.RootUsed + parts.Boot.Size + parts.Boot.Used
	if have := o.newRootSize(); have > 0 && need > have/100*95 {
		return &PermanentError{Err: fmt.Errorf("%w: image %s needs %d MiB and 5%% reserve, the partition has %d MiB", errBootSpace, name, need>>20, have>>20)}
	}
	return nil
}

// newRootSize returns the configured size of the new root partition in bytes,
// or 0 when it gets the rest of the disk.
func (o *Orchestrator) newRootSize() int64 {
	if o.isABImageMode() {
		return int64(o.cfg.Provision.AB.WithDefaults().RootSizeMB) << 20
	}
	for _, p := range o.cfg.Provision.Disk.PartitionLayout.Partitions {
		if p.Mountpoint == "/" {
			return int64(p.SizeMB) << 20
		}
	}
	return 0
}

// mergeSeparateBoot copies the /boot partition of the image into the root file
// system that stream-image wrote. It reads the image a second time, because in
// the first read /boot can come before the root. It is a part of stream-image:
// if it fails, an upgrade clears the target slot, and a retry writes the root
// again.
func (o *Orchestrator) mergeSeparateBoot(ctx context.Context, imageURL string, boot image.BootImage) error {
	if boot.Size == 0 {
		return nil
	}
	err := o.withWritablePartition(ctx, o.rootPartition, func(root string) error {
		// The image comes with a small root file system.
		if err := o.disk.ResizeFilesystem(ctx, o.rootPartition, root); err != nil {
			return fmt.Errorf("grow the root for /boot: %w", err)
		}
		return mergeBootInto(ctx, root, imageURL, boot)
	})
	if err != nil {
		err = classifyImageStreamError(imageURL, fmt.Errorf("merge the /boot partition of the image into the root: %w", err))
		if errors.Is(err, unix.ENOSPC) {
			err = &PermanentError{Err: fmt.Errorf("%w: %w", errBootSpace, err)}
		}
		return o.clearFailedTarget(ctx, err)
	}
	o.log.Info("merged the separate /boot partition of the image into the root", "bytes", boot.Size)
	return nil
}

func mergeBootInto(ctx context.Context, root, imageURL string, boot image.BootImage) (err error) {
	bootDir := filepath.Join(root, "boot")
	if err := emptyBootDir(bootDir); err != nil {
		return err
	}
	work, err := os.MkdirTemp(root, ".booty-boot-*")
	if err != nil {
		return fmt.Errorf("create a temporary directory: %w", err)
	}
	// It must not stay in the installed system.
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	file, mnt := filepath.Join(work, "boot.img"), filepath.Join(work, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		return fmt.Errorf("create a mountpoint: %w", err)
	}
	if err := readImageBoot(ctx, imageURL, boot, file); err != nil {
		return err //nolint:wrapcheck // the caller names the step
	}
	unmount, err := mountBootCopy(ctx, file, mnt)
	if err != nil {
		return err //nolint:wrapcheck // as above
	}
	defer unmount()
	lostFound := filepath.Join(mnt, "lost+found")
	if err := copyTreeWithSymlinks(ctx, mnt, bootDir, lostFound); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(bootDir, "lost+found")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the empty lost+found: %w", err)
	}
	return nil
}

// emptyBootDir makes dir an empty directory. Files there are hidden in the image,
// because it mounts its /boot partition over them.
func emptyBootDir(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		err = os.Mkdir(dir, 0o755) //nolint:gosec // the mode of /boot; the copy sets the one of the partition
		if err != nil {
			return fmt.Errorf("create /boot: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat /boot: %w", err)
	}
	if !info.IsDir() {
		return &PermanentError{Err: fmt.Errorf("/boot of the image is not a directory: %w", image.ErrSeparateBoot)}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list /boot: %w", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("clear the hidden /boot: %w", err)
		}
	}
	return nil
}
