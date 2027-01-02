---
section: Breaking changes
---

- Hard deprovisioning with `WIPE_ALL_DISKS=true` (preset by
  `CAPRF_LEGACY_COMPAT`) and `MODE=decommission` end with an error when a disk
  could not be wiped. BOOTy tries every disk first, and the error names each
  disk that failed. CAPRF then counts a failed attempt and keeps the host. To
  release such a host, repair or remove the disk, or release the host without a
  wipe. `decommission` removes the EFI boot entries before the wipe. A removable
  drive without a medium is left out. Provisioning does not change (#PRNUM).
