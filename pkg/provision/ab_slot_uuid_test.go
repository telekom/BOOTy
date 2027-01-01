//go:build linux

package provision

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/telekom/BOOTy/pkg/config"
	"github.com/telekom/BOOTy/pkg/disk"
)

// slotUUIDCommander is a disk tool set for two ext4 slots.
type slotUUIDCommander struct {
	*mockCommander
	uuids   map[string]string
	changes int
}

func (c *slotUUIDCommander) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	device := args[len(args)-1]
	switch {
	case name == "blkid" && args[len(args)-2] == "TYPE":
		return []byte("ext4\n"), nil
	case name == "blkid":
		return []byte(c.uuids[device] + "\n"), nil
	case name == "tune2fs":
		c.changes++
		c.uuids[device] = args[1]
		return nil, nil
	}
	return c.mockCommander.Run(ctx, name, args...)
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
			o := newTestOrchestrator(t, cfg, &mockProvider{})
			o.disk = disk.NewManager(cmd)
			o.targetDisk, o.rootPartition = "/dev/sda", "/dev/sda3"
			grubCfg := filepath.Join(o.config.rootDir, "boot/grub/grub.cfg")
			mustMkdir(t, filepath.Dir(grubCfg), 0o755)
			writeFile(t, grubCfg, "search --fs-uuid "+image+"\nlinux root=UUID="+image+"\n")

			if err := o.checkFilesystem(context.Background()); err != nil {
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
