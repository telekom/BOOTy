---
section: Behaviour changes in all modes
---

- An A/B upgrade gives the new slot its own ext2/3/4 file system UUID when the
  image has the UUID of the active slot. Before, GRUB could load the kernel of
  the other slot, or stop when that slot had no such kernel (#1039).
