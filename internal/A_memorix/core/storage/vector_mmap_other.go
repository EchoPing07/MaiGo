//go:build !unix && !windows

package storage

import "os"

type readOnlyMapping struct{}

func mapFileReadOnly(_ *os.File, _ int64) (*readOnlyMapping, error) {
	return nil, nil
}

func (m *readOnlyMapping) Bytes() []byte { return nil }

func (m *readOnlyMapping) Close() error { return nil }
