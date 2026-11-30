package test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/grpcbridge"
	"MaiGo/internal/plugin_runtime/protocol"
)

const pythonBridgePluginID = "test.python-bridge-sample"

type pythonBridgeEnv struct {
	host      *pluginruntime.Host
	server    *grpcbridge.Server
	address   string
	pluginDir string
	instance  string
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("解析仓库根目录失败: %v", err)
	}
	return root
}

func pythonBridgeDir(t *testing.T) string {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("MAIGO_PYTHON_BRIDGE_DIR"))
	if dir == "" {
		dir = filepath.Join(repoRoot(t), "python_bridge")
	}
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err != nil {
		t.Skipf("python_bridge 未找到: %s", dir)
	}
	return dir
}

func bridgePython(t *testing.T, dir string) string {
	t.Helper()
	for _, candidate := range []string{
		filepath.Join(dir, ".venv", "Scripts", "python.exe"),
		filepath.Join(dir, ".venv", "bin", "python"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	t.Skip("python_bridge/.venv 未准备，请先在 python_bridge 运行 uv sync")
	return ""
}

func samplePluginSource(t *testing.T) string {
	t.Helper()
	return filepath.Join(pythonBridgeDir(t), "tests", "fixtures", "sample_plugin")
}

func copyPlugin(t *testing.T, destination string, enabled bool) string {
	t.Helper()
	source := samplePluginSource(t)
	target := filepath.Join(destination, "sample_plugin")
	if err := copyDirectory(source, target); err != nil {
		t.Fatalf("复制测试插件失败: %v", err)
	}
	if !enabled {
		config := "[plugin]\nenabled = false\nconfig_version = \"1.0.0\"\n\n[sample]\nmessage = \"hello\"\ncount = 3\nmode = \"a\"\n"
		if err := os.WriteFile(filepath.Join(target, "config.toml"), []byte(config), 0o644); err != nil {
			t.Fatalf("写入禁用配置失败: %v", err)
		}
	}
	return target
}

func copyDirectory(source, target string) error {
	return filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return os.MkdirAll(target, 0o755)
		}
		destination := filepath.Join(target, relative)
		if info.IsDir() {
			return os.MkdirAll(destination, 0o755)
		}
		if strings.HasSuffix(destination, ".pyc") || strings.Contains(destination, "__pycache__") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(destination, raw, info.Mode())
	})
}

func newPythonBridgeHost(t *testing.T, pluginDirs, instance string) *pluginruntime.Host {
	t.Helper()
	t.Setenv("MAIBOT_PLUGIN_DIRS", pluginDirs)
	t.Setenv("MAIBOT_INSTANCE_DIR", instance)
	t.Setenv("MAIGO_INSTANCE_DIR", instance)
	host := pluginruntime.NewHost()
	host.SetInstanceRoot(instance)
	register := func(name string, handler func(context.Context, string, string, map[string]any) (any, error)) {
		if err := host.RegisterCapability(name, handler); err != nil {
			t.Fatalf("注册能力 %s 失败: %v", name, err)
		}
	}
	register("send.text", func(context.Context, string, string, map[string]any) (any, error) {
		return map[string]any{"success": true, "message_id": "msg-1"}, nil
	})
	register("send.image", func(context.Context, string, string, map[string]any) (any, error) {
		return map[string]any{"success": true, "message_id": "msg-2"}, nil
	})
	register("render.html2png", func(context.Context, string, string, map[string]any) (any, error) {
		return map[string]any{"success": true, "result": map[string]any{"image_base64": "aGk=", "mime_type": "image/png"}}, nil
	})
	register("llm.generate", func(context.Context, string, string, map[string]any) (any, error) {
		return map[string]any{"response": "hello"}, nil
	})
	register("webui.claim_upload", func(context.Context, string, string, map[string]any) (any, error) {
		upload := map[string]any{
			"path":           "/remote/uploads/up.txt",
			"filename":       "up.txt",
			"content_base64": base64.StdEncoding.EncodeToString([]byte("proxied-bytes")),
		}
		return map[string]any{"success": true, "upload": upload}, nil
	})
	return host
}

func startPythonBridge(t *testing.T, mode grpcbridge.Mode) *pythonBridgeEnv {
	t.Helper()
	bridgeDir := pythonBridgeDir(t)
	instance := t.TempDir()
	pluginRoot := t.TempDir()
	pluginDir := copyPlugin(t, pluginRoot, true)
	host := newPythonBridgeHost(t, pluginRoot, instance)
	config := grpcbridge.Config{
		Mode:               mode,
		Listen:             "127.0.0.1:0",
		Token:              "test-bridge-token",
		InstanceRoot:       instance,
		MaxRestartAttempts: 3,
		ManagedDir:         bridgeDir,
		SpawnTimeout:       90 * time.Second,
	}
	server, err := grpcbridge.New(host, config)
	if err != nil {
		t.Fatalf("创建 gRPC Bridge 失败: %v", err)
	}
	address, err := server.Start(context.Background())
	if err != nil {
		t.Fatalf("启动 gRPC Bridge 失败: %v", err)
	}
	env := &pythonBridgeEnv{host: host, server: server, address: address, pluginDir: pluginDir, instance: instance}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
		_ = host.Stop(ctx)
	})
	return env
}

func waitFor(t *testing.T, timeout time.Duration, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", description)
}

func waitPluginReady(t *testing.T, env *pythonBridgeEnv) {
	t.Helper()
	waitFor(t, 90*time.Second, "python_bridge 注册插件", func() bool {
		return env.host.HasPluginBackend(pythonBridgePluginID)
	})
}

func toolStructured(t *testing.T, host *pluginruntime.Host, name string, args map[string]any) map[string]any {
	t.Helper()
	result := host.ExecuteTool(context.Background(), name, args, pluginruntime.ToolExecutionContext{SessionID: "session-1"})
	if !result.Success {
		t.Fatalf("工具 %s 执行失败: %s", name, result.ErrorMessage)
	}
	output, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("工具 %s 返回不是对象: %#v", name, result.StructuredContent)
	}
	return output
}

func asInt64(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	default:
		return 0
	}
}

func TestPythonBridgeManagedLifecycle(t *testing.T) {
	env := startPythonBridge(t, grpcbridge.ModeManaged)
	waitPluginReady(t, env)
	if !env.server.ManagedRunning() {
		t.Fatal("托管模式应拉起 python_bridge 子进程")
	}

	echo := toolStructured(t, env.host, "sample_echo", map[string]any{"text": "abc"})
	if echo["content"] != "abc" {
		t.Fatalf("工具返回内容错误: %#v", echo)
	}
	if big := asInt64(echo["big"]); big != 9007199254740993 {
		t.Fatalf("大整数精度丢失: %d", big)
	}

	entry := env.host.Components().GetComponent(pythonBridgePluginID + ".sample_ping")
	if entry == nil {
		t.Fatal("命令组件未注册")
	}
	command := env.host.ExecuteCommand(context.Background(), entry, pluginruntime.CommandExecutionContext{
		Text: "/ping", SessionID: "session-1", Platform: "test", UserID: "u1",
	})
	if !command.Success || command.Response != "pong" {
		t.Fatalf("命令执行结果错误: %#v", command)
	}

	event, err := env.host.InvokePlugin(context.Background(), protocol.MethodPluginEmitEvent, pythonBridgePluginID, "sample_event", map[string]any{"stream_id": "session-1"}, 10000)
	if err != nil || event.Error != nil {
		t.Fatalf("事件调用失败: %v %v", err, event.Error)
	}
	if event.Payload["continue_processing"] != true {
		t.Fatalf("事件返回值错误: %#v", event.Payload)
	}

	hook := env.host.EmitHook(context.Background(), "chat.receive.before_process", map[string]any{"message": map[string]any{}})
	if len(hook.Errors) != 0 || hook.Aborted {
		t.Fatalf("Hook 执行失败: %#v", hook)
	}

	api, err := env.host.InvokeAPI(context.Background(), pythonBridgePluginID, "sample_api", nil, 10000)
	if err != nil || api.Error != nil {
		t.Fatalf("API 调用失败: %v %v", err, api.Error)
	}
	if count := asInt64(api.Payload["result"].(map[string]any)["count"]); count != 3 {
		t.Fatalf("API 配置值错误: %d", count)
	}

	caps := toolStructured(t, env.host, "sample_capabilities", map[string]any{"stream_id": "session-1"})
	if caps["text_ok"] != true {
		t.Fatalf("send.text 调用失败: %#v", caps)
	}
	if asInt64(caps["image_base64_len"]) != 4 {
		t.Fatalf("render.html2png 结果错误: %#v", caps)
	}

	claimed := toolStructured(t, env.host, "sample_claim_upload", map[string]any{"upload_id": "upload-1"})
	if asInt64(claimed["size"]) != int64(len("proxied-bytes")) {
		t.Fatalf("claim_upload 字节落盘失败: %#v", claimed)
	}

	config := map[string]any{
		"plugin": map[string]any{"enabled": true, "config_version": "1.0.0"},
		"sample": map[string]any{"message": "updated", "count": int64(9), "mode": "b"},
	}
	acknowledged, err := env.host.NotifyPluginConfigUpdated(context.Background(), pythonBridgePluginID, config, "1.0.1", "self")
	if err != nil || !acknowledged {
		t.Fatalf("配置热更新失败: %v", err)
	}
	state := toolStructured(t, env.host, "sample_state", nil)
	if asInt64(state["generation"]) != 1 {
		t.Fatalf("on_config_update 未触发: %#v", state)
	}
	api, err = env.host.InvokeAPI(context.Background(), pythonBridgePluginID, "sample_api", nil, 10000)
	if err != nil || api.Error != nil {
		t.Fatalf("配置更新后 API 调用失败: %v %v", err, api.Error)
	}
	if count := asInt64(api.Payload["result"].(map[string]any)["count"]); count != 9 {
		t.Fatalf("配置热更新未生效: %d", count)
	}

	oldPID := env.server.ManagedPID()
	if oldPID <= 0 {
		t.Fatal("托管进程 PID 无效")
	}
	if err := grpcbridge.KillProcessTree(oldPID); err != nil {
		t.Fatalf("强杀托管进程树失败: %v", err)
	}
	waitFor(t, 90*time.Second, "python_bridge 重连并恢复插件", func() bool {
		if env.server.ManagedPID() == 0 || env.server.ManagedPID() == oldPID {
			return false
		}
		if !env.host.HasPluginBackend(pythonBridgePluginID) {
			return false
		}
		result := env.host.ExecuteTool(context.Background(), "sample_echo", map[string]any{"text": "after"}, pluginruntime.ToolExecutionContext{})
		return result.Success
	})
}

func TestPythonBridgeDynamicEnable(t *testing.T) {
	bridgeDir := pythonBridgeDir(t)
	instance := t.TempDir()
	pluginRoot := t.TempDir()
	pluginDir := copyPlugin(t, pluginRoot, false)
	host := newPythonBridgeHost(t, pluginRoot, instance)
	if host.HasEnabledPythonBridgePlugins() {
		t.Fatal("禁用配置不应判为需要 Bridge")
	}
	server, err := grpcbridge.New(host, grpcbridge.Config{
		Mode:               grpcbridge.ModeManaged,
		Listen:             "127.0.0.1:0",
		InstanceRoot:       instance,
		MaxRestartAttempts: 3,
		ManagedDir:         bridgeDir,
		SpawnTimeout:       90 * time.Second,
	})
	if err != nil {
		t.Fatalf("创建 Bridge 失败: %v", err)
	}
	if _, err := server.Start(context.Background()); err != nil {
		t.Fatalf("启动 Bridge 失败: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
		_ = host.Stop(ctx)
	})
	time.Sleep(500 * time.Millisecond)
	if server.ManagedRunning() || server.HasSessions() {
		t.Fatal("全部 Python 插件禁用时不应拉起 python_bridge")
	}
	if host.HasPluginBackend(pythonBridgePluginID) {
		t.Fatal("禁用插件不应注册")
	}

	enabled := "[plugin]\nenabled = true\nconfig_version = \"1.0.0\"\n\n[sample]\nmessage = \"hello\"\ncount = 3\nmode = \"a\"\n"
	if err := os.WriteFile(filepath.Join(pluginDir, "config.toml"), []byte(enabled), 0o644); err != nil {
		t.Fatalf("写入启用配置失败: %v", err)
	}
	status, err := host.ApplyPluginConfig(context.Background(), pythonBridgePluginID)
	if err != nil {
		t.Fatalf("动态启用失败: %v", err)
	}
	if status != "success" {
		t.Fatalf("动态启用状态错误: %s", status)
	}
	if !server.ManagedRunning() || !host.HasPluginBackend(pythonBridgePluginID) {
		t.Fatal("动态启用后托管进程或插件注册缺失")
	}
	if result := host.ExecuteTool(context.Background(), "sample_echo", map[string]any{"text": "dynamic"}, pluginruntime.ToolExecutionContext{}); !result.Success {
		t.Fatalf("动态启用后工具调用失败: %s", result.ErrorMessage)
	}

	disabled := "[plugin]\nenabled = false\nconfig_version = \"1.0.0\"\n\n[sample]\nmessage = \"hello\"\ncount = 3\nmode = \"a\"\n"
	if err := os.WriteFile(filepath.Join(pluginDir, "config.toml"), []byte(disabled), 0o644); err != nil {
		t.Fatalf("写入禁用配置失败: %v", err)
	}
	if _, err := host.ApplyPluginConfig(context.Background(), pythonBridgePluginID); err != nil {
		t.Fatalf("动态禁用失败: %v", err)
	}
	waitFor(t, 30*time.Second, "禁用全部 Python 插件后关闭托管进程", func() bool {
		return !server.ManagedRunning() && !host.HasPluginBackend(pythonBridgePluginID)
	})
}

func TestPythonBridgeRemoteMode(t *testing.T) {
	bridgeDir := pythonBridgeDir(t)
	python := bridgePython(t, bridgeDir)
	instance := t.TempDir()
	pluginRoot := t.TempDir()
	copyPlugin(t, pluginRoot, true)
	host := newPythonBridgeHost(t, pluginRoot, instance)
	server, err := grpcbridge.New(host, grpcbridge.Config{
		Mode:         grpcbridge.ModeRemote,
		Listen:       "127.0.0.1:0",
		Token:        "remote-token",
		InstanceRoot: instance,
		SpawnTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("创建远程 Bridge 失败: %v", err)
	}
	address, err := server.Start(context.Background())
	if err != nil {
		t.Fatalf("启动远程 Bridge 失败: %v", err)
	}
	var logs bytes.Buffer
	command := exec.Command(python, "-m", "maigo_bridge",
		"--mode", "remote",
		"--target", address,
		"--token", "remote-token",
		"--plugin-dirs", pluginRoot,
		"--data-dir", filepath.Join(instance, "data", "plugins"),
		"--no-dependency-install",
	)
	command.Dir = bridgeDir
	command.Env = append(os.Environ(), "MAIGO_BRIDGE_LOG_LEVEL=INFO")
	command.Stdout = io.Discard
	command.Stderr = &logs
	if err := command.Start(); err != nil {
		t.Fatalf("启动远程 python_bridge 失败: %v", err)
	}
	t.Cleanup(func() {
		if command.Process != nil {
			_ = grpcbridge.KillProcessTree(command.Process.Pid)
			_ = command.Process.Kill()
		}
		_ = command.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
		_ = host.Stop(ctx)
		if t.Failed() {
			t.Logf("python_bridge 日志:\n%s", logs.String())
		}
	})
	waitFor(t, 90*time.Second, "远程 python_bridge 注册插件", func() bool {
		return host.HasPluginBackend(pythonBridgePluginID)
	})
	if supports, remote := host.PluginFileProxyEnabled(pythonBridgePluginID); !supports || !remote {
		t.Fatalf("远程模式应声明文件代理: supports=%v remote=%v", supports, remote)
	}
	claimed := toolStructured(t, host, "sample_claim_upload", map[string]any{"upload_id": "upload-remote"})
	if asInt64(claimed["size"]) != int64(len("proxied-bytes")) {
		t.Fatalf("远程文件字节透传失败: %#v", claimed)
	}
}
