package grpcbridge

import (
	"context"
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

// managedSupervisor 管理本地 python_bridge 子进程的拉起与退避重启。
//
// Phase 2 只提供生命周期骨架与配置注入；Phase 3 接入真实的 python_bridge 模块。
type managedSupervisor struct {
	server *Server
	mu     sync.Mutex
	cmd    *exec.Cmd
	stop   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

func newManagedSupervisor(server *Server) *managedSupervisor {
	return &managedSupervisor{server: server, stop: make(chan struct{})}
}

// Start 在配置了可执行入口时拉起托管子进程；未配置时保持空转。
func (m *managedSupervisor) Start(ctx context.Context) error {
	command := resolveManagedCommand(m.server.cfg)
	if len(command) == 0 {
		zap.L().Info("python_bridge 托管入口未配置，跳过本地拉起")
		return nil
	}
	if err := m.spawn(ctx, command); err != nil {
		return err
	}
	m.wg.Add(1)
	go m.supervise(command)
	return nil
}

// Stop 停止托管子进程。
func (m *managedSupervisor) Stop() {
	if m == nil {
		return
	}
	m.once.Do(func() { close(m.stop) })
	m.mu.Lock()
	cmd := m.cmd
	m.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	m.wg.Wait()
}

func (m *managedSupervisor) supervise(command []string) {
	defer m.wg.Done()
	maxAttempts := m.server.cfg.MaxRestartAttempts
	for {
		m.mu.Lock()
		cmd := m.cmd
		m.mu.Unlock()
		if cmd == nil {
			return
		}
		_ = cmd.Wait()
		select {
		case <-m.stop:
			return
		default:
		}
		if maxAttempts <= 0 {
			zap.L().Warn("python_bridge 托管进程退出，自动重启已禁用")
			return
		}
		for attempt := 0; attempt < maxAttempts; attempt++ {
			select {
			case <-m.stop:
				return
			case <-time.After(managedRestartBackoff):
			}
			if err := m.spawn(context.Background(), command); err != nil {
				zap.L().Warn("python_bridge 托管进程重启失败",
					zap.Int("attempt", attempt+1), zap.Error(err))
				continue
			}
			break
		}
	}
}

func (m *managedSupervisor) spawn(ctx context.Context, command []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(command[0], command[1:]...) // #nosec G204 -- 入口来自运维配置
	cmd.Env = append(os.Environ(), m.environment()...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 python_bridge 失败: %w", err)
	}
	m.mu.Lock()
	m.cmd = cmd
	m.mu.Unlock()
	return nil
}

func (m *managedSupervisor) environment() []string {
	server := m.server
	target := server.Address()
	env := []string{
		"MAIGO_GRPC_BRIDGE_TARGET=" + target,
		"MAIGO_GRPC_BRIDGE_TOKEN=" + server.Token(),
		"MAIGO_BRIDGE_MODE=managed",
	}
	if root := strings.TrimSpace(server.cfg.InstanceRoot); root != "" {
		env = append(env, "MAIGO_INSTANCE_DIR="+root)
	}
	return env
}

func resolveManagedCommand(cfg Config) []string {
	if bin := strings.TrimSpace(cfg.ManagedBin); bin != "" {
		return []string{bin}
	}
	dir := strings.TrimSpace(cfg.ManagedDir)
	if dir == "" {
		return nil
	}
	for _, candidate := range []string{
		filepath.Join(dir, ".venv", "bin", "python"),
		filepath.Join(dir, ".venv", "Scripts", "python.exe"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return []string{candidate, "-m", "maigo_bridge"}
		}
	}
	return nil
}
