//go:build linux

package sriov

import (
	"log/slog"

	"github.com/telekom/BOOTy/pkg/firmware/nic"
)

// DefaultBackends returns the firmware backends of the ramdisk, in the
// order BOOTy asks them; a setting belongs to the first backend that reads
// it. The backends are mstconfig (mstflint), mlxconfig (MFT, only with
// NIC_TOOLS=vendor and a flavor that has it), the devlink parameters and
// the Intel private flags.
//
// The order matters only for ConnectX, where a new kernel offers the VF
// settings through devlink too. mstconfig goes first: it writes the values
// of the whole adapter (NUM_OF_VFS), as the tools of the installed OS do,
// while devlink switches the adapter to values per port, and NUM_OF_VFS then
// has no effect. Under kernel lockdown (Secure Boot) mstconfig cannot work
// and devlink goes first.
func DefaultBackends(log *slog.Logger) []FirmwareBackend {
	cmd := nic.OSCommander{}
	devlink, mst, mlx, intel := NewDevlinkParams(), NewMstconfig(cmd), NewMlxconfig(cmd), NewIntelFlags(log, cmd)
	portEnable := func(pf *PF) (string, error) {
		s, _, err := devlink.vfState(pf.Bus, pf.PCIAddress)
		return s.enabled, err
	}
	mst.portEnable, mlx.portEnable = portEnable, portEnable
	if KernelLockdown() != "" {
		return []FirmwareBackend{devlink, mst, mlx, intel}
	}
	return []FirmwareBackend{mst, mlx, devlink, intel}
}
