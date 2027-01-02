---
section: Behaviour changes in all modes
---

- A/B mode and `PARTITION_LAYOUT` copy a separate ext2/3/4 `/boot` partition of the
  image into `/boot` of the root, for example with the unchanged Ubuntu 24.04 cloud
  image. Before, such a run could report success, but the installed system had no
  kernel. BOOTy reads such an image twice, so the source must give the same image
  again. The new root needs space for it (`BOOTY-IMG-011`), and the image needs
  `update-grub`. When BOOTy cannot copy `/boot`, it refuses the image
  (`BOOTY-IMG-010`), in most cases before the disk changes (#1055).
