package pluginruntime

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"MaiGo/plugins/sdk"
)

// ManifestValidator 是插件 Manifest v2 的严格校验器
type ManifestValidator struct {
	ProjectRoot string
	HostVersion string
	SDKVersion  string
	// ForcePluginCompatibility 跳过 Host / SDK 版本范围校验，仅记录告警
	ForcePluginCompatibility bool
	// SkipPythonPackageDependencies 保留调用方开关；Python 包依赖由 python_bridge 安装，宿主不做环境探测
	SkipPythonPackageDependencies bool

	hostResolved bool
	sdkResolved  bool
}

// NewManifestValidator 构造默认校验器
func NewManifestValidator(projectRoot string) *ManifestValidator {
	if strings.TrimSpace(projectRoot) == "" {
		projectRoot = ResolveInstanceRoot()
	}
	return &ManifestValidator{ProjectRoot: projectRoot}
}

// ParseManifest 校验原始 Manifest 字典，skipRuntimeValidation 用于解析禁用插件
func (validator *ManifestValidator) ParseManifest(raw map[string]any, source string, skipRuntimeValidation bool) ManifestValidation {
	result := ManifestValidation{Source: source, Errors: []string{}, Warnings: []string{}}
	manifest, structuralErrors := parsePluginManifest(raw)
	if len(structuralErrors) > 0 {
		result.Errors = append(result.Errors, structuralErrors...)
		return result
	}
	if !skipRuntimeValidation {
		validator.validateRuntimeCompatibility(manifest, &result.Errors, &result.Warnings)
	}
	if len(result.Errors) > 0 {
		return result
	}
	if strings.TrimSpace(result.Source) == "" {
		result.Source = manifest.ID
	}
	result.Manifest = manifest
	return result
}

// ValidateManifest 是 ParseManifest 的布尔包装
func (validator *ManifestValidator) ValidateManifest(raw map[string]any, source string) bool {
	return validator.ParseManifest(raw, source, false).OK()
}

// GetUnsatisfiedPluginDependencies 返回未满足的插件依赖描述
func (validator *ManifestValidator) GetUnsatisfiedPluginDependencies(manifest *PluginManifest, available map[string]string) []string {
	return GetUnsatisfiedPluginDependencies(manifest, available)
}

// GetUnsatisfiedPluginDependencies 对齐 get_unsatisfied_plugin_dependencies
func GetUnsatisfiedPluginDependencies(manifest *PluginManifest, available map[string]string) []string {
	if manifest == nil {
		return []string{}
	}
	unsatisfied := []string{}
	for _, dependency := range manifest.PluginDependencies {
		version := strings.TrimSpace(available[dependency.ID])
		if version == "" {
			unsatisfied = append(unsatisfied, dependency.ID+" (未找到依赖插件)")
			continue
		}
		if !manifestVersionMatchesSpecifier(version, dependency.VersionSpec) {
			unsatisfied = append(unsatisfied, dependency.ID+" (需要 "+dependency.VersionSpec+"，当前 "+version+")")
		}
	}
	return unsatisfied
}

// IsPluginDependencySatisfied 判断单个插件依赖是否被指定版本满足
func IsPluginDependencySatisfied(dependency PluginManifestDependency, pluginVersion string) bool {
	return manifestVersionMatchesSpecifier(strings.TrimSpace(pluginVersion), dependency.VersionSpec)
}

func (validator *ManifestValidator) validateRuntimeCompatibility(manifest *PluginManifest, errors *[]string, warnings *[]string) {
	hostVersion := validator.resolveHostVersion()
	sdkVersion := validator.resolveSDKVersion()
	if validator.ForcePluginCompatibility {
		*warnings = append(*warnings, "已开启强制插件兼容，跳过版本校验（插件声明 Host "+
			manifest.HostApplication.MinVersion+" - "+manifest.HostApplication.MaxVersion+
			"、SDK "+manifest.SDK.MinVersion+" - "+manifest.SDK.MaxVersion+
			"，当前 Host "+hostVersion+" / SDK "+sdkVersion+"）")
	} else {
		if ok, message := isManifestVersionInRange(hostVersion, manifest.HostApplication.MinVersion, manifest.HostApplication.MaxVersion); !ok {
			if isSameMajorMinorHigher(hostVersion, manifest.HostApplication.MaxVersion) {
				*warnings = append(*warnings, "当前版本 "+hostVersion+" 以兼容模式加载插件（插件声明的 Host 最高支持版本为 "+
					normalizeManifestVersion(manifest.HostApplication.MaxVersion)+"）")
			} else {
				*errors = append(*errors, "Host 版本不兼容: "+message+" (当前 Host: "+hostVersion+")")
			}
		}
		if ok, message := isManifestVersionInRange(sdkVersion, manifest.SDK.MinVersion, manifest.SDK.MaxVersion); !ok {
			*warnings = append(*warnings, "SDK 版本超出插件声明范围，已放行: "+message+" (当前 SDK: "+sdkVersion+")")
		}
	}
}

func (validator *ManifestValidator) resolveHostVersion() string {
	if strings.TrimSpace(validator.HostVersion) != "" {
		return strings.TrimSpace(validator.HostVersion)
	}
	if validator.hostResolved {
		return ""
	}
	validator.hostResolved = true
	validator.HostVersion = detectManifestHostVersion(validator.projectRoot())
	return validator.HostVersion
}

func (validator *ManifestValidator) resolveSDKVersion() string {
	if strings.TrimSpace(validator.SDKVersion) != "" {
		return strings.TrimSpace(validator.SDKVersion)
	}
	if validator.sdkResolved {
		return ""
	}
	validator.sdkResolved = true
	validator.SDKVersion = sdk.ContractVersion
	return validator.SDKVersion
}

func (validator *ManifestValidator) projectRoot() string {
	root := strings.TrimSpace(validator.ProjectRoot)
	if root != "" {
		return root
	}
	return ResolveInstanceRoot()
}

func detectManifestHostVersion(projectRoot string) string {
	root := strings.TrimSpace(projectRoot)
	if root == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(root, "pyproject.toml"))
	if err != nil {
		return ""
	}
	var payload struct {
		Project struct {
			Version string `toml:"version"`
		} `toml:"project"`
	}
	if err := toml.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	version := strings.TrimSpace(payload.Project.Version)
	if !isValidManifestProjectVersion(version) {
		return ""
	}
	return version
}

// sortedManifestPluginIDs 返回稳定排序的依赖映射键
func sortedManifestPluginIDs(dependencies map[string][]string) []string {
	ids := make([]string, 0, len(dependencies))
	for id := range dependencies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
