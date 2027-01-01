//go:build linux

package image

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// fatEntrySize is the size of a FAT directory entry; the first 11 bytes hold
// the 8.3 name in upper case, padded with spaces.
const fatEntrySize = 32

// ErrQCOW2BootLoader is the refusal of HasSignedBootLoader for qcow2.
var ErrQCOW2BootLoader = errors.New("cannot look for the boot loader in a qcow2 image, use a raw image (gzip, zstd or xz)")

// HasSignedBootLoader reports whether the EFI system partition of the image
// at url holds shim and GRUB of a distribution: a directory with one of the
// vendor names, and both loaders (file names like shimx64.efi). It reads the
// image up to the end of that partition and writes nothing, so it can run
// before a disk wipe. It fails for qcow2, whose partitions are not in order.
//
// ponytail: it looks for directory entries, not for paths. The installation
// checks the paths on the written partition again.
func HasSignedBootLoader(ctx context.Context, url string, vendors []string, loaders ...string) (bool, error) {
	src, cleanup, format, err := openAndDecompress(ctx, url, nil)
	if err != nil {
		return false, err
	}
	defer cleanup()
	if format == FormatQCOW2 {
		return false, ErrQCOW2BootLoader
	}
	return hasSignedBootLoader(ctx, src, vendors, loaders)
}

func hasSignedBootLoader(ctx context.Context, src io.Reader, vendors, loaders []string) (bool, error) {
	// The partition can be gigabytes into the image: report watchdog progress.
	counter := &WriteCounter{}
	defer startProgressTicker(counter)()
	src = io.TeeReader(src, counter)
	prefix, err := readStreamPrefix(src, streamABPrefixBytes)
	if err != nil {
		return false, err
	}
	parts, err := parseStreamPartitions(prefix)
	if errors.Is(err, errNoPartitionTable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	esp, ok := selectSourceBootPartition(parts)
	if !ok {
		return false, nil
	}
	src = io.MultiReader(bytes.NewReader(prefix), src)
	if _, err := copyReader(ctx, io.Discard, io.LimitReader(src, esp.Start*gptSectorSize)); err != nil {
		return false, fmt.Errorf("skipping to the EFI system partition of the image: %w", err)
	}

	missing := make(map[string]bool, len(loaders))
	for _, name := range loaders {
		missing[fatShortName(name)] = true
	}
	isVendor := make(map[string]bool, len(vendors))
	for _, name := range vendors {
		isVendor[fatShortName(name)] = true
	}
	vendorFound := false
	buf := make([]byte, 1<<20)
	for left := esp.Size * gptSectorSize; left > 0; {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("reading the EFI system partition of the image: %w", err)
		}
		chunk := buf[:min(left, int64(len(buf)))]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return false, fmt.Errorf("reading the EFI system partition of the image: %w", err)
		}
		left -= int64(len(chunk))
		for entry := range len(chunk) / fatEntrySize {
			name := string(chunk[entry*fatEntrySize:][:11])
			delete(missing, name)
			vendorFound = vendorFound || isVendor[name]
		}
		if vendorFound && len(missing) == 0 {
			return true, nil
		}
	}
	return false, nil
}

// fatShortName returns the 8.3 directory entry form of a short file name.
func fatShortName(name string) string {
	base, ext, _ := strings.Cut(strings.ToUpper(name), ".")
	return fmt.Sprintf("%-8s%-3s", base, ext)
}
