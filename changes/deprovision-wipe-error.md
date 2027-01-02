---
section: Breaking changes
---

- Hard deprovisioning and `MODE=decommission` report success only when BOOTy
  wiped every disk that it selected (#1058). Two new errors, in all
  configurations:
  - A disk was not wiped: its wipe failed (also with `WIPE_ALL_DISKS=true`,
    which `CAPRF_LEGACY_COMPAT` presets, and in `decommission`), or it is in use
    (`not wiped, disk in use: /dev/sdX`). BOOTy tries every disk first, and the
    error names each disk.
  - BOOTy found no disk (`BOOTY-DSK-030`).

  CAPRF then counts a failed attempt and keeps the host. To release such a host,
  repair it, or release it without a wipe, also when it really has no disk.
  `decommission` removes the EFI boot entries before the wipe. A removable drive
  without a medium is left out and named in the success status.

  Not changed: a failed crypto-erase still stops the run before the wipe of any
  disk. With `WIPE_DEPTH=thorough`, a failed `wipefs` on a partition and a
  failed write of zeros to the edges are still only logged, like a failed
  `blkdiscard` and a failed LVM or RAID stop.
