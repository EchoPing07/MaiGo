package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/pelletier/go-toml/v2"
)

func writeInitialPluginConfig(path string, config map[string]any) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := toml.Marshal(config)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".plugin-config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("创建插件配置失败: %w", err)
	}
	return nil
}

func goPluginDefaults(raw map[string]any) map[string]any {
	return mergeNativeConfig(map[string]any{
		"plugin": map[string]any{"enabled": true, "config_version": "1.0.0"},
	}, raw)
}

func (p *goPlugin) inspect(ctx context.Context, source string, provided map[string]any, useProvided bool) (InspectPluginConfigResult, error) {
	snapshot := InspectPluginConfigResult{
		Success: true, DefaultConfig: cloneConfigMap(p.record.DefaultConfig), ConfigSchema: cloneConfigMap(p.record.ConfigSchema),
	}
	current := provided
	if !useProvided {
		raw, err := os.ReadFile(ResolvePluginConfigPath(source))
		switch {
		case errors.Is(err, os.ErrNotExist):
			current = nil
		case err != nil:
			return snapshot, err
		default:
			if err := toml.Unmarshal(raw, &current); err != nil {
				snapshot.ConfigError = err.Error()
				return snapshot, nil
			}
		}
	}
	merged := mergeNativeConfig(snapshot.DefaultConfig, current)
	enabled, err := goPluginEnabled(merged)
	if err != nil {
		snapshot.ConfigError = err.Error()
		return snapshot, nil
	}
	snapshot.Enabled = enabled
	response, err := p.process.Call(ctx, "plugin.validate_config", map[string]any{"config_data": merged})
	if err != nil {
		snapshot.ConfigError = err.Error()
		return snapshot, nil
	}
	snapshot.NormalizedConfig = payloadMap(response, "normalized_config")
	if snapshot.NormalizedConfig == nil {
		return snapshot, errors.New("Go 插件未返回规范化配置")
	}
	restoreConfigNumbers(snapshot.NormalizedConfig, merged)
	if snapshot.Enabled, err = goPluginEnabled(snapshot.NormalizedConfig); err != nil {
		snapshot.ConfigError = err.Error()
		return snapshot, nil
	}
	snapshot.Changed = !reflect.DeepEqual(current, snapshot.NormalizedConfig)
	return snapshot, nil
}

func goPluginEnabled(config map[string]any) (bool, error) {
	section, ok := config["plugin"].(map[string]any)
	if !ok {
		return false, errors.New("插件配置缺少 [plugin] 表")
	}
	on, ok := section["enabled"].(bool)
	if !ok {
		return false, errors.New("plugin.enabled 必须是布尔值")
	}
	return on, nil
}

func restoreConfigNumbers(result, original map[string]any) {
	for key, value := range result {
		switch next := value.(type) {
		case map[string]any:
			prior, _ := original[key].(map[string]any)
			restoreConfigNumbers(next, prior)
		case int64:
			switch original[key].(type) {
			case float32, float64:
				result[key] = float64(next)
			}
		}
	}
}

func (h *Host) inspectGoPlugin(ctx context.Context, id string, config map[string]any, provided bool) (InspectPluginConfigResult, error) {
	ctx, cancel := context.WithTimeout(ctx, goPluginOperationTimeout)
	defer cancel()
	source := h.goPluginSource(id)
	if source == "" {
		return InspectPluginConfigResult{}, fmt.Errorf("未找到 Go 插件 %s", id)
	}
	p := h.goPluginInstance(id)
	if p != nil {
		release, err := p.lease()
		if err != nil {
			return InspectPluginConfigResult{}, err
		}
		defer release()
	} else {
		var err error
		p, err = h.openGoPlugin(ctx, source, false)
		if err != nil {
			return InspectPluginConfigResult{}, err
		}
		defer p.process.Close()
	}
	return p.inspect(ctx, source, config, provided)
}

func (h *Host) inspectGoPluginWidgets(ctx context.Context, id string, payload map[string]any) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, goPluginOperationTimeout)
	defer cancel()
	source := h.goPluginSource(id)
	if source == "" {
		return nil, fmt.Errorf("未找到 Go 插件 %s", id)
	}
	p := h.goPluginInstance(id)
	if p == nil {
		var err error
		p, err = h.openGoPlugin(ctx, source, false)
		if err != nil {
			return nil, err
		}
		defer p.process.Close()
	} else {
		release, err := p.lease()
		if err != nil {
			return nil, err
		}
		defer release()
	}
	snapshot, err := p.inspect(ctx, source, nil, false)
	if err != nil {
		return nil, err
	}
	if snapshot.ConfigError != "" {
		return nil, errors.New(snapshot.ConfigError)
	}
	payload["source_dir"] = source
	payload["config_data"] = snapshot.NormalizedConfig
	return p.process.Call(ctx, "plugin.config_widgets", payload)
}

func (h *Host) updateGoPluginConfig(ctx context.Context, p *goPlugin, source string) (string, error) {
	snapshot, err := p.inspect(ctx, source, nil, false)
	if err != nil {
		return "", err
	}
	if snapshot.ConfigError != "" {
		return "config_error", errors.New(snapshot.ConfigError)
	}
	if !snapshot.Enabled {
		return "inactive", h.stopGoPlugin(ctx, p.prepared.ID, p)
	}
	if reflect.DeepEqual(snapshot.NormalizedConfig, p.config) {
		return "success", nil
	}
	version := payloadText(payloadMap(snapshot.NormalizedConfig, "plugin"), "config_version")
	response, err := p.process.Call(ctx, "plugin.config_updated", map[string]any{
		"config_scope": "self", "config_data": snapshot.NormalizedConfig, "config_version": version,
	})
	if err != nil {
		return "", err
	}
	if !payloadBool(response, "acknowledged", false) {
		return "", errors.New("插件配置更新未确认")
	}
	p.config = snapshot.NormalizedConfig
	return "success", nil
}
