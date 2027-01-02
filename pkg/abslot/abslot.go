// Package abslot is how the boot loader on the EFI system partition (ESP)
// selects an A/B root slot. BOOTy writes the files, GRUB reads them on every
// firmware boot, and booty-ab-confirm changes the selected slot.
//
// Each slot has a marker file with a fixed name. An environment file on the
// ESP holds the selected slot. It is always overwritten in place: FAT has no
// journal, but a disk writes a single sector completely or not at all, so a
// power loss leaves the old or the new value.
package abslot

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The slots.
const (
	A = "a"
	B = "b"
)

const (
	// MarkerPrefix is the path of the marker files by which GRUB finds a root
	// slot; the rest of the name is hexadecimal.
	MarkerPrefix = "/etc/booty/grub-target-"
	// StateFile is the file in each slot that says how BOOTy installed it.
	StateFile = "/etc/booty/ab-slot.env"
	// HandoffTail ends every grub.cfg of BOOTy on the ESP. A file without it
	// was not written completely.
	HandoffTail = "configfile ($booty_root)/boot/grub/grub.cfg\n"

	envPrefix = "EFI/BOOT/booty-ab-"
	envHeader = "# GRUB Environment Block\n"
	// envSize is the fixed size of a GRUB environment block.
	envSize = 1024
	noTry   = "-"
)

var envName = regexp.MustCompile(`/` + envPrefix + `([0-9a-f]+)\.env\b`)

// Marker returns the path of the marker file of slot in the installation id.
func Marker(id, slot string) string {
	return MarkerPrefix + id + "0" + slot // the slot letters are hexadecimal
}

// HasMarker reports whether root has the marker file. It is false for a
// directory and for a symlink, which GRUB may not be able to open. A directory
// that leads out of root is an error.
func HasMarker(root, marker string) (bool, error) {
	slot, err := os.OpenRoot(root)
	if err != nil {
		return false, fmt.Errorf("open the root slot: %w", err)
	}
	defer func() { _ = slot.Close() }()
	info, err := slot.Lstat(strings.TrimPrefix(marker, "/"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking for the GRUB marker: %w", err)
	}
	return info.Mode().IsRegular(), nil
}

// Files returns the files of dir whose name matches pattern, sorted. A missing
// dir has none. filepath.Glob is no replacement: it hides read errors.
func Files(dir, pattern string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list files: %w", err)
	}
	var files []string
	for _, e := range entries {
		match, err := filepath.Match(pattern, e.Name())
		if err != nil {
			return nil, fmt.Errorf("list files %q: %w", pattern, err)
		}
		if match {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	return files, nil
}

// EnvFile returns the path of the environment file below the ESP. The id in
// its name keeps GRUB from reading the one of another disk.
func EnvFile(id string) string { return envPrefix + id + ".env" }

// InstallationID returns the id in a grub.cfg of GRUBConfig, or "".
func InstallationID(grubCfg []byte) string {
	if m := envName.FindSubmatch(grubCfg); m != nil {
		return string(m[1])
	}
	return ""
}

// Selection is the content of the environment file.
type Selection struct {
	// Slot is the slot that the firmware starts.
	Slot string
	// Try is a slot that the next firmware boot starts once, or "".
	Try string
}

func valid(slot string) bool { return slot == A || slot == B }

// encode returns the environment block. The values have a fixed length and
// are in the first sector.
func (s Selection) encode() []byte {
	try := s.Try
	if try == "" {
		try = noTry
	}
	text := envHeader + "booty_slot=" + s.Slot + "\nbooty_try=" + try + "\n"
	return append([]byte(text), bytes.Repeat([]byte("#"), envSize-len(text))...)
}

// ErrDamaged is an environment file that GRUB does not follow: it then starts
// the first complete slot.
var ErrDamaged = errors.New("the environment file of the A/B boot loader is damaged")

// ReadSelection reads the environment file on the mounted ESP.
func ReadSelection(esp, id string) (Selection, error) {
	data, err := os.ReadFile(filepath.Join(esp, EnvFile(id)))
	if err != nil {
		return Selection{}, fmt.Errorf("read the selected A/B slot: %w", err)
	}
	var s Selection
	rest, ok := strings.CutPrefix(string(data), envHeader)
	for _, line := range strings.Split(rest, "\n") {
		if v, found := strings.CutPrefix(line, "booty_slot="); found {
			s.Slot = v
		} else if v, found := strings.CutPrefix(line, "booty_try="); found && valid(v) {
			s.Try = v
		}
	}
	if !ok || !valid(s.Slot) {
		return Selection{}, ErrDamaged
	}
	return s, nil
}

// WriteSelection writes the environment file on the mounted ESP and reads it
// back. It overwrites an existing file in place.
func WriteSelection(esp, id string, s Selection) (err error) {
	if !valid(s.Slot) || (s.Try != "" && !valid(s.Try)) {
		return fmt.Errorf("invalid A/B slot selection %+v", s)
	}
	path, want := filepath.Join(esp, EnvFile(id)), s.encode()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // FAT has no permissions
		return fmt.Errorf("directory of the A/B environment file: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat the A/B environment file: %w", err)
	}
	// Only a new or damaged file changes its size: GRUB does not follow it
	// before and after a power loss in this write.
	flags := os.O_RDWR
	if err != nil || info.Size() != envSize {
		flags |= os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644) //nolint:gosec // on the ESP, which has no symlinks; no secret
	if err != nil {
		return fmt.Errorf("open the A/B environment file: %w", err)
	}
	_, err = f.WriteAt(want, 0)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write the selected A/B slot: %w", err)
	}
	if flags&os.O_CREATE != 0 {
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	got, err := os.ReadFile(path) //nolint:gosec // as above
	if err != nil || !bytes.Equal(got, want) {
		return errors.Join(errors.New("the A/B environment file is not as written"), err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // as above
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}

func search(marker string) string {
	return "search --no-floppy --set=booty_root --file " + marker + "\n"
}

// HandoffConfig is the grub.cfg on the ESP that starts the root with marker.
func HandoffConfig(marker string) string {
	return search(marker) + "set prefix=($booty_root)/boot/grub\n" + HandoffTail
}

// GRUBConfig is the grub.cfg on the ESP of an A/B host. It starts the slot in
// booty_try once, but only after GRUB could clear the value, otherwise the
// slot in booty_slot, otherwise the first slot that has its marker. It has no
// other state, so it stays the same for the life of the installation. An upgrade
// refuses a changed file (BOOTY-EFI-018): a new version of this text must accept
// the old one.
func GRUBConfig(id string) string {
	a, b := search(Marker(id, A)), search(Marker(id, B))
	slotOf := func(variable string) string {
		return `if [ -z "$booty_root" ]; then
  if [ "$` + variable + `" = "a" ]; then
    ` + a + `  elif [ "$` + variable + `" = "b" ]; then
    ` + b + `  fi
fi
`
	}
	return `search --no-floppy --set=booty_esp --file /` + EnvFile(id) + `
set booty_env=($booty_esp)/` + EnvFile(id) + `
set booty_slot=
set booty_try=
set booty_once=
load_env -f $booty_env booty_slot booty_try
if [ "$booty_slot" = "a" -o "$booty_slot" = "b" ]; then
  if [ "$booty_try" = "a" -o "$booty_try" = "b" ]; then
    set booty_once=$booty_try
    set booty_try=-
    if save_env -f $booty_env booty_try; then true; else set booty_once=; fi
  fi
fi
` + slotOf("booty_once") + slotOf("booty_slot") + `if [ -z "$booty_root" ]; then
  ` + a + `fi
if [ -z "$booty_root" ]; then
  ` + b + `fi
set prefix=($booty_root)/boot/grub
` + HandoffTail
}
