//go:build linux

package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/abslot"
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

// abHost is the disk of an installed A/B host.
type abHost struct {
	esp, a, b  string
	unreadable string // device with an error at the mount
	empty      string // device without a file system
	confirm    string
	uuid       string // of slot b
}

func newABHost(t *testing.T, grubCfg string) abHost {
	t.Helper()
	h := abHost{esp: t.TempDir(), a: t.TempDir(), b: t.TempDir()}
	for _, dir := range []string{h.esp + "/EFI/BOOT", h.esp + "/EFI/ubuntu", h.a + "/etc/booty", h.b + "/etc/booty"} {
		mustMkdir(t, dir, 0o755)
	}
	writeFile(t, filepath.Join(h.esp, "EFI/BOOT/grub.cfg"), grubCfg)
	writeFile(t, filepath.Join(h.esp, "EFI/ubuntu/grub.cfg"), "distribution")
	return h
}

// pointFirmware runs pointFirmwareToActiveSlot with active slot b.
func (h abHost) pointFirmware(t *testing.T) (o *Orchestrator, written map[string]bool, err error) {
	t.Helper()
	written = fakeMounts(t, map[string]string{"/dev/sda1": h.esp, "/dev/sda2": h.a, "/dev/sda3": h.b})
	mountRO := mountReadOnlyPart
	mountReadOnlyPart = func(ctx context.Context, mgr *disk.Manager, device, dir string) error {
		if device == h.unreadable || device == h.empty {
			return errors.New("bad superblock")
		}
		return mountRO(ctx, mgr, device, dir)
	}
	oldID := newEFIFallbackHandoffID
	newEFIFallbackHandoffID = func() (string, error) { return "cc", nil }
	t.Cleanup(func() { newEFIFallbackHandoffID = oldID })
	cfg := &config.MachineConfig{}
	cfg.Provision.AB = config.ABConfig{PreserveExisting: true, ActiveSlot: config.ABSlotB, Confirm: h.confirm}
	cfg.Provision.Image.Mode = config.ImageModeAB
	o = newSlotUUIDOrchestrator(t, cfg, &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{"/dev/sda3": h.uuid}, fail: map[string]error{h.empty: exitError(t, "2")}})
	oldReadable := checkReadable
	checkReadable = func(string) error { return nil }
	t.Cleanup(func() { checkReadable = oldReadable })
	o.bootPartition = "/dev/sda1"
	return o, written, o.pointFirmwareToActiveSlot(context.Background())
}

func TestPointFirmwareToActiveSlot(t *testing.T) {
	old := abslot.HandoffConfig(abslot.MarkerPrefix + "ee")
	current := abslot.GRUBConfig("aa")
	for _, tc := range []struct {
		name      string
		cfg       string
		selection string // slot in the environment file of installation aa
		marker    bool   // slot b has its marker
		id        string
		slotWrite bool
		espWrite  bool
	}{
		{name: "nothing to do", cfg: current, selection: "b", marker: true, id: "aa"},
		{name: "marker missing", cfg: current, selection: "b", id: "aa", slotWrite: true},
		{name: "other slot selected, without AB_CONFIRM", cfg: current, selection: "a", marker: true, id: "aa", espWrite: true},
		{name: "damaged environment file", cfg: current, selection: "x", marker: true, id: "aa", espWrite: true},
		{name: "no environment file", cfg: current, marker: true, id: "aa", espWrite: true},
		{name: "incomplete grub.cfg", cfg: current[:len(current)-9], selection: "b", marker: true, id: "aa", espWrite: true},
		{name: "incomplete marker path", cfg: old[:strings.Index(old, "grub-target-")], id: "cc", slotWrite: true, espWrite: true},
		{name: "incomplete command", cfg: old[:12], id: "cc", slotWrite: true, espWrite: true},
		{name: "incomplete trial of an earlier BOOTy", cfg: "set booty_env=($root)/EFI", id: "cc", slotWrite: true, espWrite: true},
		{name: "earlier BOOTy", cfg: old, id: "cc", slotWrite: true, espWrite: true},
		{name: "empty grub.cfg", cfg: "", id: "cc", slotWrite: true, espWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newABHost(t, tc.cfg)
			if tc.selection != "" {
				writeFile(t, filepath.Join(h.esp, abslot.EnvFile("aa")), "# GRUB Environment Block\nbooty_slot="+tc.selection+"\nbooty_try=-\n")
			}
			if tc.marker {
				writeFile(t, filepath.Join(h.b, abslot.Marker("aa", "b")), "x")
			}
			o, written, err := h.pointFirmware(t)
			if err != nil {
				t.Fatal(err)
			}
			requireESPFile(t, h.esp, "EFI/BOOT/grub.cfg", abslot.GRUBConfig(tc.id))
			requireESPFile(t, h.esp, "EFI/ubuntu/grub.cfg", "distribution")
			if got, err := abslot.ReadSelection(h.esp, tc.id); err != nil || got != (abslot.Selection{Slot: "b"}) {
				t.Errorf("selection = %+v, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(h.b, abslot.Marker(tc.id, "b"))); err != nil {
				t.Error(err)
			}
			if o.abLoaderID != tc.id || written["/dev/sda3"] != tc.slotWrite || written["/dev/sda1"] != tc.espWrite {
				t.Errorf("id %q, mounted writable: %v", o.abLoaderID, written)
			}
		})
	}
}

// GRUB cannot open a dangling symlink or a directory as marker.
func TestActiveSlotMarkerMustBeAFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entry   func(path string) error
		wantErr bool
	}{
		{name: "symlink", entry: func(path string) error { return os.Symlink("gone", path) }},
		{name: "directory", entry: func(path string) error { return os.Mkdir(path, 0o755) }, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newABHost(t, abslot.GRUBConfig("aa"))
			marker := filepath.Join(h.b, abslot.Marker("aa", "b"))
			if err := tc.entry(marker); err != nil {
				t.Fatal(err)
			}
			_, _, err := h.pointFirmware(t)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if info, err := os.Lstat(marker); !tc.wantErr && (err != nil || !info.Mode().IsRegular()) {
				t.Fatalf("marker: %v, %v", info, err)
			}
		})
	}
}

// The upgrade must not erase the slot in use, whatever activeSlot says. The
// active slot is b.
func TestPointFirmwareRefusesOtherSlot(t *testing.T) {
	const confirm, none, earlier = "BOOTY_AB_CONFIRM=node-ready\n", "BOOTY_AB_CONFIRM=\n", "BOOTY_AB_SCHEME=dual-root\n"
	for _, tc := range []struct {
		name, a, b string
		selection  string // "a" by default, "-" for a damaged file, "none" for no file
		markers    string // "a" by default
		unreadable string
		empty      string
		refused    bool
		wantErr    bool
	}{
		{name: "a confirmed itself", a: confirm, b: confirm, refused: true},
		{name: "b without AB_CONFIRM after a with it", a: confirm, b: none, refused: true},
		{name: "a from an earlier BOOTy, b was not healthy", a: earlier, b: confirm, refused: true},
		{name: "a has no state file, b was not healthy", b: confirm, refused: true},
		{name: "both without AB_CONFIRM", a: none, b: none},
		{name: "both from an earlier BOOTy", a: earlier, b: earlier},
		{name: "a is not complete", a: confirm, b: confirm, markers: "b"},
		{name: "a cannot be mounted", a: confirm, b: confirm, unreadable: "/dev/sda2", wantErr: true},
		{name: "b cannot be mounted", a: none, b: confirm, unreadable: "/dev/sda3", wantErr: true},
		{name: "damaged selection, GRUB starts a", a: confirm, b: confirm, selection: "-", markers: "ab", refused: true},
		{name: "no selection, GRUB starts a", a: confirm, b: confirm, selection: "none", markers: "ab", refused: true},
		{name: "no selection, without AB_CONFIRM", a: none, b: none, selection: "none", markers: "ab"},
		{name: "no selection, only b is complete", a: confirm, b: confirm, selection: "none", markers: "b"},
		{name: "no selection, a cannot be mounted", a: confirm, b: confirm, selection: "none", markers: "ab", unreadable: "/dev/sda2", wantErr: true},
		{name: "damaged selection, a failed upgrade cleared a", a: confirm, b: confirm, selection: "-", markers: "b", empty: "/dev/sda2"},
		{name: "b is selected without marker, GRUB starts a", a: confirm, b: confirm, selection: "b", refused: true},
		{name: "b is selected and complete", a: confirm, b: confirm, selection: "b", markers: "ab", unreadable: "/dev/sda2"},
		{name: "the selection cannot be read", a: confirm, b: confirm, selection: "dir", markers: "ab", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newABHost(t, abslot.GRUBConfig("aa"))
			env := filepath.Join(h.esp, abslot.EnvFile("aa"))
			switch slot := cmp.Or(tc.selection, "a"); slot {
			case "none":
			case "dir":
				mustMkdir(t, env, 0o755)
			default:
				writeFile(t, env, "# GRUB Environment Block\nbooty_slot="+slot+"\nbooty_try=-\n")
			}
			if tc.a != "" {
				writeFile(t, filepath.Join(h.a, abslot.StateFile), tc.a)
			}
			writeFile(t, filepath.Join(h.b, abslot.StateFile), tc.b)
			for _, slot := range cmp.Or(tc.markers, "a") {
				writeFile(t, filepath.Join(map[rune]string{'a': h.a, 'b': h.b}[slot], abslot.Marker("aa", string(slot))), "x")
			}
			h.unreadable, h.empty = tc.unreadable, tc.empty
			_, written, err := h.pointFirmware(t)
			if errors.Is(err, errABSlotNotActive) != tc.refused || (err != nil) != (tc.refused || tc.wantErr) {
				t.Fatalf("err = %v, want refusal %v", err, tc.refused)
			}
			if tc.refused && (!isPermanent(err) || codeFor("parse-partitions", err) != "BOOTY-EFI-018") {
				t.Fatalf("err = %v", err)
			}
			if err != nil && (written["/dev/sda1"] || written["/dev/sda2"] || written["/dev/sda3"]) {
				t.Fatalf("mounted writable: %v", written)
			}
		})
	}
}

// A package update can replace the grub.cfg of the vendor or the one in EFI/BOOT.
// A signed GRUB can read either, and with the unsigned loader the firmware can
// start the GRUB of the vendor. The active slot is b.
func TestPointFirmwareReplacedConfig(t *testing.T) {
	const active, other = "9a3e62be-0000-4000-8000-00000000000b", "9a3e62be-0000-4000-8000-00000000000a"
	starts := func(uuid string) string {
		return "search.fs_uuid " + uuid + " root hd0,gpt2 \nset prefix=($root)'/boot/grub'\nconfigfile $prefix/grub.cfg\n"
	}
	for _, tc := range []struct {
		name, cfg string
		confirm   string
		refused   bool
	}{
		{name: "of BOOTy", cfg: abslot.GRUBConfig("aa"), confirm: "node-ready"},
		{name: "empty", confirm: "node-ready"},
		{name: "starts the active slot", cfg: starts(active), confirm: "node-ready"},
		{name: "starts the other slot", cfg: starts(other), confirm: "node-ready", refused: true},
		{name: "starts the other slot, without AB_CONFIRM", cfg: starts(other)},
		{name: "sets another variable", cfg: strings.Replace(starts(active), " root ", " root2 ", 1), confirm: "node-ready", refused: true},
		{name: "names no disk", cfg: strings.Replace(starts(active), " root hd0,gpt2 ", " root", 1), confirm: "node-ready"},
		{name: "names the active slot in a comment", cfg: "# " + active + "\n" + starts(other), confirm: "node-ready", refused: true},
		{name: "starts both", cfg: starts(active) + starts(other), confirm: "node-ready", refused: true},
		{name: "two commands in a line", cfg: strings.Replace(starts(active), "hd0,gpt2 ", "; search.fs_uuid "+other+" root", 1), confirm: "node-ready", refused: true},
		{name: "of BOOTy, changed", cfg: strings.Replace(abslot.GRUBConfig("aa"), "set booty_once=\n", "set booty_once=a\n", 1), confirm: "node-ready", refused: true},
		{name: "of BOOTy, cut off", cfg: abslot.GRUBConfig("aa")[:300], confirm: "node-ready"},
		{name: "of an earlier BOOTy", cfg: abslot.HandoffConfig(abslot.MarkerPrefix + "ee"), confirm: "node-ready", refused: true},
		{name: "of an earlier BOOTy, ends with a semicolon", cfg: strings.TrimSpace(abslot.HandoffConfig(abslot.MarkerPrefix+"ee")) + ";", confirm: "node-ready", refused: true},
		{name: "of an earlier BOOTy, changed", cfg: strings.Replace(abslot.HandoffConfig(abslot.MarkerPrefix+"ee"), "($booty_root)/boot/grub/grub.cfg", "$prefix/grub.cfg", 1), confirm: "node-ready", refused: true},
		{name: "of an earlier BOOTy, cut off in the last line", cfg: strings.TrimSuffix(abslot.HandoffConfig(abslot.MarkerPrefix+"ee"), ".cfg\n"), confirm: "node-ready"},
		{name: "of an earlier BOOTy, cut off", cfg: abslot.HandoffConfig(abslot.MarkerPrefix + "ee")[:60], confirm: "node-ready"},
		{name: "of an earlier BOOTy, second command, cut off", cfg: strings.TrimSuffix(abslot.HandoffConfig(abslot.MarkerPrefix+"ee; configfile (hd0,gpt2)/boot/grub/grub.cfg"), ".cfg\n"), confirm: "node-ready", refused: true},
		{name: "of an earlier BOOTy, without AB_CONFIRM", cfg: abslot.HandoffConfig(abslot.MarkerPrefix + "ee")},
		{name: "of another installation", cfg: abslot.GRUBConfig("ab"), refused: true},
	} {
		for _, where := range []struct {
			path   string
			signed bool
		}{{"EFI/ubuntu/grub.cfg", true}, {"EFI/ubuntu/grub.cfg", false}, {"EFI/BOOT/grub.cfg", true}, {"EFI/BOOT/grub.cfg", false}} {
			t.Run(fmt.Sprintf("%s, %s, signed %v", tc.name, where.path, where.signed), func(t *testing.T) {
				h := newABHost(t, abslot.GRUBConfig("aa"))
				_, grub, _ := writeVendorESP(t, h.esp)
				if where.signed {
					writeFile(t, filepath.Join(h.esp, "EFI/BOOT", grub), "grub")
				}
				writeFile(t, filepath.Join(h.esp, "EFI/ubuntu/grub.cfg"), abslot.GRUBConfig("aa"))
				writeFile(t, filepath.Join(h.esp, where.path), tc.cfg)
				if err := abslot.WriteSelection(h.esp, "aa", abslot.Selection{Slot: "b"}); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(h.b, abslot.Marker("aa", "b")), "x")
				writeFile(t, filepath.Join(h.b, abslot.StateFile), "BOOTY_AB_CONFIRM="+tc.confirm+"\n")
				h.uuid = active
				_, written, err := h.pointFirmware(t)
				if errors.Is(err, errABSlotNotActive) != tc.refused || (err != nil) != tc.refused {
					t.Fatalf("err = %v, want refusal %v", err, tc.refused)
				}
				if tc.refused {
					if len(written) > 0 && written["/dev/sda1"] {
						t.Fatal("changed the ESP")
					}
					return
				}
				requireESPFile(t, h.esp, where.path, abslot.GRUBConfig("aa"))
			})
		}
	}
}

// AB_CONFIRM is refused before the disk changes when its parts are missing.
func TestCheckABConfirm(t *testing.T) {
	loader, err := efiRemovableLoaderName(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                           string
		preserve, helper, bundled, off bool
		refused                        bool
	}{
		{name: "full flavor", helper: true, bundled: true},
		{name: "slim and micro flavor", refused: true},
		{name: "slim and micro flavor, upgrade", preserve: true, refused: true},
		{name: "slim and micro flavor, no AB_CONFIRM", off: true},
		{name: "no boot loader of BOOTy", helper: true, refused: true},
		{name: "no boot loader of BOOTy, upgrade", helper: true, preserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoot, oldAssets := ramdiskRoot, efiFallbackAssetDirectory
			t.Cleanup(func() { ramdiskRoot, efiFallbackAssetDirectory = oldRoot, oldAssets })
			ramdiskRoot, efiFallbackAssetDirectory = t.TempDir(), t.TempDir()
			if tc.helper {
				mustMkdir(t, filepath.Join(ramdiskRoot, "usr/lib/booty"), 0o755)
				writeFile(t, targetHelperAsset(abConfirmHelper), "x")
			}
			if tc.bundled {
				writeFile(t, filepath.Join(efiFallbackAssetDirectory, loader), "x")
			}
			cfg := abSecureBootConfig(tc.preserve)
			if !tc.off {
				cfg.Provision.AB.Confirm = config.ABConfirmNodeReady
			}
			err := newTestOrchestrator(t, cfg, &mockProvider{}).checkABConfirm()
			if (err != nil) != tc.refused || tc.refused && (!isPermanent(err) || codeFor("check-secureboot-loader", err) != "BOOTY-EFI-021") {
				t.Fatalf("err = %v, want refusal %v", err, tc.refused)
			}
		})
	}
}

// Without a grub.cfg of BOOTy nothing can select the slot.
func TestPointFirmwareNeedsLoaderForConfirm(t *testing.T) {
	for _, confirm := range []string{"", config.ABConfirmNodeReady} {
		h := newABHost(t, "distribution")
		h.confirm = confirm
		_, written, err := h.pointFirmware(t)
		if errors.Is(err, errNoABConfirm) != (confirm != "") || written["/dev/sda1"] || written["/dev/sda3"] {
			t.Errorf("confirm %q: err = %v, mounted writable: %v", confirm, err, written)
		}
	}
}

// A BOOTy without installation ID wrote only the grub.cfg in EFI/BOOT here.
func TestPointFirmwareVendorConfigOfEarlierBOOTy(t *testing.T) {
	h := newABHost(t, abslot.HandoffConfig(abslot.MarkerPrefix+"ee"))
	_, grub, _ := writeVendorESP(t, h.esp)
	writeFile(t, filepath.Join(h.esp, "EFI/BOOT", grub), "grub")
	writeFile(t, filepath.Join(h.esp, "EFI/ubuntu/grub.cfg"), "distribution")
	if _, _, err := h.pointFirmware(t); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"EFI/BOOT/grub.cfg", "EFI/ubuntu/grub.cfg"} {
		requireESPFile(t, h.esp, path, abslot.GRUBConfig("cc"))
	}
}

// The grub.cfg of an earlier BOOTy on a host with AB_CONFIRM: it names no slot,
// so BOOTy does not know which one runs.
func TestPointFirmwareEarlierConfigRefusesConfirm(t *testing.T) {
	old := abslot.HandoffConfig(abslot.MarkerPrefix + "ee")
	for _, tc := range []struct {
		name, grubCfg, a, unreadable string
		badState, refused            bool
	}{
		{name: "with AB_CONFIRM", grubCfg: old, a: "BOOTY_AB_CONFIRM=node-ready\n", refused: true},
		{name: "starts nothing", grubCfg: old[:60], a: "BOOTY_AB_CONFIRM=node-ready\n"},
		{name: "without AB_CONFIRM", grubCfg: old, a: "BOOTY_AB_CONFIRM=\n"},
		{name: "a failed upgrade of an earlier BOOTy", grubCfg: old, unreadable: "/dev/sda2"},
		{name: "a can be mounted, its state file cannot be read", grubCfg: old, badState: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newABHost(t, tc.grubCfg)
			if tc.badState {
				mustMkdir(t, filepath.Join(h.a, abslot.StateFile), 0o755)
			} else {
				writeFile(t, filepath.Join(h.a, abslot.StateFile), tc.a)
			}
			h.unreadable = tc.unreadable
			_, written, err := h.pointFirmware(t)
			if errors.Is(err, errABSlotNotActive) != tc.refused || errors.Is(err, errSlotFiles) != tc.badState || (err != nil) != (tc.refused || tc.badState) {
				t.Fatalf("err = %v, want refusal %v", err, tc.refused)
			}
			if err != nil && (written["/dev/sda1"] || written["/dev/sda3"]) {
				t.Fatalf("mounted writable: %v", written)
			}
		})
	}
}

// booty-ab-confirm would confirm no slot of such a host, so the upgrade stops
// before the erase.
func TestPointFirmwareUnusedGRUB(t *testing.T) {
	for _, tc := range []struct {
		name, confirm   string
		vendor, refused bool
	}{
		{name: "with AB_CONFIRM", confirm: config.ABConfirmNodeReady, refused: true},
		{name: "without AB_CONFIRM"},
		{name: "with the directory of the vendor", confirm: config.ABConfirmNodeReady, vendor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newABHost(t, abslot.GRUBConfig("aa"))
			_, grub, err := efiLoaderNames(runtime.GOARCH)
			if err != nil {
				t.Fatal(err)
			}
			if tc.vendor {
				writeVendorESP(t, h.esp)
			}
			writeFile(t, filepath.Join(h.esp, "EFI/BOOT", grub), "grub")
			h.confirm = tc.confirm
			_, written, err := h.pointFirmware(t)
			if errors.Is(err, errNoABConfirm) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refusal %v", err, tc.refused)
			}
			if tc.refused && (!strings.Contains(err.Error(), "EFI/BOOT/"+grub) || !isPermanent(err) || written["/dev/sda1"] || written["/dev/sda3"]) {
				t.Fatalf("err = %v, mounted writable: %v", err, written)
			}
		})
	}
}

func TestPointFirmwareNamesTwoInstallations(t *testing.T) {
	h := newABHost(t, abslot.GRUBConfig("aa"))
	mustMkdir(t, filepath.Join(h.esp, "EFI/debian"), 0o755)
	writeFile(t, filepath.Join(h.esp, "EFI/debian/grub.cfg"), abslot.GRUBConfig("ab"))
	_, _, err := h.pointFirmware(t)
	if !errors.Is(err, errABSlotNotActive) || !strings.Contains(err.Error(), "EFI/BOOT/grub.cfg and EFI/debian/grub.cfg") {
		t.Fatalf("err = %v", err)
	}
}

// The GRUB that an image left in EFI/BOOT is unused with the loader of BOOTy, and
// booty-ab-confirm would not confirm a slot with it.
func TestBundledLoaderRemovesUnusedGRUB(t *testing.T) {
	_, grub, err := efiLoaderNames(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := efiRemovableLoaderName(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	oldAssets := efiFallbackAssetDirectory
	t.Cleanup(func() { efiFallbackAssetDirectory = oldAssets })
	efiFallbackAssetDirectory = t.TempDir()
	writeFile(t, filepath.Join(efiFallbackAssetDirectory, loader), "x")
	for _, slot := range []string{"a", ""} {
		c := newTestConfigurator(t, newMockCommander())
		boot := filepath.Join(c.rootDir, targetESP, "EFI/BOOT")
		mustMkdir(t, boot, 0o755)
		mustMkdir(t, filepath.Join(c.rootDir, "boot/grub"), 0o755)
		writeFile(t, filepath.Join(c.rootDir, "boot/grub/grub.cfg"), "x")
		writeFile(t, filepath.Join(boot, grub), "x")
		if err := c.installBundledEFIFallbackLoader("/dev/sda2", slot); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(boot, grub)); os.IsNotExist(err) != (slot != "") {
			t.Errorf("slot %q: GRUB of the image: err = %v", slot, err)
		}
	}
}

// booty-ab-confirm needs the grub.cfg in EFI/BOOT, also when only the one of the
// vendor is left.
func TestPointFirmwareWritesMissingConfig(t *testing.T) {
	h := newABHost(t, "")
	writeVendorESP(t, h.esp)
	writeFile(t, filepath.Join(h.esp, "EFI/ubuntu/grub.cfg"), abslot.GRUBConfig("aa"))
	if err := os.RemoveAll(filepath.Join(h.esp, "EFI/BOOT")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.pointFirmware(t); err != nil {
		t.Fatal(err)
	}
	requireESPFile(t, h.esp, "EFI/BOOT/grub.cfg", abslot.GRUBConfig("aa"))
}

func TestPointFirmwareUnreadableESP(t *testing.T) {
	h := newABHost(t, "")
	if err := os.RemoveAll(filepath.Join(h.esp, "EFI")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(h.esp, "EFI"), "no directory")
	if _, written, err := h.pointFirmware(t); err == nil || written["/dev/sda1"] || written["/dev/sda3"] {
		t.Fatalf("err = %v, mounted writable: %v", err, written)
	}
}

// An image that was made from a slot of this host must not start instead of
// the active slot.
func TestRemoveImageMarkers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		link    string // of etc/booty
		file    bool   // etc/booty cannot be listed
		marker  bool
		written bool
		wantErr bool
	}{
		{name: "other image"},
		{name: "image of slot b", marker: true, written: true},
		{name: "directory outside the slot", link: "/", wantErr: true},
		{name: "directory not readable", file: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot, cmd := t.TempDir(), &slotUUIDCommander{mockCommander: newMockCommander(), uuids: map[string]string{}}
			mustMkdir(t, filepath.Join(slot, "etc"), 0o755)
			if tc.link != "" {
				if err := os.Symlink(tc.link, filepath.Join(slot, "etc/booty")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.file {
				writeFile(t, filepath.Join(slot, "etc/booty"), "no directory")
			}
			if tc.marker {
				mustMkdir(t, filepath.Join(slot, "etc/booty"), 0o755)
				writeFile(t, filepath.Join(slot, abslot.Marker("aa", "b")), "x")
			}
			written := fakeMounts(t, map[string]string{"/dev/sda3": slot})
			o := newSlotUUIDOrchestrator(t, abSecureBootConfig(true), cmd)
			if err := o.removeImageMarkers(context.Background()); (err != nil) != tc.wantErr {
				t.Fatal(err)
			}
			if got := globNames(t, slot); len(got) != 0 || written["/dev/sda3"] != tc.written {
				t.Fatalf("markers %v, mounted writable: %v", got, written)
			}
			if (len(cmd.wiped) != 0) != tc.wantErr {
				t.Fatalf("cleared %q", cmd.wiped)
			}
		})
	}
}

// The marker is the last change in the new slot, and markers of the image go.
func TestMarkABSlot(t *testing.T) {
	cfg := &config.MachineConfig{}
	cfg.Provision.AB = config.ABConfig{PreserveExisting: true, ActiveSlot: config.ABSlotB}
	o := newTestOrchestrator(t, cfg, &mockProvider{})
	root := o.config.rootDir
	mustMkdir(t, filepath.Join(root, "etc/booty"), 0o755)
	writeFile(t, filepath.Join(root, abslot.Marker("aa", "b")), "from the image")
	if err := o.markABSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := globNames(t, root); len(got) != 1 || got[0] != filepath.Base(abslot.Marker("aa", "b")) {
		t.Fatalf("markers without a loader = %v", got)
	}
	o.abLoaderID = "aa"
	if err := o.markABSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := globNames(t, root); len(got) != 1 || got[0] != filepath.Base(abslot.Marker("aa", "a")) {
		t.Fatalf("markers = %v", got)
	}
	steps := o.provisionSteps()
	if i := requireStepIndex(t, steps, "mark-ab-slot"); steps[i+1].Name != "teardown-chroot" || steps[i+2].Name != "stage-ab-trial" {
		t.Fatalf("mark-ab-slot is followed by %s, %s", steps[i+1].Name, steps[i+2].Name)
	}
}

func globNames(t *testing.T, root string) (names []string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, abslot.MarkerPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		names = append(names, filepath.Base(path))
	}
	return names
}

func TestInstallABConfirm(t *testing.T) {
	old := ramdiskRoot
	ramdiskRoot = t.TempDir()
	t.Cleanup(func() { ramdiskRoot = old })
	mustMkdir(t, filepath.Join(ramdiskRoot, "usr/lib/booty"), 0o755)
	writeFile(t, filepath.Join(ramdiskRoot, "usr/lib/booty/booty-ab-confirm"), "binary")
	cfg := abSecureBootConfig(false)
	o := newTestOrchestrator(t, cfg, &mockProvider{})
	helper := filepath.Join(o.config.rootDir, "usr/local/libexec/booty-ab-confirm")
	if err := o.installABConfirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helper); !os.IsNotExist(err) {
		t.Fatalf("installed without AB_CONFIRM: %v", err)
	}
	cfg.Provision.AB.Confirm, cfg.Provision.AB.ConfirmTimeoutSeconds = config.ABConfirmNodeReady, 600
	if err := o.installABConfirm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(helper); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("helper: %v, %v", info, err)
	}
	unit, err := os.ReadFile(filepath.Join(o.config.rootDir, "etc/systemd/system/multi-user.target.wants/booty-ab-confirm.service"))
	if err != nil || !strings.Contains(string(unit), "--stable 120s --timeout 600s\n") {
		t.Fatalf("unit = %q, %v", unit, err)
	}
}

func TestConfirmAddsPanicParam(t *testing.T) {
	for _, tc := range []struct{ image, confirm, extra, want string }{
		{config.ImageModeAB, "", "", ""},
		{config.ImageModeAB, config.ABConfirmNodeReady, "", "panic=60"},
		{config.ImageModeAB, config.ABConfirmNodeReady, "panic=10", "panic=10"},
		{config.ImageModeWholeDisk, config.ABConfirmNodeReady, "", ""},
	} {
		cfg := abSecureBootConfig(false)
		cfg.Provision.Image.Mode = tc.image
		cfg.Provision.AB.Confirm, cfg.Provision.ExtraKernelParams = tc.confirm, tc.extra
		for _, mode := range []string{"", config.GRUBCmdlineAppend} {
			cfg.Provision.GRUBCmdlineMode = mode
			params, err := newTestConfigurator(t, newMockCommander()).KernelParams(cfg)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, p := range strings.Fields(params) {
				if strings.HasPrefix(p, "panic=") {
					got += p
				}
			}
			if got != tc.want {
				t.Errorf("mode %q, confirm %q, extra %q: %q, want %q", mode, tc.confirm, tc.extra, got, tc.want)
			}
		}
	}
	if _, err := newTestConfigurator(t, newMockCommander()).KernelParams(nil); err != nil {
		t.Errorf("no config: %v", err)
	}
}
