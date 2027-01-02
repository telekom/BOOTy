//go:build linux && linux_e2e

package linux

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telekom/BOOTy/pkg/blockdev"
	"github.com/telekom/BOOTy/pkg/image"
)

// TestInspectImageESP reads the loaders from the FAT file system of an image.
// A deleted file leaves its name on the partition, which must not count.
func TestInspectImageESP(t *testing.T) {
	requireRoot(t)
	requireTool(t, "mkfs.vfat")
	loop := createLoopDeviceWithLayout(t, 64, "label: gpt\n1: size=32M, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name=EFI\n")
	esp, mnt := blockdev.PartitionDevicePath(loop, 1), t.TempDir()
	runCmd(t, "mkfs.vfat", esp)
	edit := func(f func(dir string) error) {
		t.Helper()
		runCmd(t, "mount", esp, mnt)
		err := f(filepath.Join(mnt, "EFI", "ubuntu"))
		runCmd(t, "umount", mnt)
		runCmd(t, "sync")
		if err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dev, err := os.Open(loop)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer dev.Close()
		_, _ = io.Copy(w, dev) // fails when the client has the partition
	}))
	t.Cleanup(srv.Close)
	shims := func() (names []string) {
		t.Helper()
		called := false
		err := image.InspectBootPartition(context.Background(), srv.URL+"/image.raw", func(dir string) (err error) {
			called = true
			names, err = filepath.Glob(filepath.Join(dir, "EFI", "ubuntu", "shim*.efi"))
			return errors.Join(err, writable(dir))
		})
		if err != nil || !called {
			t.Fatalf("inspect called %v, err = %v", called, err)
		}
		return names
	}

	edit(func(dir string) error {
		return errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "shimx64.efi"), []byte("shim"), 0o644))
	})
	if got := shims(); len(got) != 1 {
		t.Fatalf("shims = %v, want one", got)
	}
	edit(func(dir string) error {
		return os.Rename(filepath.Join(dir, "shimx64.efi"), filepath.Join(dir, "old.bin"))
	})
	if got := shims(); len(got) != 0 {
		t.Fatalf("shims = %v, want none", got)
	}
	if mounts, err := os.ReadFile("/proc/mounts"); err != nil || strings.Contains(string(mounts), "booty-ramdisk") {
		t.Fatalf("the copy is still in RAM (%v):\n%s", err, mounts)
	}
	requireDetached(t, "esp.img")
}

// requireDetached waits until no loop device has the file: the kernel detaches it
// when udev closes it.
func requireDetached(t *testing.T, file string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		loops := runCmd(t, "losetup", "--list", "--output", "BACK-FILE")
		if !strings.Contains(loops, file) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the copy is still attached:\n%s", loops)
		}
	}
}

// TestMountBootCopy mounts the copy of a separate /boot partition read-only and
// leaves no mount and no loop device, also when the mount fails.
func TestMountBootCopy(t *testing.T) {
	requireRoot(t)
	for _, fs := range []string{"ext2", "ext3", "ext4", "none"} {
		t.Run(fs, func(t *testing.T) {
			dir, mnt := t.TempDir(), t.TempDir()
			file := filepath.Join(dir, "boot-copy-"+fs+".img")
			if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Truncate(file, 16<<20)); err != nil {
				t.Fatal(err)
			}
			if fs != "none" {
				requireTool(t, "mkfs."+fs)
				runCmd(t, "mkfs."+fs, "-q", "-F", file)
				runCmd(t, "mount", "-o", "loop", file, mnt)
				err := os.WriteFile(filepath.Join(mnt, "vmlinuz"), []byte("kernel"), 0o600)
				runCmd(t, "umount", mnt)
				if err != nil {
					t.Fatal(err)
				}
			}
			unmount, err := image.MountBootCopy(t.Context(), file, mnt)
			if (err != nil) != (fs == "none") {
				t.Fatalf("err = %v", err)
			}
			if err == nil {
				got, readErr := os.ReadFile(filepath.Join(mnt, "vmlinuz"))
				writeErr := writable(mnt)
				unmount()
				if readErr != nil || string(got) != "kernel" || writeErr != nil {
					t.Fatalf("kernel = %q, %v; %v", got, readErr, writeErr)
				}
			}
			if left, err := os.ReadDir(mnt); err != nil || len(left) != 0 {
				t.Fatalf("still mounted: %v, %v", left, err)
			}
			requireDetached(t, filepath.Base(file))
		})
	}
}

// writable returns an error when dir can be changed.
func writable(dir string) error {
	if f, err := os.Create(filepath.Join(dir, "x")); err == nil {
		_ = f.Close()
		return errors.New("the copy is mounted writable")
	}
	return nil
}
