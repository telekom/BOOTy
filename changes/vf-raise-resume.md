---
section: Behaviour changes in all modes
---

- `NUM_VFS_MODE=raise`: when BOOTy runs again in the same boot, it reboots for a
  VF limit that it stored earlier in that boot, also without Secure Boot. With
  Secure Boot it stores nothing when one of the NICs can only be changed with
  `mstconfig`, which the kernel lockdown blocks. It also stores nothing and fails
  when it cannot write its journal in the ramdisk (#1051).
