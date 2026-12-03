package expressionvector

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func mmapExpressionVectors(file *os.File, length int) ([]byte, func(), error) {
	mapping, err := windows.CreateFileMapping(windows.Handle(file.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		return nil, nil, err
	}
	defer windows.CloseHandle(mapping)
	view, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_READ, 0, 0, 0)
	if err != nil {
		return nil, nil, err
	}
	// MapViewOfFile returns an address in virtual memory owned by Windows.
	address := *(*unsafe.Pointer)(unsafe.Pointer(&view))
	return unsafe.Slice((*byte)(address), length), func() { _ = windows.UnmapViewOfFile(view) }, nil
}
