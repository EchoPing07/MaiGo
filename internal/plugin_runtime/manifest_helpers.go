package pluginruntime

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	"go.uber.org/zap"
)

// isRegularFile 判断路径是否为普通文件
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// isReservedPluginDependencyDirectory 判断插件根下不参与扫描的保留目录
func isReservedPluginDependencyDirectory(name string) bool {
	lower := strings.ToLower(name)
	return lower == "data" || lower == "__pycache__" || strings.HasPrefix(lower, ".")
}

// isPluginDisabledByConfig 判断插件配置是否显式关闭
func isPluginDisabledByConfig(pluginPath string) bool {
	raw, err := os.ReadFile(ResolvePluginConfigPath(pluginPath))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			zap.L().Error("读取插件配置失败", zap.String("path", pluginPath), zap.Error(err))
		}
		return false
	}
	var config struct {
		Plugin map[string]any `toml:"plugin"`
	}
	if err := toml.Unmarshal(raw, &config); err != nil {
		zap.L().Error("解析插件配置失败", zap.String("path", pluginPath), zap.Error(err))
		return false
	}
	enabled, exists := config.Plugin["enabled"]
	if !exists {
		return false
	}
	value, ok := pydanticBoolValue(enabled)
	if !ok {
		zap.L().Error("插件配置 plugin.enabled 无效", zap.String("path", pluginPath))
		return false
	}
	return !value
}

func pydanticBoolValue(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case int64:
		return typed != 0, true
	case int:
		return typed != 0, true
	case float64:
		return typed != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "1", "yes", "on", "y", "t":
			return true, true
		case "false", "0", "no", "off", "n", "f", "":
			return false, true
		}
	}
	return false, false
}
