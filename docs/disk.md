# Disk Handling

This guide describes how BOOTy selects the target disk, wipes disks, builds
RAID arrays and NVMe namespaces, applies partition layouts, finds the root
partition, and grows the root filesystem. It describes the behaviour on `main`.

[docs/configuration.md](configuration.md) is the reference for all variables,
defaults and accepted values. This guide links to it and does not repeat the
tables. [docs/ab-partitioning.md](ab-partitioning.md) describes A/B image mode.
[docs/caprf-legacy-migration.md](caprf-legacy-migration.md) compares BOOTy with
the CAPRF legacy scripts.

## Configuration Sources

BOOTy reads the vars file `/deploy/vars` and its process environment. It does
not read YAML or JSON files (see
[Configuration sources](configuration.md#configuration-sources)). Some disk
settings exist only as `pkg/config` fields, and the vars file has no key for
them. So BOOTy does not use them at runtime today:

- `provision.disk.raid` (software RAID)
- `deprovision.device`

`BOOTY_ALLOW_REMOVABLE` is not a vars file key. BOOTy reads it from the process
environment (see [Process environment](configuration.md#process-environment)).
A vars file entry works only with `CAPRF_LEGACY_COMPAT=true`.

### Variables Used

See [docs/configuration.md](configuration.md) for each variable:

- Target disk: `DISK_DEVICE`, `DISK_SERIAL`, `DISK_SERIAL_NUMBER`,
  `DISK_SELECTION`, `MIN_DISK_SIZE_GB`, `BOOTY_ALLOW_REMOVABLE`
- Wipe: `MODE`, `SECURE_ERASE`, `DEPROVISION_SECURE_ERASE`, `WIPE_DEPTH`,
  `WIPE_ALL_DISKS`, `DISCARD_NVME`, `RAID_SUPERBLOCK_CLEAR`, `DRY_RUN`, `CAPRF_LEGACY_COMPAT`
  (presets `DISK_SELECTION=lsblk`, `WIPE_DEPTH=quick`, `WIPE_ALL_DISKS=true`,
  `DISCARD_NVME=true` and `RAID_SUPERBLOCK_CLEAR=all`)
- Layout: `PARTITION_LAYOUT`, `PARTITION_LAYOUT_URL`,
  `PARTITION_LAYOUT_IMAGE_PATH`, `IMAGE_MODE`, `IMAGE_SOURCE_ROOT_LABEL`,
  `IMAGE_SOURCE_ROOT_PARTITION`
- Root partition: `ROOT_PARTITION_LABEL`, `ROOT_PARTITION_NUMBER`
- NVMe: `NVME_NAMESPACES`
- A/B: `AB_*` (see [docs/ab-partitioning.md](ab-partitioning.md))

## Processing Order

Before any disk step, `release-stale-mounts` runs right after `report-init`.
It unmounts the target root and everything below it that a failed earlier
attempt left mounted, for example before a `RESCUE_MODE=retry` run. If this
fails, the run stops before any disk is changed and BOOTy reports the error.

`fetch-partition-layout` fetches `PARTITION_LAYOUT_URL` before the inputs
are validated (see [Layout Sources](#layout-sources)).

`check-secureboot-loader` refuses an image that cannot boot with Secure Boot
before any of these steps (see
[ab-partitioning.md](ab-partitioning.md#secure-boot)).

The provisioning pipeline then runs the disk steps in this order:

1. `disable-lvm` and `stop-raid`: deactivate LVM volume groups
   (`lvm vgchange -an`) and stop all md arrays (`mdadm --stop --scan`).
   With `RAID_SUPERBLOCK_CLEAR=all`, `stop-raid` then zeroes the RAID
   superblocks on every disk.
2. `setup-nvme-namespaces`: apply `NVME_NAMESPACES`.
3. `setup-raid`: wipe the RAID member disks and create the arrays.
4. `detect-disk`: select the target disk.
5. `wipe-disks`: wipe the target disk or all disks. With the default
   `RAID_SUPERBLOCK_CLEAR=wiped`, it first zeroes the RAID superblocks on
   the disks that it wipes.
6. `apply-partition-layout`: create the declared GPT layout and LVM volumes.
7. `stream-image`: write the image.
8. `partprobe`, `parse-partitions`: read the new partition table and find the
   boot and root partitions.
9. `load-image-partition-layout`: with `PARTITION_LAYOUT_IMAGE_PATH`, read the
   layout from the written image and repeat steps 6 to 8 with it.
10. `check-filesystem`, `enable-lvm`, `mount-root`, `mount-boot`,
    `mount-shared-data`.
11. `grow-partition` and `resize-filesystem`, after the target root is mounted.

## Target Disk Selection

The `detect-disk` step uses the first rule that applies:

1. `device` in `PARTITION_LAYOUT`.
2. `DISK_DEVICE`. The path must exist and must be a block device.
3. `DISK_SERIAL` or `DISK_SERIAL_NUMBER` (see [Serial Lookup](#serial-lookup)).
4. Automatic detection (see below). `DISK_SELECTION` selects the rule:
   `prefer-nvme` (default) or `lsblk`.

If `PARTITION_LAYOUT` sets `device` and `DISK_DEVICE` has a different value,
BOOTy stops with a `disk device conflict` error before it wipes a disk.

`NVME_NAMESPACES` and RAID can set the disk device before this step. See
[NVMe Namespaces](#nvme-namespaces) and [Software RAID](#software-raid).

### Automatic Detection

BOOTy reads `/sys/block` and skips virtual devices: `loop*`, `sr*`, `ram*`,
`zram*`, `dm-*`, `md*`, `zd*` and `nbd*`. It also skips removable media unless
`BOOTY_ALLOW_REMOVABLE=true`. If BOOTy cannot read the `removable` attribute,
it treats the device as removable. It skips disks smaller than
`MIN_DISK_SIZE_GB`. BOOTy measures sizes in GiB (2^30 bytes) and rounds down.

From the remaining disks, BOOTy prefers an NVMe disk. Among disks of the same
kind (NVMe or not NVMe), it takes the largest disk.

Planned (#632): skip hidden NVMe multipath path nodes during disk discovery.

### lsblk Order Detection

With `DISK_SELECTION=lsblk` (preset by `CAPRF_LEGACY_COMPAT=true`), automatic
detection follows the CAPRF legacy scripts:

1. BOOTy runs `lsblk --nodeps --include 259,253` (NVMe and virtio disks), then
   `lsblk --nodeps --include 8` (SCSI and SATA disks).
2. It keeps the disks of at least `MIN_DISK_SIZE_GB` GiB, in `lsblk` order.
3. It takes the first disk.

This order does not skip removable media. A USB disk (major 8) can become the
target when no NVMe or virtio disk qualifies, also without
`BOOTY_ALLOW_REMOVABLE`. `DISK_DEVICE`, the serial lookup and
`PARTITION_LAYOUT.device` keep their normal precedence.

### Disk Names Are Not Stable

The kernel names disks in the order in which it finds them. On a host with
more than one disk of a bus, the names can change between boots: in a lab run
(TCAAS-862) the same 40 GB disk was `sda` in one boot and `sdb` in the next.
These selections can then pick another disk in the next boot:

- `DISK_SELECTION=lsblk` takes the first disk in `lsblk` order. When more
  than one disk of the selected bus (NVMe and virtio, or SCSI and SATA)
  qualifies, BOOTy logs the warning `lsblk disk selection is ambiguous` with
  the candidates.
- `prefer-nvme` takes the largest disk, and the name order decides between
  disks of the same size.
- `DISK_DEVICE=/dev/sdX` is not an automatic rule, but it names the disk
  by its kernel name and has the same problem.

On hosts with more than one disk, select the root disk by a stable value:

- `DISK_SERIAL_NUMBER` (CAPRF `RedfishHost.spec.rootDiskSelector.serialNumber`):
  the identifier that the [Serial Lookup](#serial-lookup) reads, for most
  disks the serial number. For a disk without a serial, the lookup reads the
  WWID (`device/wwid`). A failed lookup lists the identifiers that BOOTy saw.
- `MIN_DISK_SIZE_GB` excludes smaller disks, for example a boot or data
  disk. It does not help when the disks have the same size.

BOOTy runs without udev, so the ramdisk has no `/dev/disk/by-id` or
`/dev/disk/by-path` links; do not use them in `DISK_DEVICE`. BOOTy itself
creates only the `by-uuid`, `by-partuuid`, `by-label` and `by-partlabel`
links (`DISK_LINKS`), and only after the disk selection, for the target
chroot. So `DISK_DEVICE` and `deprovision.device` must be kernel names
(`/dev/sda`, `/dev/nvme0n1`): provisioning, hard deprovision and soft
deprovision reject a path below `/dev/disk/` at once.

### Serial Lookup

`DISK_SERIAL` and `DISK_SERIAL_NUMBER` are aliases. Both set
`provision.disk.serialNumber`. If the vars file sets both, the last line wins.
BOOTy uses the serial only when `DISK_DEVICE` is empty.

For each non-virtual disk, BOOTy reads the first identifier that it finds in
this order:

1. `/sys/block/<disk>/device/serial`
2. `/sys/block/<disk>/serial`
3. `/sys/block/<disk>/device/wwid`
4. `/sys/block/<disk>/device/vpd_pg80` (unit serial number)
5. `/sys/block/<disk>/device/vpd_pg83` (device identification)

The match is exact after BOOTy trims white space. If no disk matches in sysfs,
BOOTy compares the `SERIAL` column of `lsblk --nodeps --paths`. The serial
lookup skips removable media unless `BOOTY_ALLOW_REMOVABLE=true`, also with
`DISK_SELECTION=lsblk`.

The lookup fails when:

- no disk matches (the error lists the observed serials),
- more than one disk matches,
- the matching disk is smaller than `MIN_DISK_SIZE_GB`.

## Wipe Behaviour

Hard deprovisioning and decommission first crypto-erase every LUKS2 header
on the disks that they wipe (`crypto-erase` step, `DEPROVISION_CRYPTO_ERASE`,
see [Crypto-erase at deprovision](disk-encryption.md#crypto-erase-at-deprovision)).

`WIPE_DEPTH` selects what a wipe of a disk does. A wipe does not write over
all data. `quick` leaves the data in place. `thorough` ends with `blkdiscard`
of the whole disk: on most SSDs and NVMe disks the discarded blocks then read
as zeros or are no longer readable, so this works like an erase of the
complete disk, but the drive does not guarantee it. For a guaranteed erase
use `SECURE_ERASE`, or `DEPROVISION_SECURE_ERASE` at deprovisioning.

- `thorough` (default): BOOTy lists the partitions and the devices on top of
  the disk with `lsblk`. It stops the LVM logical volumes
  (`lvm lvchange -an`), dm-crypt mappings (`cryptsetup close`) and MD arrays
  (`mdadm --stop`) on the disk, the top ones first. For each partition it
  removes an LVM PV label (`lvm pvremove -ff -y`) or an MD superblock
  (`mdadm --zero-superblock`), runs `wipefs -af` and writes zeros to the first
  and the last MiB. Then it runs `sgdisk --zap-all` (MBR, GPT and the backup
  GPT at the end of the disk) and `wipefs -af` on the disk, writes zeros to the
  first and the last MiB of the disk and runs `blkdiscard` on the disk. A
  device without discard support only logs this. When the old partition table
  is written back, `blkid` and `wipefs` find no file system, PV, array or LUKS
  header in the partitions. A holder that cannot be stopped and a failed
  `wipefs` on the disk fail the wipe. This includes an active LV, dm-crypt
  mapping or MD array when `lvm`, `cryptsetup` or `mdadm` is not in the
  ramdisk (for example the slim flavor): the wipe fails. The other failed
  steps are logged, at INFO when the tool is missing.
  The wipe also runs before every image write of a provision (`wipe-disks`),
  so each provision discards the whole target disk. On a large thin
  provisioned LUN or a slow device the discard can take minutes; set
  `WIPE_DEPTH=quick` when that matters.
  Stopping a holder deactivates the whole LV or array: an LVM VG or MD array
  that spans the wiped disk and a disk that is not wiped stops, and the
  members on the other disk keep their labels, so the VG or array is
  incomplete afterwards. BOOTy removes labels only on the wiped disk.
- `quick` (preset by `CAPRF_LEGACY_COMPAT=true`): `sgdisk --zap-all` and then
  `wipefs -af` on the disk only. The partition contents stay: when the old
  partition table is written back, the LVM PVs and VGs, MD members and file
  systems (with their UUIDs) are found again. The legacy `wipe_all_disks` did
  less (`wipefs -af` on each disk).

BOOTy never wipes, discards or secure-erases a disk that is in use. Before
each of these operations it reads `/proc/self/mountinfo` and `/proc/swaps`.
A device counts as in use when it backs a mounted file system or an active
swap area, directly or through a device on top (LVM, dm-crypt and MD, through
`/sys/class/block/<dev>/slaves`); a partition in use makes its disk in use.
Such a disk is not touched:

- A selected disk (`DISK_DEVICE`, `DISK_SERIAL_NUMBER`, the detected install
  target, the deprovision disk) fails the wipe with `refusing to wipe <dev>:
  it backs ...`. With `WIPE_ALL_DISKS=true`, provisioning checks the selected
  target disk first and fails the same way.
- A wipe of all disks (hard deprovision without a disk override,
  `decommission`, `WIPE_ALL_DISKS=true`, secure erase of all disks) skips the
  disk with a WARN line naming it and the mount, and wipes the other disks.
  A deprovision then fails with `not wiped, disk in use: /dev/sdX`; the error
  names it also next to a disk whose wipe failed. Provisioning goes on. When
  every disk is in use, nothing is wiped and the run fails.

If `/proc/self/mountinfo` cannot be read, or sysfs (`/sys/dev/block`,
`/sys/class/block`, `/sys/fs/btrfs/<uuid>/devices`) is missing or does not
resolve, BOOTy refuses the wipe and the run fails. This also holds for
provisioning with `WIPE_ALL_DISKS=true`, which otherwise logs a failed disk
wipe and goes on.

The mount source counts too, for file systems that report an anonymous
device number: btrfs (with all devices of a multi-device btrfs) and bcachefs
(with every device of a `/dev/a:/dev/b` source). ZFS names a pool and
dataset, not a device, so a disk of a mounted ZFS pool is not found.

In the ramdisk nothing is mounted from a disk, so the check changes nothing
there. It protects a host that runs BOOTy in a privileged container, where
`/sys/block` lists the host disks. The check is limited to the mount
namespace of BOOTy: a disk that only another container or the host mounts is
not found, so do not run a deprovision in a container that sees host disks.

The boot medium is not protected: the ramdisk does not mount the ISO or USB
stick that it booted from, so a wipe of all disks wipes it like any other
disk.

"All disks" means every entry in `/sys/block` except the virtual devices listed
in [Automatic Detection](#automatic-detection). This includes removable media,
but not a removable drive without a medium, such as an empty BMC virtual
floppy. The success status and the `completed` ACK name such a drive
(`; not wiped, no medium: /dev/sdX`). A read-only disk can not be wiped and
fails a deprovision.

A deprovision that wipes all disks fails with `BOOTY-DSK-030` when BOOTy finds
no disk: a driver can be missing, a disk controller can be defective, or the bus
scan can take longer than `DISK_SETTLE_TIMEOUT_SEC`. The disks may then still
hold their data.

| Mode | Wipe behaviour |
| --- | --- |
| `provision` | Wipe of the target disk. With `SECURE_ERASE=true`, a hardware erase of the target disk. |
| `provision` with `WIPE_ALL_DISKS=true` | All disks: with `DISCARD_NVME=true`, `blkdiscard` on each NVMe disk, then a wipe of each disk. BOOTy logs failed disk wipes and continues, but the run fails when the selected target disk is in use, when every disk is in use or when the in-use check cannot be made; a disk in use is skipped. `SECURE_ERASE` has no effect. `DISK_DEVICE` does not limit the wipe. |
| `deprovision` (alias `hard`) | `DISK_DEVICE` set: wipe only that disk. `DISK_DEVICE` empty: wipe of all disks. BOOTy tries every disk. A disk that was not wiped, also because it is in use, fails the run, and the error names it. So does a host without any disk. With a mirror, `DISK_DEVICE` also wipes the second disk, and BOOTy tries both. `DEPROVISION_SECURE_ERASE=true` erases these disks in hardware instead. |
| `deprovision` with `WIPE_ALL_DISKS=true` | `DISK_DEVICE` empty: the legacy wipe of all disks (`blkdiscard` on NVMe with `DISCARD_NVME=true`, then a wipe of each disk). Errors and `DEPROVISION_SECURE_ERASE` are the same as in the row above. `DISK_DEVICE` set: wipe only that disk. |
| `soft-deprovision` (alias `soft`) | No wipe. BOOTy renames `grub.cfg` to `grub.cfg.bak` in `/boot/grub` (Debian) and `/boot/grub2` (RHEL) on the root partition. A `grub.cfg.bak` that already exists counts as done, so a rerun succeeds. If neither directory has a `grub.cfg` or a `grub.cfg.bak`, or the root cannot be unmounted after the rename, the run fails and BOOTy reports the error to `ERROR_URL`. |
| `decommission` | Removal of all EFI boot entries, then a wipe of all disks. BOOTy tries every disk. A disk that was not wiped, also because it is in use, fails the run, and the error names it. So does a host without any disk. With `DISCARD_NVME=true`, `blkdiscard` runs on each NVMe disk first. `DISK_DEVICE` and `SECURE_ERASE` have no effect; `DEPROVISION_SECURE_ERASE=true` erases the disks in hardware instead. |
| `dry-run` (or `DRY_RUN=true`) | No wipe. The dry-run checks do not write to disk. The disk check uses `DISK_DEVICE` or automatic detection and ignores `DISK_SERIAL`. |

Exceptions in the `wipe-disks` step:

- `IMAGE_MODE=ab` with `AB_PRESERVE_EXISTING=true` skips the wipe. BOOTy clears
  only the filesystem signatures of the target root slot before it streams the
  image. See [docs/ab-partitioning.md](ab-partitioning.md).
- A RAID config disables `WIPE_ALL_DISKS`. BOOTy wipes the
  RAID member disks in `setup-raid` and then wipes the array device.
- In deprovision modes, `DISK_DEVICE` must be an absolute `/dev/` path to a
  block device. `soft-deprovision` uses `DISK_DEVICE` or automatic detection to
  find the disk. It ignores `DISK_SERIAL`.

`IMAGE_MODE=partition` wipes the target disk again before it writes the
partitions.

### Secure Erase

`SECURE_ERASE=true` sets `provision.disk.secureErase`. BOOTy uses it only in
`provision` mode, for the target disk and for RAID member disks. Deprovision
modes ignore it and read `DEPROVISION_SECURE_ERASE`.

`DEPROVISION_SECURE_ERASE=true` sets `deprovision.secureErase`. Hard
deprovisioning and `decommission` then erase the disks of the table in
[Wipe Behaviour](#wipe-behaviour) instead of wiping them, also with
`WIPE_ALL_DISKS=true` and the `CAPRF_LEGACY_COMPAT` presets (`DISCARD_NVME`
then has no effect). With `DISK_DEVICE` set, hard deprovisioning erases only
that disk. The run ends with an error that names the disk when a disk can not
be erased:

- It fails on the errors of the table below, on a disk in use and when BOOTy
  finds no disk. This also holds for `decommission`. When BOOTy erases all disks,
  it tries every disk before it fails.
- USB sticks, volumes of a RAID controller and virtual disks often have no
  erase method, so a host with such a disk fails. A removable drive without a
  medium, such as an empty BMC virtual floppy, is left out.
- `AB_PRESERVE_EXISTING=true` keeps the disks, so hard deprovisioning fails
  with both options on, before it changes a disk.

`soft-deprovision` does not change the disk data and ignores the option.

BOOTy selects the erase method by the media type. A SCSI disk (`sd*`) with
the vendor `ATA` in `/sys/block/<disk>/device/vendor` is an ATA disk, also
behind a SAS HBA; other SCSI disks are SAS disks.

| Drive | Erase method | Error when |
| --- | --- | --- |
| NVMe | `nvme format <dev> --ses=1 --force` (User Data Erase) | the format fails, or `nvme` is missing |
| ATA (SATA) | ATA Security Erase with `hdparm` and the password `BOOTy-erase` | the drive has no ATA security feature set, is security-frozen, is locked with another password, or a `hdparm` command fails; `hdparm` is missing |
| SAS | SCSI `SANITIZE` with `sg_sanitize --quick`, the first action the drive accepts of crypto erase, block erase and overwrite with zeros; when it rejects all three, `FORMAT UNIT` with `sg_format --format --quick` | the drive rejects every method, or a method fails; `sg_sanitize` and `sg_format` are missing |
| Other (virtio, unknown vendor) | none | always |
| LUKS2 header (any media, deprovisioning) | not `SECURE_ERASE`: `cryptsetup luksErase`, then zeros over the header area with `dd` (see [Wipe Behaviour](#wipe-behaviour)) | the erase or its check fails (`BOOTY-DSK-029`); `cryptsetup` is missing. A device that cannot be read is skipped and named in the status, and the wipe after it runs as before. `DEPROVISION_CRYPTO_ERASE=false` skips the step |

A failed or unsupported secure erase fails the run by default. BOOTy does not
fall back to a signature wipe on its own.

#### ATA Password

An ATA Security Erase needs a password on the drive. BOOTy sets the fixed user
password `BOOTy-erase`, and the drive removes it when the erase succeeds. After a
failed erase or a canceled run BOOTy removes it itself. The password protects
nothing. It is fixed so that nobody is locked out:

- When the host loses power during the erase, the drive is `locked` after the
  next start and all reads fail. Run the same erase again: BOOTy repeats it with
  this password, and the drive is unlocked when the erase succeeds.
- To unlock the drive by hand:
  `hdparm --user-master u --security-unlock BOOTy-erase /dev/sdX`, then
  `hdparm --user-master u --security-disable BOOTy-erase /dev/sdX`.
- A drive that is locked with another password fails the run.

#### Erase Times

An erase of an SSD or NVMe disk takes seconds to minutes. An overwrite of a large
hard disk (ATA Security Erase, `SANITIZE` overwrite or `FORMAT UNIT`) can take
many hours, and BOOTy erases one disk after the other. `hdparm -I` shows the time
that an ATA drive expects. Before you turn the erase on:

- Set the timeout of the caller to more than the sum of these times. A caller that
  ends the run early and cuts the power leaves an ATA drive locked, see above.
- Make sure that the token lives as long as the erase, or that BOOTy can renew it
  with `TOKEN_URL`. With an expired token the final status gets a `401`, and
  the caller sees a timeout although the erase succeeded. See
  [Token renewal and expiry](caprf-integration.md#token-renewal-and-expiry).

The default and the GoBGP release initramfs ship every erase tool: `nvme`
(nvme-cli), `hdparm`, `sg_sanitize` and `sg_format` (sg3-utils) and
`cryptsetup`. The slim and micro flavors ship none of them; there a secure
erase fails with `the nvme tool is not in the initramfs` (or `hdparm`, or
`sg_sanitize is not in the initramfs, sg_format is not in the initramfs`),
and the crypto-erase of a disk with a LUKS2 header fails, unless
`DEPROVISION_CRYPTO_ERASE=false`. In slim, `SECURE_ERASE_FALLBACK=wipe`
wipes the disk instead. Micro has no `wipefs` either, so the fallback wipe
fails there too; use a flavor or a custom initramfs with the tools.
`SECURE_ERASE_FALLBACK` does not cover a failed LUKS2 crypto-erase.

`SECURE_ERASE_FALLBACK=wipe` (YAML `provision.disk.secureEraseFallback`)
allows the fallback: BOOTy logs a `WARN` line with the erase error, wipes the
disk like without `SECURE_ERASE` (`WIPE_DEPTH`) and adds
`; secure erase not done, wiped instead (SECURE_ERASE_FALLBACK=wipe): <disks>`
to the success status and the standby deprovision ACK. A wipe is not an
erase: the data stays on the media. The default `fail` (or no value) fails
the run.

`CAPRF_LEGACY_COMPAT` does not depend on the fallback: its preset
`WIPE_ALL_DISKS=true` wipes every disk and ignores `SECURE_ERASE`, like the
legacy `wipe_all_disks`. `DEPROVISION_SECURE_ERASE` is not ignored there. The
plain wipe (`SECURE_ERASE=false`, the default) does not change.

### Failed Image Writes

When a whole-disk or QCOW2 write fails, or the checksum does not match, BOOTy
writes zeros to the first and the last 1 MiB of the target disk. This removes
the partition table and the backup GPT, so the machine cannot boot a partial
image. When BOOTy writes into partitions (A/B mode or `PARTITION_LAYOUT`), it
writes zeros to the first and the last 1 MiB of each target partition that it
changed.

## Software RAID

`provision.disk.raid` is a list of md arrays. The vars file has no RAID key
(see [Configuration Sources](#configuration-sources)).

| Field | Rule |
| --- | --- |
| `name` | `mdN` (for example `md0`) or `md/<name>`. No `/dev/` prefix. Names must be unique. |
| `level` | `0`, `1`, `5`, `6` or `10` |
| `devices` | Member block devices. BOOTy removes duplicates. A device must not be in two arrays. |

Minimum number of unique member devices:

| Level | Minimum devices |
| --- | --- |
| 0, 1 | 2 |
| 5 | 3 |
| 6, 10 | 4 |

Config validation and `setup-raid` both check these rules. `setup-raid` checks
them before it changes a disk.

The `setup-raid` step:

1. Selects the target device. If `DISK_DEVICE` is set, it must name one of the
   array devices. With one array and no `DISK_DEVICE`, the target is
   `/dev/<name>`. With more than one array, `DISK_DEVICE` is required.
2. Wipes each member disk (`WIPE_DEPTH` wipe, or hardware erase with
   `provision.disk.secureErase`).
3. Creates each array with
   `mdadm --create /dev/<name> --level <level> --raid-devices <n> --run --force --metadata 1.2 <devices>`.

## Disk Mirroring

`DISK_MIRRORING_MODE` mirrors the installed system with RAID1 across two
disks, like the CAPRF legacy provisioner: root as `/dev/md2`, a separate
`/boot` as `/dev/md1`. `raid-1` needs a pair of disks with equal size and
sector size, `auto` falls back to one disk, `none` is the default. See
[Configuration](configuration.md#disk-and-image) and the `DISK_MIRRORING_MODE`
row of the README for the full rules.

The quick wipe (`WIPE_DEPTH=quick`, preset by `CAPRF_LEGACY_COMPAT`) does not
clear the metadata 1.0 superblocks at the end of old member partitions, so a
replicated partition table would bring them back. So BOOTy zeroes the
superblock of every `linux_raid_member` (whole disks and partitions) after
`stop-raid` stopped the arrays. `RAID_SUPERBLOCK_CLEAR` selects the disks:
`wiped` (default) zeroes them in `wipe-disks`, only on the target disk and the
mirror disk, or on every disk with `WIPE_ALL_DISKS=true`; `all` (preset by
`CAPRF_LEGACY_COMPAT`) zeroes them in `stop-raid` on every disk, like
`clear_mdadm_superblocks` of the legacy provisioner. Hard deprovision zeroes
them on the disks it wipes: with a device override the selected disk and its
mirror companion, else every disk. BOOTy never assembles existing arrays while it provisions: the
ramdisk has no `mdadm.conf`, so a scan would also start foreign or stale
arrays. The installed system gets `/etc/mdadm/mdadm.conf` (and
`/etc/mdadm.conf`) with the legacy line `AUTO +imsm +1.x -all` and the
`ARRAY` lines of `/dev/md2` and `/dev/md1`. It also gets
`/etc/dracut.conf.d/90-booty-mirror.conf`, which adds the `mdraid` module,
sets `mdadmconf="yes"` and adds `rd.md.uuid=<uuid>` of each array to the
initramfs command line. Without it, a dracut initramfs (Ubuntu 26.04) does
not assemble the arrays. initramfs-tools ignores the file.

On UEFI, the `create-mirror-efi-boot-entry` step copies the ESP to the second
disk and creates the firmware boot entry `<label>-disk2` for it (for example
`ubuntu-disk2`), like `raid_configure_efibootmgr` of the legacy provisioner.
The removal of old boot entries also removes `<label>-disk2`.
`EFI_BOOT_ENTRY_REQUIRED=false` applies to this entry too. Without EFI
variables, the step checks that the ESP has the removable fallback loader
(`EFI/BOOT/BOOTX64.EFI` or `BOOTAA64.EFI`), copies the ESP and skips the
entry.

### ESP Synchronization

The ESP is no RAID member, because the firmware reads it directly. BOOTy copies
it to the second disk once during provisioning. So that later bootloader
updates in the installed system reach both disks, the `install-esp-sync` step
installs the `booty-esp-sync` service into every mirrored target with an ESP:

| Path in the installed system | Content |
|---|---|
| `/usr/local/libexec/booty-esp-sync` | The helper, copied from `/usr/lib/booty/booty-esp-sync` of the ramdisk |
| `/etc/systemd/system/booty-esp-sync.service` | The unit, with the PARTUUIDs of both ESPs on the command line |
| `/etc/systemd/system/multi-user.target.wants/booty-esp-sync.service` | The link that enables the unit |
| `/etc/booty/esp-sync.conf` | The PARTUUIDs of both ESPs (`source_partuuid`, `destination_partuuid`) |

The service starts when `/boot/efi` is mounted. At start and after each change
below `/boot/efi` it finds the ESP that is mounted, selects the other ESP by
its PARTUUID (never by the FAT UUID, which both copies share), mounts it at
`/run/booty/esp-sync` and makes it an exact copy: new and changed files are
written through a staging directory on the destination, files that are gone
from the source are removed. It holds `/run/lock/booty-esp-sync.lock` while it
copies and writes `/run/booty/esp-sync.ready` after each copy. After a boot
from one disk of a degraded mirror, the other ESP is missing: the service logs
this once and keeps watching, it does not fail.

To turn it off, disable the unit in the installed system, for example with a
post-provision command or cloud-init:

```sh
systemctl disable --now booty-esp-sync.service
```

`systemctl mask booty-esp-sync.service` also keeps a later package or script
from enabling it again. Without the service, copy the ESP to the other disk
after each bootloader update.

## NVMe Namespaces

`NVME_NAMESPACES` is a JSON list with one entry per NVMe controller:

```json
[
  {
    "controller": "/dev/nvme0",
    "namespaces": [
      {"label": "os", "sizePct": 20},
      {"label": "data", "sizePct": 80, "blockSize": 4096}
    ]
  }
]
```

| Field | Rule |
| --- | --- |
| `controller` | Controller character device, `/dev/nvmeN`. Each controller can occur only once. |
| `namespaces` | At least one entry. The sum of `sizePct` must not exceed 100. |
| `label` | Required. BOOTy uses it only in log messages. |
| `sizePct` | `1` to `100`, a percentage of the controller capacity (`tnvmcap`). |
| `blockSize` | `512` (default) or `4096`. |

For each controller, the `setup-nvme-namespaces` step:

1. Reads `nvme id-ctrl`. The controller must support more than one namespace
   (`nn` greater than 1), and must report a valid controller ID (`cntlid`,
   0 to 65519), or the step fails before anything is deleted.
2. Deletes all existing namespaces, including inactive ones
   (`nvme list-ns --all`).
3. Creates each namespace with `nvme create-ns` and attaches it with
   `nvme attach-ns -c <cntlid>`, using the controller ID from step 1.

The step fails if it creates no namespace. If `DISK_DEVICE` is empty, BOOTy
sets the target disk to the first namespace that it created on the first
controller, for example `/dev/nvme0n1`. BOOTy does not reset namespaces during
deprovisioning.

## Partition Layout

`PARTITION_LAYOUT` is a JSON object that declares a GPT layout. BOOTy creates
the layout on the target disk and then streams the root filesystem of the
source image into the partition or logical volume with mountpoint `/`.

```sh
export PARTITION_LAYOUT='{"partitions":[{"label":"EFI","sizeMB":512,"filesystem":"vfat","mountpoint":"/boot/efi"},{"label":"root","filesystem":"ext4","mountpoint":"/"}]}'
```

Layout rules (`config.ParsePartitionLayout`):

- `table` must be `gpt` or empty. `device` must be an absolute, clean path.
- 1 to 128 partitions. Labels are required, unique, at most 36 characters, and
  use only letters, digits, space, `-`, `_` and `.`.
- `sizeMB` is in MiB. `0` or no value fills the remaining space. Only the last
  partition can do this.
- `filesystem` is `vfat`, `ext4`, `xfs`, `swap` or empty.
- A `mountpoint` needs a `filesystem`. A swap partition has no `mountpoint`.
  Mountpoints are unique, and exactly one is `/`.
- `mountOptions` is one fstab options token without white space, for example
  `defaults,noatime`.
- `typeGUID` must be a UUID. Without it, BOOTy sets the type from the
  filesystem: EFI system partition for `vfat`, Linux swap for `swap`, Linux
  filesystem for all others. The LVM physical volume partition gets the Linux
  LVM type.
- BOOTy rejects unknown JSON fields and trailing content.

Runtime rules for layouts outside A/B mode:

- `IMAGE_MODE` must be `whole-disk` or empty.
- A logical volume cannot use `/boot/efi`. `/boot` and the mountpoints below
  it other than `/boot/efi`, `/etc`, `/etc/booty`, `/proc`, `/sys`, `/dev`
  and `/run` are not supported. A separate `/etc` would hold the new fstab,
  which the boot cannot read before it mounts `/etc`. The EFI fallback loader
  reads `/boot/grub` and its marker in `/etc/booty` from the root
  filesystem. `vfat` is supported for `/boot/efi` only.
- Mountpoints must be clean paths (`/var`, not `/var/`) without white space,
  control characters or backslashes, and unique.

`IMAGE_SOURCE_ROOT_LABEL` or `IMAGE_SOURCE_ROOT_PARTITION` selects the source
image partition to copy. They are mutually exclusive. Without them, BOOTy uses
the source root selection rules of
[docs/ab-partitioning.md](ab-partitioning.md#source-root-selection).

After `mount-root`, BOOTy writes `/etc/fstab` in the target root. Each entry
uses `PARTLABEL=<label>`, a logical volume `/dev/<volumeGroup>/<name>`. BOOTy
reads the root filesystem type of the streamed image with `blkid`. Default
options are `defaults`, and `umask=0077` for `/boot/efi`. `mountOptions`
replaces the default, for example `nodev,nosuid,noexec`. BOOTy writes the
entries in layout order, partitions first; systemd orders nested mounts
itself.

A layout cannot declare `tmpfs`, so BOOTy keeps the `tmpfs` lines of the image
`/etc/fstab`, for example `/dev/shm` with `nodev,nosuid,noexec`, and appends
them. A mountpoint of the layout replaces the `tmpfs` line for the same path,
and the first line of a repeated mountpoint is kept. All other lines of the
image are dropped. A kept `tmpfs` also covers paths that the layout leaves on
the root: `tmpfs /var` with a layout that has only `/var/log` makes the rest of
`/var` volatile and hides what BOOTy wrote there. The log names the kept
mountpoints. BOOTy creates missing ones, as systemd cannot do that on a
read-only root. An image `/etc` or `/etc/fstab` that is an absolute symlink or
a symlink out of the root fails in `write-fstab`. This also applies to A/B
mode.

The new root partition has another PARTUUID than the one of the image. So BOOTy
clears `GRUB_FORCE_PARTUUID`, which Ubuntu images of some clouds set, in
`/etc/default/grub.d/99-booty-partuuid.cfg`. An image without `update-grub` must not
name its own partition in `grub.cfg`.

With Secure Boot off, BOOTy writes only the image root into the layout; the ESP
of the image is not copied. `install-efi-fallback` puts BOOTy's removable fallback loader
(`EFI/BOOT/BOOTX64.EFI` or `BOOTAA64.EFI`, with a `grub.cfg` that loads the
GRUB configuration of the root) on the new ESP, as in A/B mode, and
`create-efi-boot-entry` points the firmware at it. This loader has no signature.

With Secure Boot on, or with `SECUREBOOT_REENABLE=true`, BOOTy also copies the
ESP of the image into the `/boot/efi` partition of the layout, and starts the
root through the shim and GRUB of Ubuntu or Debian that it has. BOOTy does the
same on a UEFI host whose EFI variables it cannot read
(`EFI_BOOT_ENTRY_REQUIRED=false`), even if Secure Boot is off there, because it
does not know the state.

Before the wipe, `check-secureboot-loader` fails with `BOOTY-EFI-014` when the
layout has no `vfat` partition for `/boot/efi`, when the image has no signed
loader, or when it is a qcow2 image, and with `BOOTY-EFI-017` when the
`/boot/efi` partition is smaller than the ESP of the image. The limits are
those of [A/B mode](ab-partitioning.md#secure-boot). It also refuses
`PARTITION_LAYOUT_IMAGE_PATH` with `BOOTY-EFI-014`: BOOTy reads that layout
only after the wipe, and does not copy the ESP of the image then. Disk
encryption has its own loader.

### Data Mountpoints

Every partition and logical volume with a mountpoint other than `/` and
`/boot/efi` is a data mountpoint, for example `/var`, `/var/log`,
`/var/log/audit`, `/var/tmp`, `/home` and `/tmp` of a CIS layout. In
`mount-shared-data`, after `mount-boot`, BOOTy:

1. Seeds each new, empty data filesystem from the directory with the same
   path in the written root: files, directories and symlinks with owners,
   modes, timestamps and extended attributes, so POSIX ACLs, file
   capabilities and security labels are kept. A nested mountpoint (`/var/log`
   below `/var`) is created as an empty directory in its parent; its content
   goes to its own filesystem. A missing directory leaves the filesystem
   empty.
2. Mounts the data filesystems below the target root, parents first, without
   the `mountOptions`, so the later steps can write to them. The installed
   system mounts them with the options from `/etc/fstab`.

The root keeps its copy of these directories under the mounts. Size the root
for the full image root. A seed that stops halfway is cleaned and repeated on
the next run.

### Layout Sources

BOOTy takes the layout from the first of these that is set:

1. `PARTITION_LAYOUT` (the JSON in the vars).
2. `PARTITION_LAYOUT_URL`: an HTTPS URL of the JSON document. Plain HTTP needs
   `IMAGE_ALLOW_INSECURE_HTTP=true`. `fetch-partition-layout` fetches it
   (at most 1 MiB, retried on network and read errors and on HTTP 408, 429
   and 5xx) before any disk is changed. A redirect from HTTPS to plain HTTP
   fails.
3. `PARTITION_LAYOUT_IMAGE_PATH`: the absolute path of the JSON document in
   the root of the image, for example `/usr/share/vendor/layout/*.json`. A
   pattern (Go `filepath.Match` syntax) must match exactly one regular file;
   the file and its directories must not be symlinks. BOOTy writes the image
   whole-disk, finds its root as usual (`ROOT_PARTITION_LABEL`,
   `ROOT_PARTITION_NUMBER`), reads the file from the root mounted read-only,
   then creates the layout and writes the image root into it. The image is
   downloaded and written twice. The root that BOOTy reads the file from is
   the partition of the whole-disk write that root detection selects; the
   root that it copies is selected by `IMAGE_SOURCE_ROOT_LABEL` or
   `IMAGE_SOURCE_ROOT_PARTITION`, so set both to the same partition in an
   image with more than one root. The image root must be a plain partition
   filesystem, not LVM or LUKS. If this step stops, a resumed run
   (`BOOTY_RESUME`) wipes the disk and writes the image whole-disk again.

A layout from a URL or the image must not set `device`; select the disk with
`DISK_DEVICE` or `DISK_SERIAL_NUMBER`. These two sources need
`IMAGE_MODE=whole-disk` and cannot be combined with `DISK_MIRRORING_MODE`.
So an image can ship its default layout, and the vars of a host override it
with `PARTITION_LAYOUT` or `PARTITION_LAYOUT_URL`. With `BOOTY_RESUME`, the
checkpoint keeps a layout from a URL or the image, so a resumed run uses the
layout on the disk.

```sh
export PARTITION_LAYOUT_IMAGE_PATH="/usr/share/vendor/layout/*.json"
export IMAGE_SOURCE_ROOT_LABEL="cloudimg-rootfs"
```

In A/B mode, BOOTy generates the layout from the `AB_*` variables and ignores
`PARTITION_LAYOUT`.

### LVM

The `lvm` object adds one volume group on one layout partition:

```sh
export PARTITION_LAYOUT='{"partitions":[{"label":"EFI","sizeMB":512,"filesystem":"vfat","mountpoint":"/boot/efi"},{"label":"lvm"}],"lvm":{"volumeGroup":"sysvg","pvPartition":2,"volumes":[{"name":"swap","sizeMB":4096,"filesystem":"swap"},{"name":"root","filesystem":"ext4","mountpoint":"/"}]}}'
```

- `pvPartition` is the 1-based index of the physical volume partition. That
  partition has no `filesystem` and no `mountpoint`.
- Each volume has a unique `name`. Its size is `sizeMB` (`lvcreate -L`) or
  `extents` (`lvcreate -l`, for example `50%VG`), not both. A volume without
  both uses `100%FREE` and must be the last volume.
- The root volume is `/dev/<volumeGroup>/<name>`.

BOOTy checks for the `lvm` tool before `wipe-disks`. Then it runs
`lvm pvcreate -f`, `lvm vgcreate` (skipped if the volume group exists) and
`lvm lvcreate`, and formats each volume.

## Root Partition Detection

The `parse-partitions` step finds the root partition with the first rule that
applies:

1. `PARTITION_LAYOUT` or A/B mode: the partition or logical volume with
   mountpoint `/`.
2. `ROOT_PARTITION_LABEL`: the partition with this GPT partition name. The match
   ignores case. The partition must have the Linux filesystem type or a
   Discoverable Partitions root type (see below). BOOTy fails if the label
   matches more than one partition or no partition.
3. `ROOT_PARTITION_NUMBER`: the partition with this 1-based number. It must
   have the Linux filesystem type or a Discoverable Partitions root type.
4. Automatic detection.

`ROOT_PARTITION_LABEL` and `ROOT_PARTITION_NUMBER` are mutually exclusive.

Automatic detection uses only partitions with the Linux filesystem type (GPT
`0FC63DAF-8483-4772-8E79-3D69D8477DE4` or MBR `83`) or a root type of the
Discoverable Partitions Specification for x86-64
(`4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709`, as in the Ubuntu 26.04 cloud image)
or arm64 (`B921B045-1DF0-41C3-AF44-4C6F280D3FAE`). The labels and numbers
above accept the same types. `GROW_PARTITION=last-linux` still uses only the
Linux filesystem type:

1. If exactly one candidate is named `root` or `/` (case is ignored), BOOTy
   uses it. If more than one has these names, BOOTy fails.
2. If there is only one candidate, BOOTy uses it.
3. If there is more than one candidate, BOOTy checks their content. It mounts
   each candidate read-only without journal replay, in partition table order.
   It selects the first candidate that has a regular file `/etc/os-release`, or
   both an `/etc` and a `/usr` directory. If no candidate matches, BOOTy fails.

`soft-deprovision` uses only rules 1 and 2 of automatic detection.

## Boot Partition and Separate /boot

BOOTy uses the first EFI system partition of the written image as the boot
partition. With `PARTITION_LAYOUT`, it uses the partition with mountpoint
`/boot/efi`. The `mount-boot` step mounts it at `/boot/efi` in the target root.
Without an EFI system partition, BOOTy logs a warning and skips the mount.

For mirrored whole-disk images, BOOTy reads the image `/etc/fstab`, identifies
the separate `/boot` partition (or the GPT XBOOTLDR partition), mirrors it as
`/dev/md1`, and mounts that array before GRUB and initramfs updates. Ambiguous
extra Linux partitions are rejected. For other whole-disk images whose root has
no `/boot/grub`, BOOTy mounts the `/boot` entry of the image `/etc/fstab`.

A/B mode and `PARTITION_LAYOUT` have no separate `/boot`. When the image has one,
`stream-image` copies its files into `/boot` of the new root. This applies to an
XBOOTLDR partition, as in the Ubuntu 24.04 cloud image, and to a Linux partition with
the GPT name `boot` next to another Linux or LVM partition. It replaces files that the
root of the image has below the mountpoint `/boot`.

BOOTy reads the image a second time for this, because `/boot` can come before the root
in the image:

- **Image source:** it must give the same image twice. BOOTy compares the SHA-256 of the
  partition with the one of the first read, also without `IMAGE_CHECKSUM`. When the
  server returns another image, the step fails and the retry writes the root again. A
  signed URL must stay valid until the end of the second read. Sources that can be read
  only once are not supported; the check before the wipe already reads the image.
- **Space:** the new root holds a temporary copy of the partition and then its files.
  The root partition of the image must also fit into it.
  BOOTy checks this before the wipe (`BOOTY-IMG-011`). An upgrade compares it with the
  real size of the target slot, before it erases that slot. Without a fixed size there is
  no check before the wipe: for a root partition with the rest of the disk, and for a
  logical volume with `extents` or without `sizeMB`. If the space is then not enough, the
  installation fails with the same code after the wipe.
- **GRUB:** the `grub.cfg` of the image does not fit the merged `/boot`. So the image needs
  `/usr/sbin/update-grub` or `/sbin/update-grub`. BOOTy can check this only after it
  wrote the root, and then fails with `BOOTY-IMG-010`. An upgrade clears the target slot.
- **Failure:** an A/B upgrade clears the target slot, and the active slot still boots. A
  new installation reports the error and has no bootable system, like after any failed
  `stream-image`.

BOOTy refuses the image before the wipe (`BOOTY-IMG-010`) when `/boot` is not
ext2/3/4, when more than one partition can be `/boot`, with disk encryption, and with
`PARTITION_LAYOUT_IMAGE_PATH`. Then put `/boot` on the root filesystem of the image and
remove the partition. Limits:

- The partition table does not show other separate `/boot` partitions, for
  example in an MBR image with two Linux partitions. BOOTy does not refuse them.
- BOOTy cannot read the partition table of a qcow2 image before the wipe. It
  refuses such an image only before it copies the root, also with an ext4 `/boot`.

## Filesystem Check, Partition Growth and Resize

`check-filesystem` checks the root partition before BOOTy mounts it:

| Filesystem | Command | Result |
| --- | --- | --- |
| ext2/3/4 (and unknown types) | `e2fsck -fy` | Exit codes 1 to 3: BOOTy logs a warning and continues. Exit code 4 or higher, or an interrupted run: BOOTy fails. Without `e2fsck`, BOOTy skips the check. |
| XFS | `xfs_repair -n` | Any error fails the step. |
| Btrfs | `btrfs check --readonly` | Any error fails the step. |
| vfat | none | BOOTy fails. vfat is supported only for the EFI system partition. |

`grow-partition` runs `growpart --update on <disk> <root partition number>`.
`NOCHANGE` (the partition already fills the space) is not an error. By default
BOOTy grows only the root partition. If the root partition is not the last
partition, it usually cannot grow. With `PARTITION_LAYOUT` or in A/B mode,
BOOTy skips this step.

With `GROW_PARTITION=last-linux` (preset by `CAPRF_LEGACY_COMPAT=true`), BOOTy
grows the last GPT Linux filesystem partition instead, like `provision.sh`,
also when it is a data partition after the root. When that partition is not
the root, BOOTy runs `e2fsck -p -f` on it before `growpart`, and
`resize-filesystem` resizes it offline with `resize2fs`; the root keeps its
size. Without a GPT Linux partition (for example an MBR image), BOOTy grows
the root.

`last-linux` assumes ext4 on a data partition after the root, like
`provision.sh`. With XFS or btrfs there, `e2fsck` fails before `growpart`
changes the partition table: the run fails, and no data is lost. The BOOTy
ramdisk ships `e2fsck`. Without it, BOOTy logs a warning and skips the
check; `growpart` then enlarges the partition and the offline resize fails
for XFS or btrfs (they grow only when mounted), so the run fails after the
table change. The
partition only grows, so the data stays, but the filesystem keeps its size.

`resize-filesystem` grows the root filesystem. It tries `resize2fs <device>`,
then `xfs_growfs <mountpoint>`, then `btrfs filesystem resize max <mountpoint>`.
It fails for vfat.

## Image Formats

BOOTy detects the image format from the magic bytes of the download, not from
the URL. After a decompression it detects again, so a `.qcow2.lz4` is found
too. The file name does not matter.

| Format | Magic | Published by T-CaaS | Write |
| --- | --- | --- | --- |
| raw | none of the others | image builder `IMAGE_COMPRESSION=none` | stream |
| lz4 frame (`.lz4`), also without content checksum (`--no-frame-crc`) and with several frames | `04 22 4d 18` | default bare-metal image (`.raw.lz4`) | stream |
| zstd (`.zst`), also several frames | `28 b5 2f fd` | image builder option (`.raw.zst`) | stream |
| gzip (`.gz`), also several members (`pigz`) | `1f 8b` | older images and the CAPRF e2e image for old deployers | stream |
| xz | `fd 37 7a 58 5a 00` | none | stream |
| bzip2 | `42 5a 68` | none | stream |
| QCOW2 v2 and v3, also compressed | `QFI\xfb` | next to every `.raw.lz4` | stage in RAM |
| VMDK, OVA, OVF | | none | rejected |

BOOTy converts a QCOW2 image to raw in process; the ramdisk has no
`qemu-img`. QCOW2 versions 2 and 3 work, with zlib or zstd compressed clusters
and extended L2 entries. A QCOW2 image must be self-contained: BOOTy rejects
images with a backing file, an external data file or encryption, a truncated
image (a table or cluster past the end of the file), and an image whose
virtual size is larger than the target disk. See
[README.md](../README.md#caprf-mode) for the image source rules.

An `oci://` source must have one layer that is not `text/plain`. An artifact
of the T-CaaS image builder has more (the image, its ansible facts and an
optional QCOW2): BOOTy then takes the one
`application/vnd.tcaas.node-image+raw*` layer (`+raw.lz4` or `+raw.zst`).
Two such layers fail the pull. BOOTy downloads an artifact layer (any media
type that is not a container layer type) as it was pushed, checks it against
the layer digest and decompresses it itself, like an HTTP download: a
`download` scope `IMAGE_CHECKSUM` is the digest of the pushed `.raw.lz4` or
`.raw.zst` file. A container layer (`application/vnd.oci.image.layer.v1.tar+gzip`
and the other container types) loses its transport compression first, as
before.

### Streaming and Staging

A **stream** is one pipeline: download, decompress, write to the target disk.
It holds only the copy buffer and the window of the decompressor in RAM
(about 20 MiB for lz4 and gzip, 35 MiB for zstd; `BenchmarkStreamPeakHeap` in
`pkg/image`), whatever the image size. Raw and compressed raw images stream
in every image mode: whole-disk, `ab`, a `PARTITION_LAYOUT` root and disk
mirroring (BOOTy writes the first disk and builds the RAID1 afterwards, see
[Disk Mirroring](#disk-mirroring)).

**Staging** keeps the image in a tmpfs at `/tmp/booty-ramdisk`, which is RAM.
Two cases need it:

- A QCOW2 image: its tables point anywhere in the file, so BOOTy downloads it,
  converts it to a sparse raw file in the same tmpfs and writes that.
- `IMAGE_MODE=partition`: BOOTy downloads and decompresses the whole image and
  attaches it to a loop device.

The ramdisk has no swap, so the staged image must fit in the free RAM. BOOTy
sizes the tmpfs at 3/4 of `MemAvailable` (4 GiB when `/proc/meminfo` cannot be
read). For a QCOW2 image the tmpfs holds the QCOW2 file and the allocated part
of the converted raw file at the same time. An image that does not fit fails
with `staged image does not fit (tmpfs N MiB, MemAvailable M MiB); use a
.raw.lz4 image or IMAGE_STREAM` and code `BOOTY-IMG-007`, without a retry,
instead of exhausting the RAM.

`IMAGE_STREAM=true` (YAML `provision.image.stream`) forbids staging:

| Case | With `IMAGE_STREAM=true` |
| --- | --- |
| Raw or compressed raw image | No change: it streams. |
| QCOW2 image | The run fails with `BOOTY-IMG-004` before the disk wipe: the pre-wipe probe reads the first bytes of the image, of an `http(s)://` source and, only with `IMAGE_STREAM=true`, of the selected `oci://` layer. Use the `.raw.lz4` image. |
| `IMAGE_MODE=partition` | The config is invalid. Use `whole-disk`. |

`IMAGE_STREAM` is off by default; then QCOW2 images and partition mode stage
as before. Set it in CAPRF with `additionalVars: {IMAGE_STREAM: "true"}`.
BOOTy logs the RAM high-water mark of the image step as `image step memory`
(`peak_used_mib`, `min_available_mib`, `total_mib`) in every mode.

Failures of a stream:

- **Checksum**: BOOTy hashes the bytes while it writes them
  (`IMAGE_CHECKSUM_SCOPE` selects the downloaded or the decompressed bytes).
  The disk is written before the digest is known: on a mismatch BOOTy zeroes
  the first and the last MiB of the target (see
  [Failed Image Writes](#failed-image-writes)) and fails with `BOOTY-IMG-003`,
  without a retry.
- **Download or write error**: BOOTy zeroes the first and the last MiB too.
  `stream-image` retries up to three times, each time with a new download
  from the first byte. Only with `IMAGE_RESUME=true` BOOTy continues a broken
  HTTP download within the attempt (see [Faster Image Writes](#faster-image-writes)).
- **Truncated download**: the decompressors fail on a truncated stream. A raw
  image without `IMAGE_CHECKSUM` is only as complete as the HTTP response
  (`Content-Length` or chunked end); set `IMAGE_CHECKSUM` to detect a short
  raw image.

### Faster Image Writes

Two options skip image writes that do not change what the disk reads back.
Both are off by default and apply only to whole-disk streaming of raw and
compressed raw images (not to QCOW2 images, `ab`, `partition` or a
`PARTITION_LAYOUT` root):

- `IMAGE_SPARSE_WRITE=auto`: BOOTy checks the image in 64 KiB blocks and does
  not write the all-zero blocks. It zeroes each run of them with one
  `fallocate(PUNCH_HOLE)` on the disk. The kernel sends that to the device as
  WRITE ZEROES, which the device may carry out by deallocating, and fails
  instead of writing zeros itself when the device cannot guarantee that the
  range reads back as zeros. So the option does not depend on an earlier
  wipe: old data never shows through a skipped block. When a punch fails,
  BOOTy logs `hole punch failed, writing zeros from here on` and writes the
  zeros, as with `off`.
- `IMAGE_SKIP_UNCHANGED=true`: BOOTy reads each 64 KiB data block of the disk
  and writes it only when it differs. All-zero blocks are always zeroed (with
  `IMAGE_SPARSE_WRITE=auto` by a punch) or written: the old OS may have
  trimmed them, and a deallocated block need not read back as zeros later. A reinstall of the image that is already on
  the disk writes only the blocks that the quick wipe or the last boot
  changed. Use it only on disks that read a deallocated block the same way
  every time (NVMe with deterministic read after deallocate, SATA with DRAT),
  or where the installed OS never discards: a data block that the old OS
  trimmed may still return its old content when BOOTy compares it, and other
  content later. BOOTy cannot tell from the block device which blocks are
  deallocated. It still downloads the whole image. On a disk that holds a
  different image it reads every block in addition to writing it. The option
  needs `WIPE_DEPTH=quick` without `SECURE_ERASE` and `DISCARD_NVME`: after a
  discard or an erase a block need not read back the same after the reboot,
  so the config is invalid otherwise.

Both options log `image write skipped blocks` with `punched_zero_bytes`,
`unchanged_bytes` and `written_bytes`. `IMAGE_CHECKSUM` is computed from the
stream before the write, so it still covers every byte of the image.
`BenchmarkStreamZstd` in `pkg/image` measures the options on a synthetic image
(`-image.bench-target` selects a block device).

Two options make HTTP downloads more robust or faster, in every image mode.
Both need a server that sends `Accept-Ranges: bytes`, a strong `ETag` and a
`Content-Length`, like common static file servers and object stores; without
them, or with `Content-Encoding`, BOOTy logs `image server does not offer
ranges with a strong ETag and a length` and downloads in one GET. A range that
fails for good (changed image, client error) stops the other ranges at once. Every ranged GET carries `If-Range`
and `If-Match` with that ETag, and the `Content-Range` must name the same
start and size, so the bytes always come from the same image. When the image
changed on the server, the attempt fails. A client error (`403`, `404`,
`416`) fails it at once.

- `IMAGE_RESUME=true`: when the body breaks (connection reset, the 2 minute
  stall timeout), BOOTy requests the rest with `Range: bytes=<received>-`
  at once and then with backoff, up to 5 times per download, and the
  decompressor and the checksum continue as if nothing happened. Without the
  option a break fails the attempt and the step retry downloads from the
  first byte.
- `IMAGE_PARALLEL_RANGES=N`: BOOTy downloads an image larger than 8 MiB as N
  ranged GETs of 8 MiB at a time and passes the chunks on in order. It helps
  when one TCP connection cannot fill the link (long round trip, a proxy or a
  server that limits each connection). A broken range is fetched again, up
  to 5 times; the download holds about N+1 chunks in RAM (136 MiB for
  N=16). On a local network one connection is usually faster than the
  decompressor and the disk, so measure before setting it
  (`BenchmarkStreamZstdDownload`).
