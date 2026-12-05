package fileio

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
)

// LinkMatchingContent links a regular, immutable cache file after checking its bytes.
func LinkMatchingContent(source, target string, content []byte) bool {
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	file, err := os.Open(source)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false
	}
	var buffer [32 * 1024]byte
	for remaining := content; len(remaining) > 0; {
		block := buffer[:min(len(buffer), len(remaining))]
		if _, err := io.ReadFull(file, block); err != nil || !bytes.Equal(block, remaining[:len(block)]) {
			return false
		}
		remaining = remaining[len(block):]
	}
	current, err := os.Lstat(source)
	return err == nil && os.SameFile(opened, current) && os.Link(source, target) == nil
}

// WriteColdFile publishes a complete file and advises the kernel after syncing.
func WriteColdFile(path string, content []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := temp.Write(content); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	DropCache(temp)
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
