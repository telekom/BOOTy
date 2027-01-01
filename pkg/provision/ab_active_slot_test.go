//go:build linux

package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
)

// fakeMounts mounts the directories of devices: a mount moves the directory
// to the mountpoint, an unmount back. It records the writable mounts.
func fakeMounts(t *testing.T, devices map[string]string) map[string]bool {
	t.Helper()
	written, mounted := map[string]bool{}, map[string]string{}
	mount := func(writable bool) func(context.Context, *disk.Manager, string, string) error {
		return func(_ context.Context, _ *disk.Manager, device, dir string) error {
			if devices[device] == "" {
				t.Errorf("unexpected mount of %s", device)
			}
			written[device] = written[device] || writable
			if err := os.Remove(dir); err != nil {
				return err
			}
			mounted[dir] = devices[device]
			return os.Rename(mounted[dir], dir)
		}
	}
	oldRO, oldRW, oldUnmount := mountReadOnlyPart, mountWritablePart, unmountPart
	mountReadOnlyPart, mountWritablePart = mount(false), mount(true)
	unmountPart = func(_ *disk.Manager, dir string) error { return os.Rename(dir, mounted[dir]) }
	t.Cleanup(func() { mountReadOnlyPart, mountWritablePart, unmountPart = oldRO, oldRW, oldUnmount })
	return written
}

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
		{name: "incomplete marker path", marker: "bb", cfg: complete[:strings.Index(complete, "grub-target-")], want: "bb", wantCfg: grubHandoffConfig(grubMarkerPrefix + "bb"), espWritten: true},
		{name: "incomplete command", marker: "bb", cfg: complete[:12], want: "bb", wantCfg: grubHandoffConfig(grubMarkerPrefix + "bb"), espWritten: true},
		{name: "incomplete trial", marker: "bb", cfg: abTrialConfig("", "")[:60], want: "bb", wantCfg: grubHandoffConfig(grubMarkerPrefix + "bb"), espWritten: true},
		{name: "empty", cfg: "", want: "cc", wantCfg: grubHandoffConfig(grubMarkerPrefix + "cc"), slotWritten: true, espWritten: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			esp, slot := t.TempDir(), t.TempDir()
			mustMkdir(t, filepath.Join(esp, "EFI/BOOT"), 0o755)
			mustMkdir(t, filepath.Join(esp, "EFI/ubuntu"), 0o755)
			mustMkdir(t, filepath.Join(slot, "etc/booty"), 0o755)
			writeFile(t, filepath.Join(esp, "EFI/BOOT/grub.cfg"), tc.cfg)
			writeFile(t, filepath.Join(esp, "EFI/ubuntu/grub.cfg"), "distribution")
			if tc.marker != "" {
				writeFile(t, filepath.Join(slot, grubMarkerPrefix+tc.marker), "/dev/sda3\n")
			}
			written := fakeMounts(t, map[string]string{"/dev/sda1": esp, "/dev/sda3": slot})
			oldID := newEFIFallbackHandoffID
			newEFIFallbackHandoffID = func() (string, error) { return "cc", nil }
			t.Cleanup(func() { newEFIFallbackHandoffID = oldID })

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

// GRUB cannot open a dangling symlink or a directory as marker.
func TestActiveSlotMarkerMustBeAFile(t *testing.T) {
	complete := grubHandoffConfig(grubMarkerPrefix + "aa")
	for _, tc := range []struct {
		name, cfg string
		entry     func(path string) error
		wantErr   bool
	}{
		{name: "named symlink", cfg: complete, entry: func(path string) error { return os.Symlink("gone", path) }},
		{name: "named directory", cfg: complete, entry: func(path string) error { return os.Mkdir(path, 0o755) }, wantErr: true},
		{name: "symlink in the slot, empty grub.cfg", entry: func(path string) error { return os.Symlink("gone", path) }},
		{name: "directory in the slot, empty grub.cfg", entry: func(path string) error { return os.Mkdir(path, 0o755) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			esp, slot := t.TempDir(), t.TempDir()
			mustMkdir(t, filepath.Join(esp, "EFI/BOOT"), 0o755)
			mustMkdir(t, filepath.Join(slot, "etc/booty"), 0o755)
			grubCfg := filepath.Join(esp, "EFI/BOOT/grub.cfg")
			writeFile(t, grubCfg, tc.cfg)
			if err := tc.entry(filepath.Join(slot, grubMarkerPrefix+"aa")); err != nil {
				t.Fatal(err)
			}
			fakeMounts(t, map[string]string{"/dev/sda1": esp, "/dev/sda3": slot})
			cfg := &config.MachineConfig{}
			cfg.Provision.AB = config.ABConfig{PreserveExisting: true, ActiveSlot: config.ABSlotB}
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			o.targetDisk, o.bootPartition = "/dev/sda", "/dev/sda1"
			err := o.pointFirmwareToActiveSlot(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			text, err := os.ReadFile(grubCfg)
			if err != nil {
				t.Fatal(err)
			}
			marker := grubMarkerPath.FindString(string(text))
			if info, err := os.Lstat(filepath.Join(slot, marker)); marker == "" || err != nil || !info.Mode().IsRegular() {
				t.Fatalf("the ESP names %q, which is no file in the active slot (%v)", marker, err)
			}
		})
	}
}
