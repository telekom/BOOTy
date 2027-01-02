//go:build linux

package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A removable drive without a medium (BMC virtual floppy) has nothing to wipe.
// A fixed disk that reports no size is broken and must not be skipped.
func TestWipeAllDisksWithoutMedium(t *testing.T) {
	for removable, wantErr := range map[string]bool{"1": false, "0": true} {
		sys := t.TempDir()
		dir := filepath.Join(sys, "block", "sdb")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{"size": "0\n", "removable": removable + "\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := newMockCommander()
		cmd.setResult("wipefs -af", nil, errors.New("no medium found"))
		_, err := newManagerWithSysfs(cmd, sys).WithQuickWipe(true).WipeAllDisks(context.Background())
		if (err != nil) != wantErr || (wantErr && !strings.Contains(err.Error(), "/dev/sdb")) {
			t.Errorf("removable=%s: WipeAllDisks() = %v, want error %v", removable, err, wantErr)
		}
	}
}
