//go:build windows

package storage

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

type readOnlyMapping struct {
	handle windows.Handle
	addr   uintptr
	data   []byte
}

func mapFileReadOnly(file *os.File, size int64) (*readOnlyMapping, error) {
	if file == nil || size <= 0 {
		return nil, nil
	}
	maxInt := int64(^uint(0) >> 1)
	if size > maxInt {
		return nil, nil
	}
	high := uint32(uint64(size) >> 32)
	low := uint32(uint64(size) & 0xFFFFFFFF)
	h, err := windows.CreateFileMapping(windows.Handle(file.Fd()), nil, windows.PAGE_READONLY, high, low, nil)
	if err != nil {
		return nil, err
	}
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	ptr := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	data := unsafe.Slice((*byte)(ptr), int(size))
	return &readOnlyMapping{handle: h, addr: addr, data: data}, nil
}

func (m *readOnlyMapping) Bytes() []byte {
	if m == nil {
		return nil
	}
	return m.data
}

func (m *readOnlyMapping) Close() error {
	if m == nil {
		return nil
	}
	var firstErr error
	if m.addr != 0 {
		if err := windows.UnmapViewOfFile(m.addr); err != nil && firstErr == nil {
			firstErr = err
		}
		m.addr = 0
		m.data = nil
	}
	if m.handle != 0 {
		if err := windows.CloseHandle(m.handle); err != nil && firstErr == nil {
			firstErr = err
		}
		m.handle = 0
	}
	return firstErr
}
