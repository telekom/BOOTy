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

// errNoSignedLoader is the refusal of an A/B run with Secure Boot on that
// would leave a host the firmware does not start.
var errNoSignedLoader = errors.New("no signed boot loader for Secure Boot: an A/B installation needs " +
	"the shim and GRUB of Ubuntu or Debian (EFI/<vendor>/shim*.efi and grub*.efi) on the EFI system partition")

// hasSignedBootLoader is replaced by tests.
var hasSignedBootLoader = image.HasSignedBootLoader

// checkABSecureBoot runs before the first destructive step. The firmware
// refuses BOOTy's own removable loader with Secure Boot on, so a new A/B
// installation needs an image with a signed one. An upgrade cannot kexec
// into every kernel under lockdown, so it starts the new slot through the
// firmware; its ESP is checked before the slot is written
// (requireABSecureBootUpgrade).
func (o *Orchestrator) checkABSecureBoot(ctx context.Context) error {
	o.cfg.Provision.AB.FirmwareTrial = false // a standby run can reuse the config
	if !o.isABImageMode() {
		return nil
	}
	on, err := o.secureBootEnabled()
	unknown := errors.Is(err, fs.ErrNotExist) && efiVarsMissing()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the Secure Boot state: %w", err)
	}
	if unknown {
		o.log.Warn("the EFI variables are not available, the Secure Boot state is unknown")
		// An upgrade tries kexec: if the lockdown of Secure Boot refuses it,
		// the host powers off and the firmware starts the active slot.
		on = !o.cfg.Provision.AB.PreserveExisting
	}
	if !on && !o.cfg.Provision.SecureBoot.ReEnable {
		return nil
	}
	if o.cfg.Provision.AB.PreserveExisting {
		o.cfg.Provision.AB.FirmwareTrial = true
		return nil
	}
	o.signedLoaderRequired = true
	shim, grub, err := efiLoaderNames(runtime.GOARCH)
	if err != nil {
		return err
	}
	ok, err := hasSignedBootLoader(ctx, o.bestImageURL, managedEFIVendors[:], shim, grub)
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

// efiVarsMissing reports a UEFI host without any EFI variable: efivarfs is
// not mounted. Firmware without Secure Boot has other variables.
func efiVarsMissing() bool {
	if uefi, err := bootedViaUEFI(); err == nil && !uefi {
		return false
	}
	entries, _ := os.ReadDir(efiVarsPath)
	return len(entries) == 0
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

func (o *Orchestrator) stageABTrial(ctx context.Context) error {
	if !o.cfg.Provision.AB.FirmwareTrial {
		return nil
	}
	marker, err := o.activeSlotMarker(ctx)
	if err != nil {
		return err
	}
	return o.config.StageABTrial(o.rootPartition, marker)
}

// requireInstalledSignedLoader repeats the check of checkABSecureBoot on the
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

// StageABTrial prepares the firmware boot after an upgrade: GRUB starts the
// new slot once and the active slot, found by activeMarker, on every later
// boot. That is what the firmware does after an upgrade that used kexec.
func (c *Configurator) StageABTrial(rootDev, activeMarker string) error {
	vendor, err := signedLoaderVendor(c.rootDir, targetESP, runtime.GOARCH)
	if err != nil {
		return err
	}
	if vendor == "" {
		return errNoSignedLoader
	}
	trialMarker, err := c.writeGRUBMarker(rootDev)
	if err != nil {
		return err
	}
	// The flag is set last: when a write before it fails, each configuration
	// starts the active slot.
	if err := c.writeABTrialFlag("0"); err != nil {
		return err
	}
	for _, dir := range []string{vendor, "BOOT"} {
		cfg := filepath.Join(c.rootDir, targetESP, "EFI", dir, "grub.cfg")
		if err := writeESPFile(cfg, []byte(abTrialConfig(activeMarker, trialMarker))); err != nil {
			return fmt.Errorf("writing the GRUB configuration of the A/B trial: %w", err)
		}
	}
	if err := c.writeABTrialFlag("1"); err != nil {
		return err
	}
	slog.Info("the next firmware boot starts the new A/B slot once", "root", rootDev, "marker", trialMarker)
	return nil
}

func (c *Configurator) writeABTrialFlag(value string) error {
	env := append([]byte("# GRUB Environment Block\nbooty_trial="+value+"\n"), bytes.Repeat([]byte("#"), grubEnvSize)...)[:grubEnvSize]
	if err := writeESPFile(filepath.Join(c.rootDir, targetESP, abTrialEnv), env); err != nil {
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
