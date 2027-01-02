//go:build linux

package sriov

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// restoreAttempts is how often BOOTy writes the earlier values of a port.
const restoreAttempts = 3

// restoreRetryDelay is the pause between two attempts. Tests shorten it.
var restoreRetryDelay = time.Second

// vfState is the stored SR-IOV enable and VF limit of one PCI function.
type vfState struct{ enabled, total string }

// applyVFs stores the SR-IOV enable and the VF limit of the change.
//
// mlx5_core writes them per PF: the first write of either parameter switches
// the whole adapter from the shared values (SRIOV_EN, NUM_OF_VFS) to values
// per PF (PF_NUM_OF_VF_VALID), and then each PF counts with its own enable
// and limit, which the firmware may never have set. So BOOTy always writes
// both parameters of the port, and gives the other ports of the adapter
// their earlier values back.
func (d *DevlinkParams) applyVFs(pf *PF, change *FirmwareSettings) error {
	if pf.Driver != driverMlx5 {
		return d.storeVFs(pf.PCIAddress, pf, vfState{boolString(change.SRIOVEnabled), intString(change.MaxVFs)})
	}
	own, ok, err := d.vfState(pf.Bus, pf.PCIAddress)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("driver %s has no devlink parameters %s and %s", pf.Driver, paramEnableSRIOV, paramTotalVFs)
	}
	target := own
	if change.SRIOVEnabled != nil {
		target.enabled = boolString(change.SRIOVEnabled)
	}
	if change.MaxVFs != nil {
		target.total = intString(change.MaxVFs)
		if err := d.checkVFLimit(pf, *change.MaxVFs); err != nil {
			return err
		}
	}
	others, err := d.siblings(pf)
	if err != nil {
		return err
	}
	// For the operator, if the host loses power between the writes.
	slog.Info("VF settings of the adapter before the change", "interface", pf.Interface,
		"detail", fmt.Sprintf("%s:%+v other ports:%+v", pf.PCIAddress, own, others))
	errs := []error{d.storeVFs(pf.PCIAddress, pf, target)}
	// The first write can have switched the adapter, so after an error the
	// port needs its earlier values back, too.
	if errs[0] != nil {
		errs = append(errs, d.restoreVFs(pf.PCIAddress, pf, own))
	}
	for addr, before := range others {
		errs = append(errs, d.restoreVFs(addr, pf, before))
	}
	return errors.Join(errs...)
}

// checkVFLimit asks the driver whether the device allows n VFs, without a
// write. The kernel (devlink_param.c, 6.18 and 7.3) lets the driver validate
// the value, which for total_vfs only reads the limit of the device, and then
// refuses a configuration mode that the parameter does not have: EINVAL above
// the limit, else EOPNOTSUPP. A kernel that checks the mode first gives
// EOPNOTSUPP always, and the write itself then finds the limit. With a
// runtime mode the probe would be a real write, so there is none then.
func (d *DevlinkParams) checkVFLimit(pf *PF, n int) error {
	p, err := d.get(pf.Bus, pf.PCIAddress, paramTotalVFs)
	if err != nil {
		return fmt.Errorf("devlink param %s: %w", paramTotalVFs, err)
	}
	for _, v := range p.Values {
		if v.CMODE == nl.DEVLINK_PARAM_CMODE_RUNTIME {
			return nil
		}
	}
	v, err := paramValue(p.Type, strconv.Itoa(n))
	if err != nil {
		return fmt.Errorf("devlink param %s: %w", paramTotalVFs, err)
	}
	err = d.set(pf.Bus, pf.PCIAddress, paramTotalVFs, nl.DEVLINK_PARAM_CMODE_RUNTIME, v)
	if n > maxVFCount { // mlx5 compares and stores only 16 bits
		err = unix.EINVAL
	}
	if errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("%d VFs are more than the device allows: %w", n, err)
	}
	return nil
}

// siblings reads the VF settings of the other PFs in the PCI slot. A
// function without the parameters is a VF, or has no driver.
//
// ponytail: only the PCI slot, like adapterKey. A Socket Direct or multi-host
// adapter has PFs in other slots or hosts; those keep their per-PF values.
func (d *DevlinkParams) siblings(pf *PF) (map[string]vfState, error) {
	out := map[string]vfState{}
	i := strings.LastIndexByte(pf.PCIAddress, '.')
	if i < 0 {
		return out, nil
	}
	for fn := range 8 {
		addr := pf.PCIAddress[:i+1] + strconv.Itoa(fn)
		if addr == pf.PCIAddress {
			continue
		}
		s, ok, err := d.vfState(pf.Bus, addr)
		if err != nil {
			return nil, fmt.Errorf("port %s of the adapter: %w", addr, err)
		}
		if ok {
			out[addr] = s
		}
	}
	return out, nil
}

// vfState reads the stored VF settings of a PCI function; ok is false when
// it does not have both parameters. A failed register read (EOPNOTSUPP) is an
// error: the function has settings that BOOTy would lose.
func (d *DevlinkParams) vfState(bus, addr string) (s vfState, ok bool, err error) {
	for _, p := range []struct {
		name string
		out  *string
	}{{paramEnableSRIOV, &s.enabled}, {paramTotalVFs, &s.total}} {
		param, err := d.get(bus, addr, p.name)
		if err != nil && (!paramMissing(err) || errors.Is(err, unix.EOPNOTSUPP)) {
			return s, false, fmt.Errorf("devlink param %s: %w", p.name, err)
		}
		if err != nil {
			return s, false, nil //nolint:nilerr // the function has no such parameter
		}
		if *p.out, ok = permanentValue(param); !ok {
			return s, false, nil
		}
	}
	return s, true, nil
}

// storeVFs writes the set fields. The enable goes first: after a half write
// the limit is then still the wrong one, so the next run sees it and repairs
// the port. NUM_VFS_MODE=raise looks only at the limit.
func (d *DevlinkParams) storeVFs(addr string, pf *PF, s vfState) error {
	for _, p := range []Setting{{paramEnableSRIOV, s.enabled}, {paramTotalVFs, s.total}} {
		if p.Value == "" {
			continue
		}
		err := d.store(pf.Bus, addr, p.Name, p.Value)
		refused := false
		if pf.Driver == driverMlx5 && p.Name == paramEnableSRIOV && errors.Is(err, unix.EOPNOTSUPP) {
			refused, err = d.perPortRefused(pf.Bus, addr, p, err)
		}
		if refused {
			// "SRIOV is not per PF on this device": refused before any write.
			err = fmt.Errorf("the NIC firmware has no VF settings per port, which mlx5 needs for devlink: %w", err)
			if KernelLockdown() != "" {
				err = fmt.Errorf("%w: %w", err, ErrFirmwareLockdown)
			}
			return err
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// perPortRefused reports whether the driver refused the first write of a port,
// because the firmware has no VF settings per port. mlx5_core gives EOPNOTSUPP
// for a failed register read too, and netlink drops the message that tells them
// apart. So the registers must be readable and a second write must be refused
// again. It returns the result of the last write; first is the one before.
func (d *DevlinkParams) perPortRefused(bus, addr string, p Setting, first error) (refused bool, err error) {
	if _, _, readErr := d.vfState(bus, addr); readErr != nil {
		return false, first
	}
	err = d.store(bus, addr, p.Name, p.Value)
	return errors.Is(err, unix.EOPNOTSUPP), err
}

// restoreVFs writes the earlier VF settings of a port of the adapter when the
// change replaced them, and checks the result. It tries again, because the
// next run takes the values it then finds for the earlier ones.
func (d *DevlinkParams) restoreVFs(addr string, pf *PF, before vfState) error {
	if now, ok, err := d.vfState(pf.Bus, addr); err == nil && ok && now == before {
		return nil
	}
	// Also when the read failed: the port can have lost its settings.
	var err error
	for attempt := range restoreAttempts {
		if attempt > 0 {
			time.Sleep(restoreRetryDelay)
		}
		if err = d.storeVFs(addr, pf, before); err != nil {
			continue
		}
		var now vfState
		if now, _, err = d.vfState(pf.Bus, addr); err != nil {
			continue
		}
		if now == before {
			return nil
		}
		err = fmt.Errorf("stored %+v", now)
	}
	return fmt.Errorf("keep the VF settings %+v of port %s of the adapter: %w", before, addr, err)
}
