// Package storage handles persistent volumes (ext4 image files) and disk
// accounting helpers.
package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const MiB = 1 << 20

// VolumePath is where a volume's image file lives.
func VolumePath(dataDir, appID, volID string) string {
	return filepath.Join(dataDir, "volumes", appID, volID+".ext4")
}

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CreateVolume makes a new ext4 image of sizeMB. With preallocate the blocks are
// reserved on the host (fallocate), otherwise the file is sparse.
func CreateVolume(path string, sizeMB int, label string, preallocate bool) error {
	return CreateVolumeFrom(path, sizeMB, label, preallocate, "")
}

// CreateVolumeFrom is CreateVolume with the filesystem filled from srcDir
// (mkfs.ext4 -d: no mount involved). Owners, modes and symlinks are kept.
func CreateVolumeFrom(path string, sizeMB int, label string, preallocate bool, srcDir string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("volume file %s already exists", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	size := int64(sizeMB) * MiB
	err = f.Truncate(size)
	f.Close()
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("allocate volume: %w", err)
	}
	if len(label) > 16 {
		label = label[:16]
	}
	// lazy init keeps creation fast for large sparse images.
	args := []string{"-F", "-q", "-L", label, "-E", "lazy_itable_init=1,lazy_journal_init=1"}
	if srcDir != "" {
		args = append(args, "-d", srcDir)
	}
	if err := run("mkfs.ext4", append(args, path)...); err != nil {
		os.Remove(path)
		if srcDir != "" && strings.Contains(err.Error(), "Could not allocate block") {
			return fmt.Errorf("the files don't fit in %d MiB: make the volume bigger", sizeMB)
		}
		return err
	}
	if preallocate {
		// After mkfs: mke2fs punches holes while zeroing its tables.
		if err := fallocate(path, size); err != nil {
			os.Remove(path)
			return fmt.Errorf("preallocate volume: %w", err)
		}
	}
	return nil
}

// fallocate reserves every block of the file without changing its contents.
func fallocate(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return syscall.Fallocate(int(f.Fd()), 0, 0, size)
}

// PunchZeros deallocates every all-zero 4 KiB block of the file, keeping its
// size and contents: the zeros become holes, which read back as zeros.
// Firecracker writes memory snapshots densely, so guest memory that was never
// touched, or that a balloon returned to the host, costs disk until punched.
// It returns how many bytes were freed. Filesystems without hole punching
// are not an error: nothing is freed.
func PunchZeros(path string) (int64, error) {
	const (
		block     = 4096
		keepSize  = 0x01 // FALLOC_FL_KEEP_SIZE
		punchHole = 0x02 // FALLOC_FL_PUNCH_HOLE
	)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	before := Allocated(path)
	zero := make([]byte, block)
	buf := make([]byte, 4<<20)
	var off, runStart int64 = 0, -1
	punch := func(end int64) error {
		if runStart < 0 {
			return nil
		}
		err := syscall.Fallocate(int(f.Fd()), punchHole|keepSize, runStart, end-runStart)
		runStart = -1
		return err
	}
	for {
		n, rerr := io.ReadFull(f, buf)
		for i := 0; i < n; i += block {
			end := min(i+block, n)
			if bytes.Equal(buf[i:end], zero[:end-i]) {
				if runStart < 0 {
					runStart = off + int64(i)
				}
			} else if err := punch(off + int64(i)); err != nil {
				return 0, punchErr(err)
			}
		}
		off += int64(n)
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	if err := punch(off); err != nil {
		return 0, punchErr(err)
	}
	return max(0, before-Allocated(path)), nil
}

func punchErr(err error) error {
	if errors.Is(err, syscall.EOPNOTSUPP) {
		return nil
	}
	return fmt.Errorf("punch holes: %w", err)
}

// SizeMB returns the current size of a volume image.
func SizeMB(path string) (int, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return int(fi.Size() / MiB), nil
}

// GrowVolume enlarges the image and its filesystem. The VM must not be running.
// Shrinking is refused: it would need an offline shrink that can lose data.
func GrowVolume(path string, sizeMB int, preallocate bool) error {
	cur, err := SizeMB(path)
	if err != nil {
		return err
	}
	if sizeMB < cur {
		return fmt.Errorf("volumes cannot shrink (%d MiB → %d MiB)", cur, sizeMB)
	}
	if sizeMB == cur {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	size := int64(sizeMB) * MiB
	err = f.Truncate(size)
	f.Close()
	if err != nil {
		return err
	}
	// e2fsck exits 1 when it fixed something; resize2fs requires a checked fs.
	if out, err := exec.Command("e2fsck", "-f", "-p", path).CombinedOutput(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := run("resize2fs", path); err != nil {
		return err
	}
	if preallocate {
		return fallocate(path, size)
	}
	return nil
}

// Allocated returns bytes actually occupied on the host (sparse-aware).
func Allocated(path string) int64 {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0
	}
	return st.Blocks * 512
}

// DirSize sums allocated bytes below dir.
func DirSize(dir string) int64 {
	var total int64
	type inode struct{ dev, ino uint64 }
	seen := map[inode]bool{} // hard links (VM disks in jails) count once
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				k := inode{uint64(st.Dev), st.Ino}
				if seen[k] {
					return nil
				}
				seen[k] = true
			}
		}
		total += Allocated(p)
		return nil
	})
	return total
}

// Free returns available and total bytes of the filesystem holding path.
func Free(path string) (free, total uint64) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0, 0
	}
	return st.Bavail * uint64(st.Bsize), st.Blocks * uint64(st.Bsize)
}

// RotateCopyTruncate copies a log that a running process appends to (O_APPEND)
// into path+".1" and truncates the original in place, so the writer keeps its fd.
func RotateCopyTruncate(path string, maxBytes int64) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= maxBytes {
		return false, nil
	}
	src, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer src.Close()
	dst, err := os.Create(path + ".1")
	if err != nil {
		return false, err
	}
	// Keep only the newest maxBytes in the rotated file.
	if fi.Size() > maxBytes {
		src.Seek(fi.Size()-maxBytes, io.SeekStart)
	}
	_, err = io.Copy(dst, src)
	dst.Close()
	if err != nil {
		return false, err
	}
	return true, os.Truncate(path, 0)
}
