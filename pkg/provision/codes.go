//go:build linux

package provision

import (
	"context"
	"errors"

	"github.com/telekom/BOOTy/pkg/disk"
	"github.com/telekom/BOOTy/pkg/image"
	"github.com/telekom/BOOTy/pkg/payload"
	"github.com/telekom/BOOTy/pkg/timesync"
)

// FailureClass groups failure codes by their likely cause.
type FailureClass string

// Failure classes.
const (
	ClassTransient   FailureClass = "transient"
	ClassPermanent   FailureClass = "permanent"
	ClassConfig      FailureClass = "config"
	ClassHardware    FailureClass = "hardware"
	ClassEnvironment FailureClass = "environment"
)

// FailureCode is a stable code BOOTY-<AREA>-<NNN> for a failure. A code
// never changes its meaning. A retired code stays in the table, so nobody
// uses it again.
type FailureCode struct {
	Code  string
	Class FailureClass
	// Step is the step or run phase that reports the code. AnyStep means
	// that every step can report it.
	Step string
	Text string
}

// AnyStep marks a code that every step can report.
const AnyStep = "*"

// failureCodes is the code catalog. docs/failure-codes.md is generated from
// it (go test ./pkg/provision -run TestFailureCodeCatalogDoc -update).
var failureCodes = []FailureCode{
	{"BOOTY-RUN-001", ClassPermanent, AnyStep, "Step failed with an error that has no specific code."},
	{"BOOTY-RUN-002", ClassEnvironment, AnyStep, "Run canceled or deadline exceeded."},

	{"BOOTY-NET-001", ClassEnvironment, "network-setup", "Network setup failed."},
	{"BOOTY-NET-002", ClassEnvironment, "network-setup", "Connectivity check to the provisioning server failed."},
	{"BOOTY-NET-003", ClassEnvironment, "network-setup", "Token exchange or token renewal start failed."},

	{"BOOTY-TIM-001", ClassEnvironment, "time-sync", "Time sync failed with TIME_SYNC=require: no usable time source, or the clock could not be set."},
	{"BOOTY-TIM-002", ClassEnvironment, AnyStep, "A TLS certificate is not valid at the local clock: clock skew or an expired certificate."},

	{"BOOTY-RPT-001", ClassTransient, "report-init", "Init callback failed."},
	{"BOOTY-RPT-002", ClassTransient, "report-success", "Success callback failed."},

	{"BOOTY-HW-001", ClassHardware, "collect-inventory", "Hardware inventory collection failed."},
	{"BOOTY-HW-002", ClassHardware, "collect-firmware", "Firmware collection failed."},
	{"BOOTY-HW-003", ClassHardware, "health-checks", "A health check failed."},
	{"BOOTY-HW-004", ClassHardware, "setup-mellanox", "Mellanox NIC setup failed."},
	{"BOOTY-HW-005", ClassHardware, "configure-sriov", "SR-IOV profile check or apply failed."},
	{"BOOTY-HW-006", ClassEnvironment, "configure-sriov", "SR-IOV firmware changed; a verify reboot needs REBOOT_URL support in CAPRF."},

	{"BOOTY-CFG-001", ClassConfig, "validate-provision-inputs", "Provisioning inputs are invalid."},
	{"BOOTY-CFG-002", ClassConfig, "config", "The vars file or the configuration is invalid."},

	{"BOOTY-IMG-001", ClassPermanent, "verify-image", "Image signature verification failed."},
	{"BOOTY-IMG-002", ClassTransient, "stream-image", "Image download or write failed."},
	{"BOOTY-IMG-003", ClassPermanent, AnyStep, "Image checksum mismatch."},
	{"BOOTY-IMG-004", ClassPermanent, AnyStep, "Image format probe failed."},
	{"BOOTY-IMG-005", ClassTransient, "apply-sysexts", "System extension download or install failed."},
	{"BOOTY-IMG-006", ClassTransient, "prepare-oci-prepulls", "OCI image pre-pull preparation failed."},
	{"BOOTY-IMG-007", ClassPermanent, AnyStep, "The staged image does not fit in the staging tmpfs; use a raw or compressed raw image or IMAGE_STREAM."},
	{"BOOTY-IMG-008", ClassTransient, "verify-image", "Fetching the cosign signature failed with a network or registry error (timeout, 5xx, connection error)."},
	{"BOOTY-IMG-009", ClassConfig, AnyStep, "The image of an A/B upgrade has the file system UUID of the active slot, and BOOTy cannot change it: XFS, btrfs, or tune2fs refused. BOOTy clears the target slot; the active slot still boots. Give the image its own UUID."},
	{"BOOTY-IMG-010", ClassConfig, AnyStep, "The image for A/B mode or PARTITION_LAYOUT has a separate /boot partition that BOOTy cannot move into the root file system: the image is qcow2, /boot is not ext2/3/4, more than one partition can be /boot, the root is encrypted, PARTITION_LAYOUT_IMAGE_PATH is set, or the image has no update-grub. Found before the disk changes, but for a qcow2 image only before the copy, and a missing update-grub only after the root is written. Use an image with /boot on the root file system and without that partition."},
	{"BOOTY-IMG-011", ClassConfig, AnyStep, "The new root partition is too small to take in the separate /boot partition of the image. It needs the used space of the root, the size of the /boot partition and its used space at the same time, and never less than the size of the root partition of the image. Found before the disk changes when the root has a configured size; an upgrade checks the real size of the slot before it erases it. Increase AB_ROOT_SIZE_MB or sizeMB in PARTITION_LAYOUT; the slots of an installed host need a new installation."},
	{"BOOTY-IMG-012", ClassConfig, AnyStep, "The selection of the root partition does not fit an image with a separate /boot partition: no partition has the configured number or label, or several partitions match. The disk is unchanged. Set AB_SOURCE_ROOT_LABEL or AB_SOURCE_ROOT_PARTITION, with PARTITION_LAYOUT IMAGE_SOURCE_ROOT_LABEL or IMAGE_SOURCE_ROOT_PARTITION."},

	{"BOOTY-DSK-001", ClassEnvironment, "release-stale-mounts", "Stale target mounts could not be released."},
	{"BOOTY-DSK-002", ClassHardware, "disable-lvm", "Disabling LVM failed."},
	{"BOOTY-DSK-003", ClassHardware, "stop-raid", "Stopping RAID arrays failed."},
	{"BOOTY-DSK-004", ClassHardware, "setup-nvme-namespaces", "NVMe namespace setup failed."},
	{"BOOTY-DSK-005", ClassHardware, "setup-raid", "RAID setup failed."},
	{"BOOTY-DSK-006", ClassHardware, "detect-disk", "No usable target disk found."},
	{"BOOTY-DSK-007", ClassHardware, "wipe-disks", "Disk wipe or secure erase failed."},
	{"BOOTY-DSK-008", ClassHardware, "apply-partition-layout", "Applying the partition layout failed."},
	{"BOOTY-DSK-009", ClassHardware, "partprobe", "Partition table re-read failed."},
	{"BOOTY-DSK-010", ClassEnvironment, AnyStep, "Disk in use, or the in-use check failed."},
	{"BOOTY-DSK-011", ClassPermanent, "parse-partitions", "Partitions of the target disk not found."},
	{"BOOTY-DSK-012", ClassPermanent, AnyStep, "Ambiguous root partition candidates."},
	{"BOOTY-DSK-013", ClassHardware, "mirror-root", "Root mirror setup failed."},
	{"BOOTY-DSK-014", ClassHardware, "check-filesystem", "File system check failed."},
	{"BOOTY-DSK-015", ClassHardware, "enable-lvm", "Enabling LVM failed."},
	{"BOOTY-DSK-016", ClassHardware, "mount-root", "Mounting the root file system failed."},
	{"BOOTY-DSK-017", ClassHardware, "mount-boot", "Mounting the boot file system failed."},
	{"BOOTY-DSK-018", ClassHardware, "mount-shared-data", "Mounting the shared data file system failed."},
	{"BOOTY-DSK-019", ClassHardware, "grow-partition", "Growing the root partition failed."},
	{"BOOTY-DSK-020", ClassHardware, "resize-filesystem", "Resizing the root file system failed."},
	{"BOOTY-DSK-021", ClassConfig, "configure-mdadm", "Writing the mdadm configuration failed."},
	{"BOOTY-DSK-022", ClassConfig, "select-deprovision-disk", "Deprovision disk selection failed."},
	{"BOOTY-DSK-023", ClassHardware, "decommission-wipe", "Decommission disk wipe or secure erase failed."},
	{"BOOTY-DSK-024", ClassTransient, "fetch-partition-layout", "Fetching the partition layout from PARTITION_LAYOUT_URL failed."},
	{"BOOTY-DSK-025", ClassPermanent, "load-image-partition-layout", "Reading or applying the partition layout from the image failed."},
	{"BOOTY-DSK-026", ClassConfig, "prepare-disk-encryption", "The image cannot unlock the encrypted disk (no separate /boot, missing tools) or writing the unlock configuration failed."},
	{"BOOTY-DSK-028", ClassPermanent, AnyStep, "Disk encryption in stream-image failed: preflight (TPM, Secure Boot, tools), recovery key hand-off, image layout or LUKS2 format. Not retried: reprovision."},
	{"BOOTY-EFI-012", ClassPermanent, "create-uki-boot-entry", "Creating the firmware boot entry for the signed UKI failed."},
	{"BOOTY-EFI-013", ClassEnvironment, "apply-secureboot-updates", "Reading the Secure Boot updates of the image or the KEK, db or dbx variable, or preparing the efivarfs write, failed. A firmware refusal of an update is a warning. SECUREBOOT_APPLY_DBX_UPDATES=false skips the step."},
	{"BOOTY-DSK-027", ClassPermanent, "close-encrypted-disk", "Closing the LUKS2 mapping or growing the encrypted data partition failed."},
	{"BOOTY-DSK-029", ClassHardware, "crypto-erase", "Crypto-erase of a LUKS2 device before the deprovision wipe failed: damaged header, cryptsetup luksErase, overwrite or check. DEPROVISION_CRYPTO_ERASE=false skips it."},
	{"BOOTY-DSK-030", ClassHardware, AnyStep, "Deprovisioning found no disk to wipe: a driver is missing, a disk controller failed, or the bus scan took longer than DISK_SETTLE_TIMEOUT_SEC. The disks may keep their data."},

	{"BOOTY-EFI-001", ClassEnvironment, "mount-efivarfs", "Mounting efivarfs failed."},
	{"BOOTY-EFI-002", ClassEnvironment, AnyStep, "EFI variables unavailable."},
	{"BOOTY-EFI-014", ClassPermanent, AnyStep, "Secure Boot is on, and the image or layout for a new A/B or PARTITION_LAYOUT installation (also a qcow2 image, which cannot be checked) or the ESP of an A/B upgrade has no signed boot loader. Found before the disk changes."},
	{"BOOTY-EFI-015", ClassEnvironment, "check-secureboot-loader", "Reading the Secure Boot state, or the image to look for a signed boot loader before the disk wipe, failed. The disk is unchanged."},
	{"BOOTY-EFI-016", ClassHardware, "stage-ab-trial", "Preparing the firmware boot of the new A/B slot failed. The firmware starts the active slot."},
	{"BOOTY-EFI-018", ClassPermanent, AnyStep, "The boot loader starts, or may start, an A/B slot that is not AB_ACTIVE_SLOT: the value is old, the new slot was never confirmed, the medium of a finished upgrade is still inserted, or the grub.cfg files on the EFI system partition disagree. No slot was changed."},
	{"BOOTY-EFI-019", ClassConfig, "install-ab-confirm", "Installing the service that confirms an A/B slot failed."},
	{"BOOTY-EFI-020", ClassHardware, "mark-ab-slot", "Writing the marker of the new A/B slot failed. The firmware starts the active slot."},
	{"BOOTY-EFI-021", ClassPermanent, AnyStep, "AB_CONFIRM is not possible: the flavor of BOOTy has no booty-ab-confirm (slim and micro), the EFI system partition has, or would get, no boot loader configuration of BOOTy, or EFI/BOOT has a signed GRUB without the directory of its vendor. No slot was changed."},
	{"BOOTY-EFI-017", ClassConfig, AnyStep, "The EFI system partition of the image is larger than AB_BOOT_SIZE_MB or the /boot/efi partition of PARTITION_LAYOUT. Found before the disk changes."},
	{"BOOTY-EFI-003", ClassHardware, "remove-efi-entries", "Removing EFI boot entries failed."},
	{"BOOTY-EFI-004", ClassHardware, "remove-all-efi-entries", "Removing all EFI boot entries failed."},
	{"BOOTY-EFI-005", ClassConfig, "install-esp-sync", "Installing ESP sync failed."},
	{"BOOTY-EFI-006", ClassConfig, "install-efi-fallback", "Installing the EFI fallback loader failed."},
	{"BOOTY-EFI-007", ClassPermanent, "verify-secureboot-chain", "Secure Boot chain verification failed."},
	{"BOOTY-EFI-008", ClassHardware, "create-efi-boot-entry", "Creating the EFI boot entry failed."},
	{"BOOTY-EFI-009", ClassHardware, "create-mirror-efi-boot-entry", "Creating the mirror EFI boot entry failed."},
	{"BOOTY-EFI-010", ClassPermanent, "sign-kernel-modules", "Signing the out-of-tree kernel modules failed."},
	{"BOOTY-EFI-011", ClassPermanent, "enroll-module-signing-key", "Enrolling the module signing key failed."},

	{"BOOTY-OS-001", ClassConfig, "configure-overlayfs", "Overlay file system configuration failed."},
	{"BOOTY-OS-017", ClassHardware, "keep-ab-node-identity", "Copying the identity of the node from the active A/B slot failed. The active slot is unchanged."},
	{"BOOTY-OS-018", ClassPermanent, AnyStep, "An A/B upgrade with AB_CONFIRM cannot keep the node: it is a control plane node, or a file of its identity in the active slot is a link. No slot was changed."},
	{"BOOTY-OS-002", ClassConfig, "set-hostname", "Setting the host name failed."},
	{"BOOTY-OS-003", ClassConfig, "copy-provisioner-files", "Copying provisioner files failed."},
	{"BOOTY-OS-004", ClassConfig, "configure-dns", "DNS configuration failed."},
	{"BOOTY-OS-005", ClassConfig, "write-fstab", "Writing fstab failed."},
	{"BOOTY-OS-006", ClassEnvironment, "setup-chroot-binds", "Chroot bind mounts failed."},
	{"BOOTY-OS-007", ClassConfig, "configure-kubelet", "Kubelet configuration failed."},
	{"BOOTY-OS-008", ClassConfig, "configure-serial-console", "Serial console configuration failed."},
	{"BOOTY-OS-009", ClassConfig, "configure-grub", "GRUB configuration failed."},
	{"BOOTY-OS-010", ClassConfig, "inject-cloudinit", "Cloud-init injection failed."},
	{"BOOTY-OS-011", ClassConfig, "copy-machine-files", "Copying machine files failed."},
	{"BOOTY-OS-012", ClassConfig, "run-machine-commands", "A machine command failed."},
	{"BOOTY-OS-013", ClassConfig, "run-post-provision-cmds", "A post-provision command failed."},
	{"BOOTY-OS-014", ClassEnvironment, "teardown-chroot", "Chroot teardown failed."},
	{"BOOTY-OS-015", ClassConfig, "soft-deprovision", "Soft deprovision failed."},
	{"BOOTY-OS-016", ClassConfig, "write-provision-report", "Encoding the provisioning report failed; a failed file write only logs a warning."},

	{"BOOTY-WDT-001", ClassEnvironment, AnyStep, "A step made no progress within its watchdog budget; the hardware watchdog resets the host."},

	{"BOOTY-PAY-001", ClassConfig, AnyStep, "The vars need a ramdisk payload (FRR) that the ramdisk does not have: the boot loader did not load its archive, or the flavor has no such tool."},
	{"BOOTY-PAY-002", ClassPermanent, "check-payloads", "A ramdisk payload archive is from another BOOTy build or architecture than the base ramdisk."},
}

// Failure codes used outside the step table.
const (
	CodeGeneric          = "BOOTY-RUN-001"
	CodeCanceled         = "BOOTY-RUN-002"
	CodeNetworkSetup     = "BOOTY-NET-001"
	CodeConnectivity     = "BOOTY-NET-002"
	CodeAuth             = "BOOTY-NET-003"
	CodeConfig           = "BOOTY-CFG-002"
	CodeNoTime           = timesync.CodeNoTime
	CodeCertTime         = timesync.CodeCertTime
	codeChecksumMismatch = "BOOTY-IMG-003"
	codeFormatProbe      = "BOOTY-IMG-004"
	codeStagingFull      = "BOOTY-IMG-007"
	codeCosignFetch      = "BOOTY-IMG-008"
	codeDiskInUse        = "BOOTY-DSK-010"
	codeAmbiguousRoot    = "BOOTY-DSK-012"
	codeEFIVars          = "BOOTY-EFI-002"
	codeNoSignedLoader   = "BOOTY-EFI-014"
	codeVerifyReboot     = "BOOTY-HW-006"
	// CodeStalled is watchdog.CodeStalled (main_watchdog_test.go checks it).
	CodeStalled = "BOOTY-WDT-001"
	// CodePayloadMissing marks a run that needs a payload the ramdisk lacks.
	CodePayloadMissing = "BOOTY-PAY-001"
	codePayloadBuild   = "BOOTY-PAY-002"
)

// sentinelCodes maps known errors to a specific code. The first match wins.
var sentinelCodes = []struct {
	err  error
	code string
}{
	// A canceled run wins, even when a signature layer failed transiently
	// before the cancel.
	{context.Canceled, CodeCanceled},
	// Before context.DeadlineExceeded: a signature fetch that timed out is
	// transient.
	{image.ErrCosignFetch, codeCosignFetch},
	{context.DeadlineExceeded, CodeCanceled},
	{image.ErrChecksumMismatch, codeChecksumMismatch},
	{errDiskEncryption, "BOOTY-DSK-028"},
	{image.ErrFormatProbe, codeFormatProbe},
	{image.ErrStagingForbidden, codeFormatProbe},
	{image.ErrStagingFull, codeStagingFull},
	{disk.ErrAllDisksInUse, codeDiskInUse},
	{disk.ErrDiskInUse, codeDiskInUse},
	{disk.ErrInUseCheck, codeDiskInUse},
	{disk.ErrNoDisk, "BOOTY-DSK-030"},
	{disk.ErrAmbiguousRootPartition, codeAmbiguousRoot},
	{ErrEFIVarsUnavailable, codeEFIVars},
	{errNoSignedLoader, codeNoSignedLoader},
	{errSameSlotUUID, "BOOTY-IMG-009"},
	{errBootSpace, "BOOTY-IMG-011"},
	{image.ErrSeparateBoot, "BOOTY-IMG-010"},
	{image.ErrSourceRoot, "BOOTY-IMG-012"},
	{errESPTooSmall, "BOOTY-EFI-017"},
	{errABSlotNotActive, "BOOTY-EFI-018"},
	{errNoABConfirm, "BOOTY-EFI-021"},
	{errNodeNotKept, "BOOTY-OS-018"},
	{image.ErrQCOW2BootLoader, codeNoSignedLoader},
	{ErrVerifyRebootUnsupported, codeVerifyReboot},
	{timesync.ErrNoTime, CodeNoTime},
	{timesync.ErrClockSkew, CodeCertTime},
	{payload.ErrMissing, CodePayloadMissing},
	{payload.ErrBuildMismatch, codePayloadBuild},
}

// FailureCodes returns a copy of the code catalog.
func FailureCodes() []FailureCode {
	return append([]FailureCode(nil), failureCodes...)
}

// CodedError attaches a failure code to an error. Error returns the text
// of the wrapped error only, so a message shows the code once.
type CodedError struct {
	Code string
	Err  error
}

func (e *CodedError) Error() string { return e.Err.Error() }

func (e *CodedError) Unwrap() error { return e.Err }

// FailureCode returns the code. pkg/telemetry reads it through this method.
func (e *CodedError) FailureCode() string { return e.Code }

// WithCode attaches the failure code of step to err. A code that err
// already carries wins. It returns nil for a nil error.
func WithCode(step string, err error) error {
	if err == nil {
		return nil
	}
	var coded *CodedError
	if errors.As(err, &coded) {
		return err
	}
	return &CodedError{Code: codeFor(step, err), Err: err}
}

// CodeOf returns the failure code that err carries, or "".
func CodeOf(err error) string {
	var coded *CodedError
	if errors.As(err, &coded) {
		return coded.Code
	}
	return ""
}

func codeFor(step string, err error) string {
	for _, s := range sentinelCodes {
		if errors.Is(err, s.err) {
			return s.code
		}
	}
	for _, c := range failureCodes {
		if c.Step == step {
			return c.Code
		}
	}
	return CodeGeneric
}
