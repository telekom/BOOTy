//go:build linux

package abconfirm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type fakeHost struct {
	slot                       Slot
	slotErr, commitErr, reboot error
	committed, rebooted        bool
	at                         time.Duration // of the commit or the reboot
	start                      time.Time
}

func (h *fakeHost) Slot() (Slot, error) { h.start = time.Now(); return h.slot, h.slotErr }
func (h *fakeHost) Commit() error {
	h.committed, h.at = h.commitErr == nil, time.Since(h.start)
	return h.commitErr
}

func (h *fakeHost) RebootOnce(context.Context) error {
	h.rebooted, h.at = h.reboot == nil, time.Since(h.start)
	return h.reboot
}

// fakeNode is healthy when healthy says so at the time since the start.
type fakeNode struct {
	start   time.Time
	healthy func(time.Duration) bool
	lease   func(time.Duration) time.Duration
	boot    string
	fails   func(time.Duration) bool // reads fail, or nil
	down    time.Duration            // reports fail until then
	phases  []string
}

func (n *fakeNode) Health(context.Context) (Health, error) {
	t := time.Since(n.start)
	if n.fails != nil && n.fails(t) {
		return Health{}, errors.New("timeout")
	}
	return Health{Ready: n.healthy(t), BootID: n.boot, Lease: n.start.Add(n.lease(t)), LeaseDuration: 40 * time.Second}, nil
}

func (n *fakeNode) Report(_ context.Context, r Report) error {
	if time.Since(n.start) < n.down {
		return errors.New("down")
	}
	n.phases = append(n.phases, fmt.Sprintf("%s:%s:%s:%s", r.Phase, r.Slot, r.UpgradeID, r.BootID))
	return nil
}

// renewals returns a lease that the kubelet renews every 10 s until it dies.
func renewals(until time.Duration) func(time.Duration) time.Duration {
	return func(t time.Duration) time.Duration { return min(t, until).Truncate(10 * time.Second) }
}

func TestService(t *testing.T) {
	always := func(time.Duration) bool { return true }
	after := func(d time.Duration) func(time.Duration) bool {
		return func(t time.Duration) bool { return t >= d }
	}
	for _, tc := range []struct {
		name    string
		host    fakeHost
		healthy func(time.Duration) bool
		lease   func(time.Duration) time.Duration // every 10 s by default
		fails   func(time.Duration) bool
		boot    string
		down    time.Duration
		uptime  time.Duration
		commit  bool
		reboot  bool
		at      time.Duration
		phases  []string
		wantErr bool
	}{
		{name: "healthy at once", healthy: always, commit: true, at: 2 * time.Minute, phases: []string{"trial", "confirmed"}},
		{name: "healthy later", healthy: after(5 * time.Minute), commit: true, at: 7 * time.Minute, phases: []string{"trial", "confirmed"}},
		{name: "a break starts again", healthy: func(d time.Duration) bool { return d < time.Minute || d > 61*time.Second }, commit: true, at: 3*time.Minute + 5*time.Second, phases: []string{"trial", "confirmed"}},
		{name: "a started period may end after the timeout", healthy: after(14 * time.Minute), commit: true, at: 16 * time.Minute, phases: []string{"trial", "confirmed"}},
		{name: "never healthy", healthy: after(time.Hour), reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "the timeout counts from the kernel", healthy: after(time.Hour), uptime: 5 * time.Minute, reboot: true, at: 10 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "status of the previous boot", healthy: always, boot: "old", reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "healthy at the timeout", healthy: after(15 * time.Minute), reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "the kubelet is dead", healthy: always, lease: renewals(0), reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "the kubelet dies after a renewal", healthy: always, lease: renewals(time.Minute), reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "the kubelet dies between two checks", healthy: always, lease: func(d time.Duration) time.Duration {
			if d >= 79*time.Second {
				return 79 * time.Second
			}
			return renewals(time.Hour)(d)
		}, reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "renewed too late", healthy: always, lease: func(d time.Duration) time.Duration {
			if d >= 105*time.Second {
				return renewals(time.Hour)(d)
			}
			return renewals(time.Minute)(d)
		}, commit: true, at: 230 * time.Second, phases: []string{"trial", "confirmed"}},
		{name: "renewed too late between two checks", healthy: always, lease: func(d time.Duration) time.Duration {
			switch {
			case d >= 110*time.Second:
				return renewals(time.Hour)(d)
			case d >= 102*time.Second:
				return 102 * time.Second
			case d >= 61*time.Second:
				return 61 * time.Second
			}
			return renewals(time.Hour)(d)
		}, commit: true, at: 230 * time.Second, phases: []string{"trial", "confirmed"}},
		{name: "one failed request after the timeout", healthy: after(14 * time.Minute), fails: func(d time.Duration) bool {
			return d == 15*time.Minute+30*time.Second
		}, commit: true, at: 16 * time.Minute, phases: []string{"trial", "confirmed"}},
		{name: "a failed request at the end", healthy: always, fails: func(d time.Duration) bool { return d == 2*time.Minute },
			commit: true, at: 2*time.Minute + 5*time.Second, phases: []string{"trial", "confirmed"}},
		{name: "requests fail longer than the lease", healthy: after(14 * time.Minute), fails: after(15*time.Minute + time.Second),
			reboot: true, at: 15*time.Minute + 45*time.Second, phases: []string{"trial", "failed"}},
		{name: "the kubelet dies while requests fail", healthy: always, lease: renewals(time.Minute), fails: func(d time.Duration) bool {
			return d > time.Minute && d < 100*time.Second
		}, reboot: true, at: 15 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "API down", healthy: always, down: time.Hour, commit: true, at: 2 * time.Minute, phases: []string{"confirmed"}},
		{name: "already selected", host: fakeHost{slot: Slot{Selected: true}}, healthy: after(time.Hour), phases: []string{"confirmed"}},
		{name: "loader not of BOOTy", host: fakeHost{slotErr: ErrLoader}, healthy: always, phases: []string{"failed"}},
		{name: "slot not found, before the timeout", host: fakeHost{slotErr: errors.New("btrfs")}, healthy: always, uptime: 14 * time.Minute, wantErr: true},
		{name: "slot not found, after the timeout", host: fakeHost{slotErr: errors.New("btrfs")}, healthy: always, uptime: 15 * time.Minute, phases: []string{"failed"}},
		{name: "loader changed during the trial", host: fakeHost{commitErr: ErrLoader}, healthy: always, at: 2 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "commit failed", host: fakeHost{commitErr: errors.New("io")}, healthy: always, reboot: true, at: 2 * time.Minute, phases: []string{"trial", "failed"}},
		{name: "second reboot", host: fakeHost{reboot: ErrRebooted}, healthy: after(time.Hour), at: 15 * time.Minute, phases: []string{"trial", "failed", "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := tc.host
				host.slot = Slot{Name: "b", UpgradeID: "u1", BootID: "boot", Selected: host.slot.Selected}
				node := &fakeNode{start: time.Now(), healthy: tc.healthy, boot: "boot", down: tc.down, lease: tc.lease, fails: tc.fails}
				if node.lease == nil {
					node.lease = renewals(time.Hour)
				}
				if tc.boot != "" {
					node.boot = tc.boot
				}
				s := &Service{Host: &host, Node: node, Stable: 2 * time.Minute, Timeout: 15 * time.Minute, Uptime: tc.uptime, Interval: 5 * time.Second}
				if err := s.Run(t.Context()); (err != nil) != tc.wantErr {
					t.Fatal(err)
				}
				want := make([]string, 0, len(tc.phases))
				for _, p := range tc.phases {
					want = append(want, p+":b:u1:boot")
				}
				if !slices.Equal(node.phases, want) {
					t.Errorf("reports = %v, want %v", node.phases, want)
				}
				if host.committed != tc.commit || host.rebooted != tc.reboot || host.at != tc.at {
					t.Errorf("committed %v, rebooted %v at %v; want %v, %v at %v", host.committed, host.rebooted, host.at, tc.commit, tc.reboot, tc.at)
				}
			})
		})
	}
}

// A stop of the service is not a failed trial.
func TestServiceStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		host := &fakeHost{}
		node := &fakeNode{start: time.Now(), healthy: func(time.Duration) bool { return false }, lease: func(time.Duration) time.Duration { return 0 }}
		s := &Service{Host: host, Node: node, Stable: time.Minute, Timeout: time.Hour, Interval: time.Second}
		if err := s.Run(ctx); !errors.Is(err, context.DeadlineExceeded) || host.rebooted {
			t.Fatalf("err = %v, rebooted %v", err, host.rebooted)
		}
	})
}
