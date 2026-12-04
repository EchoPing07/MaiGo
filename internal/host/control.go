package host

// 宿主运行主流程与本机控制通道，对齐 src/host/control.py。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"MaiGo/internal/common/version"
)

const (
	controlTimeout       = 120 * time.Second
	controlActionTimeout = 1800 * time.Second
)

// Control 宿主控制通道
type Control struct {
	supervisor  *Supervisor
	stopping    chan struct{}
	stopOnce    sync.Once
	webui       *WebUI
	maintenance *HostMaintenance
	server      net.Listener
	mu          sync.Mutex
}

// NewControl 创建控制通道
func NewControl(supervisor *Supervisor) *Control {
	return &Control{supervisor: supervisor, stopping: make(chan struct{})}
}

// Stop 请求关闭宿主
func (c *Control) Stop() {
	c.stopOnce.Do(func() { close(c.stopping) })
}

// Dispatch 执行一次控制请求
func (c *Control) Dispatch(request map[string]any) (any, error) {
	action, _ := request["action"].(string)
	select {
	case <-c.stopping:
		if action != "status" {
			return nil, errors.New("宿主正在关闭")
		}
	default:
	}
	switch action {
	case "status":
		return c.supervisor.Statuses()
	case "open_webui":
		if c.webui == nil || !c.webui.Management() {
			return nil, errors.New("宿主 WebUI 未启用")
		}
		url, err := c.webui.OpenURL()
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": url}, nil
	case "shutdown":
		c.Stop()
		return map[string]any{"status": "stopping"}, nil
	case "start", "stop", "restart":
		botID, _ := request["bot_id"].(string)
		if strings.TrimSpace(botID) == "" {
			return nil, errors.New("缺少 Bot ID")
		}
		switch action {
		case "start":
			return c.supervisor.Start(botID)
		case "stop":
			return c.supervisor.Stop(botID)
		default:
			return c.supervisor.Restart(botID)
		}
	default:
		return nil, fmt.Errorf("未知宿主操作: %s", action)
	}
}

func (c *Control) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return
	}
	var request map[string]any
	if err := json.Unmarshal(line, &request); err != nil || request == nil {
		writeControlResponse(conn, map[string]any{"ok": false, "error": "控制请求必须是 JSON 对象"})
		return
	}
	action, _ := request["action"].(string)
	timeout := controlTimeout
	if action == "start" || action == "restart" || action == "install_plugin_dependencies" {
		timeout = controlActionTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	result, dispatchErr := c.Dispatch(request)
	response := map[string]any{"ok": dispatchErr == nil}
	if dispatchErr != nil {
		response["error"] = dispatchErr.Error()
	} else {
		response["result"] = result
	}
	writeControlResponse(conn, response)
}

func writeControlResponse(conn net.Conn, payload map[string]any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = conn.Write(append(encoded, '\n'))
}

// RunHost 持有工作区运行锁启动宿主，直到信号或控制通道请求关闭
func RunHost(ctx context.Context, workspace Workspace, confirmed map[string]struct{}) error {
	applyHostMemoryTuning()
	// 仅宿主入口提供此标记，Worker 不得自行升级共享环境
	_ = os.Setenv("MAIBOT_PACKAGE_RUNNER", "1")
	runLock, err := LockFilePath(filepath.Join(workspace.HostDirectory(), "run.lock"))
	if err != nil {
		return errors.New("宿主工作区正在被其他进程使用")
	}
	runLockHeld := true
	defer func() {
		if runLockHeld {
			runLock.Release()
		}
	}()
	if updatePending() {
		return applyHostPendingUpdate(workspace, func() {
			runLock.Release()
			runLockHeld = false
		})
	}
	descriptorPath := filepath.Join(workspace.HostDirectory(), "control.json")
	confirmed = confirmHostUpgrades(workspace, confirmed)
	supervisor := NewSupervisor(workspace)
	for botID := range confirmed {
		supervisor.upgradeConfirmed[botID] = struct{}{}
	}
	control := NewControl(supervisor)
	control.maintenance = NewHostMaintenance(supervisor)
	webui, err := NewWebUI(supervisor, workspace.Config, control.stopping)
	if err != nil {
		return err
	}
	webui.maintenance = control.maintenance
	webui.stop = control.Stop
	if webui.Management() && webui.staticRoot == "" {
		fmt.Fprintln(os.Stderr, "WebUI 前端资源不可用，请执行 pip install maibot-dashboard 或构建 dashboard")
	}
	supervisor.prepareDependencies = func() error {
		_, err := control.maintenance.InstallPluginDependenciesAutomatic(context.Background())
		return err
	}
	control.webui = webui
	if endpoint, listener, endpointErr := allocateEndpoint("control"); endpointErr == nil {
		defer releaseEndpoint(listener)
		if server, listenErr := listenControl(endpoint); listenErr == nil {
			control.server = server
			defer server.Close()
			go func() {
				for {
					conn, acceptErr := server.Accept()
					if acceptErr != nil {
						return
					}
					go control.handle(conn)
				}
			}()
			_ = publishControlDescriptor(descriptorPath, endpoint)
			defer os.Remove(descriptorPath)
		}
	}

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			control.Stop()
		case <-ctx.Done():
		}
	}()

	fmt.Printf("MaiBot 宿主已启动：%s\n", workspace.Root)
	if revision := version.Revision(); revision != "" {
		fmt.Printf("MaiGo 构建版本 %s，Git 提交 %s\n", version.String(), revision)
	}
	if webui.Management() {
		if url, urlErr := webui.OpenURL(); urlErr == nil {
			fmt.Printf("WebUI：%s（登录链接一分钟内有效）\n", url)
		}
		if token := webui.TemporaryToken(); token != "" {
			fmt.Printf("WebUI 临时登录密码：%s\n", token)
		}
	}
	fmt.Println("可用 maigo host status/start/stop/restart 管理 Bot；Ctrl+C 关闭宿主。")

	go func() {
		for _, failure := range supervisor.StartDesired() {
			fmt.Fprintf(os.Stderr, "Bot 启动失败 %s\n", failure)
		}
	}()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- webui.ListenAndServe(runCtx)
	}()
	select {
	case <-control.stopping:
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			cancel()
			_ = supervisor.Shutdown()
			return fmt.Errorf("宿主 WebUI 异常退出: %w", err)
		}
	}
	control.maintenance.Finish(ctx)
	cancel()
	shutdownErr := supervisor.Shutdown()
	closeErr := webui.Close()
	joined := errors.Join(shutdownErr, closeErr)
	if joined != nil {
		return joined
	}
	return applyHostPendingUpdate(workspace, func() {
		runLock.Release()
		runLockHeld = false
	})
}

func publishControlDescriptor(path, endpoint string) error {
	encoded, err := json.Marshal(map[string]any{"version": 1, "endpoint": endpoint})
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return err
	}
	temporary := filepath.Join(directory, "."+filepath.Base(path)+"."+fmt.Sprint(time.Now().UnixNano())+".tmp")
	if err := os.WriteFile(temporary, encoded, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

const (
	defaultHostMemoryLimitBytes = 40 << 20
	defaultHostGCPercent        = 50
)

// applyHostMemoryTuning 为宿主进程收敛独立 GC 水位，不修改环境变量以免影响 Worker。
func applyHostMemoryTuning() {
	if raw := strings.TrimSpace(os.Getenv("MAIGO_HOST_GOMEMLIMIT")); raw != "" {
		if limit, ok := parseMemoryLimitBytes(raw); ok {
			debug.SetMemoryLimit(limit)
		}
	} else {
		current := debug.SetMemoryLimit(-1)
		if current <= 0 || current > defaultHostMemoryLimitBytes {
			debug.SetMemoryLimit(defaultHostMemoryLimitBytes)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("MAIGO_HOST_GOGC")); raw != "" {
		if strings.EqualFold(raw, "off") {
			debug.SetGCPercent(-1)
		} else if percent, err := strconv.Atoi(raw); err == nil && percent >= 0 {
			debug.SetGCPercent(percent)
		}
		return
	}
	if current := debug.SetGCPercent(-1); current < 0 || current > defaultHostGCPercent {
		debug.SetGCPercent(defaultHostGCPercent)
	} else {
		debug.SetGCPercent(current)
	}
}

func parseMemoryLimitBytes(raw string) (int64, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, false
	}
	suffixes := []struct {
		unit string
		mult int64
	}{
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"GB", 1000 * 1000 * 1000},
		{"MB", 1000 * 1000},
		{"KB", 1000},
		{"B", 1},
	}
	for _, entry := range suffixes {
		if strings.HasSuffix(value, entry.unit) {
			num := strings.TrimSpace(strings.TrimSuffix(value, entry.unit))
			n, err := strconv.ParseInt(num, 10, 64)
			if err != nil || n <= 0 {
				return 0, false
			}
			return n * entry.mult, true
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ControlRequest 连接运行中的宿主执行一次控制请求
func ControlRequest(root, action, botID string) (any, error) {
	descriptorPath := filepath.Join(root, "host", "control.json")
	raw, err := os.ReadFile(descriptorPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("宿主尚未运行，请先执行 maigo run")
		}
		return nil, err
	}
	var descriptor struct {
		Version  int    `json:"version"`
		Endpoint string `json:"endpoint"`
	}
	if err := json.Unmarshal(raw, &descriptor); err != nil || descriptor.Version != 1 || descriptor.Endpoint == "" {
		return nil, errors.New("宿主连接信息格式无效")
	}
	conn, err := dialControl(descriptor.Endpoint)
	if err != nil {
		return nil, errors.New("无法连接宿主，连接记录可能已过期；请检查宿主是否仍在运行")
	}
	defer conn.Close()
	request := map[string]any{"action": action}
	if botID != "" {
		request["bot_id"] = botID
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	timeout := controlTimeout
	if action == "start" || action == "restart" || action == "install_plugin_dependencies" {
		timeout = controlActionTimeout
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(append(encoded, '\n')); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var response struct {
		OK     bool            `json:"ok"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return nil, errors.New("宿主返回了无效响应")
	}
	if !response.OK {
		return nil, errors.New(response.Error)
	}
	var result any
	if len(response.Result) > 0 {
		_ = json.Unmarshal(response.Result, &result)
	}
	return result, nil
}
