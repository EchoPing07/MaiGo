package pluginruntime

import (
	"strings"

	"MaiGo/internal/plugin_runtime/artifact"
)

// PluginPythonRequirement 是插件清单中声明的一条 Python 包依赖。
type PluginPythonRequirement struct {
	PluginID    string
	PackageName string
	VersionSpec string
	Requirement string
}

// ScanPythonPackageRequirements 只读汇总插件目录声明的 Python 包依赖。
// 依赖的实际安装与校验由 python_bridge 在插件加载时负责。
func ScanPythonPackageRequirements(pluginDirs []string) []PluginPythonRequirement {
	validator := NewManifestValidator("")
	validator.ForcePluginCompatibility = true
	validator.SkipPythonPackageDependencies = true
	out := make([]PluginPythonRequirement, 0)
	for _, record := range validator.IterPluginManifests(pluginDirs, true, true) {
		if artifact.HasNativeEntrypoint(record.Path) {
			continue
		}
		manifest := record.Manifest()
		if manifest == nil {
			continue
		}
		for _, dependency := range manifest.PythonPackageDependencies {
			name := strings.TrimSpace(dependency.PackageName)
			spec := strings.TrimSpace(dependency.VersionSpec)
			if name == "" {
				continue
			}
			out = append(out, PluginPythonRequirement{
				PluginID:    manifest.ID,
				PackageName: name,
				VersionSpec: spec,
				Requirement: name + spec,
			})
		}
	}
	return out
}
