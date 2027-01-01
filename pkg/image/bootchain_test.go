//go:build linux

package image

import (
	"bytes"
	"errors"
	"io"
	"testing"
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

// A slow download before the disk wipe must not trigger the watchdog.
func TestHasSignedBootLoaderReportsProgress(t *testing.T) {
	oldInterval := progressTickInterval
	progressTickInterval = time.Millisecond
	t.Cleanup(func() { progressTickInterval = oldInterval })
	p := &progressCounter{}
	watchdog.Activate(p)
	t.Cleanup(func() { watchdog.Activate(nil) })
	if _, err := hasSignedBootLoader(t.Context(), &waitingReader{Reader: bytes.NewReader(testGPTImage(t)), p: p}, []string{"ubuntu"}, []string{"shimx64.efi"}); err != nil {
		t.Fatal(err)
	}
}

func TestHasSignedBootLoader(t *testing.T) {
	loaders := []string{"shimx64.efi", "grubx64.efi"}
	vendors := []string{"ubuntu", "debian"}
	for name, tc := range map[string]struct {
		entries []string
		want    bool
	}{
		"complete":  {[]string{"UBUNTU     ", "SHIMX64 EFI", "GRUBX64 EFI"}, true},
		"no vendor": {[]string{"FEDORA     ", "SHIMX64 EFI", "GRUBX64 EFI"}, false},
		"no shim":   {[]string{"DEBIAN     ", "GRUBX64 EFI"}, false},
		"deleted":   {[]string{"DEBIAN     ", "\xe5HIMX64 EFI", "GRUBX64 EFI"}, false},
		"empty":     {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			raw := testGPTImage(t)
			parts, err := parseGPTPartitions(raw)
			if err != nil {
				t.Fatal(err)
			}
			esp, ok := selectSourceBootPartition(parts)
			if !ok {
				t.Fatal("no ESP in the test image")
			}
			for i, entry := range tc.entries {
				copy(raw[esp.Start*gptSectorSize+int64(i*fatEntrySize):], entry)
			}
			got, err := hasSignedBootLoader(t.Context(), bytes.NewReader(raw), vendors, loaders)
			if err != nil || got != tc.want {
				t.Fatalf("hasSignedBootLoader = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
	if got, err := hasSignedBootLoader(t.Context(), bytes.NewReader(make([]byte, 4096)), vendors, loaders); got || err != nil {
		t.Fatalf("image without partitions = %v, %v", got, err)
	}
	raw := testGPTImage(t)
	if _, err := hasSignedBootLoader(t.Context(), bytes.NewReader(raw[:len(raw)/4]), vendors, loaders); err == nil {
		t.Fatal("a truncated image must fail")
	}
}
