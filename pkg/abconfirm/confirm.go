// Package abconfirm decides on the node whether a new A/B slot is healthy. It
// then makes the boot loader start this slot for good, and reports the result
// in an annotation of the Node. Without that decision, each reboot returns to
// the previous slot.
package abconfirm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Phase is the state of the slot that runs.
type Phase string

const (
	// PhaseTrial is a new slot that is not yet confirmed.
	PhaseTrial Phase = "trial"
	// PhaseConfirmed is the slot that every firmware boot starts.
	PhaseConfirmed Phase = "confirmed"
	// PhaseFailed is a new slot that was not healthy in time, or a boot
	// loader that does not follow the slot selection.
	PhaseFailed Phase = "failed"
)

// Report is the content of the Node annotation.
type Report struct {
	Version   int    `json:"v"`
	Slot      string `json:"slot"`
	UpgradeID string `json:"upgradeID"`
	Phase     Phase  `json:"phase"`
	BootID    string `json:"bootID"`
}

// Slot is the slot that runs.
type Slot struct {
	Name      string
	UpgradeID string
	BootID    string
	// Selected: the firmware starts this slot on every boot.
	Selected bool
}

// ErrLoader means that a firmware boot would not follow the slot selection.
var ErrLoader = errors.New("the boot loader does not follow the A/B slot selection")

// ErrRebooted means that this upgrade already had its reboot.
var ErrRebooted = errors.New("the host was already rebooted for this upgrade")

// Host is the disk side of the node.
type Host interface {
	// Slot returns the running slot. With ErrLoader the slot is valid too. With
	// another error it has what is known, at least the boot ID.
	Slot() (Slot, error)
	// Commit selects the running slot. It changes nothing with ErrLoader.
	Commit() error
	// RebootOnce returns to the selected slot, at most once per upgrade.
	RebootOnce(ctx context.Context) error
}

// Health is what the API server knows about the Node.
type Health struct {
	Ready bool
	// BootID is the boot that the kubelet reported.
	BootID string
	// Lease is the time of the last renewal of the Node lease.
	Lease time.Time
	// LeaseDuration is how long a renewal counts.
	LeaseDuration time.Duration
}

// Node is the API side of the node.
type Node interface {
	Health(ctx context.Context) (Health, error)
	Report(ctx context.Context, r Report) error
}

// Service confirms the slot that runs.
type Service struct {
	Host Host
	Node Node
	// Stable is how long the Node must be healthy without a break.
	Stable time.Duration
	// Timeout is the time after the start of the kernel until a slot that is
	// not healthy gives up.
	Timeout time.Duration
	// Uptime is the time from the start of the kernel to the start of Run.
	Uptime time.Duration
	// Interval is the time between two checks.
	Interval time.Duration
}

// Run returns after the final report. With an error it can run again.
func (s *Service) Run(ctx context.Context) error {
	deadline := time.Now().Add(s.Timeout - s.Uptime)
	slot, err := s.Host.Slot()
	if errors.Is(err, ErrLoader) {
		slog.Error("not confirming the slot", "slot", slot.Name, "error", err)
		return s.report(ctx, slot, PhaseFailed)
	}
	if err != nil {
		err = fmt.Errorf("find the running A/B slot: %w", err)
		if s.Uptime < s.Timeout {
			return err // systemd starts the service again
		}
		// A reboot could be a loop: nobody knows which slot is selected.
		slog.Error("not confirming the slot", "slot", slot.Name, "error", err)
		return s.report(ctx, slot, PhaseFailed)
	}
	if slot.Selected {
		slog.Info("the firmware starts the running slot", "slot", slot.Name)
		return s.report(ctx, slot, PhaseConfirmed)
	}
	slog.Info("the running slot is on trial", "slot", slot.Name, "stable", s.Stable, "timeout", s.Timeout)
	err = s.waitHealthy(ctx, slot, deadline)
	if err == nil {
		err = s.Host.Commit()
	}
	switch {
	case err == nil:
		slog.Info("confirmed the running slot", "slot", slot.Name)
		return s.report(ctx, slot, PhaseConfirmed)
	case errors.Is(err, ErrLoader):
		// A reboot would not follow the selection either.
		slog.Error("not confirming the slot", "slot", slot.Name, "error", err)
		return s.report(ctx, slot, PhaseFailed)
	case ctx.Err() != nil:
		return err
	}
	slog.Error("returning to the previous slot", "slot", slot.Name, "error", err)
	if err := s.tryReport(ctx, slot, PhaseFailed); err != nil {
		slog.Warn("could not report the slot before the reboot", "slot", slot.Name, "error", err)
	}
	if err := s.Host.RebootOnce(ctx); err != nil {
		slog.Error("staying in the slot that is not confirmed", "slot", slot.Name, "error", err)
		return s.report(ctx, slot, PhaseFailed)
	}
	return nil
}

// errNotHealthy is the end of the trial.
var errNotHealthy = errors.New("the node was not healthy in time")

// errRequest is a failed request to the API server. It says nothing about the
// Node.
var errRequest = errors.New("read the Node")

// waitHealthy returns nil when the Node was healthy for Stable without a
// break. A period that began before the deadline may end after it. Failed
// requests are a break only when they last longer than the Lease: until then
// the next answer shows whether the kubelet was alive.
func (s *Service) waitHealthy(ctx context.Context, slot Slot, deadline time.Time) error {
	var since time.Time // start of the healthy period
	var lease leaseWatch
	var reason string
	reported := false
	for {
		if !reported {
			reported = s.tryReport(ctx, slot, PhaseTrial) == nil
		}
		h, err := s.health(ctx, slot)
		now := time.Now()
		if err == nil && !lease.renewedInTime(h, now) {
			err = errors.New("the kubelet did not renew the Lease of the Node in time")
		}
		switch {
		case lease.tolerates(err, since, now):
		case err != nil:
			since = time.Time{}
			if err.Error() != reason {
				reason = err.Error()
				slog.Info("the node is not healthy yet", "slot", slot.Name, "error", err)
			}
		case !since.IsZero():
			if now.Sub(since) >= s.Stable && lease.renewed.After(since) {
				return nil
			}
		case now.Before(deadline):
			since, reason = now, ""
			slog.Info("the node is healthy", "slot", slot.Name)
		}
		if since.IsZero() && !now.Before(deadline) {
			return errNotHealthy
		}
		if err := sleep(ctx, s.Interval); err != nil {
			return err
		}
	}
}

// leaseWatch follows the Node lease: Ready stays true for a while after the
// kubelet died.
type leaseWatch struct {
	value   time.Time // of the kubelet
	renewed time.Time // when the service saw it
	// duration is how long a renewal counts.
	duration time.Duration
}

// renewedInTime is false when the lease expired since the last call, also when
// it is renewed now.
func (l *leaseWatch) renewedInTime(h Health, now time.Time) bool {
	inTime := now.Sub(h.Lease) <= h.LeaseDuration &&
		(l.renewed.IsZero() || now.Sub(l.renewed) <= h.LeaseDuration && h.Lease.Sub(l.value) <= h.LeaseDuration)
	if !h.Lease.Equal(l.value) {
		l.value, l.renewed = h.Lease, now
	}
	l.duration = h.LeaseDuration
	return inTime
}

// tolerates reports that err does not end the healthy period that began at since.
func (l *leaseWatch) tolerates(err error, since, now time.Time) bool {
	return errors.Is(err, errRequest) && !since.IsZero() && now.Sub(l.renewed) <= l.duration
}

// requestTimeout limits a request to the API server.
const requestTimeout = 10 * time.Second

func (s *Service) health(ctx context.Context, slot Slot) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	h, err := s.Node.Health(ctx)
	switch {
	case err != nil:
		return h, fmt.Errorf("%w: %w", errRequest, err)
	case h.BootID != slot.BootID:
		return h, errors.New("the kubelet did not report this boot yet")
	case !h.Ready:
		return h, errors.New("the Node is not Ready")
	}
	return h, nil
}

// report repeats until the API server has the report.
func (s *Service) report(ctx context.Context, slot Slot, phase Phase) error {
	for first := true; ; first = false {
		err := s.tryReport(ctx, slot, phase)
		if err == nil {
			break
		}
		if first {
			slog.Warn("could not report the slot, trying again", "slot", slot.Name, "phase", phase, "error", err)
		}
		if err := sleep(ctx, s.Interval); err != nil {
			return err
		}
	}
	slog.Info("reported the slot", "slot", slot.Name, "phase", phase)
	return nil
}

func (s *Service) tryReport(ctx context.Context, slot Slot, phase Phase) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	err := s.Node.Report(ctx, Report{Version: 1, Slot: slot.Name, UpgradeID: slot.UpgradeID, Phase: phase, BootID: slot.BootID})
	if err != nil {
		return fmt.Errorf("report the slot: %w", err)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("stopped: %w", ctx.Err())
	case <-time.After(d):
		return nil
	}
}
