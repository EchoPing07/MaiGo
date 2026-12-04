package grpcbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const managedRestartBackoff = 2 * time.Second

// managedSupervisor 管理本地 python_bridge 子进程的按需拉起、退避重启与空闲关闭。
type managedSupervisor struct {
	server  *Server
	mu      sync.Mutex
	cmd     *exec.Cmd
	proc    *managedProcess
	started bool
	final   bool
	stop    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
}

func newManagedSupervisor(server *Server) *managedSupervisor {
	return &managedSupervisor{server: server, stop: make(chan struct{})}
}

// Start 仅在存在启用中的 Python 插件时拉起子进程。
func (m *managedSupervisor) Start(ctx context.Context) error {
	if m == nil || m.server.cfg.Mode != ModeManaged {
		return nil
	}
	if !m.server.runtimeHost.HasEnabledPythonBridgePlugins() {
		zap.L().Info("无启用中的 Python 插件，不拉起 python_bridge")
		return nil
	}
	return m.ensure(ctx)
}

// ensure 拉起进程并等待 bridge.hello；重复调用为空操作。
func (m *managedSupervisor) ensure(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	if m.final {
		m.mu.Unlock()
		return errors.New("python_bridge 托管已关闭")
	}
	m.started = true
	m.mu.Unlock()

	command := resolveManagedCommand(ctx, m.server.cfg)
	if len(command) == 0 {
		m.mu.Lock()
		m.started = false
		m.mu.Unlock()
		return errors.New("未找到 python_bridge 入口，请设置 MAIGO_PYTHON_BRIDGE_BIN 或 MAIGO_PYTHON_BRIDGE_DIR")
	}

	cmd, proc, err := m.spawn(ctx, command)
	if err != nil {
		m.mu.Lock()
		m.started = false
		m.mu.Unlock()
		return err
	}
	m.wg.Add(1)
	go m.supervise(command, cmd, proc)

	waitCtx, cancel := context.WithTimeout(ctx, m.server.cfg.SpawnTimeout)
	defer cancel()
	if err := m.server.waitForSession(waitCtx); err != nil {
		zap.L().Warn("等待 python_bridge 就绪超时", zap.Error(err))
		return err
	}
	zap.L().Info("python_bridge 托管子进程已就绪", zap.Int("pid", m.processID()))
	return nil
}

// StopIfIdle 在全部 Python 插件禁用后关闭托管子进程，保留后续按需重启能力。
func (m *managedSupervisor) StopIfIdle() {
	if m == nil || m.server.cfg.Mode != ModeManaged {
		return
	}
	if m.server.runtimeHost.HasEnabledPythonBridgePlugins() {
		return
	}
	cmd, proc := m.detachProcess()
	terminateManagedProcess(cmd, proc)
}

// Stop 永久停止托管子进程。
func (m *managedSupervisor) Stop() {
	if m == nil {
		return
	}
	m.once.Do(func() { close(m.stop) })
	m.mu.Lock()
	m.final = true
	m.mu.Unlock()
	cmd, proc := m.detachProcess()
	terminateManagedProcess(cmd, proc)
	m.wg.Wait()
}

// detachProcess 取出当前子进程并清空托管状态。
func (m *managedSupervisor) detachProcess() (*exec.Cmd, *managedProcess) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd, proc := m.cmd, m.proc
	m.cmd = nil
	m.proc = nil
	m.started = false
	return cmd, proc
}

// terminateManagedProcess 终止整棵进程树，避免 shim 退场后孙进程继续占用管道。
func terminateManagedProcess(cmd *exec.Cmd, proc *managedProcess) {
	if proc != nil {
		proc.kill()
	}
	if cmd != nil && cmd.Process != nil {
		_ = KillProcessTree(cmd.Process.Pid)
		_ = cmd.Process.Kill()
	}
}

func (m *managedSupervisor) processID() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil && m.cmd.Process != nil {
		return m.cmd.Process.Pid
	}
	return 0
}

func (m *managedSupervisor) supervise(command []string, cmd *exec.Cmd, proc *managedProcess) {
	defer m.wg.Done()
	maxAttempts := m.server.cfg.MaxRestartAttempts
	for cmd != nil {
		_ = cmd.Wait()
		if proc != nil {
			proc.close()
		}
		select {
		case <-m.stop:
			return
		default:
		}
		m.mu.Lock()
		current := m.cmd
		m.mu.Unlock()
		if current != cmd {
			return
		}
		if maxAttempts <= 0 {
			zap.L().Warn("python_bridge 托管进程退出，自动重启已禁用")
			m.clearCurrent(cmd)
			return
		}
		exited := cmd
		cmd, proc = nil, nil
		for attempt := 0; attempt < maxAttempts; attempt++ {
			select {
			case <-m.stop:
				return
			case <-time.After(managedRestartBackoff):
			}
			m.mu.Lock()
			current = m.cmd
			final := m.final
			m.mu.Unlock()
			if final || current != exited {
				return
			}
			nextCmd, nextProc, err := m.spawn(context.Background(), command)
			if err != nil {
				zap.L().Warn("python_bridge 托管进程重启失败",
					zap.Int("attempt", attempt+1), zap.Error(err))
				continue
			}
			cmd, proc = nextCmd, nextProc
			break
		}
		if cmd == nil {
			m.clearCurrent(exited)
		}
	}
}

// clearCurrent 清理已退出且未重启的当前进程记录。
func (m *managedSupervisor) clearCurrent(cmd *exec.Cmd) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == cmd {
		m.cmd = nil
		m.proc = nil
		m.started = false
	}
}

func (m *managedSupervisor) spawn(ctx context.Context, command []string) (*exec.Cmd, *managedProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(command[0], command[1:]...) // #nosec G204 -- 入口来自运维配置
	prepareManagedCommand(cmd)
	cmd.Env = append(os.Environ(), m.environment()...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("启动 python_bridge 失败: %w", err)
	}
	proc := attachManagedProcess(cmd)
	m.mu.Lock()
	m.cmd = cmd
	m.proc = proc
	m.mu.Unlock()
	return cmd, proc, nil
}

func (m *managedSupervisor) environment() []string {
	server := m.server
	env := []string{
		"MAIGO_GRPC_BRIDGE_TARGET=" + server.Address(),
		"MAIGO_GRPC_BRIDGE_TOKEN=" + server.Token(),
		"MAIGO_BRIDGE_MODE=managed",
	}
	root := strings.TrimSpace(server.cfg.InstanceRoot)
	if root != "" {
		env = append(env,
			"MAIGO_INSTANCE_DIR="+root,
			"MAIBOT_INSTANCE_DIR="+root,
			"MAIGO_BRIDGE_DATA_DIR="+filepath.Join(root, "data", "plugins"),
		)
	}
	if dirs := server.runtimeHost.PluginDirs(); len(dirs) > 0 {
		env = append(env, "MAIBOT_PLUGIN_DIRS="+strings.Join(dirs, string(os.PathListSeparator)))
	}
	if projectRoot := strings.TrimSpace(os.Getenv("MAIBOT_PLUGIN_PROJECT_ROOT")); projectRoot != "" {
		env = append(env, "MAIBOT_PLUGIN_PROJECT_ROOT="+projectRoot)
	}
	if dir := strings.TrimSpace(server.cfg.ManagedDir); dir != "" {
		env = append(env, "MAIGO_PYTHON_BRIDGE_DIR="+dir)
	}
	return env
}

func resolveManagedCommand(ctx context.Context, cfg Config) []string {
	if bin := strings.TrimSpace(cfg.ManagedBin); bin != "" {
		if strings.Contains(strings.ToLower(filepath.Base(bin)), "python") {
			return []string{bin, "-m", "maigo_bridge"}
		}
		return []string{bin}
	}
	dir := resolveManagedDir(cfg)
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		if uv, err := exec.LookPath("uv"); err == nil {
			syncTimeout := cfg.SpawnTimeout
			if syncTimeout < 2*time.Minute {
				syncTimeout = 2 * time.Minute
			}
			syncCtx, cancel := context.WithTimeout(ctx, syncTimeout)
			defer cancel()
			if err := syncManagedPythonEnv(syncCtx, uv, dir); err != nil {
				zap.L().Warn("python_bridge 环境同步失败，尝试继续启动", zap.String("dir", dir), zap.Error(err))
			}
			if py := resolveManagedVenvPython(dir); py != "" {
				return []string{py, "-m", "maigo_bridge"}
			}
			return []string{uv, "run", "--locked", "--no-dev", "--project", dir, "python", "-m", "maigo_bridge"}
		}
	}
	if py := resolveManagedVenvPython(dir); py != "" {
		return []string{py, "-m", "maigo_bridge"}
	}
	return nil
}

func syncManagedPythonEnv(ctx context.Context, uvBin, dir string) error {
	cmd := exec.CommandContext(ctx, uvBin, "sync", "--locked", "--no-dev", "--inexact", "--project", dir) // #nosec G204 -- 入口来自运维配置
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func resolveManagedVenvPython(dir string) string {
	roots := make([]string, 0, 2)
	if envDir := strings.TrimSpace(os.Getenv("UV_PROJECT_ENVIRONMENT")); envDir != "" {
		if !filepath.IsAbs(envDir) && dir != "" {
			envDir = filepath.Join(dir, envDir)
		}
		roots = append(roots, envDir)
	}
	if dir != "" {
		roots = append(roots, filepath.Join(dir, ".venv"))
	}
	for _, root := range roots {
		for _, rel := range []string{
			filepath.Join("Scripts", "python.exe"),
			filepath.Join("bin", "python"),
			filepath.Join("bin", "python3"),
		} {
			candidate := filepath.Join(root, rel)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func resolveManagedDir(cfg Config) string {
	if dir := strings.TrimSpace(cfg.ManagedDir); dir != "" {
		return dir
	}
	candidates := make([]string, 0, 4)
	if projectRoot := strings.TrimSpace(os.Getenv("MAIBOT_PLUGIN_PROJECT_ROOT")); projectRoot != "" {
		candidates = append(candidates, filepath.Join(projectRoot, "python_bridge"))
	}
	if root := strings.TrimSpace(cfg.InstanceRoot); root != "" {
		candidates = append(candidates, filepath.Join(root, "python_bridge"))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "python_bridge"))
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "python_bridge"))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(filepath.Join(candidate, "pyproject.toml")); err == nil {
			return candidate
		}
	}
	return ""
}
