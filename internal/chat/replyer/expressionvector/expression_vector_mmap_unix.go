//go:build unix

package expressionvector

import (
	"os"

	"golang.org/x/sys/unix"
)

func mmapExpressionVectors(file *os.File, length int) ([]byte, func(), error) {
	data, err := unix.Mmap(int(file.Fd()), 0, length, unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return data, func() { _ = unix.Munmap(data) }, nil
}
