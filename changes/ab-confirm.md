---
section: Behaviour changes in all modes
---

- The ESP of an A/B host now has a file with the selected slot,
  `EFI/BOOT/booty-ab-<id>.env`, and a `grub.cfg` that reads it. An upgrade
  writes both on a host of an earlier BOOTy. `AB_CONFIRM=node-ready` makes a new
  slot permanent when its Node is Ready; without it, each boot after an upgrade
  starts the active slot, as before (#1044).
