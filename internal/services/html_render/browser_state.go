package htmlrender

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"
)

type managedBrowserRecord struct {
	BrowserName       string `json:"browser_name"`
	BrowsersPath      string `json:"browsers_path"`
	InstallSource     string `json:"install_source"`
	PlaywrightVersion string `json:"playwright_version"`
	RecordedAt        string `json:"recorded_at"`
	LastVerifiedAt    string `json:"last_verified_at"`
}

func (s *Service) recordManagedBrowser(cfg Config, source string) {
	state := filepath.Join(s.instanceDir, "data", "plugin_runtime", "html_render_browser_state.json")
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000-07:00")
	record := managedBrowserRecord{
		BrowserName:       "chromium",
		BrowsersPath:      s.browserCache(cfg),
		InstallSource:     source,
		PlaywrightVersion: playwrightVersion,
		RecordedAt:        now,
		LastVerifiedAt:    now,
	}
	if data, err := os.ReadFile(state); err == nil {
		var previous managedBrowserRecord
		if json.Unmarshal(data, &previous) == nil && previous.BrowsersPath == record.BrowsersPath &&
			previous.BrowserName != "" && previous.PlaywrightVersion != "" && previous.RecordedAt != "" &&
			previous.LastVerifiedAt != "" && (previous.InstallSource == "existing_cache" || previous.InstallSource == "auto_download") {
			record.RecordedAt = previous.RecordedAt
		}
	}
	if err := saveManagedBrowserRecord(state, record); err != nil {
		zap.L().Warn("写入 HTML 渲染浏览器状态失败", zap.Error(err))
	}
}

func saveManagedBrowserRecord(path string, record managedBrowserRecord) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".html-render-browser-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(record), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
