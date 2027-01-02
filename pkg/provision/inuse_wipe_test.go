//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
)

// guardedCommander records commands like mockCommander but is not a
// disk.FakeDisks commander, so the in-use check of the disk manager runs.
// With the fixture sysfs of withFixtureDisks the check can not be made.
type guardedCommander struct{ mock *mockCommander }

func (g guardedCommander) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return g.mock.Run(ctx, name, args...)
}

func guardedOrchestrator(t *testing.T, cfg *config.MachineConfig) *Orchestrator {
	t.Helper()
	o := NewOrchestrator(cfg, &mockProvider{}, disk.NewManager(guardedCommander{newMockCommander()}))
	withFixtureDisks(t, o, "sda", "sdb")
	return o
}

// A failed in-use check stops the run, also in provisioning with
// WIPE_ALL_DISKS, which logs failed disk wipes and goes on.
func TestWipeAllFailsWhenTheInUseCheckFails(t *testing.T) {
	if err := guardedOrchestrator(t, &config.MachineConfig{Mode: "decommission"}).decommissionWipe(context.Background()); !errors.Is(err, disk.ErrInUseCheck) {
		t.Fatalf("decommissionWipe() = %v, want ErrInUseCheck", err)
	}
	o := guardedOrchestrator(t, wipeAllCfg("provision", new(true), nil))
	if err := o.wipeAllDisks(context.Background()); !errors.Is(err, disk.ErrInUseCheck) {
		t.Fatalf("wipeAllDisks() = %v, want ErrInUseCheck", err)
	}
}

// Provision with WIPE_ALL_DISKS checks the selected target disk first. In
// the fixture only sda is mounted, so the wipe of all disks alone would
// skip it and succeed: only the target check can fail the run.
func TestWipeAllChecksTheSelectedTarget(t *testing.T) {
	for _, tt := range []struct {
		target  string
		wantErr bool
	}{{"/dev/sda", true}, {"/dev/sdb", false}} {
		t.Run(tt.target, func(t *testing.T) {
			cmd := newMockCommander()
			o := NewOrchestrator(wipeAllCfg("provision", new(true), nil), &mockProvider{}, disk.NewManager(guardedCommander{cmd}))
			sys, proc := mountedDiskFixture(t)
			o.disk.SetSysfsRoot(sys)
			o.disk.SetProcRoot(proc)
			o.targetDisk = tt.target

			handled, err := o.wipeWithoutTargetSelection(context.Background())
			var inUse *disk.InUseError
			if !handled || errors.As(err, &inUse) != tt.wantErr || (!tt.wantErr && err != nil) {
				t.Fatalf("wipeWithoutTargetSelection() = %v, %v; want in-use error %v", handled, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !hasCall(cmd.calls, "wipefs", "-af /dev/sdb") {
				t.Fatalf("sdb not wiped: %v", cmd.calls)
			}
			for _, c := range cmd.calls {
				for _, a := range c.args {
					if a == "/dev/sda" {
						t.Fatalf("the mounted sda was touched: %s %v", c.name, c.args)
					}
				}
			}
		})
	}
}

// mountedDiskFixture returns a sysfs with the disks sda and sdb and a procfs
// in which sda is mounted at /target.
func mountedDiskFixture(t *testing.T) (sys, proc string) {
	t.Helper()
	root := t.TempDir()
	sys, proc = filepath.Join(root, "sys"), filepath.Join(root, "proc")
	for _, d := range []string{"devices/sda", "devices/sdb", "class/block", "dev/block", "block", "../proc/self"} {
		if err := os.MkdirAll(filepath.Join(sys, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"sda", "sdb"} {
		for _, link := range []string{"class/block/" + name, "block/" + name} {
			if err := os.Symlink(filepath.Join(sys, "devices", name), filepath.Join(sys, link)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(filepath.Join(sys, "devices", "sda"), filepath.Join(sys, "dev", "block", "8:0")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "self", "mountinfo"), []byte("30 1 8:0 / /target rw - ext4 /dev/sda rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sys, proc
}

// deprovisionWipes are the three wipes of all disks in a deprovision.
func deprovisionWipes() map[string]*config.MachineConfig {
	return map[string]*config.MachineConfig{
		"native":       wipeAllCfg("deprovision", nil, nil),
		"all disks":    wipeAllCfg("deprovision", new(true), nil),
		"decommission": wipeAllCfg("decommission", nil, nil),
	}
}

func runWipe(o *Orchestrator) error {
	if o.cfg.Mode == "decommission" {
		return WithCode("decommission-wipe", o.decommissionWipe(context.Background()))
	}
	return WithCode("wipe-disks", o.wipeOrSecureEraseDisks(context.Background()))
}

// A disk in use was not wiped, so it fails a deprovision, and the error names
// it next to a disk whose wipe failed. In the fixture sda is mounted.
func TestDeprovisionFailsForADiskInUse(t *testing.T) {
	for name, cfg := range deprovisionWipes() {
		for _, defective := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/defective=%v", name, defective), func(t *testing.T) {
				cmd := newMockCommander()
				if defective {
					cmd.setResult("wipefs -af", nil, errors.New("defect disk"))
				}
				o := NewOrchestrator(cfg, &mockProvider{}, disk.NewManager(guardedCommander{cmd}))
				sys, proc := mountedDiskFixture(t)
				o.disk.SetSysfsRoot(sys)
				o.disk.SetProcRoot(proc)

				err := runWipe(o)
				if err == nil || !strings.Contains(err.Error(), "not wiped, disk in use: /dev/sda") {
					t.Fatalf("wipe = %v, want an error that names the disk in use", err)
				}
				if got := strings.Contains(err.Error(), "/dev/sdb: defect disk"); got != defective {
					t.Fatalf("wipe = %v, names the defective disk = %v, want %v", err, got, defective)
				}
				if got := CodeOf(err) == codeDiskInUse; got == defective {
					t.Fatalf("code = %s with defective = %v", CodeOf(err), defective)
				}
				if !hasCall(cmd.calls, "wipefs", "-af /dev/sdb") || hasCall(cmd.calls, "wipefs", "-af /dev/sda") {
					t.Fatalf("want a wipe of sdb only: %v", cmd.calls)
				}
			})
		}
	}
}

// Without a disk BOOTy can not tell that the data is gone. Provisioning fails
// in its disk selection, so its wipe only logs this.
func TestDeprovisionFailsWithoutADisk(t *testing.T) {
	for name, cfg := range deprovisionWipes() {
		t.Run(name, func(t *testing.T) {
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			withFixtureDisks(t, o, "sr0", "loop0")
			if err := runWipe(o); !errors.Is(err, disk.ErrNoDisk) || CodeOf(err) != "BOOTY-DSK-030" {
				t.Fatalf("wipe = %v (%s), want ErrNoDisk", err, CodeOf(err))
			}
		})
	}
	o := newTestOrchestrator(t, wipeAllCfg("provision", new(true), nil), &mockProvider{})
	withFixtureDisks(t, o)
	if err := o.wipeAllDisks(context.Background()); err != nil {
		t.Fatalf("provision wipeAllDisks() = %v", err)
	}
}

// A deprovision of a mirror tries the second disk when the first one fails.
func TestWipeOfAMirrorTriesBothDisksInADeprovision(t *testing.T) {
	for mode, wantBoth := range map[string]bool{"deprovision": true, "provision": false} {
		o, cmd := newTestOrchestratorWithCommander(t, &config.MachineConfig{Mode: mode}, &mockProvider{})
		cmd.setResult("wipefs -af", nil, errors.New("defect disk"))
		err := o.wipeTargetDisks(context.Background(), []string{"/dev/sda", "/dev/sdb"}, false)
		if err == nil || strings.Contains(err.Error(), "/dev/sdb") != wantBoth {
			t.Errorf("%s: wipeTargetDisks() = %v, want sdb tried = %v", mode, err, wantBoth)
		}
	}
}

// The success status names the removable drives without a medium.
func TestDeprovisionSuccessNamesDrivesWithoutMedium(t *testing.T) {
	provider := &mockProvider{}
	o := newTestOrchestrator(t, wipeAllCfg("deprovision", nil, nil), provider)
	sysfs := t.TempDir()
	for _, file := range []struct{ path, content string }{
		{"sda/size", "2048"}, {"sdc/size", "0"}, {"sdc/removable", "1"},
	} {
		path := filepath.Join(sysfs, "block", file.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file.content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	o.disk.SetSysfsRoot(sysfs)
	if err := runWipe(o); err != nil {
		t.Fatal(err)
	}
	if err := o.reportDeprovisionSuccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := provider.statuses[0].message; got != "deprovisioning complete handoff=reboot; not wiped, no medium: /dev/sdc" {
		t.Fatalf("success message = %q", got)
	}
}
