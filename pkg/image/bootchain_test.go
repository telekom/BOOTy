//go:build linux

package image

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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
		"size": func(r io.Reader) error { _, err := efiPartitionSize(r); return err },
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

func TestEFIPartitionSize(t *testing.T) {
	raw := testGPTImage(t)
	parts, err := parseGPTPartitions(raw)
	if err != nil {
		t.Fatal(err)
	}
	esp, _ := selectSourceBootPartition(parts)
	if got, err := efiPartitionSize(bytes.NewReader(raw)); err != nil || got == 0 || got != esp.Size*gptSectorSize {
		t.Fatalf("efiPartitionSize = %d, %v; want %d sectors", got, err, esp.Size)
	}
	if got, err := efiPartitionSize(bytes.NewReader(make([]byte, 4096))); err != nil || got != 0 {
		t.Fatalf("image without partitions = %d, %v", got, err)
	}
}
