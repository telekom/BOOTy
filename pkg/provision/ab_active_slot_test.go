//go:build linux

package provision

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
)

func TestPointFirmwareToActiveSlot(t *testing.T) {
	complete := grubHandoffConfig(grubMarkerPrefix + "aa")
	trial := "search --file " + grubMarkerPrefix + "dd\n" + complete
	for _, tc := range []struct {
		name, marker string // marker of the active slot b
		cfg          string // EFI/BOOT/grub.cfg
		want         string // marker that the slot must have
		wantCfg      string
		slotWritten  bool
		espWritten   bool
	}{
		{name: "already right", marker: "aa", cfg: complete, want: "aa", wantCfg: complete},
		{name: "broken host or marker of the other slot", marker: "bb", cfg: complete, want: "aa", wantCfg: complete, slotWritten: true},
		{name: "active slot without marker", cfg: complete, want: "aa", wantCfg: complete, slotWritten: true},
		{name: "two markers", marker: "aa", cfg: trial, want: "dd", wantCfg: trial, slotWritten: true},
		{name: "incomplete", marker: "bb", cfg: complete[:len(complete)-9], want: "bb", wantCfg: grubHandoffConfig(grubMarkerPrefix + "bb"), espWritten: true},
		{name: "empty", cfg: "", want: "cc", wantCfg: grubHandoffConfig(grubMarkerPrefix + "cc"), slotWritten: true, espWritten: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A mount moves the directory to the mountpoint, an unmount back.
			esp, slot := t.TempDir(), t.TempDir()
			mustMkdir(t, filepath.Join(esp, "EFI/BOOT"), 0o755)
			mustMkdir(t, filepath.Join(esp, "EFI/ubuntu"), 0o755)
			mustMkdir(t, filepath.Join(slot, "etc/booty"), 0o755)
			writeFile(t, filepath.Join(esp, "EFI/BOOT/grub.cfg"), tc.cfg)
			writeFile(t, filepath.Join(esp, "EFI/ubuntu/grub.cfg"), "distribution")
			if tc.marker != "" {
				writeFile(t, filepath.Join(slot, grubMarkerPrefix+tc.marker), "/dev/sda3\n")
			}
			written, mounted := map[string]bool{}, map[string]string{}
			mount := func(writable bool) func(context.Context, *disk.Manager, string, string) error {
				return func(_ context.Context, _ *disk.Manager, device, dir string) error {
					written[device] = written[device] || writable
					if err := os.Remove(dir); err != nil {
						return err
					}
					mounted[dir] = map[string]string{"/dev/sda1": esp, "/dev/sda3": slot}[device]
					return os.Rename(mounted[dir], dir)
				}
			}
			oldRO, oldRW, oldUnmount, oldID := mountReadOnlyPart, mountWritablePart, unmountPart, newEFIFallbackHandoffID
			mountReadOnlyPart, mountWritablePart = mount(false), mount(true)
			unmountPart = func(_ *disk.Manager, dir string) error { return os.Rename(dir, mounted[dir]) }
			newEFIFallbackHandoffID = func() (string, error) { return "cc", nil }
			t.Cleanup(func() {
				mountReadOnlyPart, mountWritablePart, unmountPart, newEFIFallbackHandoffID = oldRO, oldRW, oldUnmount, oldID
			})

			cfg := &config.MachineConfig{}
			cfg.Provision.AB = config.ABConfig{PreserveExisting: true, ActiveSlot: config.ABSlotB}
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			o.targetDisk, o.bootPartition = "/dev/sda", "/dev/sda1"
			if err := o.pointFirmwareToActiveSlot(context.Background()); err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{
				filepath.Join(esp, "EFI/BOOT/grub.cfg"):       tc.wantCfg,
				filepath.Join(esp, "EFI/ubuntu/grub.cfg"):     "distribution",
				filepath.Join(slot, grubMarkerPrefix+tc.want): "/dev/sda3\n",
			} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v; want %q", path, got, err, want)
				}
			}
			if written["/dev/sda3"] != tc.slotWritten || written["/dev/sda1"] != tc.espWritten {
				t.Errorf("mounted writable: %v", written)
			}
		})
	}
}
