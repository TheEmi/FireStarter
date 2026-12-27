package storage

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVolumeCreateGrow(t *testing.T) {
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("e2fsprogs not installed")
	}
	p := filepath.Join(t.TempDir(), "vol", "v.ext4")
	if err := CreateVolume(p, 64, "data", false); err != nil {
		t.Fatal(err)
	}
	if n, _ := SizeMB(p); n != 64 {
		t.Fatalf("size %d", n)
	}
	if a := Allocated(p); a <= 0 || a >= 64*MiB {
		t.Fatalf("sparse volume allocated %d bytes", a)
	}
	if err := CreateVolume(p, 64, "data", false); err == nil {
		t.Fatal("overwrote an existing volume")
	}
	if err := GrowVolume(p, 32, false); err == nil {
		t.Fatal("shrink accepted")
	}
	if err := GrowVolume(p, 128, false); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("dumpe2fs", "-h", p).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	// 128 MiB with 1 KiB or 4 KiB blocks
	if !strings.Contains(string(out), "Block count:              131072") && !strings.Contains(string(out), "Block count:              32768") {
		t.Fatalf("filesystem not grown:\n%s", out)
	}
	pre := filepath.Join(t.TempDir(), "p.ext4")
	if err := CreateVolume(pre, 32, "pre", true); err != nil {
		t.Fatal(err)
	}
	if Allocated(pre) < 32*MiB {
		t.Fatal("preallocated volume is sparse")
	}
}

func TestRotate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "console.log")
	os.WriteFile(p, []byte(strings.Repeat("a", 900)+strings.Repeat("b", 100)), 0o644)
	if rotated, _ := RotateCopyTruncate(p, 2000); rotated {
		t.Fatal("rotated below the limit")
	}
	rotated, err := RotateCopyTruncate(p, 100)
	if err != nil || !rotated {
		t.Fatal(rotated, err)
	}
	if fi, _ := os.Stat(p); fi.Size() != 0 {
		t.Fatal("not truncated")
	}
	old, _ := os.ReadFile(p + ".1")
	if string(old) != strings.Repeat("b", 100) {
		t.Fatalf("rotated file keeps %q", old)
	}
}

func TestPunchZeros(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mem")
	data := make([]byte, 64<<20) // 64 MiB, one data page every 16 MiB plus a partial tail
	for _, off := range []int{0, 16 << 20, 32<<20 + 100} {
		copy(data[off:], "not zero")
	}
	data = append(data, 'x') // file size not a multiple of the block size
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if Allocated(p) < 64<<20 {
		t.Skip("filesystem made the file sparse on write")
	}
	freed, err := PunchZeros(p)
	if err != nil {
		t.Fatal(err)
	}
	if freed == 0 {
		t.Skip("filesystem does not punch holes")
	}
	if a := Allocated(p); a > 1<<20 {
		t.Fatalf("still %d bytes allocated after punching", a)
	}
	got, _ := os.ReadFile(p)
	if !bytes.Equal(got, data) {
		t.Fatal("contents changed")
	}
}
