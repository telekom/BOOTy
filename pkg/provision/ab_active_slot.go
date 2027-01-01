//go:build linux

package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/telekom/BOOTy/pkg/disk"
)

// grubMarkerPrefix is the path of the marker files by which GRUB finds a root
// slot; the rest of the name is a random ID.
const grubMarkerPrefix = "/etc/booty/grub-target-"

var grubMarkerName = regexp.MustCompile(`^grub-target-[0-9a-f]+$`)

// grubHandoffConfig is the grub.cfg on the ESP that starts the root slot
// with the marker file.
func grubHandoffConfig(marker string) string {
	return "search --no-floppy --set=booty_root --file " + marker + "\n" +
		"set prefix=($booty_root)/boot/grub\n" + grubHandoffTail
}

// isGRUBHandoff reports whether BOOTy wrote a grub.cfg of the ESP. That is
// also true for an empty file and for one that is cut off at any point.
func isGRUBHandoff(text []byte) bool {
	start := bytes.Trim(text, "\x00 \n")
	return bytes.Contains(text, []byte("booty_root")) ||
		bytes.HasPrefix([]byte(grubHandoffConfig("")), start) ||
		bytes.HasPrefix([]byte(abTrialConfig("", "")), start)
}

// grubHandoffTail ends every grub.cfg of BOOTy. A file without it was not
// written completely.
const grubHandoffTail = "configfile ($booty_root)/boot/grub/grub.cfg\n"

var grubMarkerPath = regexp.MustCompile(grubMarkerPrefix + `[0-9a-f]+\b`)

// pointFirmwareToActiveSlot makes the firmware start the active slot. It runs
// before an A/B upgrade erases the other slot, because the ESP can still name
// that one: an upgrade starts the new slot with kexec and leaves the ESP as
// it is. A power loss at any later point then boots the active slot. It also
// repairs a host whose ESP names a marker that an earlier upgrade erased.
//
// It gives the active slot the marker that the ESP names, because FAT has no
// journal and a power loss while grub.cfg is replaced could leave a host that
// does not boot. Until the erase both slots can have the marker, and GRUB then
// starts either of them; both are still complete.
func (o *Orchestrator) pointFirmwareToActiveSlot(ctx context.Context) error {
	if !o.cfg.Provision.AB.PreserveExisting || o.bootPartition == "" {
		return nil
	}
	if o.cfg.Provision.AB.FirmwareTrial {
		return o.installActiveSlotLoader(ctx)
	}
	configs, err := o.grubHandoffConfigs(ctx)
	if err != nil {
		return err
	}
	if len(configs) == 0 {
		o.log.Warn("no GRUB configuration of BOOTy on the EFI system partition, leaving the firmware boot path unchanged", "partition", o.bootPartition)
		return nil
	}
	var markers, damaged []string
	for path, text := range configs {
		named := grubMarkerPath.FindAllString(string(text), -1)
		if len(named) == 0 || !bytes.HasSuffix(text, []byte(grubHandoffTail)) {
			damaged = append(damaged, path)
			continue
		}
		markers = append(markers, named...)
	}
	if len(markers) == 0 {
		marker, err := o.activeSlotMarker(ctx)
		if err != nil {
			return err
		}
		markers = []string{marker}
	} else if err := o.addActiveSlotMarkers(ctx, markers); err != nil {
		return err
	}
	if err := o.repairGRUBHandoffs(ctx, damaged, markers[0]); err != nil {
		return err
	}
	o.log.Info("the firmware starts the active A/B slot", "marker", markers[0])
	return nil
}

// repairGRUBHandoffs writes the given files on the ESP again.
func (o *Orchestrator) repairGRUBHandoffs(ctx context.Context, paths []string, marker string) error {
	if len(paths) == 0 {
		return nil // does not mount the ESP writable
	}
	slices.Sort(paths)
	return o.withWritablePartition(ctx, o.bootPartition, func(esp string) error {
		for _, path := range paths {
			if err := writeESPFile(filepath.Join(esp, path), []byte(grubHandoffConfig(marker))); err != nil {
				return fmt.Errorf("write %s on the EFI system partition: %w", path, err)
			}
		}
		return nil
	})
}

// writeESPFile replaces a file on the ESP. The sync after the rename writes
// the directory entry of the new name, which FAT keeps with the file.
func writeESPFile(path string, data []byte) error {
	if err := writeFileAtomic(path, data, 0o644); err != nil {
		return err
	}
	f, err := os.Open(path) //nolint:gosec // on the ESP, which has no symlinks
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return nil
}

// grubHandoffConfigs returns the files on the ESP that select a slot by its
// marker, by their path on the ESP. Any other file is from a distribution.
func (o *Orchestrator) grubHandoffConfigs(ctx context.Context) (map[string][]byte, error) {
	configs := map[string][]byte{}
	err := o.withReadOnlyPartition(ctx, o.bootPartition, func(esp string) error {
		paths, err := filepath.Glob(filepath.Join(esp, "EFI", "*", "grub.cfg"))
		if err != nil {
			return fmt.Errorf("list GRUB configurations: %w", err)
		}
		for _, path := range paths {
			text, err := os.ReadFile(path) //nolint:gosec // below the read-only mounted ESP, which has no symlinks
			if err != nil {
				return fmt.Errorf("read GRUB configuration: %w", err)
			}
			if isGRUBHandoff(text) {
				rel, err := filepath.Rel(esp, path)
				if err != nil {
					return fmt.Errorf("path of %s: %w", path, err)
				}
				configs[rel] = text
			}
		}
		return nil
	})
	return configs, err
}

// activeSlotMarker returns a marker of the active slot and creates one if it
// has none. Each marker name is random, so any of several selects the slot.
func (o *Orchestrator) activeSlotMarker(ctx context.Context) (string, error) {
	device, err := o.activeSlotDevice()
	if err != nil {
		return "", err
	}
	marker := ""
	err = o.withReadOnlyPartition(ctx, device, func(root string) error {
		paths, err := filepath.Glob(filepath.Join(root, grubMarkerPrefix+"*"))
		for _, path := range paths {
			if name := filepath.Base(path); grubMarkerName.MatchString(name) && isRegularFile(path) {
				marker = filepath.Join(filepath.Dir(grubMarkerPrefix), name)
			}
		}
		return err //nolint:wrapcheck // only for a malformed pattern
	})
	if err != nil || marker != "" {
		return marker, err
	}
	id, err := newEFIFallbackHandoffID()
	if err != nil {
		return "", fmt.Errorf("creating GRUB marker id: %w", err)
	}
	marker = grubMarkerPrefix + id
	return marker, o.addActiveSlotMarkers(ctx, []string{marker})
}

// isRegularFile is false for a symlink, which GRUB may not be able to open.
func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// addActiveSlotMarkers creates the markers that the active slot lacks. It
// mounts the slot writable only when one is missing. It replaces a symlink
// and fails for a directory.
func (o *Orchestrator) addActiveSlotMarkers(ctx context.Context, markers []string) error {
	device, err := o.activeSlotDevice()
	if err != nil {
		return err
	}
	var missing []string
	err = o.withReadOnlyPartition(ctx, device, func(root string) error {
		for _, marker := range markers {
			if !isRegularFile(filepath.Join(root, marker)) {
				missing = append(missing, marker)
			}
		}
		return nil
	})
	if err != nil || len(missing) == 0 {
		return err
	}
	return o.withWritablePartition(ctx, device, func(root string) error {
		for _, marker := range missing {
			path := filepath.Join(root, marker)
			if err := ensureTargetParentWithinRoot(root, filepath.Dir(path)); err != nil {
				return err
			}
			if err := writeFileAtomic(path, []byte(device+"\n"), 0o644); err != nil {
				return fmt.Errorf("writing GRUB marker into the active A/B slot: %w", err)
			}
		}
		return nil
	})
}

func (o *Orchestrator) activeSlotDevice() (string, error) {
	return abSlotPartitionDevice(o.targetDisk, o.cfg.Provision.AB.WithDefaults().ActiveSlot)
}

func (o *Orchestrator) withReadOnlyPartition(ctx context.Context, device string, f func(dir string) error) error {
	dir, err := os.MkdirTemp("", "booty-ab-*")
	if err != nil {
		return fmt.Errorf("creating mountpoint for %s: %w", device, err)
	}
	defer func() { _ = os.Remove(dir) }()
	if err := mountReadOnlyPart(ctx, o.disk, device, dir); err != nil {
		return fmt.Errorf("mounting %s read-only: %w", device, err)
	}
	defer func() {
		if err := unmountPart(o.disk, dir); err != nil {
			o.log.Warn("failed to unmount read-only partition", "device", device, "mountpoint", dir, "error", err)
		}
	}()
	return f(dir)
}

// withWritablePartition fails when the unmount fails: until then the changes
// may not be on the disk.
func (o *Orchestrator) withWritablePartition(ctx context.Context, device string, f func(dir string) error) error {
	dir, err := os.MkdirTemp("", "booty-ab-*")
	if err != nil {
		return fmt.Errorf("creating mountpoint for %s: %w", device, err)
	}
	defer func() { _ = os.Remove(dir) }()
	if err := mountWritablePart(ctx, o.disk, device, dir); err != nil {
		return fmt.Errorf("mounting %s: %w", device, err)
	}
	return errors.Join(f(dir), unmountPart(o.disk, dir))
}

// Tests replace the mounts.
var (
	mountWritablePart = func(ctx context.Context, mgr *disk.Manager, device, dir string) error {
		return mgr.MountPartition(ctx, device, dir)
	}
	unmountPart = func(mgr *disk.Manager, dir string) error { return mgr.Unmount(dir) }
)
