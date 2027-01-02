//go:build linux

package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// driveFixture returns a sysfs with the drive sdb. An empty removable means
// that the attribute does not exist.
func driveFixture(t *testing.T, size, removable string) string {
	t.Helper()
	sys := t.TempDir()
	dir := filepath.Join(sys, "block", "sdb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"size": size, "removable": removable} {
		if content == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return sys
}

// Only a removable drive without a medium (BMC virtual floppy) is left out. A
// USB stick with data, a broken fixed disk that reports no size and a drive
// whose attribute can not be read get the wipe.
func TestWipeAllDisksWithoutMedium(t *testing.T) {
	for _, tt := range []struct {
		name, size, removable string
		leftOut               bool
	}{
		{"removable without medium", "0", "1", true},
		{"removable with medium", "2048", "1", false},
		{"fixed without size", "0", "0", false},
		{"attribute not readable", "0", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newMockCommander()
			cmd.setResult("wipefs -af", nil, errors.New("defect"))
			m := newManagerWithSysfs(cmd, driveFixture(t, tt.size, tt.removable)).WithQuickWipe(true)
			_, err := m.WipeAllDisks(context.Background())
			if tt.leftOut {
				if !errors.Is(err, ErrNoDisk) || !slices.Equal(m.DrivesWithoutMedium(), []string{"/dev/sdb"}) {
					t.Fatalf("WipeAllDisks() = %v, without medium %v; want ErrNoDisk and sdb", err, m.DrivesWithoutMedium())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "/dev/sdb: defect") || len(m.DrivesWithoutMedium()) != 0 {
				t.Fatalf("WipeAllDisks() = %v, without medium %v; want the failed wipe of sdb", err, m.DrivesWithoutMedium())
			}
		})
	}
}
