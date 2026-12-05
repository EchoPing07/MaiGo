//go:build !linux

package fileio

import "os"

func DropCache(*os.File) {}

func CloneFile(dst, src *os.File) bool { return false }
