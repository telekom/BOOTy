---
section: Upgrade notes for CAPRF
---

- With `AB_CONFIRM=node-ready`, an A/B upgrade copies the kubelet identity, the
  machine ID and the SSH host keys into the new slot and writes
  `/etc/booty/ab-node-joined`. When this file exists, the join command must only
  restart the kubelet. Container images and `emptyDir` data are not kept. Control
  plane nodes are refused before a slot changes (#1046).
