# A/B OS Provisioning

BOOTy supports an optional A/B image mode for dual-root OS provisioning and
upgrades. The `whole-disk` and `partition` image modes do not change.

This page describes A/B mode only. [docs/disk.md](disk.md) describes target
disk selection, wipe behaviour and the other disk steps.
[docs/configuration.md](configuration.md) lists the `AB_*` variables with their
defaults.

## Layout

Set `IMAGE_MODE=ab` (`provision.image.mode: ab`). BOOTy generates the GPT
layout from the A/B settings and ignores `PARTITION_LAYOUT`.

The default `dual-root` scheme creates this layout:

| Partition | Label | Mountpoint | Purpose |
| --- | --- | --- | --- |
| 1 | `BOOTY-EFI` | `/boot/efi` | Shared EFI system partition (vfat), `bootSizeMB`, default 512 MiB |
| 2 | `BOOTY-ROOT-A` | `/` when slot A is the target | Root slot A (ext4), `rootSizeMB`, default 32768 MiB |
| 3 | `BOOTY-ROOT-B` | `/` when slot B is the target | Root slot B (ext4), `rootSizeMB`, default 32768 MiB |
| 4 | `BOOTY-STATE` | `/var/lib/booty` | Persistent BOOTy state (ext4), `stateSizeMB`, `0` fills the remaining disk |

The `system-ab` scheme uses the same EFI and root slots. It replaces
`BOOTY-STATE` with shared data partitions. By default it creates one ext4
partition:

| Partition | Label | Mountpoint | Purpose |
| --- | --- | --- | --- |
| 4 | `BOOTY-DATA` | `/var` | Shared runtime data across root slot upgrades |

`system-ab` root slots are read-only. BOOTy writes `ro` as the mount option of
the target root in `/etc/fstab` and adds `ro` to the GRUB kernel arguments.
Keep mutable state on shared data partitions such as `/var` or `/home`.

`dataPartitions` (`AB_DATA_PARTITIONS`) replaces the default data partition
list. Each entry needs a `label` and an absolute `mountpoint`. The mountpoint
must not be `/` or `/boot/efi`. The `filesystem` defaults to `ext4` and must not
be `vfat` or `swap`. `sizeMB: 0` fills the remaining disk and only the last
entry can use it. `dataPartitions` requires `scheme: system-ab`. Without
`dataPartitions`, `stateSizeMB` (`AB_STATE_SIZE_MB`) sets the size of the
default `/var` partition.

## Target Slot

`targetSlot` is `a`, `b` or `inactive` (default). `inactive` selects the slot
that is not `activeSlot`. Without `activeSlot`, `inactive` selects slot `a`.

Initial provisioning wipes the target disk and creates the layout. Upgrades set
`preserveExisting: true` and `activeSlot`, and normally use
`targetSlot: inactive`. BOOTy then rewrites only the inactive root slot. The
active slot stays available for rollback.

## Source Root Selection

BOOTy copies one root partition from the source image into the target root
slot. It selects the source partition with the first rule that applies:

1. `sourceRootPartition` (`AB_SOURCE_ROOT_PARTITION`): the 1-based partition
   number. It must not be the EFI partition.
2. `sourceRootLabel` (`AB_SOURCE_ROOT_LABEL`): the partition with this GPT
   name. The match ignores case. Exactly one partition must match.
3. Flatcar-like images with a `USR-A` or `USR-B` partition fail. Set an
   explicit selector, for example `AB_SOURCE_ROOT_LABEL="USR-A"`.
4. Exactly one partition with a common root label: `root`, `root-a`,
   `root-b`, `rootfs`, `cloudimg-rootfs`, `booty-root-a`, `booty-root-b`,
   `ubuntu-root`, `debian-root`, `fedora-root`, `opensuse-root`,
   `opensuse-rootfs`, `flatcar-root` or `bottlerocket-root`. The match ignores
   case and treats `_` as `-`.
5. Exactly one partition with the Linux filesystem type.

If more than one partition matches a rule, BOOTy fails and does not guess.
`sourceRootLabel` and `sourceRootPartition` are mutually exclusive. If the
source image has no partition table (a plain root filesystem image), BOOTy
copies the image directly into the target root slot.

`PARTITION_LAYOUT` root streaming uses the same rules with
`IMAGE_SOURCE_ROOT_LABEL` and `IMAGE_SOURCE_ROOT_PARTITION`.

BOOTy copies a separate `/boot` partition of the image into the root slot and reads the
image twice for this, see [Separate /boot](disk.md#boot-partition-and-separate-boot).

During initial provisioning, BOOTy also copies the first EFI system partition of
the source image into `BOOTY-EFI`, if the image has one. During
`preserveExisting` upgrades, BOOTy does not change `BOOTY-EFI`, so the active
slot keeps its boot files.

## Boot Configuration

After BOOTy mounts the target root, it writes `/etc/booty/ab-slot.env` with
these keys: `BOOTY_AB_SCHEME`, `BOOTY_AB_TARGET_SLOT`, `BOOTY_AB_BOOTED_SLOT`,
`BOOTY_AB_ACTIVE_SLOT`, `BOOTY_AB_PRESERVE_EXISTING`,
`BOOTY_AB_ROOT_PARTITION`, `BOOTY_AB_CONFIRM` and `BOOTY_AB_UPGRADE_ID`. Other tools can read this file after boot to find
the active slot.

BOOTy writes `root=PARTLABEL=BOOTY-ROOT-A` or `root=PARTLABEL=BOOTY-ROOT-B` into
the GRUB defaults of the target root. Kexec and firmware boots then use the
same root slot. BOOTy also clears `GRUB_FORCE_PARTUUID` there, which Ubuntu images
of some clouds set: GRUB would first boot without the initramfs.

A/B mode does not create an EFI NVRAM boot entry. The firmware starts the
removable loader `EFI/BOOT/BOOTX64.EFI` (`BOOTAA64.EFI` on arm64) instead. With
`preserveExisting`, BOOTy also keeps the existing EFI boot entries.

A `grub.cfg` on the ESP selects the slot and loads `/boot/grub/grub.cfg` of that
slot. Each slot has a marker file with its own fixed name,
`/etc/booty/grub-target-<id>`, and is complete only with it. The environment file
`EFI/BOOT/booty-ab-<id>.env` on the ESP has two values:

| Value | Meaning |
| --- | --- |
| `booty_try` | `a` or `b`: start this slot once. GRUB clears the value first. `-`: not used |
| `booty_slot` | `a` or `b`: start this slot |

GRUB uses the first of them that names a slot with its marker. If the file is
damaged or that slot has no marker, GRUB starts the first slot that has one. BOOTy
overwrites the file in place: it has one sector with values, so a power loss leaves
the old or the new ones. BOOTy does not count boots.

The `grub.cfg` is `EFI/BOOT/grub.cfg`. When BOOTy installed the signed loader of the
image (next section), with Secure Boot on or off, the same file is also
`EFI/<vendor>/grub.cfg`: which of the two the signed GRUB reads depends on its
version.

**Hold the shim and GRUB packages in the installed system of every A/B host**, also
on one with the unsigned loader. Their update can run `grub-install`, which writes
its own `EFI/<vendor>/grub.cfg` and a boot entry of the firmware, and the host then
does not follow the slot selection. BOOTy finds this only when `EFI/<vendor>` has
both shim and GRUB. See
[Repair of a Replaced grub.cfg](#repair-of-a-replaced-grubcfg).

## Secure Boot

When the ESP of the image has the shim and GRUB of Ubuntu or Debian
(`EFI/ubuntu` or `EFI/debian`, `shimx64.efi` and `grubx64.efi`), BOOTy installs
them as the removable loader, with Secure Boot on or off. BOOTy removes
`fbx64.efi` from `EFI/BOOT`: shim would start it to create NVRAM entries. An
image without them gets the GRUB of the BOOTy ramdisk, which has no signature
and boots only with Secure Boot off.

With Secure Boot on, or with `SECUREBOOT_REENABLE=true`, BOOTy copies the ESP of
the image into RAM and looks for the loaders before it changes the host. The run
fails with `BOOTY-EFI-014` when the image has no signed loader. A qcow2 image
fails too, because BOOTy cannot read its ESP before the wipe: use a raw image,
compressed or not. A plain root file system image has no ESP and fails. If BOOTy cannot read the EFI variables
on a UEFI host, it checks the image as if Secure Boot were on.

An upgrade with Secure Boot on does not use kexec, because the kernel of the
BOOTy ISO refuses, for example, Ubuntu kernels under lockdown. Before BOOTy stops
RAID arrays or changes boot entries, it checks that the ESP of the host has a
signed loader. Before it writes the slot, it makes the ESP start only the active
slot ([Preserve-Existing Upgrades](#preserve-existing-upgrades)). An ESP with the
unsigned loader of an earlier BOOTy then gets the signed one from its
`EFI/<vendor>` directory. BOOTy does not write a shim or GRUB that is already
there.

As its last change, after it unmounted the new slot, BOOTy sets `booty_try` to
the new slot. Then it reboots. GRUB clears the value and starts the new slot. If
it cannot clear the value, it starts the active slot. Every later boot starts the
active slot, like after an upgrade with kexec, until the new slot is
[confirmed](#confirmation-of-the-new-slot). When a step fails before, no boot
starts the new slot. A resumed run (`BOOTY_RESUME`) clears `booty_try` first and
sets it again at the end.

Limits:

- An upgrade does not update the shim and GRUB on the ESP. They come from the
  first installation. If a revocation (SBAT or `dbx`) covers them, the host does
  not boot with Secure Boot on until they are replaced.
- The shim on the ESP must accept the kernel of the new image. A change between
  Ubuntu and Debian needs a new installation.
  If the shim refuses the kernel, GRUB stops with an error and waits. The value
  is already cleared, so the next reset starts the active slot. A new
  installation with such a kernel does not boot.
- BOOTy checks that the loaders exist, not their signatures and not the one of
  the kernel.

## Shared Data Partitions

For `system-ab`, BOOTy mounts the shared data partitions after the root and
EFI partitions. This happens before the hostname, provisioner files, sysexts,
fstab, cloud-init, machine files and post-provision commands.

During initial provisioning, BOOTy seeds an empty shared partition from the
matching directory in the target root slot before it mounts the partition,
with owners, modes and extended attributes (POSIX ACLs, file capabilities).
A nested data mountpoint (`/var/log` below `/var`) gets its content only on
its own partition (see [Data Mountpoints](disk.md#data-mountpoints)).
During `preserveExisting` upgrades, BOOTy mounts the shared data partitions but
does not format or seed them.

## Preserve-Existing Upgrades

Before BOOTy changes the inactive slot, it checks the disk:

1. The existing partition table must contain the generated layout: the same
   partition nodes, labels and partition types.
2. The target slot must not be the active slot.
3. If a `root=` argument on the current kernel command line identifies an A/B
   slot, that slot must equal `activeSlot`. BOOTy accepts
   `PARTLABEL=BOOTY-ROOT-A`, `LABEL=BOOTY-ROOT-A`,
   `/dev/disk/by-partlabel/...`, `/dev/disk/by-label/...`, `UUID=...`,
   `PARTUUID=...` and partition nodes such as `/dev/sda2`.
4. BOOTy mounts the active slot read-only. Its `/etc/booty/ab-slot.env` must
   report the slot that `activeSlot` declares.
5. If one of the slots was installed with `AB_CONFIRM`, `activeSlot` must be the
   slot that the loader on the ESP starts. Otherwise `activeSlot` is old, names a
   new slot that was never confirmed, or the host booted the medium of a finished
   upgrade again.
   The run then fails with `BOOTY-EFI-018`. So use `AB_CONFIRM` in every upgrade
   after the first one: a new slot without it is never selected, and the next
   upgrade from it is refused.
   A `grub.cfg` of the distribution in `EFI/BOOT`, or next to a shim and GRUB in
   `EFI/<vendor>`, must be the one of `grub-install` and name the file system of
   `activeSlot`. BOOTy then replaces it, also with Secure Boot off.
   A complete `grub.cfg` of an earlier BOOTy is refused when a slot has `AB_CONFIRM`.
   So do not use an earlier BOOTy on such a host any more. If one wrote its
   `grub.cfg`, the host needs a new installation.

If `root=` does not identify an A/B slot, for example after a virtual-media
boot, BOOTy skips check 3 and relies on check 4. A stale `AB_ACTIVE_SLOT`
value then cannot wipe the active root partition.

Then BOOTy makes the firmware boot path start the active slot: it selects this
slot in the environment file on the ESP. If the active slot does not have its
marker, BOOTy creates it there: this is the only change to the active slot. Every
firmware boot, also after a power loss, a failed upgrade or a good one, then
starts the active slot. A host of an earlier BOOTy gets the marker, the
environment file and the new `grub.cfg` here, in this order. This also repairs a
host that an earlier BOOTy left at the GRUB prompt. Boot BOOTy and run an upgrade
with the slot that was in use as `activeSlot`.

The new slot gets its marker as the last change before its unmount.

If BOOTy cannot create the marker, for example because the active slot is full or
read-only, the update stops. The target slot is unchanged.

BOOTy writes a `grub.cfg` on the ESP only when it is from an earlier BOOTy, empty
or incomplete, when the one in `EFI/BOOT` is missing, and when `grub-install`
replaced it (check 5). FAT has no journal, so a power loss in exactly that moment
can damage the file.

Limits:

- If no `grub.cfg` on the ESP comes from BOOTy, for example after
  `grub-install --removable` in the installed system, BOOTy logs a warning and
  leaves the boot path as it is. These hosts are not protected.

Then BOOTy clears the filesystem signatures of the target slot and streams the
image into it. If the write fails or the checksum does not match, BOOTy writes
zeros to the start of the changed partitions (see
[docs/disk.md](disk.md#failed-image-writes)).

With Secure Boot off, preserve-existing upgrades require kexec. BOOTy keeps
`/newroot` mounted until kexec runs. If kexec is disabled or fails, BOOTy powers
off and does not do a normal reboot, because the firmware starts the active
slot.

The kexec handoff has limits: it skips the firmware, so boot counting,
`BootNext`, measured boot and firmware changes do not apply. See
[kexec.md](kexec.md).

Images that were made from one base image have the same file system UUID. The
`grub.cfg` of a slot finds its root by this UUID, so GRUB could load the kernel
of the other slot, or stop because that slot has no such kernel. If the UUIDs
are equal, `stream-image` checks the new slot with `e2fsck` after the write and
gives it its own UUID (`tune2fs -U`). `update-grub` then writes the new UUID
into `grub.cfg`. BOOTy changes a `grub.cfg` that the image already has, for
images without `update-grub`. It follows a symlink to another file in the image.
The upgrade always fails, also with different UUIDs, when a symlink leads
nowhere or puts `grub.cfg` on the ESP, because the ESP starts the active slot.
`/etc/fstab` and `root=` use the partition label.

Limits:

- This works only for ext2/3/4. BOOTy cannot change the UUID of XFS and btrfs,
  and `tune2fs` refuses some ext4 file systems, for example with the
  `stable_inodes` feature. The upgrade then fails with `BOOTY-IMG-009`, and
  BOOTy clears the target slot, so that the active slot still boots. **Build
  each such image with its own UUID**: a new one for each image version, from
  `mkfs`, or from `xfs_admin -U generate`, `btrfstune -u` or `tune2fs -U random`
  on the unmounted file system. Then make the `grub.cfg` of the image again.
- If the power fails after the start of the image write and before the new slot
  has its own UUID, GRUB can find the unfinished slot first. The active slot
  then may not boot until the upgrade runs again. Images with different UUIDs do
  not have this problem, except an image that was made from a slot of the same
  host: it also has the marker of that slot until the image write ends.
- BOOTy does not change the UUID in other files of the image: boot loader
  entries and `grubenv` of RHEL-like systems, `/etc/kernel/cmdline`,
  `/etc/crypttab`, or an initramfs with a built-in root UUID. Give each such
  image its own UUID too.

Config validation rejects these combinations:

- `preserveExisting` without `IMAGE_MODE=ab` or without `activeSlot`.
- `preserveExisting` with a `targetSlot` equal to `activeSlot`.
- `preserveExisting` with `DISABLE_KEXEC=true`, `SECUREBOOT_REENABLE=true` or
  `CAPRF_LEGACY_COMPAT=true`.

## Confirmation of the New Slot

Without `AB_CONFIRM`, the new slot runs until the next boot, which starts the
active slot again. With `AB_CONFIRM=node-ready` (`provision.ab.confirm`, scheme
`dual-root` only), BOOTy installs the service `booty-ab-confirm` into the slot. The
`slim` and `micro` flavours do not have it and refuse `AB_CONFIRM`
(`BOOTY-EFI-021`). The service makes the slot permanent when the Node is healthy
for `AB_CONFIRM_STABLE_SECONDS` without a break:

- the Node is Ready and its `nodeInfo.bootID` is the running boot,
- the kubelet keeps renewing the Lease of the Node. Failed requests to the API
  server are a break only when they last longer than the Lease (40 seconds by
  default).

The service uses `/etc/kubernetes/kubelet.conf`, so it needs no other credentials.
This file must have a client certificate, not a token or an exec plugin. When the
kubelet reaches the API server through a proxy, the service needs the same variables:
set them in `DefaultEnvironment=` of systemd or in a drop-in of
`booty-ab-confirm.service`. A drop-in of `kubelet.service` is not enough: a good slot
then returns after the timeout.

When the Node is healthy, the service sets `booty_slot` to its own slot. Before, it
checks that a boot would follow this value: each `grub.cfg` that the loader can read is the one of BOOTy,
the environment file is valid, and the running slot has its marker. In a slot that
is selected already, it clears a `booty_try` that GRUB could not clear, so the other
slot does not start at a later boot.

If the Node is not healthy `AB_CONFIRM_TIMEOUT_SECONDS` after the start of the
kernel, the service reboots, and the active slot starts. It does this once for
each `AB_UPGRADE_ID`. It writes a record on `BOOTY-STATE` first, and does not
reboot when it cannot. This also happens to a good slot when the API server is not
reachable until then. BOOTy adds `panic=60` to the kernel arguments, so a
slot with a kernel panic also returns, unless `EXTRA_KERNEL_PARAMS` has its own
`panic=`. A slot that hangs, or stops in emergency mode because of
a broken `/etc/fstab`, stays until someone resets the host. If the service
cannot find its slot, for example because the root is btrfs or an overlay, it
reports `failed` with an empty `slot` after this time and does not reboot: the
next boot starts the active slot. After the
confirmation, nothing returns to the other slot by itself.

The service writes its state into the annotation `booty.telekom.com/ab` of the
Node, at each boot and at each change:

```json
{"v":1,"slot":"b","upgradeID":"2027-01","phase":"confirmed","bootID":"<boot ID>"}
```

| `phase` | Meaning |
| --- | --- |
| `trial` | The slot runs, but the next boot starts the other one |
| `confirmed` | Every firmware boot starts this slot |
| `failed` | The slot was not healthy in time, the boot loader does not follow the slot selection, or the service cannot find its slot |

Compare `bootID` with `nodeInfo.bootID` of the Node: an older report stays there
until the service of the running slot writes a new one. Whoever starts upgrades must
set the next `AB_ACTIVE_SLOT` to the confirmed slot.

### Identity of the Node

An upgrade with `AB_CONFIRM` keeps the node: BOOTy copies these files from the active
slot into the new one, with owners, modes and links. The active slot stays unchanged.

| Files | Purpose |
| --- | --- |
| `/etc/kubernetes/kubelet.conf`, `/etc/kubernetes/pki`, `/var/lib/kubelet/pki` | Access of the kubelet to the cluster |
| `/var/lib/kubelet/config.yaml`, `/var/lib/kubelet/kubeadm-flags.env` | Configuration from `kubeadm join` |
| `/etc/machine-id` | Machine ID |
| `/etc/ssh/ssh_host_*` | SSH host keys. BOOTy removes the ones of the image, and sets `ssh_deletekeys: false` for cloud-init |

Files that the provisioner or the machine configuration writes replace the copied ones.

BOOTy then writes the empty file `/etc/booty/ab-node-joined`. When this file exists,
the join command of the machine must only restart the kubelet:

```sh
if [ -e /etc/booty/ab-node-joined ]; then systemctl restart kubelet; else kubeadm join ...; fi
```

`kubeadm join` also restarts the kubelet. Without the restart, a kubelet that started
before an earlier command set the host name keeps the wrong node name, and the slot is
never healthy.

If `kubelet.conf` in the active slot is missing, empty or a link, the new slot must join. BOOTy
then does not write this file and copies only the machine ID and the SSH host keys:
`kubeadm join` refuses an existing `/etc/kubernetes/pki/ca.crt`.

Limits:

- **Container images, `emptyDir` volumes and all other local data are not kept.** The
  kubelet pulls the images again. The old data stays in the other slot until the next
  upgrade erases it.
- BOOTy refuses the upgrade before it changes a slot (`BOOTY-OS-018`) when one of the
  other files or directories in the table, `/etc/kubernetes` or `/etc/ssh` is a link.
- An image made from a node must not contain `kubelet.conf` and `/etc/kubernetes/pki/ca.crt`:
  BOOTy does not remove them when the new slot must join, and `kubeadm join` refuses them.
- Static pod manifests (`/etc/kubernetes/manifests`) are not copied. They must be in the
  image or in the configuration of the machine.
- User data with `ssh_deletekeys: true` wins over the setting of BOOTy, and cloud-init
  then makes new SSH host keys.
- The new image must work with the kubelet configuration of the old one. An upgrade to
  another Kubernetes minor version needs the steps of `kubeadm upgrade node`, which
  BOOTy does not run.
- This is for worker nodes. BOOTy does not copy the etcd data and the static pods of a
  control plane node, and refuses its upgrade before it changes a slot
  (`BOOTY-OS-018`): when the active slot has `etcd.yaml` or `kube-apiserver.yaml` in
  `/etc/kubernetes/manifests`, or `/var/lib/etcd/member`. Replace such a node instead.

### Repair of a Replaced grub.cfg

When a package update replaced `EFI/<vendor>/grub.cfg`, the service reports `failed`
at each boot. An upgrade is refused with `BOOTY-EFI-018` and `started "unknown, ..."`
when this file does not start `activeSlot`. Repair it in the running system:

1. Look at the running slot and at the selected one:

   ```sh
   lsblk -no PARTLABEL "$(findmnt -no SOURCE /)"
   grep -a booty_slot= /boot/efi/EFI/BOOT/booty-ab-*.env
   ```

2. Put the file of BOOTy back. The vendor is `ubuntu` or `debian`:

   ```sh
   cp /boot/efi/EFI/BOOT/grub.cfg /boot/efi/EFI/ubuntu/grub.cfg && sync
   ```

3. If the running slot is the good one but not the selected one, select it, here
   slot `a`. Otherwise the next boot starts the other slot:

   ```sh
   grub-editenv /boot/efi/EFI/BOOT/booty-ab-*.env set booty_slot=a && sync
   ```

4. Reboot. The service reports `confirmed`. Hold the packages.

When `EFI/BOOT/grub.cfg` itself was replaced, and the signed GRUB has the one of BOOTy in
`EFI/<vendor>` (it contains `booty_slot`), copy that one back in step 2. Without
such a file the host needs a new installation.

### Other Repairs of the EFI System Partition

- **`... are from two installations` (`BOOTY-EFI-018`):** the image was made from an
  A/B host and brought its `grub.cfg` along. The one of this host is
  `EFI/BOOT/grub.cfg`, which each installation writes. Delete the other file that the
  error names.
- **A signed GRUB in `EFI/BOOT` without the directory of its vendor
  (`BOOTY-EFI-021`):** an installation by an earlier BOOTy left
  `EFI/BOOT/grubx64.efi` (`grubaa64.efi`) of the image there. With the loader of BOOTy
  nothing starts this file, but the service would not confirm a slot. Delete it only
  if this command finds the loader of BOOTy (`BOOTAA64.EFI` on arm64); otherwise the
  shim in `EFI/BOOT` needs it:

  ```sh
  grep -c 'set=esp --file /EFI/BOOT/grub.cfg' /boot/efi/EFI/BOOT/BOOTX64.EFI
  ```

## Vars File Example

The initramfs agent reads the vars file `/deploy/vars`:

```sh
export PROVISION_TARGET_OS="linux"
# Pin the OCI image by digest. A mutable tag needs IMAGE_CHECKSUM.
export IMAGE="oci://registry.example.com/tcaas/os-node@sha256:<digest>"
export IMAGE_MODE="ab"
export AB_SCHEME="dual-root"
export AB_ACTIVE_SLOT="a"
export AB_TARGET_SLOT="inactive"
export AB_PRESERVE_EXISTING="true"
export AB_SOURCE_ROOT_LABEL="rootfs"
export AB_BOOT_SIZE_MB="512"
export AB_ROOT_SIZE_MB="65536"
export AB_STATE_SIZE_MB="0"
```

Use `AB_SOURCE_ROOT_PARTITION="2"` instead of `AB_SOURCE_ROOT_LABEL` only for
source images without a stable GPT root partition label.

For `system-ab`, set the shared data partitions as JSON:

```sh
export AB_SCHEME="system-ab"
export AB_DATA_PARTITIONS='[{"label":"BOOTY-HOME","mountpoint":"/home","filesystem":"ext4","sizeMB":65536},{"label":"BOOTY-DATA","mountpoint":"/var","filesystem":"ext4","sizeMB":0}]'
```

## YAML Example

The same settings in the `pkg/config` YAML schema. The runtime reads only
`/deploy/vars`, not YAML. The schema is for library users and tests.

```yaml
provision:
  image:
    mode: ab
    urls:
      - oci://registry.example.com/tcaas/os-node:v2
    checksumType: sha256
    checksum: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
  ab:
    scheme: system-ab
    activeSlot: a
    targetSlot: inactive
    preserveExisting: true
    sourceRootPartition: 2
    bootSizeMB: 512
    rootSizeMB: 65536
    dataPartitions:
      - label: BOOTY-HOME
        mountpoint: /home
        filesystem: ext4
        sizeMB: 65536
      - label: BOOTY-DATA
        mountpoint: /var
        filesystem: ext4
        sizeMB: 0
```

## Requirements

- Sign source images and pin them by checksum.
- `rootSizeMB` must hold the source root filesystem with operational headroom.
  BOOTy does not grow the root partition in A/B mode.
- Use `preserveExisting: true` only on disks that BOOTy provisioned with the
  same A/B scheme.
- Only one disk of a host can have partitions with the `BOOTY-*` labels. The
  kernel and `/etc/fstab` find them by label, so with a second installation they
  can use the wrong disk.
- Prefer a kernel `root=` argument that resolves to `BOOTY-ROOT-A`,
  `BOOTY-ROOT-B` or the matching partition node. For virtual-media boots, the
  state file of the active slot is the required check.
- Keep `/etc/booty/ab-slot.env` in both root slots. BOOTy writes it during
  provisioning and checks it during later upgrades.
- Sysext layers stay independent of the OS image. Preload sysexts into the
  target root during A/B provisioning, then activate the composition at boot
  or through a higher-level updater.
