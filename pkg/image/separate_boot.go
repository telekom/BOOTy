//go:build linux

package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"syscall"
)

// ErrSeparateBoot is the refusal of an image for A/B mode or a partition layout
// whose /boot BOOTy cannot move into the root file system.
var ErrSeparateBoot = errors.New("the image has a separate /boot partition that BOOTy cannot move into the root file system, " +
	"so the host would have no kernel; use an image with /boot on the root file system and without that partition")

// ErrSourceRoot is a selection of the root partition that does not fit the image.
var ErrSourceRoot = errors.New("cannot select the root partition of the image")

// BootImage is the separate /boot partition of an image.
type BootImage struct {
	Start, Size int64 // bytes; Size is 0 for an image without one
	SHA256      [sha256.Size]byte
}

// BootUsage says how much space a merge of /boot into the root needs, in bytes.
type BootUsage struct {
	Size     int64 // of the /boot partition
	Used     int64 // on its file system
	RootUsed int64 // on the root file system, or the size of a root that is not ext2/3/4
	RootSize int64 // of the root partition
}

// hasSeparateBoot reports an extended boot partition (XBOOTLDR), or a Linux
// partition with the name "boot" next to one that can hold the root. The table does not show
// a /boot partition that has neither.
func hasSeparateBoot(parts []sfdiskPartition) bool {
	named, linux := false, 0
	for _, part := range parts {
		if isExtendedBoot(part) {
			return true
		}
		if isLinuxRootTypePartition(part) || isLinuxLVMPartition(part) {
			linux++
		}
		named = named || isNamedBoot(part)
	}
	return named && linux > 1
}

func isExtendedBoot(part sfdiskPartition) bool {
	return strings.EqualFold(part.Type, extendedBootGUID) || strings.EqualFold(part.Type, extendedBootMBRType)
}

func isNamedBoot(part sfdiskPartition) bool {
	return isLinuxFilesystemPartition(part) && strings.EqualFold(strings.TrimSpace(part.Name), "boot")
}

// separateBootPartition returns the /boot partition of an image for which
// hasSeparateBoot is true, or false when more than one partition can be it.
func separateBootPartition(parts []sfdiskPartition) (sfdiskPartition, bool) {
	var boot sfdiskPartition
	count := 0
	for _, part := range parts {
		if isExtendedBoot(part) || isNamedBoot(part) {
			boot = part
			count++
		}
	}
	return boot, count == 1
}

// bootUsage reads the superblocks of the /boot and the root partition. src
// starts at the begin of the image. It returns nil when BOOTy cannot merge them.
func bootUsage(ctx context.Context, src io.Reader, parts []sfdiskPartition, rootLabel string, rootNumber int) (*BootUsage, error) {
	boot, ok := separateBootPartition(parts)
	if !ok {
		return nil, nil //nolint:nilnil // documented
	}
	root, err := selectSourceRootPartition(parts, rootLabel, rootNumber)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSourceRoot, err)
	}
	if root.Number == boot.Number {
		return nil, nil //nolint:nilnil // documented
	}
	first, second := boot, root
	if first.Start > second.Start {
		first, second = second, first
	}
	used, pos := map[int]int64{}, int64(0)
	for _, part := range []sfdiskPartition{first, second} {
		start := part.Start * gptSectorSize
		if _, err := copyReader(ctx, io.Discard, io.LimitReader(src, start-pos)); err != nil {
			return nil, fmt.Errorf("skipping to partition %d of the image: %w", part.Number, err)
		}
		head := make([]byte, 2048)
		if _, err := io.ReadFull(src, head); err != nil {
			return nil, fmt.Errorf("reading partition %d of the image: %w", part.Number, err)
		}
		pos = start + int64(len(head))
		used[part.Number] = extUsed(head[1024:])
	}
	usage := &BootUsage{Size: boot.Size * gptSectorSize, Used: used[boot.Number], RootUsed: used[root.Number], RootSize: root.Size * gptSectorSize}
	if usage.Used == 0 {
		return nil, nil //nolint:nilnil // not ext2/3/4
	}
	if usage.RootUsed == 0 {
		usage.RootUsed = usage.RootSize
	}
	return usage, nil
}

// extUsed returns the used bytes of an ext2/3/4 file system from its
// superblock, or 0 for anything else.
func extUsed(sb []byte) int64 {
	u32 := func(off int) uint64 { return uint64(binary.LittleEndian.Uint32(sb[off:])) }
	logBlock := u32(24)
	if binary.LittleEndian.Uint16(sb[56:]) != 0xEF53 || logBlock > 6 {
		return 0
	}
	blocks, free := u32(4), u32(12)
	if u32(96)&0x80 != 0 { // 64bit
		blocks |= u32(0x150) << 32
		free |= u32(0x158) << 32
	}
	if free > blocks || blocks > 1<<46 {
		return 0
	}
	return int64(blocks-free) * (1024 << logBlock) //nolint:gosec // at most 2^62
}

// ReadBoot reads the image at url again and writes its /boot partition to the
// new file path. It fails when the partition is not the one that the first read
// found, for example because the server now has another image.
func ReadBoot(ctx context.Context, url string, boot BootImage, path string) error {
	slog.Info("reading the image again for its /boot partition", "url", RedactURL(url), "bytes", boot.Size)
	src, cleanup, format, err := openAndDecompress(ctx, url, nil)
	if err != nil {
		return err
	}
	defer cleanup()
	if format == FormatQCOW2 {
		return errBootChanged
	}
	return readBoot(ctx, src, boot, path)
}

var errBootChanged = errors.New("the image changed between its two reads, or the source cannot be read twice")

func readBoot(ctx context.Context, src io.Reader, boot BootImage, path string) error {
	counter := &WriteCounter{}
	defer startProgressTicker(counter)()
	src = io.TeeReader(src, counter)
	prefix, err := readStreamPrefix(src, streamABPrefixBytes)
	if err != nil {
		return err
	}
	parts, err := parseStreamPartitions(prefix)
	if err != nil {
		return fmt.Errorf("%w: %w", errBootChanged, err)
	}
	if part, ok := separateBootPartition(parts); !ok || part.Start*gptSectorSize != boot.Start || part.Size*gptSectorSize != boot.Size {
		return fmt.Errorf("%w: another partition table", errBootChanged)
	}
	src = io.MultiReader(bytes.NewReader(prefix), src)
	if _, err := copyReader(ctx, io.Discard, io.LimitReader(src, boot.Start)); err != nil {
		return fmt.Errorf("skipping to the /boot partition of the image: %w", err)
	}
	hash := sha256.New()
	if err := copySparse(ctx, path, io.TeeReader(src, hash), boot.Size); err != nil {
		return fmt.Errorf("copying the /boot partition of the image: %w", err)
	}
	if sum := hash.Sum(nil); !bytes.Equal(sum, boot.SHA256[:]) {
		return fmt.Errorf("%w: another content of the /boot partition", errBootChanged)
	}
	return nil
}

// MountBootCopy mounts the ext2/3/4 file system in file read-only.
func MountBootCopy(ctx context.Context, file, dir string) (unmount func(), err error) {
	return mountImageFile(ctx, file, dir, "ext4")
}

func mountImageFile(ctx context.Context, file, dir, fsType string) (unmount func(), err error) {
	dev, err := setupLoopDevice(ctx, file)
	if err != nil {
		return nil, err
	}
	if err := syscall.Mount(dev, dir, fsType, syscall.MS_RDONLY, ""); err != nil {
		teardownLoopDevice(ctx, dev)
		return nil, fmt.Errorf("mounting the %s file system in %s: %w", fsType, file, err)
	}
	return func() {
		if err := syscall.Unmount(dir, 0); err != nil {
			slog.Warn("failed to unmount a partition copy of the image", "mountpoint", dir, "error", err)
		}
		teardownLoopDevice(context.WithoutCancel(ctx), dev)
	}, nil
}
