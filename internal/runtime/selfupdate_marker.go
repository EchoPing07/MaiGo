package runtime

import (
	"os"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

type pendingBinaryRecord struct {
	BinaryPath string `json:"binary_path"`
}

func readPendingBinaryFromMarker() (string, error) {
	marker, ok := pendingMarkerPath()
	if !ok {
		return "", nil
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var rec pendingBinaryRecord
	if err := sonic.ConfigStd.Unmarshal(raw, &rec); err != nil {
		return "", err
	}
	return strings.TrimSpace(rec.BinaryPath), nil
}

func resolvePendingBinary() (string, error) {
	fromMarker, err := readPendingBinaryFromMarker()
	if err != nil {
		return "", err
	}
	if fromMarker != "" {
		return fromMarker, nil
	}
	return strings.TrimSpace(os.Getenv(EnvUpdatePendingBinary)), nil
}

func consumePendingMarker() error {
	marker, ok := pendingMarkerPath()
	if !ok {
		return nil
	}
	return os.Remove(marker)
}

func moveAsidePendingMarker() error {
	marker, ok := pendingMarkerPath()
	if !ok {
		return nil
	}
	if _, err := os.Stat(marker); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	aside := marker + ".discarded." + time.Now().Format("20060102-150405")
	return os.Rename(marker, aside)
}
