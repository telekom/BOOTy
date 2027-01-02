//go:build linux

package image

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	"github.com/telekom/BOOTy/pkg/watchdog"
)

// waitingReader delivers the second part only after a progress report.
type waitingReader struct {
	io.Reader
	p     *progressCounter
	reads int
}

func (r *waitingReader) Read(b []byte) (int, error) {
	r.reads++
	for deadline := time.Now().Add(5 * time.Second); r.reads > 1 && r.p.n.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			return 0, errors.New("no watchdog progress")
		}
	}
	return r.Reader.Read(b)
}

// fakeESPMount replaces the mount, which needs root, and returns the copy of
// the partition.
func fakeESPMount(t *testing.T) (esp *[]byte) {
	t.Helper()
	esp = new([]byte)
	oldPath, oldTmpfs, oldESP := ramdiskPath, mountTmpfs, mountESPCopy
	ramdiskPath = filepath.Join(t.TempDir(), "ramdisk")
	mountTmpfs = func(string, string, string, uintptr, string) error { return nil }
	mountESPCopy = func(_ context.Context, file, _ string) (func(), error) {
		data, err := os.ReadFile(file)
		*esp = data
		return func() {}, err
	}
	t.Cleanup(func() { ramdiskPath, mountTmpfs, mountESPCopy = oldPath, oldTmpfs, oldESP })
	return esp
}

// A slow download before the disk wipe must not trigger the watchdog.
func TestInspectBootPartitionReportsProgress(t *testing.T) {
	fakeESPMount(t)
	oldInterval := progressTickInterval
	progressTickInterval = time.Millisecond
	t.Cleanup(func() { progressTickInterval = oldInterval })
	t.Cleanup(func() { watchdog.Activate(nil) })
	for name, read := range map[string]func(io.Reader) error{
		"inspect": func(r io.Reader) error {
			return inspectBootPartition(t.Context(), r, func(string) error { return nil })
		},
		"size": func(r io.Reader) error { _, err := inspectPartitions(r); return err },
	} {
		p := &progressCounter{}
		watchdog.Activate(p)
		if err := read(&waitingReader{Reader: iotest.HalfReader(bytes.NewReader(testGPTImage(t))), p: p}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestInspectImageESP in test/e2e/linux does the same with a real mount.
func TestInspectBootPartition(t *testing.T) {
	got := fakeESPMount(t)
	raw := testGPTImage(t)
	parts, err := parseGPTPartitions(raw)
	if err != nil {
		t.Fatal(err)
	}
	part, ok := selectSourceBootPartition(parts)
	if !ok {
		t.Fatal("no ESP in the test image")
	}
	esp := raw[part.Start*gptSectorSize:][:part.Size*gptSectorSize]
	copy(esp[len(esp)-20:], "end of the partition")
	want := errors.New("from inspect")
	if err := inspectBootPartition(t.Context(), bytes.NewReader(raw), func(string) error { return want }); !errors.Is(err, want) {
		t.Fatalf("err = %v, want the one of inspect", err)
	}
	if !bytes.Equal(*got, esp) {
		t.Fatalf("the copy has %d bytes and differs from the partition with %d", len(*got), len(esp))
	}
	if _, err := os.Stat(ramdiskPath); !os.IsNotExist(err) {
		t.Fatalf("the copy is still in RAM: %v", err)
	}

	fail := func(string) error { t.Error("inspect was called"); return nil }
	if err := inspectBootPartition(t.Context(), bytes.NewReader(make([]byte, 4096)), fail); err != nil {
		t.Fatalf("image without partitions: %v", err)
	}
	if err := inspectBootPartition(t.Context(), bytes.NewReader(raw[:len(raw)/4]), fail); err == nil {
		t.Fatal("a truncated image must fail")
	}
}

func TestInspectPartitions(t *testing.T) {
	raw := testGPTImage(t)
	parts, err := parseGPTPartitions(raw)
	if err != nil {
		t.Fatal(err)
	}
	esp, _ := selectSourceBootPartition(parts)
	if got, err := inspectPartitions(bytes.NewReader(raw)); err != nil || got.EFISize == 0 || got.EFISize != esp.Size*gptSectorSize || got.SeparateBoot {
		t.Fatalf("inspectPartitions = %+v, %v; want %d sectors", got, err, esp.Size)
	}
	// The type BC13C2FF-59E6-4262-A352-B275FD6F7172 as it is on the disk.
	writeGPTEntry(raw, 15, []byte{
		0xff, 0xc2, 0x13, 0xbc, 0xe6, 0x59, 0x62, 0x42,
		0xa3, 0x52, 0xb2, 0x75, 0xfd, 0x6f, 0x71, 0x72,
	}, 5000, 5007, "")
	if got, err := inspectPartitions(bytes.NewReader(raw)); err != nil || !got.SeparateBoot {
		t.Fatalf("image with an extended boot partition = %+v, %v", got, err)
	}
	// The copy refuses it as well, before it writes.
	target := ABTargets{BootPartition: filepath.Join(t.TempDir(), "esp"), RootPartition: filepath.Join(t.TempDir(), "root")}
	if err := streamABRaw(context.Background(), bytes.NewReader(raw), target, StreamOpts{}); !errors.Is(err, ErrSeparateBoot) {
		t.Fatalf("streamABRaw = %v", err)
	}
	for _, path := range []string{target.BootPartition, target.RootPartition} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: err = %v, want no write", path, err)
		}
	}
	if got, err := inspectPartitions(bytes.NewReader(make([]byte, 4096))); err != nil || got != (Partitions{}) {
		t.Fatalf("image without partitions = %+v, %v", got, err)
	}
}

// A qcow2 image is only readable after its conversion, so this is its only check.
func TestCopyABPayloadRefusesSeparateBoot(t *testing.T) {
	oldRun := runCmd
	t.Cleanup(func() { runCmd = oldRun })
	var calls []string
	runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name)
		switch name {
		case "losetup":
			return []byte("/dev/loop9\n"), nil
		case "sfdisk":
			return []byte(`{"partitiontable":{"partitions":[` +
				`{"node":"/dev/loop9p1","start":2048,"size":8,"type":"` + linuxFilesystemGUID + `"},` +
				`{"node":"/dev/loop9p16","start":4096,"size":8,"type":"` + extendedBootGUID + `"}]}}`), nil
		}
		return nil, errors.New("unexpected command")
	}
	target := ABTargets{BootPartition: filepath.Join(t.TempDir(), "esp"), RootPartition: filepath.Join(t.TempDir(), "root")}
	if err := copyABPayload(context.Background(), "image.raw", target); !errors.Is(err, ErrSeparateBoot) {
		t.Fatalf("copyABPayload = %v, commands %v", err, calls)
	}
	if want := []string{"losetup", "sfdisk", "losetup"}; !slices.Equal(calls, want) { // attach, read, detach
		t.Fatalf("commands %v, want %v", calls, want)
	}
	for _, path := range []string{target.BootPartition, target.RootPartition} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: err = %v, want no write", path, err)
		}
	}
}

func TestHasSeparateBoot(t *testing.T) {
	esp := sfdiskPartition{Type: efiSystemPartitionGUID, Name: "boot"}
	boot := sfdiskPartition{Type: linuxFilesystemGUID, Name: "Boot"}
	root := sfdiskPartition{Type: linuxFilesystemGUID, Name: "root"}
	for _, tc := range []struct {
		name  string
		parts []sfdiskPartition
		want  bool
	}{
		{"root and ESP named boot", []sfdiskPartition{esp, root}, false},
		{"Linux partition named boot", []sfdiskPartition{esp, boot, root}, true},
		{"next to an x86-64 root", []sfdiskPartition{esp, boot, {Type: linuxRootX86_64GUID}}, true},
		{"next to an arm64 root", []sfdiskPartition{esp, boot, {Type: linuxRootARM64GUID}}, true},
		{"next to LVM", []sfdiskPartition{esp, boot, {Type: linuxLVMGUID}}, true},
		{"only a root", []sfdiskPartition{esp, root}, false},
		{"root and data", []sfdiskPartition{esp, root, {Type: linuxFilesystemGUID, Name: "data"}}, false},
		{"x86-64 root and data", []sfdiskPartition{esp, {Type: linuxRootX86_64GUID}, {Type: linuxFilesystemGUID, Name: "data"}}, false},
		{"root and LVM", []sfdiskPartition{esp, root, {Type: linuxLVMGUID}}, false},
		{"LUKS root", []sfdiskPartition{esp, {Type: "CA7D7CCB-63ED-4C53-861C-1742536059CC"}}, false},
		{"RAID members", []sfdiskPartition{esp, {Type: "A19D880F-05FC-4D3B-A006-743F0F84911E"}, {Type: "A19D880F-05FC-4D3B-A006-743F0F84911E"}}, false},
		{"the only Linux partition has the name boot", []sfdiskPartition{esp, boot}, false},
		{"MBR type", []sfdiskPartition{{Type: linuxFilesystemMBRType}, {Type: extendedBootMBRType}}, true},
	} {
		if got := hasSeparateBoot(tc.parts); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}
