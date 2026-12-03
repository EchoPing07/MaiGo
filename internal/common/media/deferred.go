package media

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const DeferredImagePrefix = "deferred-media:"
const maxDeferredImageBytes = 12 << 20

func DeferredImageAvailable(ref string) bool {
	info, err := os.Stat(strings.TrimPrefix(ref, DeferredImagePrefix))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxDeferredImageBytes
}

func ReadDeferredImage(ref string) ([]byte, bool) {
	if !DeferredImageAvailable(ref) {
		return nil, false
	}
	file, err := os.Open(strings.TrimPrefix(ref, DeferredImagePrefix))
	if err != nil {
		return nil, false
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxDeferredImageBytes+1))
	return raw, err == nil && len(raw) > 0 && len(raw) <= maxDeferredImageBytes
}

func StoreDeferredImage(directory string, raw []byte) (string, bool) {
	if directory == "" || len(raw) == 0 || len(raw) > maxDeferredImageBytes {
		return "", false
	}
	hash := sha256.Sum256(raw)
	path := filepath.Join(directory, hex.EncodeToString(hash[:]))
	ref := DeferredImagePrefix + path
	if DeferredImageAvailable(ref) {
		return ref, true
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", false
	}
	file, err := os.CreateTemp(directory, ".image-*")
	if err != nil {
		return "", false
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(raw)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return "", false
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return ref, DeferredImageAvailable(ref)
	}
	return ref, true
}
