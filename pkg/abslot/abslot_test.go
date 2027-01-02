package abslot

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newESP(t *testing.T) string {
	t.Helper()
	esp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(esp, "EFI/BOOT"), 0o755); err != nil {
		t.Fatal(err)
	}
	return esp
}

func TestSelection(t *testing.T) {
	esp := newESP(t)
	path := filepath.Join(esp, EnvFile("aa"))
	if _, err := ReadSelection(esp, "aa"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("without a file: %v", err)
	}
	var first os.FileInfo
	for _, want := range []Selection{{Slot: A}, {Slot: A, Try: B}, {Slot: B}} {
		if err := WriteSelection(esp, "aa", want); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadSelection(esp, "aa"); err != nil || got != want {
			t.Fatalf("got %+v, %v; want %+v", got, err, want)
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() != envSize {
			t.Fatalf("size %v, %v", info, err)
		}
		if first == nil {
			first = info
		}
		if !os.SameFile(first, info) {
			t.Error("the file was replaced instead of overwritten")
		}
	}
	for _, bad := range []Selection{{}, {Slot: "c"}, {Slot: A, Try: "c"}} {
		if err := WriteSelection(esp, "aa", bad); err == nil {
			t.Errorf("wrote %+v", bad)
		}
	}
	for name, data := range map[string]string{
		"empty": "", "zeros": strings.Repeat("\x00", envSize), "no header": "booty_slot=a\n", "bad slot": envHeader + "booty_slot=c\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSelection(esp, "aa"); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: %v", name, err)
		}
		if err := WriteSelection(esp, "aa", Selection{Slot: B}); err != nil {
			t.Errorf("repair %s: %v", name, err)
		}
	}
	// GRUB itself writes the value with its own padding.
	if err := os.WriteFile(path, []byte(envHeader+"booty_slot=b\nbooty_try=-\n"+strings.Repeat("#", 970)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSelection(esp, "aa"); err != nil || got != (Selection{Slot: B}) {
		t.Errorf("file of GRUB: %+v, %v", got, err)
	}
}

func TestWriteSelectionCreatesDirectory(t *testing.T) {
	esp, want := t.TempDir(), Selection{Slot: "b"}
	if err := WriteSelection(esp, "aa", want); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSelection(esp, "aa"); err != nil || got != want {
		t.Fatalf("selection = %+v, %v", got, err)
	}
}

func TestHasMarkerStaysInSlot(t *testing.T) {
	slot, other := t.TempDir(), t.TempDir()
	marker := Marker("aa", "b")
	for _, dir := range []string{filepath.Join(slot, "etc"), filepath.Join(other, "etc/booty")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if found, err := HasMarker(other, marker); err != nil || !found {
		t.Fatalf("marker in the slot: %v, %v", found, err)
	}
	if err := os.Symlink(filepath.Join(other, "etc/booty"), filepath.Join(slot, "etc/booty")); err != nil {
		t.Fatal(err)
	}
	if found, err := HasMarker(slot, marker); err == nil || found {
		t.Fatalf("marker outside the slot: %v, %v", found, err)
	}
}

func TestFiles(t *testing.T) {
	dir := newESP(t)
	for _, name := range []string{"grubx64.efi", "grubaa64.efi", "shimx64.efi"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Files(dir, "grub*.efi")
	if err != nil || len(got) != 2 || got[0] != filepath.Join(dir, "grubaa64.efi") {
		t.Errorf("files = %v, %v", got, err)
	}
	if got, err := Files(filepath.Join(dir, "missing"), "*"); err != nil || len(got) != 0 {
		t.Errorf("missing directory: %v, %v", got, err)
	}
	if _, err := Files(filepath.Join(dir, "shimx64.efi"), "*"); err == nil {
		t.Error("a directory that cannot be read has no error")
	}
}

func TestInstallationID(t *testing.T) {
	for text, want := range map[string]string{
		GRUBConfig("0af3"):                   "0af3",
		HandoffConfig(MarkerPrefix + "0af3"): "",
		"":                                   "",
	} {
		if got := InstallationID([]byte(text)); got != want {
			t.Errorf("InstallationID = %q, want %q", got, want)
		}
	}
	if !strings.HasSuffix(GRUBConfig("aa"), HandoffTail) {
		t.Error("GRUBConfig does not end with HandoffTail")
	}
}
