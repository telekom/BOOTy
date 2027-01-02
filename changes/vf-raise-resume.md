---
section: Behaviour changes in all modes
---

- `NUM_VFS_MODE=raise`: when BOOTy runs again in the same boot, it reboots for a
  VF limit that it stored earlier in that boot, also without Secure Boot. With
  Secure Boot it stores nothing when one of the NICs cannot be changed.
