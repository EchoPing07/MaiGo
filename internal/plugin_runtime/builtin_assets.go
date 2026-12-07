package pluginruntime

import (
	"encoding/json"
	"io/fs"
	"path"
	"strings"

	"MaiGo/internal/platform_io/drivers/qq_official"
	"MaiGo/internal/platform_io/drivers/telegram"
	"MaiGo/internal/platform_io/drivers/weixin_clawbot"
	qqofficialassets "MaiGo/plugins/built_in/qq_official_adapter"
	telegramassets "MaiGo/plugins/built_in/telegram_adapter"
	weixinclawbotassets "MaiGo/plugins/built_in/weixin_clawbot_adapter"
)

// BuiltinAdapterBundle 描述内嵌到二进制中的内置原生适配器静态资源。
type BuiltinAdapterBundle struct {
	PluginID  string
	Directory string
	FS        fs.FS
}

var builtinAdapterBundles = []BuiltinAdapterBundle{
	{PluginID: qq_official.PluginID, Directory: qq_official.DirectoryName, FS: qqofficialassets.WebUI},
	{PluginID: telegram.PluginID, Directory: telegram.DirectoryName, FS: telegramassets.Assets},
	{PluginID: weixin_clawbot.PluginID, Directory: weixin_clawbot.DirectoryName, FS: weixinclawbotassets.Assets},
}

// BuiltinAdapterBundles 返回全部内置原生适配器的内嵌静态资源描述。
func BuiltinAdapterBundles() []BuiltinAdapterBundle {
	out := make([]BuiltinAdapterBundle, len(builtinAdapterBundles))
	copy(out, builtinAdapterBundles)
	return out
}

// FindBuiltinAdapterBundle 按插件 ID 查找内嵌原生适配器静态资源。
func FindBuiltinAdapterBundle(pluginID string) (BuiltinAdapterBundle, bool) {
	trimmed := strings.TrimSpace(pluginID)
	if trimmed == "" {
		return BuiltinAdapterBundle{}, false
	}
	for _, bundle := range builtinAdapterBundles {
		if strings.EqualFold(trimmed, bundle.PluginID) {
			return bundle, true
		}
	}
	return BuiltinAdapterBundle{}, false
}

// Manifest 读取并解析内嵌的 _manifest.json。
func (b BuiltinAdapterBundle) Manifest() (map[string]any, error) {
	raw, err := fs.ReadFile(b.FS, "_manifest.json")
	if err != nil {
		return nil, err
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

// ReadFile 读取内嵌资源文件。
func (b BuiltinAdapterBundle) ReadFile(rel string) ([]byte, error) {
	cleaned := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/")), "/")
	return fs.ReadFile(b.FS, cleaned)
}

// ReadDocument 读取内嵌文档（readme 或 changelog）。
func (b BuiltinAdapterBundle) ReadDocument(kind string) (string, bool) {
	var names []string
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "changelog":
		names = []string{"CHANGELOG.md", "Changelog.md", "changelog.md", "CHANGELOG.MD"}
	case "readme":
		names = []string{"README.md", "Readme.md", "readme.md", "README.MD"}
	default:
		return "", false
	}
	for _, name := range names {
		raw, err := fs.ReadFile(b.FS, name)
		if err != nil {
			continue
		}
		return string(raw), true
	}
	return "", false
}
