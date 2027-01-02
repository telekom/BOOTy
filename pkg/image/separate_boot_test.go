//go:build linux

package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The /boot partition of testGPTImage after addExtendedBoot, before the root
// like in the Ubuntu 24.04 cloud image.
const testBootStart, testBootSize = 3000 * gptSectorSize, 16 * gptSectorSize

func addExtendedBoot(raw []byte) {
	// The type BC13C2FF-59E6-4262-A352-B275FD6F7172 as it is on the disk.
	writeGPTEntry(raw, 15, []byte{
		0xff, 0xc2, 0x13, 0xbc, 0xe6, 0x59, 0x62, 0x42,
		0xa3, 0x52, 0xb2, 0x75, 0xfd, 0x6f, 0x71, 0x72,
	}, 3000, 3015, "")
	fillPartition(raw, 3000, 3015, 'K')
}

// putExt writes an ext4 superblock with 4 KiB blocks.
func putExt(raw []byte, start int, blocks, free uint64) {
	sb := raw[start+1024:][:1024]
	clear(sb)
	binary.LittleEndian.PutUint32(sb[4:], uint32(blocks))
	binary.LittleEndian.PutUint32(sb[12:], uint32(free))
	binary.LittleEndian.PutUint32(sb[24:], 2)
	binary.LittleEndian.PutUint16(sb[56:], 0xEF53)
	binary.LittleEndian.PutUint32(sb[96:], 0x80)
	binary.LittleEndian.PutUint32(sb[0x150:], uint32(blocks>>32))
	binary.LittleEndian.PutUint32(sb[0x158:], uint32(free>>32))
}

func TestInspectPartitionsBootUsage(t *testing.T) {
	raw := testGPTImage(t)
	addExtendedBoot(raw)
	inspect := func() *BootUsage {
		t.Helper()
		got, err := inspectPartitions(t.Context(), bytes.NewReader(raw), "", 0)
		if err != nil || !got.SeparateBoot {
			t.Fatalf("inspectPartitions = %+v, %v", got, err)
		}
		return got.Boot
	}
	if got := inspect(); got != nil {
		t.Fatalf("/boot without an ext file system: %+v", got)
	}
	putExt(raw, testBootStart, 1<<32+500, 400)
	if got := inspect(); got == nil || *got != (BootUsage{Size: testBootSize, Used: (1<<32 + 100) * 4096, RootUsed: 16 * gptSectorSize, RootSize: 16 * gptSectorSize}) {
		t.Fatalf("root without an ext file system: %+v", got)
	}
	putExt(raw, 4096*gptSectorSize, 300, 100)
	if got := inspect(); got == nil || got.RootUsed != 200*4096 {
		t.Fatalf("both ext4: %+v", got)
	}
	if _, err := inspectPartitions(t.Context(), bytes.NewReader(raw), "missing", 0); !errors.Is(err, ErrSourceRoot) {
		t.Fatal("a wrong label of the root must fail before the wipe")
	}
	if _, err := inspectPartitions(t.Context(), bytes.NewReader(raw[:4096*gptSectorSize]), "", 0); err == nil {
		t.Fatal("a truncated image must fail")
	}
	binary.LittleEndian.PutUint32(raw[testBootStart+1024+12:], 1<<31) // more free blocks than blocks
	binary.LittleEndian.PutUint32(raw[testBootStart+1024+0x158:], 2)
	if got := inspect(); got != nil {
		t.Fatalf("damaged superblock: %+v", got)
	}
	// The name "boot" next to an extended boot partition: which one is /boot?
	putExt(raw, testBootStart, 500, 400)
	if got := inspect(); got == nil {
		t.Fatal("one /boot partition was refused")
	}
	copy(raw[2*gptSectorSize+2*128:][:16], raw[2*gptSectorSize+128:][:16]) // the type of the root
	writeGPTEntry(raw, 2, nil, 5000, 5015, "boot")
	if got := inspect(); got != nil {
		t.Fatalf("two /boot partitions: %+v", got)
	}
}

// The first read gives the place and the hash of /boot, the second one must
// find the same bytes.
func TestReadBootComparesBothReads(t *testing.T) {
	raw := testGPTImage(t)
	addExtendedBoot(raw)
	boot := &BootImage{}
	dir := t.TempDir()
	target := ABTargets{RootPartition: filepath.Join(dir, "root"), SeparateBoot: boot}
	if err := os.WriteFile(target.RootPartition, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := streamABRaw(context.Background(), bytes.NewReader(raw), target, StreamOpts{}); err != nil {
		t.Fatal(err)
	}
	part := raw[testBootStart:][:testBootSize]
	if *boot != (BootImage{Start: testBootStart, Size: testBootSize, SHA256: sha256.Sum256(part)}) {
		t.Fatalf("boot = %+v", boot)
	}
	if root, err := os.ReadFile(target.RootPartition); err != nil || !bytes.Equal(root, raw[4096*gptSectorSize:][:16*gptSectorSize]) {
		t.Fatalf("root has %d bytes, %v", len(root), err)
	}
	file := filepath.Join(dir, "boot.img")
	if err := readBoot(t.Context(), bytes.NewReader(raw), *boot, file); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, part) {
		t.Fatalf("copy has %d bytes, %v", len(got), err)
	}

	content, table := bytes.Clone(raw), testGPTImage(t)
	content[testBootStart+testBootSize-1] = 'x'
	for name, image := range map[string][]byte{"another content": content, "another table": table, "no table": make([]byte, len(raw))} {
		if err := readBoot(t.Context(), bytes.NewReader(image), *boot, file); !errors.Is(err, errBootChanged) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := readBoot(t.Context(), bytes.NewReader(raw[:testBootStart+100]), *boot, file); err == nil {
		t.Error("a truncated second read must fail")
	}

	// Without the partition the result is empty, so nothing is merged.
	boot = &BootImage{}
	target.SeparateBoot = boot
	if err := streamABRaw(context.Background(), bytes.NewReader(table), target, StreamOpts{}); err != nil || boot.Size != 0 {
		t.Fatalf("boot = %+v, %v", boot, err)
	}
}
