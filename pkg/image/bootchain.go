//go:build linux

package image

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrQCOW2BootLoader is the refusal of InspectBootPartition for qcow2.
var ErrQCOW2BootLoader = errors.New("cannot look for the boot loader in a qcow2 image, use a raw image (gzip, zstd or xz)")

// InspectBootPartition calls inspect with the mounted EFI system partition of
// the image at url, or not at all when the image has none. It reads the image
// up to the end of that partition into a temporary copy in RAM and writes no
// disk, so it can run before a disk wipe. It fails for qcow2, whose
// partitions are not in order.
func InspectBootPartition(ctx context.Context, url string, inspect func(dir string) error) error {
	src, cleanup, format, err := openAndDecompress(ctx, url, nil)
	if err != nil {
		return err
	}
	defer cleanup()
	if format == FormatQCOW2 {
		return ErrQCOW2BootLoader
	}
	return inspectBootPartition(ctx, src, inspect)
}

// Partitions is what the partition table of an image says before a disk wipe.
type Partitions struct {
	EFISize      int64 // bytes of the EFI system partition, 0 without one
	SeparateBoot bool  // the image has a partition for /boot
	// Boot is the space for a merge of that partition into the root, or nil when
	// BOOTy cannot merge them.
	Boot *BootUsage
}

// InspectPartitions reads the partition table of the image at url, and for an
// image with a separate /boot the start of this partition and of the root. The
// result is empty for an image without a table, and for qcow2, whose table is not
// at the start.
func InspectPartitions(ctx context.Context, url, rootLabel string, rootNumber int) (Partitions, error) {
	src, cleanup, format, err := openAndDecompress(ctx, url, nil)
	if err != nil {
		return Partitions{}, err
	}
	defer cleanup()
	if format == FormatQCOW2 {
		return Partitions{}, nil
	}
	return inspectPartitions(ctx, src, rootLabel, rootNumber)
}

func inspectPartitions(ctx context.Context, src io.Reader, rootLabel string, rootNumber int) (Partitions, error) {
	counter := &WriteCounter{}
	defer startProgressTicker(counter)()
	src = io.TeeReader(src, counter)
	prefix, err := readStreamPrefix(src, streamABPrefixBytes)
	if err != nil {
		return Partitions{}, err
	}
	parts, err := parseStreamPartitions(prefix)
	if errors.Is(err, errNoPartitionTable) {
		return Partitions{}, nil
	}
	if err != nil {
		return Partitions{}, err
	}
	esp, _ := selectSourceBootPartition(parts)
	result := Partitions{EFISize: esp.Size * gptSectorSize, SeparateBoot: hasSeparateBoot(parts)}
	if result.SeparateBoot {
		result.Boot, err = bootUsage(ctx, io.MultiReader(bytes.NewReader(prefix), src), parts, rootLabel, rootNumber)
	}
	return result, err
}

func inspectBootPartition(ctx context.Context, src io.Reader, inspect func(dir string) error) error {
	// The partition can be gigabytes into the image: report watchdog progress.
	counter := &WriteCounter{}
	defer startProgressTicker(counter)()
	src = io.TeeReader(src, counter)
	prefix, err := readStreamPrefix(src, streamABPrefixBytes)
	if err != nil {
		return err
	}
	parts, err := parseStreamPartitions(prefix)
	if errors.Is(err, errNoPartitionTable) {
		return nil
	}
	if err != nil {
		return err
	}
	esp, ok := selectSourceBootPartition(parts)
	if !ok {
		return nil
	}
	src = io.MultiReader(bytes.NewReader(prefix), src)
	if _, err := copyReader(ctx, io.Discard, io.LimitReader(src, esp.Start*gptSectorSize)); err != nil {
		return fmt.Errorf("skipping to the EFI system partition of the image: %w", err)
	}

	limit, err := setupRamdisk()
	if err != nil {
		return fmt.Errorf("setting up ramdisk: %w", err)
	}
	defer cleanupRamdisk()
	file, dir := filepath.Join(ramdiskPath, "esp.img"), filepath.Join(ramdiskPath, "esp")
	if err := copySparse(ctx, file, src, esp.Size*gptSectorSize); err != nil {
		return limit.check(fmt.Errorf("reading the EFI system partition of the image: %w", err))
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("creating mountpoint: %w", err)
	}
	unmount, err := mountESPCopy(ctx, file, dir)
	if err != nil {
		return err
	}
	defer unmount()
	return inspect(dir)
}

// copySparse writes the next size bytes of src to the new file path. Zeros
// stay holes, so a mostly empty partition needs little RAM.
func copySparse(ctx context.Context, path string, src io.Reader, size int64) (err error) {
	out, err := os.Create(path) //nolint:gosec // controlled ramdisk path
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if err := out.Truncate(size); err != nil {
		return fmt.Errorf("sizing %s: %w", path, err)
	}
	buf := make([]byte, 1<<20)
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("copy canceled: %w", err)
		}
		chunk := buf[:min(size-off, int64(len(buf)))]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if err := writeSparse(out, chunk, off); err != nil {
			return err
		}
		off += int64(len(chunk))
	}
	return nil
}

// mountESPCopy mounts the FAT file system in file read-only. Tests replace it.
var mountESPCopy = func(ctx context.Context, file, dir string) (unmount func(), err error) {
	return mountImageFile(ctx, file, dir, "vfat")
}
