# Failure codes

<!-- Generated from pkg/provision/codes.go by TestFailureCodeCatalogDoc. Do not edit. -->

BOOTy attaches a stable code `BOOTY-<AREA>-<NNN>` to every step failure.
The code is in the `ERROR_URL` body
(`step <name> failed [<code>]: <error>`) and in the failed step of the
`METRICS_URL` summary. A code never changes its meaning. A retired
code stays reserved.

A known error (for example a checksum mismatch) gets its own code in every
step (step `*`). Any other error gets the code of its step.

A failure before the network is up (for example `check-payloads`, or a
missing FRR payload in `network-setup`) can not reach `ERROR_URL`: its code
is only in the console log, in the `BOOTY1` status line (`OOB_STATUS`)
and, with `OOB_EFI_VAR`, in the `BootyLastResult` UEFI variable.

| Code | Class | Step | Meaning |
|------|-------|------|---------|
| `BOOTY-RUN-001` | permanent | `*` | Step failed with an error that has no specific code. |
| `BOOTY-RUN-002` | environment | `*` | Run canceled or deadline exceeded. |
| `BOOTY-NET-001` | environment | `network-setup` | Network setup failed. |
| `BOOTY-NET-002` | environment | `network-setup` | Connectivity check to the provisioning server failed. |
| `BOOTY-NET-003` | environment | `network-setup` | Token exchange or token renewal start failed. |
| `BOOTY-TIM-001` | environment | `time-sync` | Time sync failed with TIME_SYNC=require: no usable time source, or the clock could not be set. |
| `BOOTY-TIM-002` | environment | `*` | A TLS certificate is not valid at the local clock: clock skew or an expired certificate. |
| `BOOTY-RPT-001` | transient | `report-init` | Init callback failed. |
| `BOOTY-RPT-002` | transient | `report-success` | Success callback failed. |
| `BOOTY-HW-001` | hardware | `collect-inventory` | Hardware inventory collection failed. |
| `BOOTY-HW-002` | hardware | `collect-firmware` | Firmware collection failed. |
| `BOOTY-HW-003` | hardware | `health-checks` | A health check failed. |
| `BOOTY-HW-004` | hardware | `setup-mellanox` | Mellanox NIC setup failed. |
| `BOOTY-HW-005` | hardware | `configure-sriov` | SR-IOV profile check or apply failed. |
| `BOOTY-HW-006` | environment | `configure-sriov` | SR-IOV firmware changed; a verify reboot needs REBOOT_URL support in CAPRF. |
| `BOOTY-CFG-001` | config | `validate-provision-inputs` | Provisioning inputs are invalid. |
| `BOOTY-CFG-002` | config | `config` | The vars file or the configuration is invalid. |
| `BOOTY-IMG-001` | permanent | `verify-image` | Image signature verification failed. |
| `BOOTY-IMG-002` | transient | `stream-image` | Image download or write failed. |
| `BOOTY-IMG-003` | permanent | `*` | Image checksum mismatch. |
| `BOOTY-IMG-004` | permanent | `*` | Image format probe failed. |
| `BOOTY-IMG-005` | transient | `apply-sysexts` | System extension download or install failed. |
| `BOOTY-IMG-006` | transient | `prepare-oci-prepulls` | OCI image pre-pull preparation failed. |
| `BOOTY-IMG-007` | permanent | `*` | The staged image does not fit in the staging tmpfs; use a raw or compressed raw image or IMAGE_STREAM. |
| `BOOTY-IMG-008` | transient | `verify-image` | Fetching the cosign signature failed with a network or registry error (timeout, 5xx, connection error). |
| `BOOTY-IMG-009` | config | `*` | The image of an A/B upgrade has the file system UUID of the active slot, and BOOTy cannot change it: XFS, btrfs, or tune2fs refused. BOOTy clears the target slot; the active slot still boots. Give the image its own UUID. |
| `BOOTY-IMG-010` | config | `*` | The image for A/B mode or PARTITION_LAYOUT has a separate /boot partition that BOOTy cannot move into the root file system: the image is qcow2, /boot is not ext2/3/4, more than one partition can be /boot, the root is encrypted, PARTITION_LAYOUT_IMAGE_PATH is set, or the image has no update-grub. Found before the disk changes, but for a qcow2 image only before the copy, and a missing update-grub only after the root is written. Use an image with /boot on the root file system and without that partition. |
| `BOOTY-IMG-011` | config | `*` | The new root partition is too small to take in the separate /boot partition of the image. It needs the used space of the root, the size of the /boot partition and its used space at the same time, and never less than the size of the root partition of the image. Found before the disk changes when the root has a configured size; an upgrade checks the real size of the slot before it erases it. Increase AB_ROOT_SIZE_MB or sizeMB in PARTITION_LAYOUT; the slots of an installed host need a new installation. |
| `BOOTY-IMG-012` | config | `*` | The selection of the root partition does not fit an image with a separate /boot partition: no partition has the configured number or label, or several partitions match. The disk is unchanged. Set AB_SOURCE_ROOT_LABEL or AB_SOURCE_ROOT_PARTITION, with PARTITION_LAYOUT IMAGE_SOURCE_ROOT_LABEL or IMAGE_SOURCE_ROOT_PARTITION. |
| `BOOTY-DSK-001` | environment | `release-stale-mounts` | Stale target mounts could not be released. |
| `BOOTY-DSK-002` | hardware | `disable-lvm` | Disabling LVM failed. |
| `BOOTY-DSK-003` | hardware | `stop-raid` | Stopping RAID arrays failed. |
| `BOOTY-DSK-004` | hardware | `setup-nvme-namespaces` | NVMe namespace setup failed. |
| `BOOTY-DSK-005` | hardware | `setup-raid` | RAID setup failed. |
| `BOOTY-DSK-006` | hardware | `detect-disk` | No usable target disk found. |
| `BOOTY-DSK-007` | hardware | `wipe-disks` | Disk wipe or secure erase failed. |
| `BOOTY-DSK-008` | hardware | `apply-partition-layout` | Applying the partition layout failed. |
| `BOOTY-DSK-009` | hardware | `partprobe` | Partition table re-read failed. |
| `BOOTY-DSK-010` | environment | `*` | Disk in use, or the in-use check failed. |
| `BOOTY-DSK-011` | permanent | `parse-partitions` | Partitions of the target disk not found. |
| `BOOTY-DSK-012` | permanent | `*` | Ambiguous root partition candidates. |
| `BOOTY-DSK-013` | hardware | `mirror-root` | Root mirror setup failed. |
| `BOOTY-DSK-014` | hardware | `check-filesystem` | File system check failed. |
| `BOOTY-DSK-015` | hardware | `enable-lvm` | Enabling LVM failed. |
| `BOOTY-DSK-016` | hardware | `mount-root` | Mounting the root file system failed. |
| `BOOTY-DSK-017` | hardware | `mount-boot` | Mounting the boot file system failed. |
| `BOOTY-DSK-018` | hardware | `mount-shared-data` | Mounting the shared data file system failed. |
| `BOOTY-DSK-019` | hardware | `grow-partition` | Growing the root partition failed. |
| `BOOTY-DSK-020` | hardware | `resize-filesystem` | Resizing the root file system failed. |
| `BOOTY-DSK-021` | config | `configure-mdadm` | Writing the mdadm configuration failed. |
| `BOOTY-DSK-022` | config | `select-deprovision-disk` | Deprovision disk selection failed. |
| `BOOTY-DSK-023` | hardware | `decommission-wipe` | Decommission disk wipe or secure erase failed. |
| `BOOTY-DSK-024` | transient | `fetch-partition-layout` | Fetching the partition layout from PARTITION_LAYOUT_URL failed. |
| `BOOTY-DSK-025` | permanent | `load-image-partition-layout` | Reading or applying the partition layout from the image failed. |
| `BOOTY-DSK-026` | config | `prepare-disk-encryption` | The image cannot unlock the encrypted disk (no separate /boot, missing tools) or writing the unlock configuration failed. |
| `BOOTY-DSK-028` | permanent | `*` | Disk encryption in stream-image failed: preflight (TPM, Secure Boot, tools), recovery key hand-off, image layout or LUKS2 format. Not retried: reprovision. |
| `BOOTY-EFI-012` | permanent | `create-uki-boot-entry` | Creating the firmware boot entry for the signed UKI failed. |
| `BOOTY-EFI-013` | environment | `apply-secureboot-updates` | Reading the Secure Boot updates of the image or the KEK, db or dbx variable, or preparing the efivarfs write, failed. A firmware refusal of an update is a warning. SECUREBOOT_APPLY_DBX_UPDATES=false skips the step. |
| `BOOTY-DSK-027` | permanent | `close-encrypted-disk` | Closing the LUKS2 mapping or growing the encrypted data partition failed. |
| `BOOTY-DSK-029` | hardware | `crypto-erase` | Crypto-erase of a LUKS2 device before the deprovision wipe failed: damaged header, cryptsetup luksErase, overwrite or check. DEPROVISION_CRYPTO_ERASE=false skips it. |
| `BOOTY-DSK-030` | hardware | `*` | Deprovisioning found no disk to wipe: a driver is missing, a disk controller failed, or the bus scan took longer than DISK_SETTLE_TIMEOUT_SEC. The disks may keep their data. |
| `BOOTY-EFI-001` | environment | `mount-efivarfs` | Mounting efivarfs failed. |
| `BOOTY-EFI-002` | environment | `*` | EFI variables unavailable. |
| `BOOTY-EFI-014` | permanent | `*` | Secure Boot is on, and the image or layout for a new A/B or PARTITION_LAYOUT installation (also a qcow2 image, which cannot be checked) or the ESP of an A/B upgrade has no signed boot loader. Found before the disk changes. |
| `BOOTY-EFI-015` | environment | `check-secureboot-loader` | Reading the Secure Boot state, or the image to look for a signed boot loader before the disk wipe, failed. The disk is unchanged. |
| `BOOTY-EFI-016` | hardware | `stage-ab-trial` | Preparing the firmware boot of the new A/B slot failed. The firmware starts the active slot. |
| `BOOTY-EFI-018` | permanent | `*` | The boot loader starts, or may start, an A/B slot that is not AB_ACTIVE_SLOT: the value is old, the new slot was never confirmed, the medium of a finished upgrade is still inserted, or the grub.cfg files on the EFI system partition disagree. No slot was changed. |
| `BOOTY-EFI-019` | config | `install-ab-confirm` | Installing the service that confirms an A/B slot failed. |
| `BOOTY-EFI-020` | hardware | `mark-ab-slot` | Writing the marker of the new A/B slot failed. The firmware starts the active slot. |
| `BOOTY-EFI-021` | permanent | `*` | AB_CONFIRM is not possible: the flavor of BOOTy has no booty-ab-confirm (slim and micro), the EFI system partition has, or would get, no boot loader configuration of BOOTy, or EFI/BOOT has a signed GRUB without the directory of its vendor. No slot was changed. |
| `BOOTY-EFI-017` | config | `*` | The EFI system partition of the image is larger than AB_BOOT_SIZE_MB or the /boot/efi partition of PARTITION_LAYOUT. Found before the disk changes. |
| `BOOTY-EFI-003` | hardware | `remove-efi-entries` | Removing EFI boot entries failed. |
| `BOOTY-EFI-004` | hardware | `remove-all-efi-entries` | Removing all EFI boot entries failed. |
| `BOOTY-EFI-005` | config | `install-esp-sync` | Installing ESP sync failed. |
| `BOOTY-EFI-006` | config | `install-efi-fallback` | Installing the EFI fallback loader failed. |
| `BOOTY-EFI-007` | permanent | `verify-secureboot-chain` | Secure Boot chain verification failed. |
| `BOOTY-EFI-008` | hardware | `create-efi-boot-entry` | Creating the EFI boot entry failed. |
| `BOOTY-EFI-009` | hardware | `create-mirror-efi-boot-entry` | Creating the mirror EFI boot entry failed. |
| `BOOTY-EFI-010` | permanent | `sign-kernel-modules` | Signing the out-of-tree kernel modules failed. |
| `BOOTY-EFI-011` | permanent | `enroll-module-signing-key` | Enrolling the module signing key failed. |
| `BOOTY-OS-001` | config | `configure-overlayfs` | Overlay file system configuration failed. |
| `BOOTY-OS-017` | hardware | `keep-ab-node-identity` | Copying the identity of the node from the active A/B slot failed. The active slot is unchanged. |
| `BOOTY-OS-018` | permanent | `*` | An A/B upgrade with AB_CONFIRM cannot keep the node: it is a control plane node, or a file of its identity in the active slot is a link. No slot was changed. |
| `BOOTY-OS-002` | config | `set-hostname` | Setting the host name failed. |
| `BOOTY-OS-003` | config | `copy-provisioner-files` | Copying provisioner files failed. |
| `BOOTY-OS-004` | config | `configure-dns` | DNS configuration failed. |
| `BOOTY-OS-005` | config | `write-fstab` | Writing fstab failed. |
| `BOOTY-OS-006` | environment | `setup-chroot-binds` | Chroot bind mounts failed. |
| `BOOTY-OS-007` | config | `configure-kubelet` | Kubelet configuration failed. |
| `BOOTY-OS-008` | config | `configure-serial-console` | Serial console configuration failed. |
| `BOOTY-OS-009` | config | `configure-grub` | GRUB configuration failed. |
| `BOOTY-OS-010` | config | `inject-cloudinit` | Cloud-init injection failed. |
| `BOOTY-OS-011` | config | `copy-machine-files` | Copying machine files failed. |
| `BOOTY-OS-012` | config | `run-machine-commands` | A machine command failed. |
| `BOOTY-OS-013` | config | `run-post-provision-cmds` | A post-provision command failed. |
| `BOOTY-OS-014` | environment | `teardown-chroot` | Chroot teardown failed. |
| `BOOTY-OS-015` | config | `soft-deprovision` | Soft deprovision failed. |
| `BOOTY-OS-016` | config | `write-provision-report` | Encoding the provisioning report failed; a failed file write only logs a warning. |
| `BOOTY-WDT-001` | environment | `*` | A step made no progress within its watchdog budget; the hardware watchdog resets the host. |
| `BOOTY-PAY-001` | config | `*` | The vars need a ramdisk payload (FRR) that the ramdisk does not have: the boot loader did not load its archive, or the flavor has no such tool. |
| `BOOTY-PAY-002` | permanent | `check-payloads` | A ramdisk payload archive is from another BOOTy build or architecture than the base ramdisk. |
