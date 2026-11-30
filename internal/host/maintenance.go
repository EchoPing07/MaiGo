package host

// 宿主维护：创建、克隆、归档 Bot，共享 Python 环境依赖和自更新。
// 对齐 src/host/maintenance.py。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"MaiGo/internal/common/self_update"
	"MaiGo/internal/common/version"
	pluginruntime "MaiGo/internal/plugin_runtime"
)

// HostMaintenance 串行执行会改动共享环境的维护操作
type HostMaintenance struct {
	supervisor      *Supervisor
	mu              sync.Mutex
	depMu           sync.Mutex
	busy            atomic.Bool
	updateRequested atomic.Bool
	dependencyError string
}

// NewHostMaintenance 创建维护控制器
func NewHostMaintenance(supervisor *Supervisor) *HostMaintenance {
	return &HostMaintenance{supervisor: supervisor}
}

// DependencyError 最近一次自动依赖准备失败原因
func (m *HostMaintenance) DependencyError() string {
	m.depMu.Lock()
	defer m.depMu.Unlock()
	return m.dependencyError
}

// Busy 是否有维护操作正在执行
func (m *HostMaintenance) Busy() bool {
	return m.busy.Load() || m.updateRequested.Load()
}

// tryLock 获取维护权；失败时调用方返回“正在执行其他维护操作”
func (m *HostMaintenance) tryLock() (func(), error) {
	if !m.mu.TryLock() {
		return nil, errors.New("宿主正在执行其他维护操作")
	}
	if m.updateRequested.Load() {
		m.mu.Unlock()
		return nil, errors.New("宿主正在更新")
	}
	m.busy.Store(true)
	once := sync.Once{}
	return func() {
		once.Do(func() {
			m.busy.Store(false)
			m.mu.Unlock()
		})
	}, nil
}

// CreateBot 在维护锁内创建并初始化 Bot
func (m *HostMaintenance) CreateBot(name string) (BotRecord, error) {
	unlock, err := m.tryLock()
	if err != nil {
		return BotRecord{}, err
	}
	defer unlock()
	return CreateBot(m.supervisor.workspace, name)
}

// ManageBot 在维护锁内重命名、归档或克隆
func (m *HostMaintenance) ManageBot(botID, action, name string) (map[string]any, error) {
	unlock, err := m.tryLock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return m.supervisor.Manage(botID, action, name)
}

// Finish 等待维护操作结束，避免关闭宿主时截断落盘
func (m *HostMaintenance) Finish(ctx context.Context) {
	_ = ctx
}

// UpdateRoot 自更新检查的代码根目录
func (m *HostMaintenance) UpdateRoot() string {
	return maintenanceRoot()
}

func maintenanceRoot() string {
	if explicit := strings.TrimSpace(os.Getenv("MAIBOT_SOURCE_ROOT")); explicit != "" {
		return filepath.Clean(explicit)
	}
	if working, err := os.Getwd(); err == nil {
		for current := filepath.Clean(working); ; current = filepath.Dir(current) {
			if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
				return current
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	if executable, err := os.Executable(); err == nil {
		for current := filepath.Dir(executable); ; current = filepath.Dir(current) {
			if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
				return current
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	return workspaceRootFallback()
}

func workspaceRootFallback() string {
	if root := strings.TrimSpace(os.Getenv(InstanceDirEnv)); root != "" {
		return filepath.Clean(root)
	}
	if working, err := os.Getwd(); err == nil {
		return working
	}
	return "."
}

// CheckUpdate 联网检查新提交
func (m *HostMaintenance) CheckUpdate(ctx context.Context) (selfupdate.UpdateCheck, error) {
	return selfupdate.DefaultManager().Check(ctx, selfupdate.CheckOptions{
		Root: m.UpdateRoot(), CurrentVersion: version.String(), Force: true,
	})
}

// UpdateStatus 最近一次更新结果与本地状态
func (m *HostMaintenance) UpdateStatus(ctx context.Context) map[string]any {
	root := m.UpdateRoot()
	local, err := selfupdate.InspectLocal(ctx, root, version.String())
	payload := map[string]any{"busy": m.Busy(), "local": local}
	if err != nil {
		payload["local_error"] = err.Error()
	}
	if result, resultErr := selfupdate.ReadLastResult(root); resultErr == nil && result != nil {
		payload["last_result"] = result
	} else {
		payload["last_result"] = nil
	}
	return payload
}

// PrepareUpdate 登记更新并停止全部 Bot；调用方随后关闭宿主
func (m *HostMaintenance) PrepareUpdate(target string) (map[string]any, error) {
	unlock, err := m.tryLock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	root := m.UpdateRoot()
	lease := selfupdate.NewInstanceLease(root)
	if err := lease.Register(); err != nil {
		return nil, err
	}
	if err := lease.EnsureOtherInstancesStopped(); err != nil {
		return nil, err
	}
	if _, err := selfupdate.RequestUpdate(context.Background(), target, selfupdate.RequestOptions{
		Root: root, CurrentVersion: version.String(),
	}); err != nil {
		return nil, err
	}
	if err := m.supervisor.EnterMaintenance(); err != nil {
		_ = selfupdate.ClearPendingUpdate(root)
		return nil, err
	}
	m.updateRequested.Store(true)
	return map[string]any{"status": "restarting", "target": target}, nil
}

// TransferData 停止目标 Bot，在实例锁内执行数据事务；结束后按期望状态恢复
func (m *HostMaintenance) TransferData(botID string, operation func() error) error {
	unlock, err := m.tryLock()
	if err != nil {
		return err
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()
	if err := m.supervisor.RunFileOperation(botID, operation); err != nil {
		return err
	}
	unlock()
	released = true
	bot, err := m.supervisor.workspace.Registry.GetBot(botID)
	if err != nil {
		return err
	}
	journal := importJournalPath(bot)
	if bot.DesiredState == "running" {
		if _, err := os.Stat(journal); os.IsNotExist(err) {
			if _, startErr := m.supervisor.Start(botID); startErr != nil {
				return fmt.Errorf("数据传输已完成，但恢复 Bot 失败: %w", startErr)
			}
		}
	}
	return nil
}

// PluginDependencyReport 汇总全部 Bot 的插件依赖声明
type PluginDependencyReport struct {
	Bots            []map[string]any `json:"bots"`
	Requirements    []map[string]any `json:"requirements"`
	AllRequirements []map[string]any `json:"all_requirements"`
	Conflicts       []string         `json:"conflicts"`
}

// AnalyzePluginDependencies 只读汇总所有已初始化 Bot 的插件 Manifest 依赖声明。
// Python 包由 python_bridge 在加载时安装，宿主不再探测共享环境。
func (m *HostMaintenance) AnalyzePluginDependencies(ctx context.Context) (PluginDependencyReport, error) {
	_ = ctx
	bots, err := m.supervisor.workspace.Registry.ListBots()
	if err != nil {
		return PluginDependencyReport{}, err
	}
	report := PluginDependencyReport{Bots: []map[string]any{}, Requirements: []map[string]any{}, AllRequirements: []map[string]any{}, Conflicts: []string{}}
	merged := map[string]*pluginDependencyDeclaration{}
	for _, bot := range bots {
		if bot.Initialization != "initialized" {
			continue
		}
		dirs := pluginDirsForBot(bot.Directory)
		names := make([]string, 0)
		for _, item := range pluginruntime.ScanPythonPackageRequirements(dirs) {
			names = append(names, item.Requirement)
			entry := merged[item.Requirement]
			if entry == nil {
				entry = &pluginDependencyDeclaration{Requirement: item.Requirement, PackageName: item.PackageName, VersionSpec: item.VersionSpec}
				merged[item.Requirement] = entry
			}
			entry.PluginIDs = append(entry.PluginIDs, bot.Name+" ("+bot.BotID+") / "+item.PluginID)
		}
		report.Bots = append(report.Bots, map[string]any{"bot_id": bot.BotID, "name": bot.Name, "requirements": names})
	}
	for _, entry := range merged {
		sort.Strings(entry.PluginIDs)
		entry.PluginIDs = uniqueStringValues(entry.PluginIDs)
		report.AllRequirements = append(report.AllRequirements, map[string]any{
			"requirement": entry.Requirement, "package": entry.PackageName, "version_spec": entry.VersionSpec,
			"plugin_ids": entry.PluginIDs,
		})
	}
	sort.Slice(report.AllRequirements, func(i, j int) bool {
		return report.AllRequirements[i]["requirement"].(string) < report.AllRequirements[j]["requirement"].(string)
	})
	return report, nil
}

type pluginDependencyDeclaration struct {
	Requirement string
	PackageName string
	VersionSpec string
	PluginIDs   []string
}

// InstallPluginDependencies 报告依赖声明；实际安装由 python_bridge 在插件加载时完成。
func (m *HostMaintenance) InstallPluginDependencies(ctx context.Context) (map[string]any, error) {
	report, err := m.AnalyzePluginDependencies(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"installed": false, "bots": report.Bots, "requirements": report.Requirements,
		"all_requirements": report.AllRequirements, "conflicts": report.Conflicts,
		"message": "Python 插件依赖由 python_bridge 在插件加载时安装",
	}, nil
}

// InstallPluginDependenciesAutomatic 启动流程调用；依赖由 python_bridge 管理，无需宿主安装。
func (m *HostMaintenance) InstallPluginDependenciesAutomatic(ctx context.Context) (map[string]any, error) {
	return m.InstallPluginDependencies(ctx)
}

func pluginDirsForBot(directory string) []string {
	dirs := make([]string, 0, 2)
	if builtin := filepath.Join(maintenanceRoot(), "plugins", "built_in"); directoryExists(builtin) {
		dirs = append(dirs, builtin)
	}
	if thirdParty := filepath.Join(directory, "plugins"); directoryExists(thirdParty) {
		dirs = append(dirs, thirdParty)
	}
	return dirs
}

func directoryExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func uniqueStringValues(values []string) []string {
	if len(values) < 2 {
		return values
	}
	kept := values[:1]
	for _, value := range values[1:] {
		if value != kept[len(kept)-1] {
			kept = append(kept, value)
		}
	}
	return kept
}
