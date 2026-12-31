---
section: Behaviour changes in all modes
---

- SR-IOV with Secure Boot on: BOOTy sets the SR-IOV enable and the VF limit
  of ConnectX NICs through devlink when the ramdisk kernel (Linux 6.18 or
  later) and the NIC firmware offer it. When a profile with `onDrift: apply`
  needs a setting that the kernel lockdown blocks, BOOTy now stores nothing
  and fails with `nic-firmware-lockdown`; before, it could store the other
  settings first. The default ramdisk has Linux 6.12, so nothing changes there
  except that check. See `docs/sriov.md`, section "Secure Boot and kernel
  lockdown" (#1032).
