//go:build linux

package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/image"
)

func TestMergeSeparateBoot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preserve bool
		link     bool // /boot of the root is a link
		noGRUB   bool // the image has no update-grub
		readErr  error
		wantCode string
		wantErr  bool
	}{
		{name: "upgrade", preserve: true},
		{name: "installation"},
		{name: "changed image", preserve: true, readErr: errors.New("the image changed"), wantErr: true},
		{name: "changed image, installation", readErr: errors.New("the image changed"), wantErr: true},
		{name: "no space", preserve: true, readErr: unix.ENOSPC, wantErr: true, wantCode: "BOOTY-IMG-011"},
		{name: "link", preserve: true, link: true, wantErr: true, wantCode: "BOOTY-IMG-010"},
		{name: "no update-grub", preserve: true, noGRUB: true, wantErr: true, wantCode: "BOOTY-IMG-010"},
		{name: "no update-grub, installation", noGRUB: true, wantErr: true, wantCode: "BOOTY-IMG-010"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := t.TempDir(), t.TempDir()
			if tc.link {
				if err := os.Symlink("usr", filepath.Join(root, "boot")); err != nil {
					t.Fatal(err)
				}
			} else {
				mustMkdir(t, filepath.Join(root, "boot/old"), 0o755)
				writeFile(t, filepath.Join(root, "boot/old/hidden"), "x")
			}
			if !tc.noGRUB {
				writeFixture(t, filepath.Join(root, "usr/sbin/update-grub"), "#!/bin/sh\n", 0o755)
			}
			mustMkdir(t, filepath.Join(source, "grub"), 0o755)
			mustMkdir(t, filepath.Join(source, "lost+found"), 0o700)
			writeFile(t, filepath.Join(source, "vmlinuz-1"), "kernel")
			if err := os.Symlink("vmlinuz-1", filepath.Join(source, "vmlinuz")); err != nil {
				t.Fatal(err)
			}
			oldRead, oldMount := readImageBoot, mountBootCopy
			t.Cleanup(func() { readImageBoot, mountBootCopy = oldRead, oldMount })
			readImageBoot = func(_ context.Context, _ string, _ image.BootImage, path string) error {
				if tc.noGRUB {
					t.Error("the image is read again without update-grub")
				}
				writeFile(t, path, "copy")
				return tc.readErr
			}
			mountBootCopy = func(_ context.Context, _, dir string) (func(), error) {
				if err := os.Remove(dir); err != nil {
					return nil, err
				}
				return func() { _ = os.Rename(dir, source) }, os.Rename(source, dir)
			}
			cmd := &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{}}
			fakeMounts(t, map[string]string{"/dev/sda3": root})
			o := newSlotUUIDOrchestrator(t, abSecureBootConfig(tc.preserve), cmd)

			err := o.mergeSeparateBoot(t.Context(), "https://images.local/node.raw", image.BootImage{Size: 1})
			if (err != nil) != tc.wantErr || tc.wantCode != "" && (codeFor("stream-image", err) != tc.wantCode || !isPermanent(err)) {
				t.Fatalf("err = %v", err)
			}
			if (len(cmd.wiped) != 0) != (tc.wantErr && tc.preserve) {
				t.Fatalf("cleared %q", cmd.wiped)
			}
			if left, _ := filepath.Glob(filepath.Join(root, ".booty-boot-*")); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if tc.wantErr {
				return
			}
			if got, err := os.ReadFile(filepath.Join(root, "boot/vmlinuz")); err != nil || string(got) != "kernel" {
				t.Fatalf("kernel = %q, %v", got, err)
			}
			for _, gone := range []string{"old", "lost+found"} {
				if _, err := os.Lstat(filepath.Join(root, "boot", gone)); !os.IsNotExist(err) {
					t.Errorf("%s: %v", gone, err)
				}
			}
		})
	}

	// An image without the partition needs no second read and no mount.
	o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), &slotUUIDCommander{mockCommander: newMockCommander()})
	if err := o.mergeSeparateBoot(t.Context(), "https://images.local/node.raw", image.BootImage{}); err != nil {
		t.Fatal(err)
	}
}
