---
section: Behaviour changes in all modes
---

- An A/B upgrade now makes sure that the firmware starts the active slot,
  before it erases the other one. Before, a host that was updated from slot a to
  b and back to a ended at the GRUB prompt at the next firmware boot or after a
  power loss. The next upgrade repairs such a host (#1037).
