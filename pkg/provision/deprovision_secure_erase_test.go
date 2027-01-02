//go:build linux

package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
)

const ataSecurityOn = "Security: \n\t\tsupported\n\tnot\tenabled\n\tnot\tlocked\n\tnot\tfrozen\n"

// secureEraseDisks puts disks (name -> sysfs vendor) into the sysfs of o.
func secureEraseDisks(t *testing.T, o *Orchestrator, disks map[string]string) {
	t.Helper()
	sys := t.TempDir()
	for name, vendor := range disks {
		dir := filepath.Join(sys, "block", name, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	o.disk.SetSysfsRoot(sys)
}

// secureEraseRuns are the deprovision wipes of all disks: native, with the
// CAPRF_LEGACY_COMPAT preset WIPE_ALL_DISKS=true, and decommission.
func secureEraseRuns() map[string]*config.MachineConfig {
	runs := map[string]*config.MachineConfig{
		"hard":                withPresets(&config.MachineConfig{Mode: "hard"}),
		"hard preset":         withPresets(&config.MachineConfig{Mode: "deprovision", LegacyCompat: true}),
		"decommission":        withPresets(&config.MachineConfig{Mode: "decommission"}),
		"decommission preset": withPresets(&config.MachineConfig{Mode: "decommission", LegacyCompat: true}),
	}
	for _, cfg := range runs {
		cfg.Deprovision.SecureErase = true
	}
	return runs
}

func runDeprovisionWipe(o *Orchestrator) error {
	if o.cfg.Mode == "decommission" {
		return o.decommissionWipe(context.Background())
	}
	return o.wipeOrSecureEraseDisks(context.Background())
}

func TestDeprovisionSecureErasePerDiskType(t *testing.T) {
	failed := errors.New("exit status 1")
	for name, tt := range map[string]struct {
		disk, vendor, tool, args string
		breakErase               func(*mockCommander)
	}{
		"nvme": {"nvme0n1", "", "nvme", "format /dev/nvme0n1 --ses=1 --force",
			func(c *mockCommander) { c.setResult("nvme format", nil, failed) }},
		"ata": {"sda", "ATA", "hdparm", "-I /dev/sda",
			func(c *mockCommander) { c.setResult("hdparm -I", []byte("no security section"), nil) }},
		"sas": {"sdb", "SEAGATE", "sg_sanitize", "--quick --crypto /dev/sdb",
			func(c *mockCommander) { c.setResult("sg_sanitize --quick", nil, failed) }},
	} {
		for run, cfg := range secureEraseRuns() {
			t.Run(name+"/"+run, func(t *testing.T) {
				for _, broken := range []bool{false, true} {
					o, cmd := newTestOrchestratorWithCommander(t, cfg, &mockProvider{})
					// The second disk must be erased also when the first fails.
					secureEraseDisks(t, o, map[string]string{tt.disk: tt.vendor, "sdz": "SEAGATE"})
					cmd.setResult("hdparm -I", []byte(ataSecurityOn), nil)
					if broken {
						tt.breakErase(cmd)
					}
					err := runDeprovisionWipe(o)
					if (err != nil) != broken || (broken && !strings.Contains(err.Error(), "/dev/"+tt.disk+":")) {
						t.Fatalf("broken=%v: error = %v, want it to name /dev/%s only when broken", broken, err, tt.disk)
					}
					if !hasCall(cmd.calls, tt.tool, tt.args) || !hasCall(cmd.calls, "sg_sanitize", "--quick --crypto /dev/sdz") {
						t.Fatalf("broken=%v: not every disk was erased: %v", broken, cmd.calls)
					}
					for _, tool := range []string{"wipefs", "sgdisk", "blkdiscard"} {
						if hasCommandName(cmd.calls, tool) {
							t.Fatalf("broken=%v: %s ran instead of the secure erase: %v", broken, tool, cmd.calls)
						}
					}
				}
			})
		}
	}
}

// A disk without an erase method fails the whole run, also decommission,
// and the error status names the disk.
func TestDeprovisionSecureEraseUnsupportedDiskFailsTheRun(t *testing.T) {
	provider := &mockProvider{}
	cfg := secureEraseRuns()["decommission preset"]
	o, _ := newTestOrchestratorWithCommander(t, cfg, provider)
	secureEraseDisks(t, o, map[string]string{"vda": ""})
	if err := o.Deprovision(context.Background()); !errors.Is(err, disk.ErrSecureEraseUnsupported) {
		t.Fatalf("Deprovision() = %v, want ErrSecureEraseUnsupported", err)
	}
	last := provider.statuses[len(provider.statuses)-1]
	if last.status != config.StatusError || !strings.Contains(last.message, "/dev/vda") {
		t.Fatalf("last status = %+v, want an error that names /dev/vda", last)
	}
}

func TestDeprovisionSecureEraseFailsOnDiskInUse(t *testing.T) {
	for run, cfg := range secureEraseRuns() {
		t.Run(run, func(t *testing.T) {
			cmd := newMockCommander()
			o := NewOrchestrator(cfg, &mockProvider{}, disk.NewManager(guardedCommander{cmd}))
			sys, proc := mountedDiskFixture(t) // sda is mounted
			if err := os.MkdirAll(filepath.Join(sys, "devices", "sdb", "device"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sys, "devices", "sdb", "device", "vendor"), []byte("SEAGATE\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			o.disk.SetSysfsRoot(sys)
			o.disk.SetProcRoot(proc)
			if err := runDeprovisionWipe(o); err == nil || !strings.Contains(err.Error(), "disk in use: /dev/sda") {
				t.Fatalf("error = %v, want it to name /dev/sda", err)
			}
			if !hasCall(cmd.calls, "sg_sanitize", "--quick --crypto /dev/sdb") {
				t.Fatalf("/dev/sdb was not erased: %v", cmd.calls)
			}
		})
	}
}

// The conflict is found before the run touches LVM, RAID or a disk.
func TestDeprovisionSecureEraseRejectsABPreserveExisting(t *testing.T) {
	cfg := &config.MachineConfig{Mode: "hard"}
	cfg.Provision.Image.Mode = config.ImageModeAB
	cfg.Provision.AB.PreserveExisting = true
	o, cmd := newTestOrchestratorWithCommander(t, cfg, &mockProvider{})
	if err := o.selectDeprovisionDisk(context.Background()); err != nil {
		t.Fatalf("without secure erase = %v; want no conflict", err)
	}
	cfg.Deprovision.SecureErase = true
	if err := o.selectDeprovisionDisk(context.Background()); err == nil || !strings.Contains(err.Error(), "AB_PRESERVE_EXISTING") {
		t.Fatalf("with secure erase = %v, want the conflict", err)
	}
	if len(cmd.calls) != 0 {
		t.Fatalf("commands before the conflict: %v", cmd.calls)
	}
	steps := o.deprovisionSteps("hard")
	if requireStepIndex(t, steps, "select-deprovision-disk") > requireStepIndex(t, steps, "disable-lvm") {
		t.Fatal("the conflict check runs after disable-lvm")
	}
}

// SECURE_ERASE_FALLBACK=wipe lets a deprovision wipe a disk that has no erase
// method, and the success status names it. Without any disk it still fails.
func TestDeprovisionSecureEraseFallbackAndNoDisk(t *testing.T) {
	for run, cfg := range secureEraseRuns() {
		t.Run(run, func(t *testing.T) {
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			withFixtureDisks(t, o, "sr0")
			if err := runDeprovisionWipe(o); !errors.Is(err, disk.ErrNoDisk) {
				t.Fatalf("without a disk = %v, want ErrNoDisk", err)
			}

			cfg.Provision.Disk.SecureEraseFallback = config.SecureEraseFallbackWipe
			provider := &mockProvider{}
			o, cmd := newTestOrchestratorWithCommander(t, cfg, provider)
			secureEraseDisks(t, o, map[string]string{"vda": ""})
			if err := runDeprovisionWipe(o); err != nil {
				t.Fatalf("with the fallback = %v", err)
			}
			if !hasCall(cmd.calls, "wipefs", "-af /dev/vda") {
				t.Fatalf("no fallback wipe: %v", cmd.calls)
			}
			if err := o.reportDeprovisionSuccess(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := provider.statuses[0].message; !strings.Contains(got, "secure erase not done, wiped instead (SECURE_ERASE_FALLBACK=wipe): /dev/vda") {
				t.Fatalf("status = %q", got)
			}
		})
	}
}
