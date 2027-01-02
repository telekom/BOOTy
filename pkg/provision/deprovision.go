//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
	"github.com/telekom/BOOTy/pkg/oob"
	"github.com/telekom/BOOTy/pkg/watchdog"
)

// Deprovision runs the deprovisioning pipeline.
// Mode "soft-deprovision" (or "soft") renames grub.cfg to make the system unbootable.
// Mode "deprovision" or "hard" (default) wipes all disks and removes EFI boot entries.
// Mode "decommission" removes all EFI boot entries on a best-effort basis and
// wipes all disks. It tries every disk; a disk that was not wiped fails the run.
func (o *Orchestrator) Deprovision(ctx context.Context) error {
	defer watchdog.Idle()
	mode := o.cfg.Mode
	if mode == "" {
		mode = "hard"
	}
	o.cfg.Mode = mode
	o.log.Info("starting deprovisioning", "mode", mode)

	steps := o.deprovisionSteps(mode)
	defer o.flushTelemetry(context.Background())
	tracker := o.collector.Steps()

	for i, step := range steps {
		watchdog.Step(step.Name)
		o.log.Info("deprovisioning step", "step", step.Name, "index", i+1, "total", len(steps))
		tracker.StartStep(step.Name)
		err := WithCode(step.Name, step.Fn(ctx))
		tracker.EndStep(step.Name, err)
		if err != nil {
			msg := stepFailureMessage(step.Name, err)
			o.log.Error("deprovisioning step failed", "step", step.Name, "error", err)
			oob.Fail(step.Name, CodeOf(err))
			DumpDebugState(step.Name)
			if reportErr := o.provider.ReportStatus(ctx, config.StatusError, msg); reportErr != nil {
				o.log.Error("failed to report error status", "error", reportErr)
			}
			return fmt.Errorf("deprovision step %s: %w", step.Name, err)
		}
	}
	oob.Done()
	return nil
}

func (o *Orchestrator) deprovisionSteps(mode string) []Step {
	steps := []Step{
		{"report-init", o.reportInit},
		{"copy-provisioner-files", o.copyProvisionerFiles},
		{"configure-dns", o.configureDNS},
	}

	switch mode {
	case "soft", "soft-deprovision":
		steps = append(steps, Step{"soft-deprovision", o.softDeprovision})
	case "decommission":
		steps = append(steps,
			// Before the wipe, so the installed OS usually does not boot
			// again when the wipe of a disk fails the run. The firmware can
			// still find a loader at the removable media path of the ESP.
			Step{"mount-efivarfs", o.mountEFIVarsBestEffort},
			Step{"remove-all-efi-entries", o.removeAllEFIBootEntries},
			Step{"crypto-erase", o.cryptoErase},
			Step{"decommission-wipe", o.decommissionWipe},
		)
	default:
		steps = append(steps,
			// The EFI entry steps run before the wipe: when the EFI
			// variables are unavailable, the run fails before it destroys
			// anything (the legacy script removed them after the wipe).
			Step{"mount-efivarfs", o.mountEFIVars},
			Step{"remove-efi-entries", o.removeEFIBootEntries},
			Step{"select-deprovision-disk", o.selectDeprovisionDisk},
			Step{"disable-lvm", o.disableLVM},
			Step{"stop-raid", o.stopRAIDForDeprovision},
			Step{"crypto-erase", o.cryptoErase},
			Step{"wipe-disks", o.wipeOrSecureEraseDisks},
		)
	}
	return append(steps, Step{"report-success", o.reportDeprovisionSuccess})
}

// cryptoErase destroys the LUKS2 headers on the disks that the wipe after it
// clears: the target disk and its mirror companion, or every disk not in
// use (docs/disk-encryption.md#crypto-erase-at-deprovision). Any LUKS2
// header on these disks counts as BOOTy-managed: the disks are wiped
// anyway, and the LUKS2 format has no field that tells BOOTy's header from
// another one. A failure fails the run unless DEPROVISION_CRYPTO_ERASE=false.
func (o *Orchestrator) cryptoErase(ctx context.Context) error {
	if !config.BoolOr(o.cfg.Deprovision.CryptoErase, true) {
		o.log.Warn("crypto-erase is off (DEPROVISION_CRYPTO_ERASE=false); LUKS2 keyslots stay until the wipe, which may leave them")
		o.cryptoEraseNote = "; crypto-erase off (DEPROVISION_CRYPTO_ERASE=false)"
		return nil
	}
	o.cryptoEraseNote = ""
	if wipes, err := o.hardDeprovisionWipes(); !wipes || err != nil {
		return err
	}
	o.waitForDisks(ctx, "", "") // decommission has selected no disk yet
	var disks []string
	if target := strings.TrimSpace(o.targetDisk); target != "" {
		disks = append(disks, target)
		if mirror := strings.TrimSpace(o.mirrorDisk); mirror != "" {
			disks = append(disks, mirror)
		}
	}
	found, unreadable, err := o.disk.FindLUKS2(disks)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		o.log.Debug("no LUKS2 header on the disks to wipe")
	}
	erased := make([]string, 0, len(found))
	for _, d := range found {
		o.log.Info("crypto-erasing LUKS2 device", "device", d.Device, "luksUUID", d.UUID, "headerBytes", d.Area)
		if err := o.disk.CryptoEraseLUKS2(ctx, d); err != nil {
			return err
		}
		o.log.Info("LUKS2 keyslots and header destroyed", "device", d.Device, "luksUUID", d.UUID)
		erased = append(erased, d.Device+" luksUUID="+d.UUID)
	}
	if len(erased) > 0 {
		o.cryptoEraseNote = "; crypto-erased: " + strings.Join(erased, ", ")
	}
	if len(unreadable) > 0 {
		o.cryptoEraseNote += "; crypto-erase could not read: " + strings.Join(unreadable, ", ")
	}
	return nil
}

// hardDeprovisionWipes runs the config checks of wipe-disks, so a hard
// deprovision that would fail before its wipe erases nothing, and reports
// false when wipe-disks keeps the disks (A/B preserve-existing).
// Decommission always wipes and does not use the provisioning layout.
func (o *Orchestrator) hardDeprovisionWipes() (bool, error) {
	if o.cfg.Mode == "decommission" {
		return true, nil
	}
	if err := o.ensureABPartitionLayout(); err != nil {
		return false, err
	}
	if err := o.validatePartitionLayoutConfig(); err != nil {
		return false, err
	}
	if o.isABImageMode() && o.cfg.Provision.AB.PreserveExisting {
		o.log.Info("A/B preserveExisting keeps the disks, skipping crypto-erase")
		return false, nil
	}
	return true, nil
}

// decommissionWipe wipes every disk, like decommission_wipe in the CAPRF
// legacy deprovision.sh. A failed LVM or RAID stop is logged; a disk that could
// not be wiped fails the run. With DEPROVISION_SECURE_ERASE it erases every disk
// in hardware instead.
func (o *Orchestrator) decommissionWipe(ctx context.Context) error {
	o.waitForDisks(ctx, "", "")
	if err := o.disk.DisableLVM(ctx); err != nil {
		o.log.Warn("decommission: disabling LVM failed, continuing", "error", err)
	}
	if err := o.disk.StopRAIDArrays(ctx); err != nil {
		o.log.Warn("decommission: stopping RAID arrays failed, continuing", "error", err)
	}
	if o.cfg.Deprovision.SecureErase {
		return o.wipeEveryDisk(ctx, true)
	}
	if config.BoolOr(o.cfg.Provision.Disk.DiscardNVMe, false) {
		// wipe_all_disks discards NVMe disks before the signature wipe.
		o.disk.DiscardNVMeDisks(ctx)
	}
	if err := o.wipeEveryDisk(ctx, false); err != nil {
		return err
	}
	o.log.Info("decommission: disk wipe complete")
	return nil
}

// wipeEveryDisk wipes every disk, or erases it in hardware. It tries all disks.
// A deprovision fails when a disk was not wiped, also because it is in use, and
// when there is no disk; the error names the disks. Provisioning logs failed
// wipes and goes on, but fails after a failed in-use check and when every disk
// is in use: then BOOTy can not tell what it wiped.
func (o *Orchestrator) wipeEveryDisk(ctx context.Context, secureErase bool) error {
	wipe := o.disk.WipeAllDisks
	if secureErase {
		o.log.Info("secure erase enabled, performing hardware-level erase on all disks")
		wipe = o.disk.SecureEraseAllDisks
	}
	skipped, err := wipe(ctx)
	inUse := strings.Join(skipped, ", ")
	switch {
	case errors.Is(err, disk.ErrAllDisksInUse):
		return err
	case !config.IsDeprovisionMode(o.cfg.Mode):
		if errors.Is(err, disk.ErrInUseCheck) {
			return err
		}
		if err != nil {
			o.log.Warn("disk wipe failed, continuing", "error", err)
		}
		return nil
	case inUse == "":
		return err
	case err != nil:
		// Only text, so the failure code stays the one of the failed wipe.
		return fmt.Errorf("%w; %s: %s", err, disk.ErrDiskInUse.Error(), inUse)
	}
	return fmt.Errorf("%w: %s", disk.ErrDiskInUse, inUse)
}

func (o *Orchestrator) removeAllEFIBootEntries(ctx context.Context) error {
	o.config.RemoveAllEFIBootEntries(ctx)
	return nil
}

func (o *Orchestrator) selectDeprovisionDisk(ctx context.Context) error {
	// Here and not in wipe-disks, so the run fails before it changes a disk.
	if o.cfg.Deprovision.SecureErase && o.isABImageMode() && o.cfg.Provision.AB.PreserveExisting {
		return errors.New("DEPROVISION_SECURE_ERASE=true conflicts with AB_PRESERVE_EXISTING=true, which keeps the disks")
	}
	device := strings.TrimSpace(o.cfg.Deprovision.Device)
	name := "deprovision.device"
	if device == "" {
		device, name = strings.TrimSpace(o.cfg.Provision.Disk.Device), "provision.disk.device/DISK_DEVICE"
	}
	// The ramdisk has no udev and BOOTy creates no /dev/disk links before
	// the deprovision disk selection, so an alias can never exist here.
	// detect-disk of provisioning uses the same rule.
	if err := checkRamdiskDevicePath(name, device); err != nil {
		return err
	}
	o.waitForDisks(ctx, device, "")
	device, err := o.configuredDeprovisionDisk()
	if err != nil {
		return err
	}
	if device == "" {
		o.log.Info("no deprovision disk override configured; hard deprovision will wipe all disks")
		return nil
	}
	o.targetDisk = device
	// If a configured target is a member of an assembled BOOTy mirror, retain
	// its companion before stop-raid tears the array down. Auto mode may also
	// have selected a single disk, so only an observed array membership expands
	// the wipe scope.
	if err := o.captureMirrorCompanion(ctx, device); err != nil {
		return err
	}
	o.log.Info("using configured deprovision disk", "device", device)
	return nil
}

func (o *Orchestrator) configuredDeprovisionDisk() (string, error) {
	for _, candidate := range []struct {
		name   string
		device string
	}{
		{name: "deprovision.device", device: o.cfg.Deprovision.Device},
		{name: "provision.disk.device/DISK_DEVICE", device: o.cfg.Provision.Disk.Device},
	} {
		device := strings.TrimSpace(candidate.device)
		if device == "" {
			continue
		}
		if err := checkRamdiskDevicePath(candidate.name, device); err != nil {
			return "", err
		}
		if err := validateConfiguredBlockDevice(candidate.name, device); err != nil {
			return "", err
		}
		return device, nil
	}
	return "", nil
}

func validateConfiguredBlockDevice(name, device string) error {
	if !strings.HasPrefix(device, "/dev/") {
		return fmt.Errorf("%s %q must be an absolute /dev/ path", name, device)
	}
	info, err := statPath(device)
	if err != nil {
		return fmt.Errorf("%s %q: %w", name, device, err)
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return fmt.Errorf("%s %q is not a block device", name, device)
	}
	return nil
}

// softDeprovision renames grub.cfg so the system won't boot.
func (o *Orchestrator) softDeprovision(ctx context.Context) error {
	var d string
	var err error
	if dev, devErr := o.configuredDeprovisionDisk(); devErr != nil {
		return devErr
	} else if dev != "" {
		d = dev
	} else {
		d, err = o.disk.DetectDisk(ctx, o.cfg.Provision.Disk.MinSizeGB)
		if err != nil {
			return fmt.Errorf("detecting disk: %w", err)
		}
	}
	if err := o.disk.PartProbe(ctx, d); err != nil {
		return fmt.Errorf("partprobe: %w", err)
	}
	parts, err := o.disk.ParsePartitions(ctx, d)
	if err != nil {
		return fmt.Errorf("parsing partitions: %w", err)
	}
	root, err := o.disk.FindRootPartition(parts)
	if err != nil {
		return fmt.Errorf("finding root: %w", err)
	}
	// A member of a DISK_MIRRORING_MODE array mounts as a plain filesystem,
	// but writing to it bypasses the array, and the other disk stays
	// bootable. Hard deprovision without a device override wipes both disks.
	fsType, err := o.disk.FilesystemType(ctx, root.Node)
	if err != nil {
		// Without the type BOOTy can not rule out a RAID member, and a
		// mount could still recognize the filesystem inside it.
		return fmt.Errorf("detecting root filesystem type: %w", err)
	}
	if fsType == "linux_raid_member" {
		return fmt.Errorf("root partition %s is a RAID member of a mirrored install; soft deprovision supports single-disk roots only, use hard deprovision without a device override", root.Node)
	}
	if err := o.disk.MountPartition(ctx, root.Node, newroot); err != nil {
		return fmt.Errorf("mounting root: %w", err)
	}
	return disableGRUBAndUnmount(newroot, o.disk.Unmount)
}

// disableGRUBAndUnmount disables GRUB under root and unmounts root. The
// rename must reach the disk, so an unmount failure is an error too.
func disableGRUBAndUnmount(root string, unmount func(string) error) error {
	disableErr := disableGRUBConfig(root)
	if err := unmount(root); err != nil {
		return errors.Join(disableErr, fmt.Errorf("unmounting root: %w", err))
	}
	return disableErr
}

// disableGRUBConfig renames the GRUB config under root to grub.cfg.bak so
// the system does not boot. It checks the Debian and the RHEL path. A
// config that was already renamed counts as done, so a rerun succeeds. No
// config at all is an error, because the system would stay bootable while
// deprovisioning reports success.
func disableGRUBConfig(root string) error {
	renamed := false
	for _, dir := range []string{"grub", "grub2"} {
		grubDir := filepath.Join(root, "boot", dir)
		// A symlinked boot or grub directory must not lead the rename out
		// of the target root.
		if err := ensureTargetParentWithinRoot(root, grubDir); err != nil {
			return fmt.Errorf("checking %s: %w", grubDir, err)
		}
		grubCfg := filepath.Join(grubDir, "grub.cfg")
		grubBak := grubCfg + ".bak"
		done, err := renameGRUBConfig(grubCfg, grubBak)
		if err != nil {
			return err
		}
		renamed = renamed || done
	}
	if !renamed {
		return fmt.Errorf("no grub.cfg found under %s/boot/grub or %s/boot/grub2; system would stay bootable", root, root)
	}
	return nil
}

// renameGRUBConfig renames cfg to bak. It reports true when cfg was renamed
// now or bak already exists. Only ENOENT counts as absence.
func renameGRUBConfig(cfg, bak string) (bool, error) {
	if _, err := os.Lstat(cfg); err == nil {
		slog.Info("renaming grub.cfg", "from", cfg, "to", bak)
		if err := os.Rename(cfg, bak); err != nil {
			return false, fmt.Errorf("renaming grub.cfg: %w", err)
		}
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("checking %s: %w", cfg, err)
	}
	if _, err := os.Lstat(bak); err == nil {
		slog.Info("grub.cfg already renamed", "path", bak)
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("checking %s: %w", bak, err)
	}
	return false, nil
}

func (o *Orchestrator) reportDeprovisionSuccess(ctx context.Context) error {
	message := "deprovisioning complete handoff=" + deprovisionHandoff(o.cfg) + o.cryptoEraseNote + NoMediumNote(o.DrivesWithoutMedium()) + o.eraseFallbackNote()
	return o.reportTerminalSuccess(ctx, "deprovisioning", message)
}

// HandoffStandby is the deprovision handoff of a standby agent that stays
// in the ramdisk (STANDBY_DEPROVISION_SUCCESS_ACTION=standby).
const HandoffStandby = "standby"

// deprovisionHandoff is what BOOTy does after a successful deprovision:
// stay in standby (only a command of a standby run: CAPRF renders
// COMMANDS_URL into every ISO, so the URL says nothing), power off, or
// reboot. CAPRF waits for a power off, and
// powers a rebooting host off at once (the disks are wiped).
func deprovisionHandoff(cfg *config.MachineConfig) string {
	switch {
	case cfg.StandbyCommand && cfg.Agent.DeprovisionSuccessAction == config.AgentDeprovisionStandby:
		return HandoffStandby
	case cfg.PowerOffOnSuccess():
		return HandoffPowerOff
	default:
		return HandoffReboot
	}
}

// DrivesWithoutMedium returns the removable drives that the wipe of all disks
// of the last run left out because they have no medium.
func (o *Orchestrator) DrivesWithoutMedium() []string {
	if o.disk == nil {
		return nil
	}
	return o.disk.DrivesWithoutMedium()
}

// SecureEraseFallbacks returns the disks of the last run that got the plain
// wipe instead of the secure erase (SECURE_ERASE_FALLBACK=wipe).
func (o *Orchestrator) SecureEraseFallbacks() []string {
	if o.disk == nil {
		return nil
	}
	return o.disk.SecureEraseFallbacks()
}

func (o *Orchestrator) eraseFallbackNote() string {
	return EraseFallbackNote(o.SecureEraseFallbacks())
}

// EraseFallbackNote is the status and ACK suffix that names the disks that
// got the plain wipe instead of the secure erase, or "" when there are none.
func EraseFallbackNote(disks []string) string {
	if len(disks) == 0 {
		return ""
	}
	return "; secure erase not done, wiped instead (SECURE_ERASE_FALLBACK=wipe): " + strings.Join(disks, ", ")
}

// NoMediumNote is the status and ACK suffix that names the removable drives
// without a medium, or "" when there are none.
func NoMediumNote(drives []string) string {
	if len(drives) == 0 {
		return ""
	}
	return "; not wiped, no medium: " + strings.Join(drives, ", ")
}

func canonicalBlockDevice(device string) string {
	if !strings.HasPrefix(device, "/dev/disk/") {
		return device
	}
	resolved, err := evalRootSymlinks(device)
	if err != nil || !strings.HasPrefix(resolved, "/dev/") {
		return ""
	}
	return resolved
}

// wholeDiskForPartition returns the whole disk that holds device, or device
// itself when it is no partition, such as a whole disk, /dev/md2 or
// /dev/dm-0. It asks sysfs instead of parsing the name: a partition has a
// "partition" attribute, and its sysfs directory sits in the directory of
// its parent disk. A device that sysfs does not know is an error, because
// then the wipe scope can not be told.
func wholeDiskForPartition(device string) (string, error) {
	if !strings.HasPrefix(device, "/dev/") {
		return "", fmt.Errorf("%q is not a /dev/ path", device)
	}
	dir := filepath.Join(sysBlockRoot, filepath.Base(device))
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s in sysfs: %w", device, err)
	}
	if _, err := os.Stat(filepath.Join(resolved, "partition")); errors.Is(err, fs.ErrNotExist) {
		return device, nil
	} else if err != nil {
		return "", fmt.Errorf("check whether %s is a partition: %w", device, err)
	}
	return "/dev/" + filepath.Base(filepath.Dir(resolved)), nil
}

func (o *Orchestrator) captureMirrorCompanion(ctx context.Context, target string) error {
	mode := o.mirroringMode()
	if mode != disk.MirroringModeRAID1 && mode != disk.MirroringModeAuto {
		return nil
	}
	targetDisk, err := wholeDiskForPartition(target)
	if err != nil {
		return fmt.Errorf("refusing scoped deprovision: %w", err)
	}
	var companion string
	for _, array := range []string{disk.MirrorRootArray, disk.MirrorBootArray} {
		arrayCompanion, err := o.mirrorArrayCompanion(ctx, array, targetDisk)
		if err != nil {
			return err
		}
		if arrayCompanion == "" {
			continue
		}
		if companion != "" && companion != arrayCompanion {
			return fmt.Errorf("refusing scoped deprovision: mirror arrays disagree on companion disk (%s and %s)", companion, arrayCompanion)
		}
		companion = arrayCompanion
	}
	if companion != "" {
		o.mirrorDisk = companion
	}
	return nil
}

func (o *Orchestrator) mirrorArrayCompanion(ctx context.Context, array, targetDisk string) (string, error) {
	members, err := o.disk.MirrorMembers(ctx, array)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such") || strings.Contains(strings.ToLower(err.Error()), "not found") {
			return "", nil
		}
		return "", err
	}
	disks := make(map[string]struct{}, len(members))
	for _, originalMember := range members {
		member := canonicalBlockDevice(originalMember)
		if member == "" {
			return "", fmt.Errorf("refusing scoped deprovision: cannot resolve mirror member %q", originalMember)
		}
		wholeDisk, err := wholeDiskForPartition(member)
		if err != nil {
			return "", fmt.Errorf("refusing scoped deprovision: mirror member %s: %w", originalMember, err)
		}
		disks[wholeDisk] = struct{}{}
	}
	if _, ok := disks[targetDisk]; !ok {
		return "", nil
	}
	if len(disks) != 2 {
		return "", fmt.Errorf("refusing scoped deprovision: mirror array %s has %d whole-disk members, want exactly 2", array, len(disks))
	}
	for candidate := range disks {
		if candidate != targetDisk {
			return candidate, nil
		}
	}
	return "", nil
}
