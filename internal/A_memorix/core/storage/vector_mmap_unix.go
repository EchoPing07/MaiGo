//go:build unix

package storage

import (
	"os"

	"golang.org/x/sys/unix"
)

type readOnlyMapping struct {
	data []byte
}

func mapFileReadOnly(file *os.File, size int64) (*readOnlyMapping, error) {
	if file == nil || size <= 0 {
		return nil, nil
	}
	maxInt := int64(^uint(0) >> 1)
	if size > maxInt {
		return nil, nil
	}
	data, err := unix.Mmap(int(file.Fd()), 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	_ = unix.Madvise(data, unix.MADV_SEQUENTIAL)
	return &readOnlyMapping{data: data}, nil
}

func (m *readOnlyMapping) Bytes() []byte {
	if m == nil {
		return nil
	}
	return m.data
}

func (m *readOnlyMapping) Close() error {
	if m == nil || m.data == nil {
		return nil
	}
	err := unix.Munmap(m.data)
	m.data = nil
	return err
}
