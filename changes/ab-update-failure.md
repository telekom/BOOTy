---
section: Behaviour changes in all modes
---

- An A/B upgrade fails with `BOOTY-IMG-009` when the image has the file system
  UUID of the active slot and BOOTy cannot change it: XFS, btrfs, or an ext4
  file system that `tune2fs` refuses. Before, such an upgrade with XFS or btrfs
  succeeded with a warning. Every failure of this step now clears the target
  slot, because GRUB could start it instead of the active slot (#1041).
- An A/B upgrade also repairs the firmware boot path when the `grub.cfg` on the
  ESP is cut off at any point, or when the marker in the active slot is not a
  file (#1041).
