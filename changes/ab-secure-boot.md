---
section: Behaviour changes in all modes
---

- A/B installations boot with Secure Boot on when the image has the shim and
  GRUB of Ubuntu or Debian on its ESP; BOOTy now uses them instead of its own
  unsigned GRUB, also with Secure Boot off. With Secure Boot on or
  `SECUREBOOT_REENABLE=true`, BOOTy refuses an image without them before the
  disk wipe (`BOOTY-EFI-014`). It does the same for a new A/B installation on a
  UEFI host whose EFI variables it cannot read, for example with
  `EFI_BOOT_ENTRY_REQUIRED=false` and `efi=noruntime`, even if Secure Boot is
  off there. An A/B upgrade with Secure Boot on reboots
  through the firmware into the new slot once instead of powering off. It fails
  before any change when the ESP of the host has no signed loader. The slot
  selection is now also in `EFI/<vendor>/grub.cfg`, with Secure Boot on or off:
  a package update that runs `grub-install` can overwrite it, so hold shim and
  GRUB (#1036).
