//go:build linux

package fileio

import (
	"os"

	"golang.org/x/sys/unix"
)

// DropCache asks Linux to release clean cached pages after a completed write.
func DropCache(file *os.File) {
	_ = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
}

// CloneFile creates a copy-on-write copy when the filesystem supports it.
func CloneFile(dst, src *os.File) bool {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil
}
