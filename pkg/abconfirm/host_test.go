//go:build linux

package abconfirm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/abslot"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckLoader(t *testing.T) {
	good := abslot.GRUBConfig("aa")
	arch, otherArch := "x64.efi", "aa64.efi"
	if runtime.GOARCH == "arm64" {
		arch, otherArch = otherArch, arch
	}
	signed := func(vendorCfg string) func(esp, root string) error {
		return func(esp, _ string) error {
			return errors.Join(os.WriteFile(filepath.Join(esp, "EFI/BOOT/grub"+arch), nil, 0o600),
				os.WriteFile(filepath.Join(esp, "EFI/ubuntu/shim"+arch), nil, 0o600),
				os.WriteFile(filepath.Join(esp, "EFI/ubuntu/grub"+arch), nil, 0o600),
				os.WriteFile(filepath.Join(esp, "EFI/ubuntu/grub.cfg"), []byte(vendorCfg), 0o600))
		}
	}
	for _, tc := range []struct {
		name   string
		change func(esp, root string) error
		want   string // selected slot, "" for ErrLoader
	}{
		{"good", func(string, string) error { return nil }, "a"},
		{"distribution file, unsigned loader", func(esp, _ string) error {
			return os.WriteFile(filepath.Join(esp, "EFI/ubuntu/grub.cfg"), []byte("x"), 0o600)
		}, "a"},
		// grub-install on a host with the unsigned loader: the firmware then
		// starts the GRUB of the distribution, which reads the other file.
		{"distribution loader and file, unsigned loader", func(esp, root string) error {
			return errors.Join(signed("search.fs_uuid 9a3e62be-0000-4000-8000-00000000000a root hd0,gpt2\n")(esp, root),
				os.Remove(filepath.Join(esp, "EFI/BOOT/grub"+arch)))
		}, ""},
		{"distribution loader, unsigned loader", func(esp, root string) error {
			return errors.Join(signed(good)(esp, root), os.Remove(filepath.Join(esp, "EFI/BOOT/grub"+arch)))
		}, "a"},
		{"signed loader", signed(good), "a"},
		{"distribution file, signed loader", signed("x"), ""},
		{"second vendor that is not used", func(esp, root string) error {
			dir := filepath.Join(esp, "EFI/debian")
			return errors.Join(signed(good)(esp, root), os.Mkdir(dir, 0o755),
				os.WriteFile(filepath.Join(dir, "shim"+arch), nil, 0o600),
				os.WriteFile(filepath.Join(dir, "grub"+arch), nil, 0o600),
				os.WriteFile(filepath.Join(dir, "grub.cfg"), []byte("x"), 0o600))
		}, "a"},
		{"first vendor is for another architecture", func(esp, root string) error {
			ubuntu, debian := filepath.Join(esp, "EFI/ubuntu"), filepath.Join(esp, "EFI/debian")
			return errors.Join(signed(good)(esp, root), os.Rename(ubuntu, debian), os.Mkdir(ubuntu, 0o755),
				os.WriteFile(filepath.Join(ubuntu, "shim"+otherArch), nil, 0o600),
				os.WriteFile(filepath.Join(ubuntu, "grub"+otherArch), nil, 0o600))
		}, "a"},
		{"no vendor file, signed loader", func(esp, root string) error {
			return errors.Join(signed(good)(esp, root), os.Remove(filepath.Join(esp, "EFI/ubuntu/grub.cfg")))
		}, ""},
		{"no vendor loader, signed loader", func(esp, root string) error {
			return errors.Join(signed(good)(esp, root), os.Remove(filepath.Join(esp, "EFI/ubuntu/grub"+arch)))
		}, ""},
		{"replaced grub.cfg", func(esp, _ string) error {
			return os.WriteFile(filepath.Join(esp, "EFI/BOOT/grub.cfg"), []byte(good+"#"), 0o600)
		}, ""},
		{"no grub.cfg", func(esp, _ string) error { return os.Remove(filepath.Join(esp, "EFI/BOOT/grub.cfg")) }, ""},
		{"damaged environment file", func(esp, _ string) error { return os.Truncate(filepath.Join(esp, abslot.EnvFile("aa")), 0) }, ""},
		{"marker is a directory", func(_, root string) error {
			marker := filepath.Join(root, abslot.Marker("aa", "b"))
			return errors.Join(os.Remove(marker), os.Mkdir(marker, 0o755))
		}, ""},
		{"no marker", func(_, root string) error { return os.Remove(filepath.Join(root, abslot.Marker("aa", "b"))) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			esp, root := t.TempDir(), t.TempDir()
			write(t, filepath.Join(esp, "EFI/BOOT/grub.cfg"), good)
			write(t, filepath.Join(esp, "EFI/ubuntu/grub.cfg"), good)
			write(t, filepath.Join(root, abslot.Marker("aa", "b")), "")
			if err := abslot.WriteSelection(esp, "aa", abslot.Selection{Slot: "a"}); err != nil {
				t.Fatal(err)
			}
			if err := tc.change(esp, root); err != nil {
				t.Fatal(err)
			}
			id, sel, err := checkLoader(esp, root, "b")
			if err == nil && sel.Slot != tc.want || errors.Is(err, ErrLoader) != (tc.want == "") || (err == nil && id != "aa") {
				t.Fatalf("id %q, selection %+v, err %v", id, sel, err)
			}
		})
	}
}

// GRUB starts the selected slot when it cannot clear booty_try. The other slot
// must then not start at a later boot of a host that reported "confirmed".
func TestCheckSelected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sel      abslot.Selection
		selected bool
		left     abslot.Selection
	}{
		{"selected", abslot.Selection{Slot: "b"}, true, abslot.Selection{Slot: "b"}},
		{"trial of the other slot left", abslot.Selection{Slot: "b", Try: "a"}, true, abslot.Selection{Slot: "b"}},
		{"on trial", abslot.Selection{Slot: "a"}, false, abslot.Selection{Slot: "a"}},
		{"on trial, value left", abslot.Selection{Slot: "a", Try: "b"}, false, abslot.Selection{Slot: "a", Try: "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			esp, root := t.TempDir(), t.TempDir()
			write(t, filepath.Join(esp, "EFI/BOOT/grub.cfg"), abslot.GRUBConfig("aa"))
			write(t, filepath.Join(root, abslot.Marker("aa", "b")), "")
			if err := abslot.WriteSelection(esp, "aa", tc.sel); err != nil {
				t.Fatal(err)
			}
			id, selected, err := checkSelected(esp, root, "b")
			if err != nil || id != "aa" || selected != tc.selected {
				t.Fatalf("id %q, selected %v, err %v", id, selected, err)
			}
			if left, err := abslot.ReadSelection(esp, "aa"); err != nil || left != tc.left {
				t.Fatalf("selection %+v, want %+v, err %v", left, tc.left, err)
			}
		})
	}
}

// A loaded kexec kernel or /run/nextroot must not replace the firmware boot.
func TestRebootCommand(t *testing.T) {
	env := rebootCommand(t.Context()).Env
	for _, want := range []string{"SYSTEMCTL_SKIP_AUTO_KEXEC=1", "SYSTEMCTL_SKIP_AUTO_SOFT_REBOOT=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %q", want, env)
		}
	}
}

func TestRecordReboot(t *testing.T) {
	path := filepath.Join(t.TempDir(), rebootRecord)
	slot := Slot{Name: "b", UpgradeID: "u1"}
	if err := recordReboot(path, slot); err != nil {
		t.Fatal(err)
	}
	if err := recordReboot(path, slot); !errors.Is(err, ErrRebooted) {
		t.Fatalf("second reboot: %v", err)
	}
	slot.UpgradeID = "u2"
	if err := recordReboot(path, slot); err != nil {
		t.Fatalf("next upgrade: %v", err)
	}
}

// The second disk has an old installation with the same labels.
func TestDiskPartitions(t *testing.T) {
	sys := t.TempDir()
	for i, disk := range []string{"sda", "sdb"} {
		for n, label := range []string{"BOOTY-EFI", "BOOTY-ROOT-A", "BOOTY-ROOT-B"} {
			name := fmt.Sprintf("%s%d", disk, n+1)
			dir := filepath.Join(sys, "devices", disk, name)
			write(t, filepath.Join(dir, "partition"), "1\n")
			write(t, filepath.Join(dir, "uevent"), fmt.Sprintf("MAJOR=8\nMINOR=%d\nDEVNAME=%s\nPARTNAME=%s\n", i*16+n+1, name, label))
			link := filepath.Join(sys, "dev/block", fmt.Sprintf("8:%d", i*16+n+1))
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}
		}
	}
	own, parts, err := diskPartitions(sys, unix.Mkdev(8, 19))
	if err != nil || own != "BOOTY-ROOT-B" || parts["BOOTY-EFI"].name != "sdb1" {
		t.Fatalf("own %q, parts %v, err %v", own, parts, err)
	}
	if _, _, err := diskPartitions(sys, unix.Mkdev(7, 0)); err == nil {
		t.Fatal("found a device that does not exist")
	}
	write(t, filepath.Join(sys, "devices/sdb/sdb1/uevent"), "MAJOR=8\nMINOR=17\nDEVNAME=sdb1\nPARTNAME=BOOTY-ROOT-A\n")
	if _, _, err := diskPartitions(sys, unix.Mkdev(8, 19)); err == nil {
		t.Fatal("accepted two partitions with one label")
	}
}

func TestUpgradeID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ab-slot.env")
	write(t, path, "BOOTY_AB_CONFIRM=node-ready\nBOOTY_AB_UPGRADE_ID=2027-01=x\n")
	if got, err := upgradeID(path); err != nil || got != "2027-01=x" {
		t.Fatalf("%q, %v", got, err)
	}
}
