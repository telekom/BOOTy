//go:build linux

package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/image"
)

const (
	// targetESP is the mountpoint of the ESP in the target root.
	targetESP = "/boot/efi"
	// abTrialEnv is the GRUB environment block on the ESP that starts a new
	// slot once.
	abTrialEnv = "/EFI/BOOT/booty-ab.env"
	// grubEnvSize is the fixed size of a GRUB environment block.
	grubEnvSize = 1024
)

// errNoSignedLoader is the refusal of a run with Secure Boot on that would
// leave a host the firmware does not start.
var errNoSignedLoader = errors.New("no signed boot loader for Secure Boot: an A/B or PARTITION_LAYOUT installation needs " +
	"the shim and GRUB of Ubuntu or Debian (EFI/<vendor>/shim*.efi and grub*.efi) on the EFI system partition")

// errESPTooSmall is the refusal of an installation whose new EFI system
// partition cannot hold the one of the image.
var errESPTooSmall = errors.New("the EFI system partition of the image does not fit into the new one (AB_BOOT_SIZE_MB or sizeMB in PARTITION_LAYOUT)")

// hasSignedBootLoader reports whether the EFI system partition of the image
// has the shim and GRUB of a distribution. Tests replace it.
var hasSignedBootLoader = func(ctx context.Context, url string) (bool, error) {
	vendor := ""
	err := image.InspectBootPartition(ctx, url, func(esp string) (err error) {
		vendor, err = signedLoaderVendor(esp, "", runtime.GOARCH)
		return err
	})
	return vendor != "", err //nolint:wrapcheck // the caller names the step
}

// inspectImagePartitions is replaced by tests.
var inspectImagePartitions = image.InspectPartitions

// checkSecureBootLoader runs before the first destructive step. The firmware
// refuses BOOTy's own removable loader with Secure Boot on, so a new A/B or
// PARTITION_LAYOUT installation needs an image with a signed one. An upgrade
// cannot kexec into every kernel under lockdown, so it starts the new slot
// through the firmware and needs a signed loader on the ESP of the host.
func (o *Orchestrator) checkSecureBootLoader(ctx context.Context) error {
	o.cfg.Provision.AB.FirmwareTrial = false // a standby run can reuse the config
	d := o.cfg.Provision.Disk
	if !o.isABImageMode() && (o.encryptionEnabled() || d.PartitionLayout == nil && d.PartitionLayoutImagePath == "") {
		return nil // the image brings its own ESP, or encryption installs a UKI
	}
	on, err := o.assumeSecureBoot()
	if err != nil {
		return err
	}
	if !on && !o.cfg.Provision.SecureBoot.ReEnable {
		return nil
	}
	if o.cfg.Provision.AB.PreserveExisting {
		o.cfg.Provision.AB.FirmwareTrial = true
		return o.checkUpgradeESP(ctx)
	}
	o.signedLoaderRequired = true
	if err := o.checkLayoutESP(); err != nil {
		return err
	}
	ok, err := hasSignedBootLoader(ctx, o.bestImageURL)
	if err != nil {
		err = classifyImageStreamError(o.bestImageURL, err)
		if errors.Is(err, image.ErrQCOW2BootLoader) {
			err = &PermanentError{Err: err}
		}
		return fmt.Errorf("looking for a signed boot loader in the image before the disk wipe: %w", err)
	}
	if !ok {
		return &PermanentError{Err: fmt.Errorf("image %s: %w", image.RedactURL(o.bestImageURL), errNoSignedLoader)}
	}
	return nil
}

// checkLayoutESP refuses a PARTITION_LAYOUT that cannot take the ESP of the
// image.
func (o *Orchestrator) checkLayoutESP() error {
	layout := o.cfg.Provision.Disk.PartitionLayout
	switch {
	case o.isABImageMode():
		return nil
	case layout == nil: // known only after the first write of the image
		return &PermanentError{Err: fmt.Errorf("PARTITION_LAYOUT_IMAGE_PATH is not supported with Secure Boot: %w", errNoSignedLoader)}
	case layoutESP(layout) == -1:
		return &PermanentError{Err: fmt.Errorf("the partition layout has no vfat partition for /boot/efi: %w", errNoSignedLoader)}
	}
	return nil
}

// checkBootLoaderImage is check-secureboot-loader.
func (o *Orchestrator) checkBootLoaderImage(ctx context.Context) error {
	if o.shouldPreserveABBootEntries() {
		// checkSecureBootLoader can end a pending trial boot on the ESP of the
		// host. An image that is refused must not do that.
		if err := o.checkImagePartitions(ctx); err != nil {
			return err
		}
		return o.checkSecureBootLoader(ctx)
	}
	if err := o.checkSecureBootLoader(ctx); err != nil {
		return err
	}
	return o.checkImagePartitions(ctx)
}

// checkImagePartitions fails before the wipe when the root and the ESP of the
// image are not enough to boot, or when the new ESP is too small for the copy.
func (o *Orchestrator) checkImagePartitions(ctx context.Context) error {
	d := o.cfg.Provision.Disk
	if !o.isABImageMode() && d.PartitionLayout == nil && d.PartitionLayoutImagePath == "" {
		return nil // the whole image is written
	}
	parts, err := inspectImagePartitions(ctx, o.bestImageURL)
	if err != nil {
		return fmt.Errorf("reading the partition table of the image before the disk wipe: %w", classifyImageStreamError(o.bestImageURL, err))
	}
	if parts.SeparateBoot {
		return &PermanentError{Err: fmt.Errorf("image %s: %w", image.RedactURL(o.bestImageURL), image.ErrSeparateBoot)}
	}
	sizeMB := 0 // no copy, or the partition gets the rest of the disk
	switch {
	case o.isABImageMode():
		if !o.cfg.Provision.AB.PreserveExisting { // an upgrade keeps the ESP
			sizeMB = o.cfg.Provision.AB.WithDefaults().BootSizeMB
		}
	case o.signedLoaderRequired:
		sizeMB = d.PartitionLayout.Partitions[layoutESP(d.PartitionLayout)].SizeMB
	}
	if have := int64(sizeMB) << 20; have > 0 && parts.EFISize > have {
		return &PermanentError{Err: fmt.Errorf("%w: image %s has %d bytes, the partition for /boot/efi %d (%d MiB)",
			errESPTooSmall, image.RedactURL(o.bestImageURL), parts.EFISize, have, sizeMB)}
	}
	return nil
}

// layoutESP returns the index of the vfat partition for /boot/efi, or -1.
func layoutESP(layout *config.PartitionLayout) int {
	return slices.IndexFunc(layout.Partitions, func(p config.Partition) bool {
		return p.Mountpoint == "/boot/efi" && strings.EqualFold(strings.TrimSpace(p.Filesystem), "vfat")
	})
}

// assumeSecureBoot reports whether Secure Boot is on. For an installation it
// also returns true when the state is unknown.
func (o *Orchestrator) assumeSecureBoot() (bool, error) {
	on, err := o.secureBootEnabled()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("read the Secure Boot state: %w", err)
	}
	if err != nil && efiVarsMissing() {
		o.log.Warn("the EFI variables are not available, the Secure Boot state is unknown")
		// An upgrade tries kexec: if the lockdown of Secure Boot refuses it,
		// the host powers off and the firmware starts the active slot.
		return !o.cfg.Provision.AB.PreserveExisting, nil
	}
	return on, nil
}

// efiVarsMissing reports a UEFI host without any EFI variable: efivarfs is
// not mounted. Firmware without Secure Boot has other variables.
func efiVarsMissing() bool {
	if uefi, err := bootedViaUEFI(); err == nil && !uefi {
		return false
	}
	entries, _ := os.ReadDir(efiVarsPath)
	return len(entries) == 0
}

// checkUpgradeESP checks the ESP of the host before stop-raid, which can
// clear RAID superblocks. The later steps find the disk again. It also
// disables the trial: a resumed run changes the new slot again after
// stage-ab-trial, and until that step runs again no boot may start the slot.
func (o *Orchestrator) checkUpgradeESP(ctx context.Context) error {
	// The generated layout names the disk, and detect-disk would take it as
	// the configured one.
	layout := o.cfg.Provision.Disk.PartitionLayout
	defer func() { o.cfg.Provision.Disk.PartitionLayout = layout }()
	if err := o.detectDisk(ctx); err != nil {
		return WithCode("detect-disk", err)
	}
	if err := o.ensureABPartitionLayout(); err != nil {
		return err
	}
	if err := o.parsePartitionsFromLayout(ctx); err != nil {
		return err
	}
	if err := o.requireABSecureBootUpgrade(ctx); err != nil {
		return err
	}
	return o.disableABTrial(ctx)
}

// requireABSecureBootUpgrade fails before an upgrade changes the host when
// the firmware could not start a slot.
func (o *Orchestrator) requireABSecureBootUpgrade(ctx context.Context) error {
	if !o.cfg.Provision.AB.FirmwareTrial {
		return nil
	}
	if o.bootPartition == "" {
		return &PermanentError{Err: errNoSignedLoader}
	}
	err := o.withReadOnlyPartition(ctx, o.bootPartition, func(esp string) error {
		vendor, err := signedLoaderVendor(esp, "", runtime.GOARCH)
		if err == nil && vendor == "" {
			err = &PermanentError{Err: errNoSignedLoader}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("existing EFI system partition %s: %w", o.bootPartition, err)
	}
	return nil
}

// installActiveSlotLoader is pointFirmwareToActiveSlot for an upgrade with
// Secure Boot on: the active slot as the only entry also disables the flag
// of an earlier trial. An ESP with the unsigned loader of an earlier BOOTy
// gets the signed one.
func (o *Orchestrator) installActiveSlotLoader(ctx context.Context) error {
	marker, err := o.activeSlotMarker(ctx)
	if err != nil {
		return err
	}
	return o.withWritablePartition(ctx, o.bootPartition, func(esp string) error {
		vendor, err := signedLoaderVendor(esp, "", runtime.GOARCH)
		if err != nil {
			return err
		}
		if vendor == "" {
			return &PermanentError{Err: errNoSignedLoader}
		}
		return installSignedLoader(esp, "", vendor, runtime.GOARCH, grubHandoffConfig(marker))
	})
}

// stageABTrial runs after teardown-chroot: GRUB does not replay a journal, so
// the new slot must be unmounted before the flag is set.
func (o *Orchestrator) stageABTrial(ctx context.Context) error {
	if !o.cfg.Provision.AB.FirmwareTrial {
		return nil
	}
	activeMarker, err := o.activeSlotMarker(ctx)
	if err != nil {
		return err
	}
	trialMarker := ""
	err = o.withWritablePartition(ctx, o.rootPartition, func(root string) (err error) {
		trialMarker, err = writeGRUBMarker(root, o.rootPartition)
		return err
	})
	if err != nil {
		return err
	}
	err = o.withWritablePartition(ctx, o.bootPartition, func(esp string) error {
		return writeABTrial(esp, activeMarker, trialMarker)
	})
	if err != nil {
		// The flag can be set already, for example when the unmount failed.
		return errors.Join(err, o.disableABTrial(context.WithoutCancel(ctx)))
	}
	return nil
}

// disableABTrial clears the trial flag, if the ESP has one.
func (o *Orchestrator) disableABTrial(ctx context.Context) error {
	return o.withWritablePartition(ctx, o.bootPartition, func(esp string) error {
		if _, err := os.Stat(filepath.Join(esp, abTrialEnv)); os.IsNotExist(err) {
			return nil
		}
		return writeABTrialFlag(esp, "0")
	})
}

// requireInstalledSignedLoader repeats the check of checkSecureBootLoader on the
// ESP that stream-image wrote.
func (o *Orchestrator) requireInstalledSignedLoader() error {
	if !o.signedLoaderRequired {
		return nil
	}
	vendor, err := signedLoaderVendor(o.config.rootDir, targetESP, runtime.GOARCH)
	if err == nil && vendor == "" {
		err = &PermanentError{Err: errNoSignedLoader}
	}
	return err
}

// writeABTrial prepares the firmware boot after an upgrade: GRUB starts the
// new slot once and the active slot, found by activeMarker, on every later
// boot. That is what the firmware does after an upgrade that used kexec.
func writeABTrial(esp, activeMarker, trialMarker string) error {
	vendor, err := signedLoaderVendor(esp, "", runtime.GOARCH)
	if err != nil {
		return err
	}
	if vendor == "" {
		return errNoSignedLoader
	}
	// The flag is set last: when a write before it fails, each configuration
	// starts the active slot.
	if err := writeABTrialFlag(esp, "0"); err != nil {
		return err
	}
	for _, dir := range []string{vendor, "BOOT"} {
		cfg := filepath.Join(esp, "EFI", dir, "grub.cfg")
		if err := writeESPFile(cfg, []byte(abTrialConfig(activeMarker, trialMarker))); err != nil {
			return fmt.Errorf("writing the GRUB configuration of the A/B trial: %w", err)
		}
	}
	if err := writeABTrialFlag(esp, "1"); err != nil {
		return err
	}
	slog.Info("the next firmware boot starts the new A/B slot once", "marker", trialMarker)
	return nil
}

func writeABTrialFlag(esp, value string) error {
	env := append([]byte("# GRUB Environment Block\nbooty_trial="+value+"\n"), bytes.Repeat([]byte("#"), grubEnvSize)...)[:grubEnvSize]
	if err := writeESPFile(filepath.Join(esp, abTrialEnv), env); err != nil {
		return fmt.Errorf("writing the A/B trial flag: %w", err)
	}
	return nil
}

// signedLoaderVendor returns the directory below EFI/ that holds the shim and
// GRUB of a distribution, or "" when there is none. The ESP is esp below
// root. The signed GRUB has this directory as its prefix, but the one of
// Ubuntu 24.04 prefers the grub.cfg next to it (EFI/BOOT), so both get the
// same configuration.
func signedLoaderVendor(root, esp, arch string) (string, error) {
	shim, grub, err := efiLoaderNames(arch)
	if err != nil {
		return "", err
	}
vendors:
	for _, vendor := range managedEFIVendors {
		for _, name := range []string{shim, grub} {
			err := statEFILoader(root, filepath.Join(root, esp, "EFI", vendor, name))
			if os.IsNotExist(err) {
				continue vendors
			}
			if err != nil {
				return "", fmt.Errorf("signed EFI loader: %w", err)
			}
		}
		return vendor, nil
	}
	return "", nil
}

// installSignedLoader starts the shim and GRUB of vendor from the removable
// path, with grubCfg as configuration.
func installSignedLoader(root, esp, vendor, arch, grubCfg string) error {
	shim, grub, err := efiLoaderNames(arch)
	if err != nil {
		return err
	}
	removable, err := efiRemovableLoaderName(arch)
	if err != nil {
		return err
	}
	efiDir := filepath.Join(root, esp, "EFI")
	vendorDir, bootDir := filepath.Join(efiDir, vendor), filepath.Join(efiDir, "BOOT")
	if err := ensureTargetParentWithinRoot(root, bootDir); err != nil {
		return fmt.Errorf("EFI fallback directory: %w", err)
	}
	if err := os.MkdirAll(bootDir, 0o755); err != nil {
		return fmt.Errorf("creating EFI fallback directory: %w", err)
	}
	// shim last: until then the loader that is there keeps working.
	for _, f := range []struct{ src, dst string }{
		{"", filepath.Join(vendorDir, "grub.cfg")},
		{"", filepath.Join(bootDir, "grub.cfg")},
		{filepath.Join(vendorDir, grub), filepath.Join(bootDir, grub)},
		{filepath.Join(vendorDir, shim), filepath.Join(bootDir, removable)},
	} {
		data := []byte(grubCfg)
		if f.src != "" {
			if data, err = os.ReadFile(f.src); err != nil {
				return fmt.Errorf("read signed EFI loader: %w", err)
			}
		}
		if err := replaceFile(f.dst, data); err != nil {
			return fmt.Errorf("write %s: %w", f.dst, err)
		}
	}
	// shim starts fbx64.efi instead of GRUB when it is there. It writes NVRAM
	// boot entries, which A/B does not use, and resets hosts with a TPM.
	fallback := map[string]string{"amd64": "fbx64.efi", "arm64": "fbaa64.efi"}[arch]
	if err := os.Remove(filepath.Join(bootDir, fallback)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the shim fallback application: %w", err)
	}
	slog.Info("installed the signed boot loader of the image", "vendor", vendor, "loader", filepath.Join(bootDir, removable))
	return nil
}

// replaceFile writes path unless it already has this content: on FAT a power
// loss during the rename can damage a loader that works.
func replaceFile(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) { //nolint:gosec // on the ESP, which has no symlinks
		return nil
	}
	return writeESPFile(path, data)
}

// abTrialConfig is the grub.cfg on the ESP that starts the slot with
// trialMarker while booty_trial is 1 in abTrialEnv, and only after GRUB could
// clear the flag. Otherwise it starts the slot with marker. $root is the ESP
// when the signed GRUB reads the configuration.
func abTrialConfig(marker, trialMarker string) string {
	return `set booty_env=($root)` + abTrialEnv + `
set booty_trial=
load_env -f $booty_env booty_trial
if [ "$booty_trial" = "1" ]; then
  set booty_trial=0
  if save_env -f $booty_env booty_trial; then
    search --no-floppy --set=booty_root --file ` + trialMarker + `
  fi
fi
if [ -n "$booty_root" ]; then
  set prefix=($booty_root)/boot/grub
  configfile ($booty_root)/boot/grub/grub.cfg
fi
` + grubHandoffConfig(marker)
}
