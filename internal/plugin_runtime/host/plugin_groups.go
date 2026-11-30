package host

import "strings"

// RunnerGroup 插件注册来源分组，内置与第三方插件共享同一注册表。
type RunnerGroup string

const (
	// RunnerGroupBuiltin 内置插件分组
	RunnerGroupBuiltin RunnerGroup = "builtin"
	// RunnerGroupThirdParty 第三方插件分组
	RunnerGroupThirdParty RunnerGroup = "third_party"
)

// runnerGroupOrDefault 归一插件分组，空值回落到第三方
func runnerGroupOrDefault(group RunnerGroup) RunnerGroup {
	if strings.TrimSpace(string(group)) == "" {
		return RunnerGroupThirdParty
	}
	return group
}
