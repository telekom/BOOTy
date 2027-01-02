---
section: Behaviour changes in all modes
---

- SR-IOV with Secure Boot on: BOOTy sets the SR-IOV enable and the VF limit
  of ConnectX NICs through devlink when the ramdisk kernel (Linux 6.18 or
  later) and the NIC firmware offer it. The first such write switches the
  adapter to values per port, and the shared `NUM_OF_VFS` then has no effect.
  When a profile with `onDrift: apply` needs a setting that the kernel lockdown
  blocks, BOOTy now stores nothing and fails with `nic-firmware-lockdown`;
  before, it could store the other settings first. The default ramdisk has
  Linux 6.12, so nothing changes there except that check. See `docs/sriov.md`,
  section "Secure Boot and kernel lockdown" (#1032).
- SR-IOV profiles for ConnectX NICs, with and without Secure Boot (#1032):
  `devlinkParams` no longer takes `enable_sriov` and `total_vfs`; use
  `sriovEnabled` and `maxVFs`. `nvConfig` `CQE_COMPRESSION` and `devlinkParams`
  `cqe_compress_type` are the same setting of the adapter: a profile with both, or
  two profiles for the ports of one adapter, fail, also with equal values; keep
  one of them. Ports of one adapter must also not ask for different
  `cqe_compress_type` values. A conflict counts also when one of the profiles has
  `onDrift: warn`.
- Without Secure Boot, BOOTy still uses `mstconfig` first, and now understands
  an adapter with values per port. On Linux 6.18 or later it reads the enable of
  such a port through devlink (#1032).
- When some devlink settings of a NIC are stored and a later one fails, the run
  still fails, but a retry in the same boot now reboots for the stored ones. This
  applies to all NICs with `devlinkParams` (#1032).
- When BOOTy runs again in the same boot, it reboots for settings that it stored
  earlier in that boot, also when the NIC does not show the active value (#1032).
