---
section: Upgrade notes for CAPRF
---

- `DEPROVISION_SECURE_ERASE=true` makes hard deprovisioning and decommission
  (force-clean) erase the disks in hardware instead of wiping them, also with
  the preset `WIPE_ALL_DISKS=true`. A disk that is in use, has no erase method
  or fails its erase ends the run with an error that names it, and so does a
  host without any disk. The default is off and changes nothing. An erase can
  take many hours per disk. The timeout of the caller and the lifetime of the
  token must allow it: a caller that cuts the power during an ATA erase leaves
  the drive locked (#1057).
- The ATA Security Erase, also of `SECURE_ERASE=true`, uses the fixed password
  `BOOTy-erase`. BOOTy repeats the erase of a drive that an interrupted run left
  locked with it, and removes the password also when the run is canceled.
