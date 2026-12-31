---
section: Behaviour changes in all modes
---

- With a `PARTITION_LAYOUT` or A/B mode, BOOTy keeps the `tmpfs` lines of the
  image `/etc/fstab`, for example `/dev/shm` with `nodev,nosuid,noexec`, unless
  the layout has the same mountpoint. Before, they were lost. An image
  `/etc/fstab` that is an absolute symlink or a symlink out of the root now
  fails in `write-fstab`; before, BOOTy wrote the file outside the
  target root (#1034).
