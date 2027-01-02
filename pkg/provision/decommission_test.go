//go:build linux

package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
)

func TestDecommissionSteps(t *testing.T) {
	o := newTestOrchestrator(t, &config.MachineConfig{Mode: "decommission"}, &mockProvider{})
	steps := o.deprovisionSteps("decommission")
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, step.Name)
	}
	want := []string{
		"report-init", "copy-provisioner-files", "configure-dns",
		"mount-efivarfs", "remove-all-efi-entries", "crypto-erase", "decommission-wipe",
		"report-success",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("decommission steps = %v, want %v", names, want)
	}
}

// A missing EFI runtime does not stop a decommission. A disk that could not be
// wiped fails it, after every other disk was tried.
func TestDecommissionReportsAnErrorWhenAWipeFails(t *testing.T) {
	var efiCalls []string
	oldCommand := hostCommandCombinedOutput
	hostCommandCombinedOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		efiCalls = append(efiCalls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		if name == "efibootmgr" && len(args) == 0 {
			return []byte("BootCurrent: 0001\nBootOrder: 0001,0003\nBoot0001* ubuntu\nBoot0003* PXE\n"), nil
		}
		return nil, errors.New("efi failure")
	}
	t.Cleanup(func() { hostCommandCombinedOutput = oldCommand })
	// A UEFI host whose efivarfs can not be mounted; never mount the
	// efivarfs of the machine running the tests.
	withEFIFirmware(t, true)
	oldMount := mountEFIVarFS
	mountEFIVarFS = func(string, string, string, uintptr, string) error { return syscall.ENODEV }
	t.Cleanup(func() { mountEFIVarFS = oldMount })

	provider := &mockProvider{}
	o, cmd := newTestOrchestratorWithCommander(t, withPresets(&config.MachineConfig{Mode: "decommission", LegacyCompat: true}), provider)
	sysfs := t.TempDir()
	for _, name := range []string{"sda", "nvme0n1", "sdb"} {
		if err := os.MkdirAll(filepath.Join(sysfs, "block", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o.disk.SetSysfsRoot(sysfs)
	cmd.setResult("wipefs -af", nil, errors.New("defect disk"))
	cmd.setResult("mdadm --stop", nil, errors.New("no arrays"))

	err := o.Deprovision(context.Background())
	for _, dev := range []string{"/dev/nvme0n1", "/dev/sda", "/dev/sdb"} {
		if err == nil || !strings.Contains(err.Error(), dev+": ") {
			t.Fatalf("Deprovision(decommission) = %v, want an error that names %s", err, dev)
		}
		if !hasCall(cmd.calls, "wipefs", "-af "+dev) {
			t.Fatalf("decommission did not try to wipe %s: %v", dev, cmd.calls)
		}
	}
	if last := provider.statuses[len(provider.statuses)-1].message; !strings.Contains(last, "/dev/sda: ") {
		t.Fatalf("error status %q does not name /dev/sda", last)
	}
	if !hasCall(cmd.calls, "blkdiscard", "/dev/nvme0n1") {
		t.Fatalf("decommission did not discard /dev/nvme0n1: %v", cmd.calls)
	}
	got := make([]config.Status, 0, len(provider.statuses))
	for _, s := range provider.statuses {
		got = append(got, s.status)
	}
	if !reflect.DeepEqual(got, []config.Status{config.StatusInit, config.StatusError}) {
		t.Fatalf("statuses = %v, want init then error", got)
	}
	for _, want := range []string{"efibootmgr -b 0001 -B", "efibootmgr -b 0003 -B"} {
		found := false
		for _, call := range efiCalls {
			if call == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %q in %v: decommission removes every BootOrder entry", want, efiCalls)
		}
	}
}

func TestEFIBootOrder(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want []string
	}{
		{name: "entries", out: "BootCurrent: 0002\nTimeout: 1 seconds\nBootOrder: 0002,0000,000A\nBoot0000* PXE\n", want: []string{"0002", "0000", "000A"}},
		{name: "no boot order", out: "BootCurrent: 0002\n", want: nil},
		{name: "empty boot order", out: "BootOrder: \n", want: nil},
		{name: "invalid entries skipped", out: "BootOrder: 0001,zz;rm,00012\n", want: []string{"0001"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := efiBootOrder(tt.out); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("efiBootOrder() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDecommissionDiscardsNVMeOnlyWithDiscardNVMe(t *testing.T) {
	presetOff := &config.MachineConfig{Mode: "decommission", LegacyCompat: true}
	presetOff.Provision.Disk.DiscardNVMe = new(false)
	for name, tt := range map[string]struct {
		cfg  *config.MachineConfig
		want bool
	}{
		"default":             {cfg: wipeAllCfg("decommission", nil, nil)},
		"native":              {cfg: wipeAllCfg("decommission", nil, new(true)), want: true},
		"preset":              {cfg: withPresets(&config.MachineConfig{Mode: "decommission", LegacyCompat: true}), want: true},
		"explicit false wins": {cfg: withPresets(presetOff)},
	} {
		t.Run(name, func(t *testing.T) {
			o, cmd := newTestOrchestratorWithCommander(t, tt.cfg, &mockProvider{})
			withFixtureDisks(t, o, "nvme0n1")
			if err := o.decommissionWipe(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := hasCall(cmd.calls, "blkdiscard", "/dev/nvme0n1"); got != tt.want {
				t.Fatalf("blkdiscard /dev/nvme0n1 = %v, want %v: %v", got, tt.want, cmd.calls)
			}
		})
	}
}
