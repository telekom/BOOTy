---
section: Behaviour changes in all modes
---

- A/B mode and `PARTITION_LAYOUT` refuse an image with a separate `/boot`
  partition before the disk changes (`BOOTY-IMG-010`), for example the
  unchanged Ubuntu 24.04 cloud image. These modes copy only the root and the
  EFI system partition of the image. Before, such a run could report success,
  but the installed system had no kernel. What to do: use an image with `/boot`
  on the root file system, and remove the unused partition from the image. An
  installation that writes the whole image is not affected.
