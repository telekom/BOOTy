//go:build linux

package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/telekom/BOOTy/pkg/health"
)

// ramdiskFallbackMiB is the tmpfs size when MemAvailable is unknown.
const ramdiskFallbackMiB = 4096

// The staging tmpfs: its mount point, the meminfo file that sizes it and the
// mount call; tests replace them.
var (
	ramdiskPath    = "/tmp/booty-ramdisk"
	ramdiskMemInfo = "/proc/meminfo"
	mountTmpfs     = syscall.Mount
)

// stagingLimit is the size of the staging tmpfs and the MemAvailable it was
// derived from (0: unknown).
type stagingLimit struct {
	tmpfsMiB, availableMiB int64
}

// newStagingLimit sizes the staging tmpfs at 3/4 of MemAvailable, so that a
// staged image that does not fit fails with ENOSPC instead of exhausting the
// RAM of the ramdisk, which has no swap.
func newStagingLimit() stagingLimit {
	_, available := health.MemInfoMiB(ramdiskMemInfo)
	if available <= 0 {
		return stagingLimit{tmpfsMiB: ramdiskFallbackMiB}
	}
	return stagingLimit{tmpfsMiB: max(available*3/4, 1), availableMiB: available}
}

// check turns a full staging tmpfs (ENOSPC) into ErrStagingFull, which
// stream-image does not retry: the same image does not fit the next time.
func (l stagingLimit) check(err error) error {
	if err == nil || !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	available := "unknown"
	if l.availableMiB > 0 {
		available = fmt.Sprintf("%d MiB", l.availableMiB)
	}
	return fmt.Errorf("%w (tmpfs %d MiB, MemAvailable %s); use a .raw.lz4 image or IMAGE_STREAM: %w",
		ErrStagingFull, l.tmpfsMiB, available, err)
}

func init() {
	convertQCOW2Hook = func(ctx context.Context, src io.Reader, sourceName, device string, opt StreamOpts) error {
		return ConvertQCOW2FromReader(ctx, src, sourceName, device, opt)
	}
}

// ConvertQCOW2 downloads a qcow2 image to a tmpfs ramdisk, converts it to raw
// in process, and streams the result to the target device.
//
// The flow is: download → tmpfs → qcow2 to raw → dd to device.
// The ramdisk is cleaned up after conversion.
func ConvertQCOW2(ctx context.Context, url, device string, opts ...StreamOpts) error {
	var opt StreamOpts
	if len(opts) > 0 {
		opt = opts[0]
	}
	opt, err := withDownloadChecksum(opt, url)
	if err != nil {
		return err
	}
	body, err := openSource(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	src := opt.download.verifyAtEOF(opt.download.source(body))
	return ConvertQCOW2FromReader(ctx, src, url, device, opt)
}

// ConvertQCOW2FromReader writes an already-open qcow2 stream to a tmpfs
// ramdisk, converts it to raw, and streams the result to the target device.
func ConvertQCOW2FromReader(ctx context.Context, src io.Reader, sourceName, device string, opts ...StreamOpts) error {
	slog.Info("qcow2 image detected, writing to ramdisk for conversion",
		"source", redactQCOW2SourceForLog(sourceName), "device", device)
	var opt StreamOpts
	if len(opts) > 0 {
		opt = opts[0]
	}

	limit, err := setupRamdisk()
	if err != nil {
		return fmt.Errorf("setting up ramdisk: %w", err)
	}
	defer cleanupRamdisk()

	qcow2Path := filepath.Join(ramdiskPath, "image.qcow2")
	rawPath := filepath.Join(ramdiskPath, "image.raw")

	if err := writeImageToFile(src, qcow2Path); err != nil {
		return limit.check(fmt.Errorf("writing qcow2 image: %w", err))
	}

	if err := checkQCOW2FitsDevice(qcow2Path, device); err != nil {
		return err
	}
	if err := convertQCOW2ToRaw(ctx, qcow2Path, rawPath); err != nil {
		return limit.check(fmt.Errorf("converting qcow2 to raw: %w", err))
	}

	// Remove qcow2 to free ramdisk space before streaming.
	_ = os.Remove(qcow2Path)

	if err := streamRawToDevice(rawPath, device, opt); err != nil {
		return fmt.Errorf("streaming raw image to device: %w", err)
	}

	return nil
}

func redactQCOW2SourceForLog(sourceName string) string {
	return RedactURL(sourceName)
}

// setupRamdisk creates and mounts a tmpfs at ramdiskPath, sized by
// newStagingLimit.
func setupRamdisk() (stagingLimit, error) {
	limit := newStagingLimit()
	if err := os.MkdirAll(ramdiskPath, 0o700); err != nil {
		return limit, fmt.Errorf("creating ramdisk dir: %w", err)
	}
	if err := mountTmpfs("tmpfs", ramdiskPath, "tmpfs", 0, fmt.Sprintf("size=%dm", limit.tmpfsMiB)); err != nil {
		return limit, fmt.Errorf("mounting tmpfs at %s: %w", ramdiskPath, err)
	}
	slog.Info("ramdisk mounted", "path", ramdiskPath, "size_mib", limit.tmpfsMiB, "mem_available_mib", limit.availableMiB)
	return limit, nil
}

// cleanupRamdisk unmounts and removes the tmpfs ramdisk. The unmount is lazy:
// losetup --detach returns before the kernel closes the file in it when
// another program, such as udev, has the loop device open.
func cleanupRamdisk() {
	if err := syscall.Unmount(ramdiskPath, syscall.MNT_DETACH); err != nil {
		slog.Warn("failed to unmount ramdisk", "error", err)
	}
	_ = os.RemoveAll(ramdiskPath)
}

// downloadToFile downloads a URL to a local file path. A non-nil download
// checksum is verified before the download counts as complete.
func downloadToFile(ctx context.Context, url, dest string, download *downloadChecksum) error {
	body, err := openSource(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	return writeImageToFile(download.verifyAtEOF(download.source(body)), dest)
}

func writeImageToFile(src io.Reader, dest string) error {
	f, err := os.Create(dest) //nolint:gosec // dest is a controlled ramdisk path
	if err != nil {
		return fmt.Errorf("creating file %s: %w", dest, err)
	}
	defer func() { _ = f.Close() }()

	counter := &WriteCounter{}
	stopProgress := startProgressTicker(counter)

	buf := make([]byte, imageCopyBufferSize)
	written, err := io.CopyBuffer(f, io.TeeReader(src, counter), buf)
	stopProgress()
	if err != nil {
		return fmt.Errorf("writing to file: %w", err)
	}
	fmt.Println()
	slog.Info("image written to ramdisk", "bytes", written)
	return nil
}

// convertQCOW2ToRaw converts the qcow2 image src to the raw file dst in
// process (qcow2raw.go), like `qemu-img convert -f qcow2 -O raw`.
func convertQCOW2ToRaw(ctx context.Context, src, dst string) error {
	slog.Info("converting qcow2 to raw", "src", src, "dst", dst)
	in, err := os.Open(src) //nolint:gosec // controlled ramdisk path
	if err != nil {
		return fmt.Errorf("open qcow2 image: %w", err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst) //nolint:gosec // controlled ramdisk path
	if err != nil {
		return fmt.Errorf("create raw image: %w", err)
	}
	if err := qcow2ToRaw(ctx, in, out); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("qcow2 to raw: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close raw image: %w", err)
	}
	slog.Info("qcow2 conversion complete")
	return nil
}

// checkQCOW2FitsDevice fails, before the conversion, when the virtual size
// of the qcow2 image is larger than the target device. A regular file as
// target (tests) has no fixed size and is not checked.
func checkQCOW2FitsDevice(qcow2Path, device string) error {
	fi, err := os.Stat(device)
	if err != nil || fi.Mode()&os.ModeDevice == 0 {
		return nil //nolint:nilerr // the write reports a missing device
	}
	src, err := os.Open(qcow2Path) //nolint:gosec // controlled ramdisk path
	if err != nil {
		return fmt.Errorf("open qcow2 image: %w", err)
	}
	defer func() { _ = src.Close() }()
	h, err := readQCOW2Header(src)
	if err != nil {
		return err
	}
	dev, err := os.Open(device) //nolint:gosec // device from config
	if err != nil {
		return fmt.Errorf("open target device %s: %w", device, err)
	}
	defer func() { _ = dev.Close() }()
	size, err := dev.Seek(0, io.SeekEnd)
	if err != nil {
		return fmt.Errorf("size of target device %s: %w", device, err)
	}
	if h.size > uint64(size) { //nolint:gosec // a size is not negative
		return fmt.Errorf("qcow2 virtual size %d bytes is larger than the target device %s (%d bytes)", h.size, device, size)
	}
	return nil
}

// qcow2Magic starts every qcow2 image ("QFI\xfb").
var qcow2Magic = []byte{0x51, 0x46, 0x49, 0xfb}

// qcow2HeaderLen covers the qcow2 v3 header fields up to
// incompatible_features.
const qcow2HeaderLen = 80

// qcow2IncompatExternalData is the incompatible feature bit for an external
// data file.
const qcow2IncompatExternalData = 1 << 2

// streamRawToDevice streams a raw image file to a block device.
func streamRawToDevice(rawPath, device string, opt StreamOpts) error {
	slog.Info("streaming raw image to device", "src", rawPath, "device", device)

	src, err := os.Open(rawPath) //nolint:gosec // controlled ramdisk path
	if err != nil {
		return fmt.Errorf("opening raw image: %w", err)
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(device, os.O_WRONLY, 0) //nolint:gosec // device from config
	if err != nil {
		return fmt.Errorf("opening device %s: %w", device, err)
	}
	defer func() { _ = dst.Close() }()

	counter := &WriteCounter{}
	stopProgress := startProgressTicker(counter)

	checksummed, h, err := wrapChecksum(src, opt)
	if err != nil {
		stopProgress()
		return err
	}

	buf := make([]byte, imageCopyBufferSize)
	written, err := io.CopyBuffer(dst, io.TeeReader(checksummed, counter), buf)
	stopProgress()
	if err != nil {
		slog.Error("qcow2 write failed: wiping partial image", "device", device, "error", err)
		wipeImageTarget(device)
		return fmt.Errorf("writing raw to device: %w", err)
	}

	if err := verifyChecksum(h, opt); err != nil {
		slog.Error("checksum mismatch: wiping partition table to prevent booting corrupt image",
			"device", device, "error", err)
		wipeImageTarget(device)
		return err
	}

	if err := syncImageTarget(dst, device); err != nil {
		slog.Error("qcow2 image sync failed: attempting to wipe partial image", "device", device, "error", err)
		wipeImageTarget(device)
		return err
	}

	fmt.Println()
	slog.Info("raw image written to device", "bytes", written)
	return nil
}
