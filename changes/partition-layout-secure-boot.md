---
section: Behaviour changes in all modes
---

- `PARTITION_LAYOUT` installations boot with Secure Boot on: BOOTy copies the
  ESP of the image and uses its shim and GRUB. An image without them, a qcow2
  image, a layout without a `vfat` partition for `/boot/efi` and
  `PARTITION_LAYOUT_IMAGE_PATH` are refused before the disk wipe
  (`BOOTY-EFI-014`). Before, the host was wiped and did not boot. BOOTy does the
  same on a UEFI host whose EFI variables it cannot read, for example with
  `EFI_BOOT_ENTRY_REQUIRED=false` and `efi=noruntime`, even if Secure Boot is
  off there (#1040).
- A new A/B installation, and a `PARTITION_LAYOUT` installation that copies the
  ESP of the image, fails before the disk wipe when that ESP is larger than the
  new one (`BOOTY-EFI-017`). Before, it failed after the wipe (#1040).
