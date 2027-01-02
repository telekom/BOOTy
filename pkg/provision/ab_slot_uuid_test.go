//go:build linux

package provision

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
	"github.com/telekom/BOOTy/pkg/executil"
)

// slotUUIDCommander is a disk tool set for two ext4 slots.
type slotUUIDCommander struct {
	*mockCommander
	uuids   map[string]string
	changes int
	fsType  string           // default: ext4
	fail    map[string]error // by tool, or by blkid device
	wiped   []string

	onTune2fs func()
}

func (c *slotUUIDCommander) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	device := args[len(args)-1]
	if name == "tune2fs" && c.onTune2fs != nil {
		c.onTune2fs()
	}
	if err := c.fail[name]; err != nil {
		return []byte(name + ": refused"), err
	}
	switch {
	case name == "blkid" && c.fail[device] != nil:
		return nil, c.fail[device]
	case name == "blkid" && slices.Contains(args, "TYPE"):
		return []byte(cmp.Or(c.fsType, "ext4") + "\n"), nil
	case name == "wipefs":
		c.wiped = append(c.wiped, device)
		c.uuids[device] = ""
		return nil, nil
	case name == "blkid":
		return []byte(c.uuids[device] + "\n"), nil
	case name == "tune2fs":
		c.changes++
		c.uuids[device] = args[1]
		return nil, nil
	}
	return c.mockCommander.Run(ctx, name, args...)
}

func newSlotUUIDOrchestrator(t *testing.T, cfg *config.MachineConfig, cmd *slotUUIDCommander) *Orchestrator {
	t.Helper()
	o := newTestOrchestrator(t, cfg, &mockProvider{})
	o.disk = disk.NewManager(cmd)
	o.targetDisk, o.rootPartition = "/dev/sda", "/dev/sda3"
	return o
}

// exitError returns the error of a tool that ended with code.
func exitError(t *testing.T, code string) error {
	t.Helper()
	err := exec.CommandContext(context.Background(), "sh", "-c", "exit "+code).Run()
	if err == nil {
		t.Fatal("no exit error")
	}
	return err
}

func TestABSlotUUID(t *testing.T) {
	const image = "9a3e62be-0000-4000-8000-000000000001"
	derived := abSlotUUID(image)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(derived) {
		t.Fatalf("abSlotUUID = %q", derived)
	}
	for _, tc := range []struct {
		name, target, active, want string
		changes                    int
		preserve                   bool
	}{
		{name: "equal", target: image, active: image, want: derived, changes: 1, preserve: true},
		{name: "changed before a resume", target: derived, active: image, want: derived, preserve: true},
		{name: "different", target: image, active: derived, want: image, preserve: true},
		{name: "installation", target: image, active: image, want: image},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{"/dev/sda2": tc.active, "/dev/sda3": tc.target}}
			cfg := &config.MachineConfig{}
			cfg.Provision.Image.Mode = config.ImageModeAB
			cfg.Provision.AB = config.ABConfig{PreserveExisting: tc.preserve, ActiveSlot: config.ABSlotA}
			o := newSlotUUIDOrchestrator(t, cfg, cmd)
			grubCfg := filepath.Join(o.config.rootDir, "boot/grub/grub.cfg")
			mustMkdir(t, filepath.Dir(grubCfg), 0o755)
			writeFile(t, grubCfg, "search --fs-uuid "+image+"\nlinux root=UUID="+image+"\n")

			uuid, err := o.activeSlotUUID(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := o.separateABSlotUUID(context.Background(), uuid); err != nil {
				t.Fatal(err)
			}
			if err := o.replaceABSlotUUID(context.Background()); err != nil {
				t.Fatal(err)
			}
			if cmd.changes != tc.changes || cmd.uuids["/dev/sda3"] != tc.want || cmd.uuids["/dev/sda2"] != tc.active {
				t.Fatalf("UUIDs = %v after %d changes, want %s for the target slot", cmd.uuids, cmd.changes, tc.want)
			}
			if got, err := os.ReadFile(grubCfg); err != nil || string(got) != "search --fs-uuid "+tc.want+"\nlinux root=UUID="+tc.want+"\n" {
				t.Fatalf("grub.cfg = %q, %v", got, err)
			}
		})
	}
}

// With the UUID of the active slot, the target slot could take over the
// firmware boot of the active slot. So a failed update must clear it.
func TestABSlotUUIDFailureClearsTarget(t *testing.T) {
	const image = "9a3e62be-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name      string
		cmd       slotUUIDCommander
		permanent bool
	}{
		{name: "tune2fs refuses", cmd: slotUUIDCommander{fail: map[string]error{"tune2fs": exitError(t, "1")}}, permanent: true},
		{name: "no tune2fs", cmd: slotUUIDCommander{fail: map[string]error{"tune2fs": executil.ErrNotFound}}, permanent: true},
		{name: "xfs", cmd: slotUUIDCommander{fsType: "xfs"}, permanent: true},
		{name: "btrfs", cmd: slotUUIDCommander{fsType: "btrfs"}, permanent: true},
		{name: "e2fsck fails", cmd: slotUUIDCommander{fail: map[string]error{"e2fsck": exitError(t, "8")}}},
		{name: "blkid fails for the target slot", cmd: slotUUIDCommander{fail: map[string]error{"/dev/sda3": exitError(t, "4")}}},
		{name: "canceled", cmd: slotUUIDCommander{fail: map[string]error{"tune2fs": context.Canceled}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &tc.cmd
			cmd.mockCommander, cmd.uuids = newMockCommander(), map[string]string{"/dev/sda2": image, "/dev/sda3": image}
			o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), cmd)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if errors.Is(cmd.fail["tune2fs"], context.Canceled) {
				cmd.onTune2fs = cancel
			}
			err := o.separateABSlotUUID(ctx, image)
			if err == nil || isPermanent(err) != tc.permanent {
				t.Fatalf("err = %v, permanent %v; want permanent %v", err, isPermanent(err), tc.permanent)
			}
			if code := codeFor("stream-image", err); (code == "BOOTY-IMG-009") != tc.permanent {
				t.Fatalf("code = %s", code)
			}
			if !slices.Equal(cmd.wiped, []string{"/dev/sda3"}) {
				t.Fatalf("wiped %q, want only the target slot", cmd.wiped)
			}
		})
	}
}

func TestABSlotUUIDWithoutUUID(t *testing.T) {
	dir := t.TempDir()
	squashfs := filepath.Join(dir, "sda3")
	writeFile(t, squashfs, "hsqs")
	// blkid ends with code 2 and no text also when it cannot read.
	for dev, wantErr := range map[string]bool{squashfs: false, dir: true, filepath.Join(dir, "missing"): true} {
		cmd := &slotUUIDCommander{mockCommander: newMockCommander(), fail: map[string]error{dev: exitError(t, "2")}, uuids: map[string]string{}}
		o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), cmd)
		o.rootPartition = dev
		err := o.separateABSlotUUID(context.Background(), "9a3e62be-0000-4000-8000-000000000001")
		if (err != nil) != wantErr || (len(cmd.wiped) != 0) != wantErr {
			t.Fatalf("%s: err = %v, wiped %q", dev, err, cmd.wiped)
		}
	}
}

// The link counts from the real directory: /boot/grub is a symlink too.
func TestTargetFileInLinkedDirectory(t *testing.T) {
	c := newTestConfigurator(t, newMockCommander())
	mustMkdir(t, filepath.Join(c.rootDir, "boot"), 0o755)
	mustMkdir(t, filepath.Join(c.rootDir, "usr/lib/grub"), 0o755)
	writeFile(t, filepath.Join(c.rootDir, "usr/lib/image.cfg"), "right")
	writeFile(t, filepath.Join(c.rootDir, "boot/image.cfg"), "wrong")
	if err := errors.Join(os.Symlink("../usr/lib/grub", filepath.Join(c.rootDir, "boot/grub")),
		os.Symlink("../image.cfg", filepath.Join(c.rootDir, "usr/lib/grub/grub.cfg"))); err != nil {
		t.Fatal(err)
	}
	path, _, err := c.targetFile("/boot/grub/grub.cfg")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "right" {
		t.Fatalf("%s = %q, %v", path, got, err)
	}
}

// An active slot that blkid cannot read stops the upgrade before the target
// slot is erased.
func TestABActiveSlotUUIDIsReadBeforeTheErase(t *testing.T) {
	withProcCmdline(t, "")
	dir, esp, active := t.TempDir(), t.TempDir(), t.TempDir()
	device := filepath.Join(dir, "sda")
	writeFile(t, device+"2", "")
	mustMkdir(t, filepath.Join(active, "etc/booty"), 0o755)
	writeFile(t, filepath.Join(active, "etc/booty/ab-slot.env"), "BOOTY_AB_BOOTED_SLOT=a\n")
	// The layout check unmounts with the disk manager, so each mount gets a link.
	oldMount := mountReadOnlyPart
	mountReadOnlyPart = func(_ context.Context, _ *disk.Manager, dev, mountpoint string) error {
		src := map[string]string{device + "1": esp, device + "2": active}[dev]
		return errors.Join(os.Remove(mountpoint), os.Symlink(src, mountpoint))
	}
	oldUnmount := unmountPart
	unmountPart = func(*disk.Manager, string) error { return nil }
	t.Cleanup(func() { mountReadOnlyPart, unmountPart = oldMount, oldUnmount })

	cmd := &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{}, fail: map[string]error{device + "2": exitError(t, "8")}}
	cmd.setResult("sfdisk --json", sfdiskJSON(t, []disk.Partition{
		{Node: device + "1", Type: disk.EFISystemPartitionGUID, Name: "BOOTY-EFI"},
		{Node: device + "2", Type: disk.LinuxFilesystemGUID, Name: "BOOTY-ROOT-A"},
		{Node: device + "3", Type: disk.LinuxFilesystemGUID, Name: "BOOTY-ROOT-B"},
		{Node: device + "4", Type: disk.LinuxFilesystemGUID, Name: "BOOTY-STATE"},
	}), nil)
	o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), cmd)
	o.targetDisk = device
	err := o.streamABImage(context.Background(), "https://image.example/os.raw", nil)
	if err == nil || !strings.Contains(err.Error(), "blkid "+device+"2") || len(cmd.wiped) != 0 {
		t.Fatalf("err = %v, wiped %q", err, cmd.wiped)
	}

	// So does a target slot that is too small for the /boot of the image, whatever
	// size is configured.
	writeFile(t, device+"3", strings.Repeat("x", 1000))
	o.bootMergeSpace = 1001
	err = o.streamABImage(context.Background(), "https://image.example/os.raw", nil)
	if codeFor("stream-image", err) != "BOOTY-IMG-011" || !isPermanent(err) || len(cmd.wiped) != 0 {
		t.Fatalf("err = %v, wiped %q", err, cmd.wiped)
	}
	o.bootMergeSpace = 1000
	if err := o.checkTargetSlotSpace(); err != nil {
		t.Fatal(err)
	}
}

// What is on the ESP starts the active slot. No upgrade may write the menu
// of the new slot there, whatever the UUIDs are.
func TestUpgradeRefusesGRUBConfigOutsideSlot(t *testing.T) {
	old := sameMount
	shared := false
	sameMount = func(a, _ string) (bool, error) {
		path, err := filepath.EvalSymlinks(a)
		return !shared && !strings.Contains(path+"/", "/boot/efi/"), err
	}
	t.Cleanup(func() { sameMount = old })
	for _, tc := range []struct {
		name, link, to string // link below /boot
		wantErr        bool
		shared         bool // /boot is a data partition
	}{
		{name: "no link"},
		{name: "data partition at /boot", wantErr: true, shared: true},
		{name: "link in the slot", link: "grub/grub.cfg", to: "../slot.cfg"},
		{name: "file on the ESP", link: "grub/grub.cfg", to: "../efi/EFI/ubuntu/grub.cfg", wantErr: true},
		{name: "missing file on the ESP", link: "grub/grub.cfg", to: "../efi/new.cfg", wantErr: true},
		{name: "file on the ESP through a linked directory", link: "grub/grub.cfg", to: "../bridge/../grub/menu.cfg", wantErr: true},
		{name: "directory on the ESP", link: "grub", to: "efi/EFI", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared = tc.shared
			o, cmd := newTestOrchestratorWithCommander(t, abSecureBootConfig(true), &mockProvider{})
			o.targetDisk, o.rootPartition = "/dev/sda", "/dev/sda3"
			boot := filepath.Join(o.config.rootDir, "boot")
			mustMkdir(t, filepath.Join(boot, "efi/EFI/ubuntu"), 0o755)
			writeFile(t, filepath.Join(boot, "efi/EFI/ubuntu/grub.cfg"), "distribution\n")
			writeFile(t, filepath.Join(boot, "slot.cfg"), "menu\n")
			if err := os.Symlink("efi/EFI/ubuntu", filepath.Join(boot, "bridge")); err != nil {
				t.Fatal(err)
			}
			mustMkdir(t, filepath.Join(boot, "efi/EFI/grub"), 0o755)
			writeFile(t, filepath.Join(boot, "efi/EFI/grub/menu.cfg"), "menu\n")
			if tc.link != "" {
				mustMkdir(t, filepath.Dir(filepath.Join(boot, tc.link)), 0o755)
				if err := os.Symlink(tc.to, filepath.Join(boot, tc.link)); err != nil {
					t.Fatal(err)
				}
				if tc.link != "grub" { // what a lexical ".." would find
					writeFile(t, filepath.Join(boot, "grub/menu.cfg"), "menu\n")
				}
			}
			err := o.configureGRUB(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.shared && !strings.Contains(err.Error(), "dataPartitions mountpoint") {
				t.Fatalf("err = %v does not name the data partition", err)
			}
			if hasCommandName(cmd.calls, "chroot") == tc.wantErr {
				t.Fatalf("calls = %v, want update-grub: %v", cmd.calls, !tc.wantErr)
			}
		})
	}
}

// The second comparison must not take a blkid error for "no UUID": the
// grub.cfg of the image would keep the UUID of the active slot.
func TestReplaceABSlotUUID(t *testing.T) {
	const image = "9a3e62be-0000-4000-8000-000000000001"
	derived := abSlotUUID(image)
	for _, tc := range []struct {
		name, link, file string // grub.cfg links to link, which is file below the root
		fail             error
		wantErr          bool
	}{
		{name: "relative link", link: "image.cfg", file: "boot/grub/image.cfg"},
		{name: "absolute link", link: "/boot/grub2/grub.cfg", file: "boot/grub2/grub.cfg"},
		{name: "broken link", link: "missing.cfg", file: "boot/grub/image.cfg", wantErr: true},
		{name: "link loop", link: "grub.cfg", file: "boot/grub/image.cfg", wantErr: true},
		{name: "blkid fails", link: "image.cfg", file: "boot/grub/image.cfg", fail: exitError(t, "4"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{"/dev/sda2": image, "/dev/sda3": derived}}
			if tc.fail != nil {
				cmd.fail = map[string]error{"/dev/sda3": tc.fail}
			}
			o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), cmd)
			root := o.config.rootDir
			mustMkdir(t, filepath.Join(root, "boot/grub"), 0o755)
			mustMkdir(t, filepath.Dir(filepath.Join(root, tc.file)), 0o755)
			writeFile(t, filepath.Join(root, tc.file), "search --fs-uuid "+image+"\n")
			if err := os.Symlink(tc.link, filepath.Join(root, "boot/grub/grub.cfg")); err != nil {
				t.Fatal(err)
			}
			if err := o.replaceABSlotUUID(context.Background()); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			got, err := os.ReadFile(filepath.Join(root, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantErr && !strings.Contains(string(got), derived) {
				t.Fatalf("%s = %q, want the UUID of the target slot", tc.file, got)
			}
			if info, err := os.Lstat(filepath.Join(root, "boot/grub/grub.cfg")); err != nil || info.Mode().IsRegular() {
				t.Fatalf("grub.cfg is no link any more (%v)", err)
			}
			if tc.wantErr {
				return
			}
			before, err1 := os.Stat(filepath.Join(root, tc.file))
			err2 := o.replaceABSlotUUID(context.Background())
			after, err3 := os.Stat(filepath.Join(root, tc.file))
			if err := errors.Join(err1, err2, err3); err != nil || !os.SameFile(before, after) {
				t.Fatalf("a second run without a change wrote the file again (%v)", err)
			}
		})
	}
}
