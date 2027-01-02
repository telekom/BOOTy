//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/network"
	"github.com/telekom/BOOTy/pkg/sriov"
)

// sriovRunner is the reconcile of configure-sriov.
type sriovRunner interface {
	Run(ctx context.Context) (*sriov.Result, error)
}

// newSRIOVRunner builds the reconcile of configure-sriov. Tests replace it.
var newSRIOVRunner = func(cfg *sriov.Config, log *slog.Logger) sriovRunner {
	return sriovReconciler(cfg, log, discoverSRIOV)
}

// discoverSRIOV reports the PF ports of the host. Tests replace it.
var discoverSRIOV = func() ([]sriov.PF, error) { return sriov.NewInspector().Discover() }

func sriovReconciler(cfg *sriov.Config, log *slog.Logger, discover func() ([]sriov.PF, error)) *sriov.Reconciler {
	return &sriov.Reconciler{
		Config:   cfg,
		Discover: discover,
		Backends: sriov.DefaultBackends(log),
		Runtime:  kernelRuntime(),
		Journal:  &sriov.Journal{Path: sriov.DefaultJournalPath},
		Log:      log,
	}
}

// configureSRIOV checks the SR-IOV profiles (provision.sriov, SRIOV_PROFILES)
// against the PF ports and applies them with onDrift apply. Stored firmware
// settings take effect only after a reboot, so the handoff then reboots
// instead of kexec.
func (o *Orchestrator) configureSRIOV(ctx context.Context) error {
	cfg := &o.cfg.Provision.SRIOV
	if len(cfg.Profiles) == 0 {
		o.log.Info("No SR-IOV profiles, skipping")
		return nil
	}
	res, err := newSRIOVRunner(cfg, o.log.With("component", "sriov")).Run(ctx)
	if res != nil && res.Reboot {
		o.firmwareChanged = true
	}
	if err == nil && res != nil && res.VerifyReboot {
		switch {
		case !cfg.VerifyRebootEnabled():
			o.log.Warn("SRIOV_VERIFY_REBOOT=off: the runtime settings that wait for the firmware change are not verified",
				"detail", res.VerifyDetail)
		case o.cfg.Transport.RebootURL == "":
			return fmt.Errorf("%w (%s)", ErrVerifyRebootUnsupported, res.VerifyDetail)
		default:
			return o.requestVerifyReboot(ctx, RebootReasonSRIOVFirmware, res.VerifyDetail)
		}
	}
	// The inventory of collect-inventory predates these changes; send it
	// again. Firmware values that wait for the reboot still show the old
	// active values (sriovTotalVFs, linkType).
	if invErr := o.collectInventory(ctx); invErr != nil {
		o.log.Warn("SR-IOV inventory after configure-sriov failed", "error", invErr)
	}
	return err
}

// ErrVerifyRebootUnsupported fails the run when a verify reboot is needed
// but CAPRF has no reboot-required support (no REBOOT_URL): a plain
// reboot would boot the old OS in the middle of the task, whose compute
// profile can rewrite NUM_OF_VFS, and the task would stall.
var ErrVerifyRebootUnsupported = errors.New("sriov-verify-reboot-unsupported: SR-IOV firmware changed; " +
	"a verify reboot needs REBOOT_URL support in CAPRF (or SRIOV_VERIFY_REBOOT=off to hand off without the runtime check)")

// kernelRuntime is the SR-IOV runtime with the interfaces of the ramdisk
// network, so SR-IOV changes leave the BGP uplinks alone.
func kernelRuntime() *sriov.KernelRuntime {
	k := sriov.NewKernelRuntime()
	k.Uplinks = func() ([]string, bool, bool) {
		u, known := network.ActiveInterfaces()
		return u.Names, u.AllPhysical, known
	}
	return k
}

// RebootRequiredError stops the task before any disk change: BOOTy stored
// firmware settings that need a reset before it can check the rest, and
// boots the ramdisk again. It is not a failure; the run mode reboots
// without rescue handling and without the error status.
type RebootRequiredError struct {
	// Reason is the reason token, for example sriov-firmware.
	Reason string
	// Detail are more key=value tokens, separated by spaces.
	Detail string
}

func (e *RebootRequiredError) Error() string { return e.Message() }

// Message is the body of the reboot-required status: one line of
// space-separated tokens, "reboot-required reason=<reason>" followed by
// the key=value tokens of Detail. Values have no spaces.
func (e *RebootRequiredError) Message() string {
	msg := "reboot-required reason=" + e.Reason
	if e.Detail != "" {
		msg += " " + e.Detail
	}
	return msg
}

// RebootReasonSRIOVFirmware is the reason of a verify reboot after stored
// SR-IOV firmware changes.
const RebootReasonSRIOVFirmware = "sriov-firmware"

// requestVerifyReboot reports the reboot-required status (REBOOT_URL) and
// returns the RebootRequiredError that ends the task. CAPRF keeps or
// inserts again the boot media, so the host boots BOOTy again; there the
// stored firmware values are active and the runtime settings are checked.
func (o *Orchestrator) requestVerifyReboot(ctx context.Context, reason, detail string) error {
	rerr := &RebootRequiredError{Reason: reason, Detail: detail}
	o.log.Warn("SR-IOV firmware changed: rebooting into the ramdisk to verify the runtime settings", "status", rerr.Message())
	o.reportRebootRequired(ctx, rerr.Message())
	return rerr
}

// Timing of the reboot-required report. CAPRF arms the boot media again
// before it answers 2xx, so BOOTy waits for that answer before the reboot.
var (
	rebootRequiredWait  = 30 * time.Second
	rebootRequiredRetry = 2 * time.Second
)

// reportRebootRequired posts the reboot-required status until the server
// answers 2xx, for at most rebootRequiredWait. Without an answer BOOTy
// reboots anyway and logs an error: CAPRF may then boot the disk instead
// of BOOTy.
func (o *Orchestrator) reportRebootRequired(ctx context.Context, msg string) {
	deadline := time.Now().Add(rebootRequiredWait)
	for attempt := 1; ; attempt++ {
		err := o.provider.ReportStatus(ctx, config.StatusRebootRequired, msg)
		if err == nil {
			return
		}
		if time.Now().Add(rebootRequiredRetry).After(deadline) || ctx.Err() != nil {
			o.log.Error("no 2xx for the reboot-required status, rebooting anyway; the host may not boot BOOTy again",
				"attempts", attempt, "error", err)
			return
		}
		o.log.Warn("reporting the reboot-required status failed, retrying", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(rebootRequiredRetry):
		}
	}
}

// kernelLockdown is the lockdown mode of the kernel. Tests replace it.
var kernelLockdown = sriov.KernelLockdown

// numVFsRunner builds the reconcile of NUM_VFS under lockdown. Tests replace it.
var numVFsRunner = func(cfg *sriov.Config, log *slog.Logger, discover func() ([]sriov.PF, error)) sriovRunner {
	return sriovReconciler(cfg, log, discover)
}

// raiseMaxVFs is NUM_VFS_MODE=raise under lockdown. Tests replace it.
var raiseMaxVFs = func(ctx context.Context, log *slog.Logger, pfs []sriov.PF, n int) (bool, error) {
	changed, err := sriov.RaiseMaxVFs(ctx, log, sriov.DefaultBackends(log), &sriov.Journal{Path: sriov.DefaultJournalPath}, pfs, n)
	if err != nil {
		return changed, fmt.Errorf("raise the VF limit: %w", err)
	}
	return changed, nil
}

// numVFsProfile is the name of the profile that stands for NUM_VFS.
const numVFsProfile = "NUM_VFS"

// setupMellanoxLockdown applies NUM_VFS while the kernel is locked down
// (Secure Boot). mstconfig cannot work then, so NUM_VFS becomes a profile of
// every ConnectX port and takes the way of configure-sriov: devlink when the
// kernel and the NIC offer it, else the coded error nic-firmware-lockdown.
// NUM_VFS_MODE=raise keeps its meaning: only the adapters of the legacy
// step, only a higher limit, and SR-IOV stays on or off as it is.
func (o *Orchestrator) setupMellanoxLockdown(ctx context.Context) (bool, error) {
	n := o.cfg.Provision.Disk.NumVFs
	if o.cfg.Provision.Firmware.NumVFsMode == config.NumVFsModeRaise {
		if n <= 0 {
			n = legacyMellanoxNumVFs
		}
		pfs, err := discoverSRIOV()
		if err != nil {
			return false, fmt.Errorf("discover ConnectX ports: %w", err)
		}
		pfs = slices.DeleteFunc(pfs, func(pf sriov.PF) bool {
			return pf.VendorID != "15b3" || !legacyConnectXDeviceIDs["0x"+pf.DeviceID] || pf.LinkType != sriov.LinkTypeEthernet
		})
		return raiseMaxVFs(ctx, o.log, pfs, n)
	}
	if n <= 0 {
		o.log.Info("mellanox SR-IOV setup disabled", "numVFs", n)
		return false, nil
	}
	on := true
	cfg := &sriov.Config{NICTools: o.cfg.Provision.SRIOV.NICTools, OnDrift: sriov.OnDriftApply, Profiles: []sriov.Profile{{
		Name: numVFsProfile, Match: sriov.Match{VendorID: "15b3"},
		Firmware: sriov.FirmwareSettings{SRIOVEnabled: &on, MaxVFs: &n},
	}}}
	res, err := numVFsRunner(cfg, o.log.With("component", "sriov"), discoverSRIOV).Run(ctx)
	if res == nil {
		return false, err
	}
	if err != nil && onlyPendingReset(res.Findings) {
		// setup-mellanox never checked the active value. The handoff must
		// reboot, because a kexec does not reset the NIC.
		o.log.Warn("NUM_VFS is stored, but not active yet", "error", err)
		return true, nil
	}
	return res.Reboot, err
}

// onlyPendingReset reports whether every finding that is not compliant
// waits for a firmware reset.
func onlyPendingReset(findings []sriov.Finding) bool {
	pending := false
	for i := range findings {
		if findings[i].Status == sriov.StatusPendingReset {
			pending = true
		} else if !findings[i].Compliant() {
			return false
		}
	}
	return pending
}
