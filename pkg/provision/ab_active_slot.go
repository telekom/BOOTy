//go:build linux

package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/abslot"
	"github.com/telekom/BOOTy/pkg/disk"
)

// isGRUBHandoff reports whether BOOTy wrote a grub.cfg of the ESP. That is
// also true for an empty file and for one that is cut off at any point.
func isGRUBHandoff(text []byte) bool {
	start := bytes.Trim(text, "\x00 \n")
	for _, begin := range []string{abslot.HandoffConfig(""), "set booty_"} { // the second is from the trial of an earlier BOOTy
		if strings.HasPrefix(begin, string(start)) {
			return true
		}
	}
	return bytes.Contains(text, []byte("booty_"))
}

// pointFirmwareToActiveSlot makes the firmware start the active slot. It runs
// before an A/B upgrade erases the other slot. Until the new slot is confirmed
// (booty-ab-confirm), every firmware boot then starts the active slot, also
// after a power loss at any point.
//
// A host of an earlier BOOTy gets the grub.cfg of abslot.GRUBConfig here, in
// the order marker, environment file, grub.cfg: each needs the one before.
func (o *Orchestrator) pointFirmwareToActiveSlot(ctx context.Context) error {
	ab := o.cfg.Provision.AB.WithDefaults()
	if !ab.PreserveExisting || o.bootPartition == "" {
		return nil
	}
	loader, err := o.readABLoader(ctx)
	if err != nil {
		return err
	}
	if len(loader.configs) == 0 && !ab.FirmwareTrial {
		if ab.Confirm != "" {
			return &PermanentError{Err: fmt.Errorf("%w: the EFI system partition has no GRUB configuration of BOOTy", errNoABConfirm)}
		}
		o.log.Warn("no GRUB configuration of BOOTy on the EFI system partition, leaving the firmware boot path unchanged", "partition", o.bootPartition)
		return nil
	}
	if ab.Confirm != "" && loader.unusedGRUB != "" {
		return &PermanentError{Err: fmt.Errorf("%w: %s is from the image, but the ESP has no directory of its vendor with shim and GRUB, "+
			"so the service would not confirm the new slot; delete this file if EFI/BOOT has the loader of BOOTy (docs/ab-partitioning.md)", errNoABConfirm, loader.unusedGRUB)}
	}
	if err := o.requireSelectedSlot(ctx, loader); err != nil {
		return err
	}
	if loader.id == "" {
		if loader.id, err = newEFIFallbackHandoffID(); err != nil {
			return fmt.Errorf("creating the id of the A/B boot loader: %w", err)
		}
	}
	if err := o.addActiveSlotMarker(ctx, abslot.Marker(loader.id, ab.ActiveSlot)); err != nil {
		return err
	}
	if err := o.selectActiveSlot(ctx, loader); err != nil {
		return err
	}
	o.abLoaderID = loader.id
	o.log.Info("the firmware starts the active A/B slot", "slot", ab.ActiveSlot)
	return nil
}

// selectActiveSlot mounts the ESP writable only when something must change.
func (o *Orchestrator) selectActiveSlot(ctx context.Context, loader *abLoader) error {
	ab := o.cfg.Provision.AB.WithDefaults()
	want := abslot.Selection{Slot: ab.ActiveSlot}
	if loader.selection == want && !ab.FirmwareTrial && !loader.outdated() {
		return nil
	}
	return o.withWritablePartition(ctx, o.bootPartition, func(esp string) error {
		if loader.selection != want {
			if err := abslot.WriteSelection(esp, loader.id, want); err != nil {
				return fmt.Errorf("select the active A/B slot: %w", err)
			}
		}
		return installABLoaderConfig(esp, loader, ab.FirmwareTrial)
	})
}

func installABLoaderConfig(esp string, loader *abLoader, signed bool) error {
	text := abslot.GRUBConfig(loader.id)
	if signed {
		vendor, err := signedLoaderVendor(esp, "", runtime.GOARCH)
		if err != nil {
			return err
		}
		if vendor == "" {
			return &PermanentError{Err: errNoSignedLoader}
		}
		return installSignedLoader(esp, "", vendor, runtime.GOARCH, text)
	}
	for _, path := range slices.Sorted(maps.Keys(loader.configs)) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(esp, path)), 0o755); err != nil { //nolint:gosec // FAT has no permissions
			return fmt.Errorf("directory of %s on the EFI system partition: %w", path, err)
		}
		if err := replaceFile(filepath.Join(esp, path), []byte(text)); err != nil {
			return fmt.Errorf("write %s on the EFI system partition: %w", path, err)
		}
	}
	return nil
}

// abLoader is what selects the slot on the ESP of an installed host.
type abLoader struct {
	// configs are the grub.cfg files of BOOTy by their path on the ESP, the one
	// in EFI/BOOT and the one next to the shim and GRUB of a distribution. Any
	// other file is from a distribution and not used.
	configs map[string][]byte
	// id is the id of the installation, or "" for one of an earlier BOOTy.
	id string
	// selection is empty when the ESP has no valid one.
	selection abslot.Selection
	// foreign are the files of configs that are not from BOOTy, because an
	// update of the distribution replaced them.
	foreign [][]byte
	// unusedGRUB is the signed GRUB in EFI/BOOT of an ESP without the directory
	// of its vendor. booty-ab-confirm confirms no slot with it.
	unusedGRUB string
}

func (l *abLoader) outdated() bool {
	for _, text := range l.configs {
		if string(text) != abslot.GRUBConfig(l.id) {
			return true
		}
	}
	return false
}

// oldMarker is the marker file in the grub.cfg of an earlier BOOTy.
var oldMarker = regexp.MustCompile(`^` + abslot.MarkerPrefix + `[0-9a-f]+$`)

// modified reports whether a grub.cfg can start another slot than the selection
// says: anything but the generated text, or a cut-off start of it or of the one
// of an earlier BOOTy. A file that is only cut off starts nothing.
func (l *abLoader) modified() bool {
	for _, text := range l.configs {
		if !isGRUBHandoff(text) {
			continue // the one of a distribution, see requireSelectedSlot
		}
		got := strings.Trim(string(text), "\x00 \n")
		_, rest, _ := strings.Cut(got, "--file ")
		marker, _, _ := strings.Cut(rest, "\n")
		if !oldMarker.MatchString(marker) && !strings.HasPrefix(abslot.MarkerPrefix, marker) { //nolint:gocritic // a marker that is cut off
			marker = "" // could hold a second command
		}
		old := strings.TrimSpace(abslot.HandoffConfig(marker))
		if !strings.HasPrefix(abslot.GRUBConfig(l.id), got) && (got == old || !strings.HasPrefix(old, got)) {
			return true
		}
	}
	return false
}

func (o *Orchestrator) readABLoader(ctx context.Context) (*abLoader, error) {
	l := &abLoader{configs: map[string][]byte{}}
	err := o.withReadOnlyPartition(ctx, o.bootPartition, func(esp string) error {
		if err := l.readConfigs(esp); err != nil {
			return err
		}
		if len(l.configs) == 0 {
			return nil
		}
		if err := l.readReplacedConfigs(esp); err != nil {
			return err
		}
		if l.id == "" {
			return nil // an earlier BOOTy, which had no selection
		}
		var err error
		l.selection, err = abslot.ReadSelection(esp, l.id)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, abslot.ErrDamaged) {
			o.log.Warn("no valid slot selection on the EFI system partition, writing it again", "partition", o.bootPartition, "error", err)
			return nil
		}
		return err //nolint:wrapcheck // names the file
	})
	return l, err
}

// readConfigs reads the grub.cfg files that BOOTy wrote on the ESP.
func (l *abLoader) readConfigs(esp string) error {
	dirs, err := abslot.Files(filepath.Join(esp, "EFI"), "*")
	if err != nil {
		return fmt.Errorf("GRUB configurations: %w", err)
	}
	idPath := "" // the file with l.id
	for _, dir := range dirs {
		path := filepath.Join(dir, "grub.cfg")
		text, err := os.ReadFile(path) //nolint:gosec // below the read-only mounted ESP, which has no symlinks
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read GRUB configuration: %w", err)
		}
		if !isGRUBHandoff(text) {
			continue
		}
		rel, err := filepath.Rel(esp, path)
		if err != nil {
			return fmt.Errorf("path of %s: %w", path, err)
		}
		l.configs[rel] = text
		id := abslot.InstallationID(text)
		if l.id != "" && id != "" && id != l.id {
			return &PermanentError{Err: fmt.Errorf("%w: %s and %s on the EFI system partition are from two installations; "+
				"keep the one of this host and delete the other one (docs/ab-partitioning.md)", errABSlotNotActive, idPath, rel)}
		}
		if l.id == "" && id != "" {
			l.id, idPath = id, rel
		}
	}
	return nil
}

// distributionConfig is the grub.cfg that grub-install of Ubuntu and Debian
// writes on the ESP. Only with exactly these lines it is known what it starts.
var distributionConfig = regexp.MustCompile(`^search\.fs_uuid ([0-9a-fA-F-]+) root(?: [\w,./ -]*)?\n` +
	`set prefix=\(\$root\)'?/boot/grub'?\nconfigfile \$prefix/grub\.cfg\n*$`)

// readReplacedConfigs reads the grub.cfg files that the firmware path uses also
// when they are not from BOOTy: the one in EFI/BOOT, and the one next to the
// shim and GRUB of a distribution. The firmware can start these also on a host
// with the unsigned loader, after grub-install in the installed system.
func (l *abLoader) readReplacedConfigs(esp string) error {
	vendor, err := signedLoaderVendor(esp, "", runtime.GOARCH)
	if err != nil {
		return err
	}
	dirs := []string{"BOOT"}
	if vendor != "" {
		dirs = append(dirs, vendor)
	} else if l.unusedGRUB, err = signedGRUBInBoot(esp); err != nil {
		return err
	}
	for _, dir := range dirs {
		path := filepath.Join("EFI", dir, "grub.cfg")
		text, err := os.ReadFile(filepath.Join(esp, path)) //nolint:gosec // as in readConfigs
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("read the GRUB configuration in EFI/%s: %w", dir, err)
		}
		l.configs[path] = text // a missing file is written again
		if !isGRUBHandoff(text) {
			l.foreign = append(l.foreign, text)
		}
	}
	return nil
}

// signedGRUBInBoot returns the path of the GRUB of a distribution in EFI/BOOT,
// or "". The loader of BOOTy has another name.
func signedGRUBInBoot(esp string) (string, error) {
	_, grub, err := efiLoaderNames(runtime.GOARCH)
	if err != nil {
		return "", err
	}
	files, err := abslot.Files(filepath.Join(esp, "EFI", "BOOT"), grub)
	if err != nil || len(files) == 0 {
		return "", err //nolint:wrapcheck // names the directory
	}
	return filepath.Join("EFI", "BOOT", grub), nil
}

// requireSelectedSlot refuses an upgrade that could erase the slot in use. When
// one of the slots has AB_CONFIRM, the loader knows better than activeSlot which
// slot runs: activeSlot can be old, name a new slot that was never confirmed, or
// the host booted the medium of a finished upgrade again. Without AB_CONFIRM
// nothing changes the loader, so activeSlot counts.
func (o *Orchestrator) requireSelectedSlot(ctx context.Context, loader *abLoader) error {
	active := o.cfg.Provision.AB.WithDefaults().ActiveSlot
	started := ""
	if loader.id != "" { // an earlier BOOTy had no selection
		var err error
		if started, err = o.startedSlot(ctx, loader); err != nil {
			return err
		}
	}
	if len(loader.foreign) > 0 {
		// A distribution writes the file system UUID of the slot that runs.
		uuid, err := o.activeSlotUUID(ctx)
		if err != nil {
			return err
		}
		for _, text := range loader.foreign {
			if m := distributionConfig.FindSubmatch(text); m == nil || uuid == "" || string(m[1]) != uuid {
				started = "unknown, the distribution replaced a grub.cfg on the EFI system partition"
			}
		}
	}
	if loader.modified() {
		started = "unknown, a grub.cfg of BOOTy was changed"
	}
	if started == "" || started == active {
		return nil
	}
	confirms, err := o.hasABConfirm(ctx, loader.id)
	if err != nil || !confirms {
		return err
	}
	return &PermanentError{Err: fmt.Errorf("%w: started %q, activeSlot %q", errABSlotNotActive, started, active)}
}

// hasABConfirm reports whether a slot was installed with AB_CONFIRM.
func (o *Orchestrator) hasABConfirm(ctx context.Context, id string) (bool, error) {
	for _, slot := range []string{abslot.A, abslot.B} {
		_, confirms, err := o.readABSlot(ctx, id, slot)
		if err != nil && id == "" && !errors.Is(err, errSlotFiles) {
			// A failed upgrade of an earlier BOOTy can leave a slot that cannot be
			// mounted. One that can be mounted may be the slot in use.
			o.log.Warn("cannot read an A/B slot, assuming that it is without AB_CONFIRM", "slot", slot, "error", err)
			continue
		}
		if err != nil || confirms {
			return confirms, err
		}
	}
	return false, nil
}

// startedSlot returns the slot that abslot.GRUBConfig starts: the selected one,
// or the first one when that has no marker or none is selected. It returns ""
// when no slot has its marker.
func (o *Orchestrator) startedSlot(ctx context.Context, loader *abLoader) (string, error) {
	for _, slot := range []string{loader.selection.Slot, abslot.A, abslot.B} {
		if slot == "" {
			continue
		}
		complete, _, err := o.readABSlot(ctx, loader.id, slot)
		if err != nil {
			return "", err
		}
		if complete {
			return slot, nil
		}
	}
	return "", nil
}

// errSlotFiles is a read error in a slot that could be mounted.
var errSlotFiles = errors.New("cannot read the files of an A/B slot")

// readABSlot returns whether GRUB can start the slot, and whether it was
// installed with AB_CONFIRM. A slot that cannot be read is an error: GRUB may
// still start it. It cannot start a slot without a file system, which a failed
// upgrade leaves.
func (o *Orchestrator) readABSlot(ctx context.Context, id, slot string) (complete, confirms bool, err error) {
	device, err := abSlotPartitionDevice(o.targetDisk, slot)
	if err != nil {
		return false, false, err
	}
	fsType, err := o.probeTag(ctx, device, "TYPE")
	if err != nil || fsType == "" {
		return false, false, err
	}
	err = o.withReadOnlyPartition(ctx, device, func(root string) error {
		if complete, err = abslot.HasMarker(root, abslot.Marker(id, slot)); err != nil {
			return fmt.Errorf("%w: slot %s: %w", errSlotFiles, slot, err)
		}
		state, err := readABSlotStateFile(root)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: slot %s: %w", errSlotFiles, slot, err)
		}
		confirms = state["BOOTY_AB_CONFIRM"] != ""
		return nil
	})
	return complete, confirms, err
}

// errABSlotNotActive is the refusal of an upgrade that would erase the slot
// in use.
var errABSlotNotActive = errors.New("the boot loader starts, or may start, an A/B slot that is not activeSlot, so the upgrade could erase the slot in use")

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

// addActiveSlotMarker creates the marker in the active slot. It mounts the
// slot writable only when the marker is missing. It replaces a symlink and
// fails for a directory.
func (o *Orchestrator) addActiveSlotMarker(ctx context.Context, marker string) error {
	device, err := o.activeSlotDevice()
	if err != nil {
		return err
	}
	marked := false
	err = o.withReadOnlyPartition(ctx, device, func(root string) error {
		var err error
		marked, err = abslot.HasMarker(root, marker)
		return err //nolint:wrapcheck // names the file
	})
	if err != nil || marked {
		return err
	}
	return o.withWritablePartition(ctx, device, func(root string) error {
		return writeGRUBMarker(root, marker, device)
	})
}

// markABSlot writes the marker of the new slot after an upgrade. Until then
// GRUB does not start this slot, so it is the last change in it.
func (o *Orchestrator) markABSlot(_ context.Context) error {
	if !o.cfg.Provision.AB.PreserveExisting || o.abLoaderID == "" {
		return nil
	}
	slot, err := o.cfg.Provision.AB.ResolvedTargetSlot()
	if err != nil {
		return err //nolint:wrapcheck // names the value
	}
	return o.config.writeSlotMarker(o.abLoaderID, slot, o.rootPartition)
}

// writeSlotMarker writes the marker of slot into the target root and removes
// the ones that an image of another host can have.
func (c *Configurator) writeSlotMarker(id, slot, rootDev string) error {
	if err := removeGRUBMarkers(c.rootDir); err != nil {
		return err
	}
	return writeGRUBMarker(c.rootDir, abslot.Marker(id, slot), rootDev)
}

// removeImageMarkers removes the markers that the image brought from another
// slot. When the image was made from a slot of this host, GRUB would start the
// unfinished target slot instead of the active one. It runs directly after the
// image write and clears the slot when it fails.
func (o *Orchestrator) removeImageMarkers(ctx context.Context) error {
	if !o.cfg.Provision.AB.PreserveExisting {
		return nil
	}
	found := false
	err := o.withReadOnlyPartition(ctx, o.rootPartition, func(root string) error {
		markers, err := grubMarkers(root)
		found = len(markers) > 0
		return err
	})
	if err == nil && found {
		err = o.withWritablePartition(ctx, o.rootPartition, removeGRUBMarkers)
	}
	return o.clearFailedTarget(ctx, err)
}

func grubMarkers(root string) ([]string, error) {
	if err := ensureTargetParentWithinRoot(root, filepath.Join(root, filepath.Dir(abslot.MarkerPrefix))); err != nil {
		return nil, fmt.Errorf("GRUB marker directory: %w", err)
	}
	prefix := filepath.Join(root, abslot.MarkerPrefix)
	markers, err := abslot.Files(filepath.Dir(prefix), filepath.Base(prefix)+"*")
	if err != nil {
		return nil, fmt.Errorf("GRUB markers: %w", err)
	}
	return markers, nil
}

func removeGRUBMarkers(root string) error {
	markers, err := grubMarkers(root)
	if err != nil {
		return err
	}
	for _, path := range markers {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove the GRUB marker of the image: %w", err)
		}
	}
	return nil
}

// writeGRUBMarker writes the marker file below root. Its content is only for
// people.
func writeGRUBMarker(root, marker, device string) error {
	path := filepath.Join(root, marker)
	if err := ensureTargetParentWithinRoot(root, filepath.Dir(path)); err != nil {
		return fmt.Errorf("GRUB marker directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating the GRUB marker directory: %w", err)
	}
	if err := writeFileAtomic(path, []byte(device+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing the GRUB marker: %w", err)
	}
	return nil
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
