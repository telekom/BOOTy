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
	// The kernel detaches the loop device when udev closes it.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		loops := runCmd(t, "losetup", "--list", "--output", "BACK-FILE")
		if !strings.Contains(loops, "esp.img") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the copy is still attached:\n%s", loops)
		}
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
