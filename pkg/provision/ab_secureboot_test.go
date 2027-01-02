//go:build linux

package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
	"github.com/telekom/BOOTy/pkg/image"
)

// withSecureBoot sets the SecureBoot variable that BOOTy reads.
func withSecureBoot(t *testing.T, on bool) {
	t.Helper()
	dir := t.TempDir()
	value := []byte{6, 0, 0, 0, 0}
	if on {
		value[4] = 1
	}
	if err := os.WriteFile(filepath.Join(dir, "SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"), value, 0o644); err != nil {
		t.Fatal(err)
	}
	old, oldMarkers := reportEFIVarsDir, containerMarkers
	reportEFIVarsDir, containerMarkers = dir, nil
	t.Cleanup(func() { reportEFIVarsDir, containerMarkers = old, oldMarkers })
}

// newUpgrade returns an upgrade of /dev/sda with esp as its EFI system
// partition. detect-disk takes the device of the layout as it is.
func newUpgrade(t *testing.T, cfg *config.MachineConfig, esp string) *Orchestrator {
	t.Helper()
	cfg.Provision.Disk.PartitionLayout = &config.PartitionLayout{Device: "/dev/sda"}
	fakeMounts(t, map[string]string{"/dev/sda1": esp})
	o := newTestOrchestrator(t, cfg, &mockProvider{})
	o.disksSettled = true
	return o
}

// writeVendorESP writes the loaders of an Ubuntu ESP and returns their names.
func writeVendorESP(t *testing.T, esp string) (shim, grub, removable string) {
	t.Helper()
	shim, grub, err := efiLoaderNames(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	removable, err = efiRemovableLoaderName(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	for rel, content := range map[string]string{
		"EFI/ubuntu/" + shim: "shim", "EFI/ubuntu/" + grub: "grub", "EFI/ubuntu/grub.cfg": "distribution",
		"EFI/BOOT/" + removable: "old loader", "EFI/BOOT/fbx64.efi": "fallback", "EFI/BOOT/fbaa64.efi": "fallback",
	} {
		mustMkdir(t, filepath.Join(esp, filepath.Dir(rel)), 0o755)
		writeFile(t, filepath.Join(esp, rel), content)
	}
	return shim, grub, removable
}

func requireESPFile(t *testing.T, esp, rel, want string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(esp, rel)); err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", rel, got, err, want)
	}
}

func abSecureBootConfig(preserve bool) *config.MachineConfig {
	cfg := &config.MachineConfig{}
	cfg.Provision.Image.Mode = config.ImageModeAB
	cfg.Provision.AB.PreserveExisting = preserve
	cfg.Provision.AB.ActiveSlot = config.ABSlotA
	return cfg
}

func layoutConfig(firstMountpoint string) *config.MachineConfig {
	cfg := &config.MachineConfig{}
	cfg.Provision.Disk.PartitionLayout = &config.PartitionLayout{Partitions: []config.Partition{
		{Label: "first", Filesystem: "vfat", Mountpoint: firstMountpoint},
		{Label: "root", Filesystem: "ext4", Mountpoint: "/"},
	}}
	return cfg
}

// Only an installation that needs the signed loader gets the ESP of the image.
func TestPartitionLayoutStreamsESPForSignedLoader(t *testing.T) {
	var got image.RootTarget
	old := streamRootImageFn
	streamRootImageFn = func(_ context.Context, _ string, target image.RootTarget, _ ...image.StreamOpts) error {
		got = target
		return nil
	}
	t.Cleanup(func() { streamRootImageFn = old })
	for required, want := range map[bool]string{true: "/dev/sda1", false: ""} {
		o := newTestOrchestrator(t, layoutConfig("/boot/efi"), &mockProvider{})
		o.targetDisk, o.bestImageURL, o.signedLoaderRequired = "/dev/sda", "https://images.local/node.img.zst", required
		if err := o.streamImage(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got.BootPartition != want || got.RootPartition != "/dev/sda2" {
			t.Errorf("signed loader required %v: target = %+v", required, got)
		}
	}
}

func TestCheckSecureBootLoader(t *testing.T) {
	ext4ESP, imageLayout := layoutConfig("/boot/efi"), func() *config.MachineConfig {
		cfg := &config.MachineConfig{}
		cfg.Provision.Disk.PartitionLayoutImagePath = "/layout.json"
		return cfg
	}
	ext4ESP.Provision.Disk.PartitionLayout.Partitions[0].Filesystem = "ext4"
	for _, tc := range []struct {
		name                           string
		cfg                            *config.MachineConfig
		secureBoot, reEnable, signed   bool
		wantProbe, wantErr, wantReboot bool
	}{
		{name: "off", cfg: abSecureBootConfig(false)},
		{name: "not A/B", cfg: &config.MachineConfig{}, secureBoot: true},
		{name: "signed image", cfg: abSecureBootConfig(false), secureBoot: true, signed: true, wantProbe: true},
		{name: "unsigned image", cfg: abSecureBootConfig(false), secureBoot: true, wantProbe: true, wantErr: true},
		{name: "unsigned image, re-enable", cfg: abSecureBootConfig(false), reEnable: true, wantProbe: true, wantErr: true},
		{name: "partition layout, signed image", cfg: layoutConfig("/boot/efi"), secureBoot: true, signed: true, wantProbe: true},
		{name: "partition layout, unsigned image", cfg: layoutConfig("/boot/efi"), secureBoot: true, wantProbe: true, wantErr: true},
		{name: "partition layout without ESP", cfg: layoutConfig("/boot"), secureBoot: true, signed: true, wantErr: true},
		{name: "partition layout with an ext4 /boot/efi", cfg: ext4ESP, secureBoot: true, signed: true, wantErr: true},
		{name: "partition layout from the image", cfg: imageLayout(), secureBoot: true, signed: true, wantErr: true},
		{name: "partition layout from the image, off", cfg: imageLayout()},
		{name: "partition layout, off", cfg: layoutConfig("/boot/efi")},
		{name: "upgrade", cfg: abSecureBootConfig(true), secureBoot: true, wantReboot: true},
		{name: "upgrade, off", cfg: abSecureBootConfig(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSecureBoot(t, tc.secureBoot)
			probed := false
			old := hasSignedBootLoader
			hasSignedBootLoader = func(context.Context, string) (bool, error) {
				probed = true
				return tc.signed, nil
			}
			t.Cleanup(func() { hasSignedBootLoader = old })
			tc.cfg.Provision.SecureBoot.ReEnable = tc.reEnable
			o := newTestOrchestrator(t, tc.cfg, &mockProvider{})
			if tc.wantReboot {
				esp := t.TempDir()
				writeVendorESP(t, esp)
				o = newUpgrade(t, tc.cfg, esp)
			}
			err := o.checkSecureBootLoader(context.Background())
			if errors.Is(err, errNoSignedLoader) != tc.wantErr || (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want refusal %v", err, tc.wantErr)
			}
			if tc.wantErr && !isPermanent(err) {
				t.Fatalf("err = %v, want a permanent error", err)
			}
			if probed != tc.wantProbe || tc.cfg.Provision.AB.FirmwareTrial != tc.wantReboot {
				t.Fatalf("probed %v, firmware trial %v", probed, tc.cfg.Provision.AB.FirmwareTrial)
			}
		})
	}
}

// An upgrade that the firmware could not start must fail before stop-raid.
func TestCheckSecureBootLoaderUpgradeESP(t *testing.T) {
	withSecureBoot(t, true)
	cfg, esp := abSecureBootConfig(true), t.TempDir()
	o := newUpgrade(t, cfg, esp)
	layout := cfg.Provision.Disk.PartitionLayout
	if err := o.checkSecureBootLoader(context.Background()); !isPermanent(err) || codeFor("check-secureboot-loader", err) != codeNoSignedLoader {
		t.Fatalf("ESP without a signed loader: %v", err)
	}

	writeVendorESP(t, esp)
	if err := o.checkSecureBootLoader(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(esp, abTrialEnv)); !os.IsNotExist(err) {
		t.Fatalf("the check created the trial flag: %v", err)
	}
	if cfg.Provision.Disk.PartitionLayout != layout {
		t.Fatal("the check changed the partition layout that detect-disk reads")
	}

	cfg.Provision.Disk.PartitionLayout = nil
	cfg.Provision.Disk.Device = filepath.Join(esp, "missing")
	if err := o.checkSecureBootLoader(context.Background()); CodeOf(err) != "BOOTY-DSK-006" {
		t.Fatalf("no disk: %v, code %q", err, CodeOf(err))
	}
}

// A refused image does not end the trial boot that an earlier upgrade staged.
func TestRefusedImageKeepsABTrial(t *testing.T) {
	withSecureBoot(t, true)
	esp := t.TempDir()
	writeVendorESP(t, esp)
	writeFile(t, filepath.Join(esp, abTrialEnv), "booty_trial=1\n")
	oldInspect := inspectImagePartitions
	t.Cleanup(func() { inspectImagePartitions = oldInspect })
	inspectImagePartitions = func(context.Context, string) (image.Partitions, error) {
		return image.Partitions{SeparateBoot: true}, nil
	}
	if err := newUpgrade(t, abSecureBootConfig(true), esp).checkBootLoaderImage(context.Background()); !errors.Is(err, image.ErrSeparateBoot) {
		t.Fatalf("err = %v", err)
	}
	requireESPFile(t, esp, abTrialEnv, "booty_trial=1\n")
}

// A run that is resumed after stage-ab-trial changes the new slot again.
func TestResumeDisablesABTrialUntilTheEnd(t *testing.T) {
	withSecureBoot(t, true)
	esp := t.TempDir()
	writeVendorESP(t, esp)
	writeFile(t, filepath.Join(esp, abTrialEnv), "booty_trial=1\n")
	if err := newUpgrade(t, abSecureBootConfig(true), esp).checkSecureBootLoader(context.Background()); err != nil {
		t.Fatal(err)
	}
	if env, err := os.ReadFile(filepath.Join(esp, abTrialEnv)); err != nil || !strings.Contains(string(env), "booty_trial=0\n") {
		t.Fatalf("flag = %q, %v", env, err)
	}
	for _, step := range []string{"check-secureboot-loader", "stage-ab-trial"} {
		if _, ok := resumeStateSteps()[step]; !ok {
			t.Errorf("%s does not run again", step)
		}
	}
}

// In a container the EFI variables are those of the container host.
func TestCheckSecureBootLoaderInContainer(t *testing.T) {
	withSecureBoot(t, true)
	marker := filepath.Join(t.TempDir(), ".dockerenv")
	writeFile(t, marker, "")
	containerMarkers = []string{marker}
	cfg := abSecureBootConfig(true)
	if err := newTestOrchestrator(t, cfg, &mockProvider{}).checkSecureBootLoader(context.Background()); err != nil || cfg.Provision.AB.FirmwareTrial {
		t.Fatalf("err = %v, firmware trial %v", err, cfg.Provision.AB.FirmwareTrial)
	}
}

func TestCheckImagePartitions(t *testing.T) {
	ab := func(preserve bool) *config.MachineConfig {
		cfg := abSecureBootConfig(preserve)
		cfg.Provision.AB.BootSizeMB = 64
		return cfg
	}
	layout := func(sizeMB int) *config.MachineConfig {
		cfg := layoutConfig("/boot/efi")
		cfg.Provision.Disk.PartitionLayout.Partitions[0].SizeMB = sizeMB
		return cfg
	}
	imageLayout := &config.MachineConfig{}
	imageLayout.Provision.Disk.PartitionLayoutImagePath = "/layout.json"
	for _, tc := range []struct {
		name         string
		cfg          *config.MachineConfig
		secureBoot   bool
		espMB        int64
		separateBoot bool
		wantProbe    bool
		wantCode     string
	}{
		{name: "A/B fits", cfg: ab(false), espMB: 64, wantProbe: true},
		{name: "A/B too small", cfg: ab(false), espMB: 65, wantProbe: true, wantCode: "BOOTY-EFI-017"},
		{name: "A/B upgrade keeps the ESP", cfg: ab(true), espMB: 65, wantProbe: true},
		{name: "layout too small", cfg: layout(64), secureBoot: true, espMB: 65, wantProbe: true, wantCode: "BOOTY-EFI-017"},
		{name: "layout fits", cfg: layout(64), secureBoot: true, espMB: 64, wantProbe: true},
		{name: "layout with the rest of the disk", cfg: layout(0), secureBoot: true, espMB: 65, wantProbe: true},
		{name: "layout without copy", cfg: layout(64), espMB: 65, wantProbe: true},
		{name: "separate /boot, A/B", cfg: ab(false), separateBoot: true, wantProbe: true, wantCode: "BOOTY-IMG-010"},
		{name: "separate /boot, A/B upgrade", cfg: ab(true), separateBoot: true, wantProbe: true, wantCode: "BOOTY-IMG-010"},
		{name: "separate /boot, layout", cfg: layout(64), separateBoot: true, wantProbe: true, wantCode: "BOOTY-IMG-010"},
		{name: "separate /boot, layout of the image", cfg: imageLayout, separateBoot: true, wantProbe: true, wantCode: "BOOTY-IMG-010"},
		{name: "separate /boot, whole disk", cfg: &config.MachineConfig{}, separateBoot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSecureBoot(t, tc.secureBoot)
			probed := false
			oldInspect, oldLoader := inspectImagePartitions, hasSignedBootLoader
			inspectImagePartitions = func(context.Context, string) (image.Partitions, error) {
				probed = true
				return image.Partitions{EFISize: tc.espMB << 20, SeparateBoot: tc.separateBoot}, nil
			}
			hasSignedBootLoader = func(context.Context, string) (bool, error) { return true, nil }
			t.Cleanup(func() { inspectImagePartitions, hasSignedBootLoader = oldInspect, oldLoader })
			err := newTestOrchestrator(t, tc.cfg, &mockProvider{}).checkBootLoaderImage(context.Background())
			if (err != nil) != (tc.wantCode != "") || probed != tc.wantProbe {
				t.Fatalf("err = %v, probed = %v", err, probed)
			}
			if tc.wantCode != "" && (!isPermanent(err) || codeFor("check-secureboot-loader", err) != tc.wantCode) {
				t.Fatalf("err = %v, want a permanent %s", err, tc.wantCode)
			}
		})
	}
}

// A broken download is tried again, an image without a signed loader is not.
func TestCheckSecureBootLoaderRetries(t *testing.T) {
	withSecureBoot(t, true)
	policy := DefaultPolicies["check-secureboot-loader"]
	policy.InitialDelay, policy.MaxDelay = 0, 0
	old := hasSignedBootLoader
	t.Cleanup(func() { hasSignedBootLoader = old })
	for _, tc := range []struct {
		err      error
		attempts int
	}{
		{errors.New("unexpected EOF"), 4},
		{nil, 1},
	} {
		attempts := 0
		hasSignedBootLoader = func(context.Context, string) (bool, error) {
			attempts++
			return false, tc.err
		}
		o := newTestOrchestrator(t, abSecureBootConfig(false), &mockProvider{})
		steps := o.provisionSteps()
		step := steps[requireStepIndex(t, steps, "check-secureboot-loader")]
		if err := WithRetry(context.Background(), step.Name, policy, step.Fn); err == nil || attempts != tc.attempts {
			t.Fatalf("%v: %d attempts (err %v), want %d", tc.err, attempts, err, tc.attempts)
		}
	}
}

// The check must run before every step that changes the host.
func TestCheckSecureBootLoaderRunsBeforeChanges(t *testing.T) {
	o := newTestOrchestrator(t, &config.MachineConfig{}, &mockProvider{})
	steps := o.provisionSteps()
	check := requireStepIndex(t, steps, "check-secureboot-loader")
	if check < requireStepIndex(t, steps, "mount-efivarfs") || check > requireStepIndex(t, steps, "disable-lvm") || check > requireStepIndex(t, steps, "stop-raid") {
		t.Fatalf("check-secureboot-loader is step %d", check)
	}
}

func TestInstallEFIFallbackLoaderUsesSignedLoaderOfImage(t *testing.T) {
	c := newTestConfigurator(t, newMockCommander())
	esp := filepath.Join(c.rootDir, "boot", "efi")
	_, grub, removable := writeVendorESP(t, esp)
	mustMkdir(t, filepath.Join(c.rootDir, "boot", "grub"), 0o755)
	writeFile(t, filepath.Join(c.rootDir, "boot", "grub", "grub.cfg"), "menuentry test {}\n")

	if err := c.InstallEFIFallbackLoader(context.Background(), "/dev/sda", "/dev/sda2"); err != nil {
		t.Fatal(err)
	}
	requireESPFile(t, esp, "EFI/BOOT/"+removable, "shim")
	requireESPFile(t, esp, "EFI/BOOT/"+grub, "grub")
	fallback := strings.Replace(grub, "grub", "fb", 1)
	if _, err := os.Stat(filepath.Join(esp, "EFI/BOOT", fallback)); !os.IsNotExist(err) {
		t.Fatalf("%s is still there: %v", fallback, err)
	}
	markers, err := filepath.Glob(filepath.Join(c.rootDir, "etc/booty/grub-target-*"))
	if err != nil || len(markers) != 1 {
		t.Fatalf("markers = %v, %v", markers, err)
	}
	requireESPFile(t, esp, "EFI/BOOT/grub.cfg", grubHandoffConfig("/etc/booty/"+filepath.Base(markers[0])))
	requireESPFile(t, esp, "EFI/ubuntu/grub.cfg", grubHandoffConfig("/etc/booty/"+filepath.Base(markers[0])))
}

func TestABUpgradeWithSecureBoot(t *testing.T) {
	cfg := abSecureBootConfig(true)
	cfg.Provision.AB.FirmwareTrial = true
	o, cmd := newTestOrchestratorWithCommander(t, cfg, &mockProvider{})
	o.targetDisk, o.bootPartition, o.rootPartition = "/dev/sda", "/dev/sda1", "/dev/sda3"
	esp, active, slot := t.TempDir(), t.TempDir(), t.TempDir()
	fakeMounts(t, map[string]string{"/dev/sda1": esp, "/dev/sda2": active, "/dev/sda3": slot})
	if err := o.requireABSecureBootUpgrade(context.Background()); !errors.Is(err, errNoSignedLoader) || !isPermanent(err) {
		t.Fatalf("ESP without signed loader: %v", err)
	}

	// The ESP still names the other slot, with the flag of an earlier trial
	// and the unsigned loader of an earlier BOOTy.
	_, grub, removable := writeVendorESP(t, esp)
	writeFile(t, filepath.Join(esp, abTrialEnv), "booty_trial=1\n")
	writeFile(t, filepath.Join(esp, "EFI/ubuntu/grub.cfg"), abTrialConfig(grubMarkerPrefix+"aa", grubMarkerPrefix+"bb"))
	mustMkdir(t, filepath.Join(active, "etc/booty"), 0o755)
	writeFile(t, filepath.Join(active, grubMarkerPrefix+"00ff"), "/dev/sda2\n")
	activeOnly := grubHandoffConfig(grubMarkerPrefix + "00ff")
	if err := errors.Join(o.requireABSecureBootUpgrade(context.Background()), o.pointFirmwareToActiveSlot(context.Background())); err != nil {
		t.Fatal(err)
	}
	requireESPFile(t, esp, "EFI/ubuntu/grub.cfg", activeOnly)
	requireESPFile(t, esp, "EFI/BOOT/"+removable, "shim")
	requireESPFile(t, esp, "EFI/BOOT/"+grub, "grub")

	// The steps in between leave the ESP alone.
	target := filepath.Join(o.config.rootDir, "boot", "efi")
	mustMkdir(t, filepath.Dir(target), 0o755)
	if err := os.Symlink(esp, target); err != nil {
		t.Fatal(err)
	}
	if err := o.installEFIFallbackLoader(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireESPFile(t, esp, "EFI/ubuntu/grub.cfg", activeOnly)

	if err := o.stageABTrial(context.Background()); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(filepath.Join(esp, abTrialEnv))
	if err != nil || len(env) != grubEnvSize || !strings.HasPrefix(string(env), "# GRUB Environment Block\nbooty_trial=1\n###") {
		t.Fatalf("environment block (%d bytes) = %q, %v", len(env), env, err)
	}
	markers, err := filepath.Glob(filepath.Join(slot, grubMarkerPrefix+"*"))
	if err != nil || len(markers) != 1 {
		t.Fatalf("markers of the new slot = %v, %v", markers, err)
	}
	for _, dir := range []string{"ubuntu", "BOOT"} {
		requireESPFile(t, esp, "EFI/"+dir+"/grub.cfg", abTrialConfig(grubMarkerPrefix+"00ff", "/etc/booty/"+filepath.Base(markers[0])))
	}
	if hasCommandName(cmd.calls, "chroot") {
		t.Fatal("the upgrade ran grub-install")
	}
}

// The signed GRUB of some releases reads EFI/ubuntu/grub.cfg, which is written
// first. When the next write fails, it must not start the new slot.
func TestStageABTrialFailureLeavesFlagOff(t *testing.T) {
	esp := t.TempDir()
	writeVendorESP(t, esp)
	writeFile(t, filepath.Join(esp, abTrialEnv), "booty_trial=1\n") // of an earlier trial
	mustMkdir(t, filepath.Join(esp, "EFI/BOOT/grub.cfg"), 0o755)
	if err := writeABTrial(esp, grubMarkerPrefix+"aa", grubMarkerPrefix+"bb"); err == nil {
		t.Fatal("no error for a grub.cfg that cannot be written")
	}
	if env, err := os.ReadFile(filepath.Join(esp, abTrialEnv)); err != nil || strings.Contains(string(env), "booty_trial=1") {
		t.Fatalf("flag = %q, %v", env, err)
	}
}

// A failed stage-ab-trial must not leave a host that starts the new slot.
func TestStageABTrialClearsFlagWhenUnmountFails(t *testing.T) {
	cfg := abSecureBootConfig(true)
	cfg.Provision.AB.FirmwareTrial = true
	o := newTestOrchestrator(t, cfg, &mockProvider{})
	o.targetDisk, o.bootPartition, o.rootPartition = "/dev/sda", "/dev/sda1", "/dev/sda3"
	esp, active := t.TempDir(), t.TempDir()
	writeVendorESP(t, esp)
	mustMkdir(t, filepath.Join(active, "etc/booty"), 0o755)
	fakeMounts(t, map[string]string{"/dev/sda1": esp, "/dev/sda2": active, "/dev/sda3": t.TempDir()})
	busy, unmount := errors.New("busy"), unmountPart
	unmountPart = func(mgr *disk.Manager, dir string) error {
		err := unmount(mgr, dir)
		if env, _ := os.ReadFile(filepath.Join(esp, abTrialEnv)); strings.Contains(string(env), "booty_trial=1") {
			err = busy
		}
		return err
	}
	if err := o.stageABTrial(context.Background()); !errors.Is(err, busy) {
		t.Fatalf("err = %v", err)
	}
	if env, err := os.ReadFile(filepath.Join(esp, abTrialEnv)); err != nil || !strings.Contains(string(env), "booty_trial=0\n") {
		t.Fatalf("flag = %q, %v", env, err)
	}
}

// The flag is the last change. A step that fails after it, or a slot that is
// still mounted, would leave a host that starts an unfinished slot.
func TestStageABTrialRunsLast(t *testing.T) {
	steps := newTestOrchestrator(t, &config.MachineConfig{}, &mockProvider{}).provisionSteps()
	stage := requireStepIndex(t, steps, "stage-ab-trial")
	if before, after := steps[stage-1].Name, steps[stage+1].Name; before != "teardown-chroot" || after != "report-success" {
		t.Fatalf("stage-ab-trial runs between %s and %s", before, after)
	}
}

// A second upgrade must not write the shim and GRUB that work.
func TestInstallSignedLoaderKeepsEqualFiles(t *testing.T) {
	esp := t.TempDir()
	_, grub, removable := writeVendorESP(t, esp)
	install := func() (infos []os.FileInfo) {
		t.Helper()
		if err := installSignedLoader(esp, "", "ubuntu", runtime.GOARCH, "config"); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{grub, removable, "grub.cfg"} {
			info, err := os.Stat(filepath.Join(esp, "EFI/BOOT", name))
			if err != nil {
				t.Fatal(err)
			}
			infos = append(infos, info)
		}
		return infos
	}
	first := install()
	for i, info := range install() {
		if !os.SameFile(first[i], info) {
			t.Errorf("%s was replaced", info.Name())
		}
	}
}

// A failed mount of efivarfs must not skip the check of the image.
func TestCheckSecureBootLoaderWithoutEFIVars(t *testing.T) {
	firmware := t.TempDir()
	t.Cleanup(SetEFIFirmwarePathForTest(firmware))
	oldDir, oldMarkers, oldProbe := reportEFIVarsDir, containerMarkers, hasSignedBootLoader
	reportEFIVarsDir, containerMarkers = filepath.Join(firmware, "efivars"), nil
	var probeErr error
	hasSignedBootLoader = func(context.Context, string) (bool, error) { return false, probeErr }
	t.Cleanup(func() { reportEFIVarsDir, containerMarkers, hasSignedBootLoader = oldDir, oldMarkers, oldProbe })

	check := func(preserve bool) error {
		o := newTestOrchestrator(t, abSecureBootConfig(preserve), &mockProvider{})
		return o.checkSecureBootLoader(context.Background())
	}
	if err := check(false); !errors.Is(err, errNoSignedLoader) {
		t.Fatalf("installation without EFI variables: %v", err)
	}
	if err := check(true); err != nil {
		t.Fatalf("upgrade without EFI variables: %v", err)
	}
	probeErr = image.ErrQCOW2BootLoader
	if err := check(false); !isPermanent(err) || codeFor("check-secureboot-loader", err) != codeNoSignedLoader {
		t.Fatalf("qcow2 image: %v", err)
	}
	probeErr = errors.New("connection reset")
	if err := check(false); err == nil || isPermanent(err) || codeFor("check-secureboot-loader", err) != "BOOTY-EFI-015" {
		t.Fatalf("download error: %v", err)
	}
	// Firmware without Secure Boot has other variables.
	mustMkdir(t, reportEFIVarsDir, 0o755)
	writeFile(t, filepath.Join(reportEFIVarsDir, "BootOrder-8be4df61-93ca-11d2-aa0d-00e098032b8c"), "x")
	if err := check(false); err != nil {
		t.Fatalf("firmware without Secure Boot: %v", err)
	}
}
