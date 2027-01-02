---
section: Behaviour changes in all modes
---

- A/B mode and `PARTITION_LAYOUT` clear `GRUB_FORCE_PARTUUID`, which Ubuntu images
  of some clouds set, for example of GCP. Before, `grub.cfg` named the root
  partition of such an image, which does not exist on the host: a layout
  installation did not find its root. In A/B mode GRUB first booted without the
  initramfs, and a failure could use up the one trial boot. Images without the
  setting do not change (#1053).
