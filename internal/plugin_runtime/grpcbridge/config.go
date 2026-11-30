package grpcbridge

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Mode gRPC Bridge 监听模式，对齐 MAIGO_GRPC_BRIDGE_MODE。
type Mode string

const (
	// ModeDisabled 不启动 Bridge 监听。
	ModeDisabled Mode = "disabled"
	// ModeManaged 由主核按需拉起本地 python_bridge 子进程。
	ModeManaged Mode = "managed"
	// ModeRemote 接受独立部署的 python_bridge 主动拨号。
	ModeRemote Mode = "remote"
)

const (
	envMode       = "MAIGO_GRPC_BRIDGE_MODE"
	envListen     = "MAIGO_GRPC_BRIDGE_LISTEN"
	envToken      = "MAIGO_GRPC_BRIDGE_TOKEN"
	envTLSCert    = "MAIGO_GRPC_TLS_CERT"
	envTLSKey     = "MAIGO_GRPC_TLS_KEY"
	envTLSCA      = "MAIGO_GRPC_TLS_CA"
	envBridgeBin  = "MAIGO_PYTHON_BRIDGE_BIN"
	envBridgeDir  = "MAIGO_PYTHON_BRIDGE_DIR"
	bridgeSocket  = "plugin_bridge.sock"
	defaultListen = "127.0.0.1:0"

	defaultSpawnTimeout = 60 * time.Second
)

// Config gRPC Bridge 启动参数。
type Config struct {
	Mode               Mode
	Listen             string
	Token              string
	TLSCertFile        string
	TLSKeyFile         string
	TLSCAFile          string
	InstanceRoot       string
	MaxRestartAttempts int
	ManagedBin         string
	ManagedDir         string
	SpawnTimeout       time.Duration
}

// ConfigFromEnv 读取 MAIGO_GRPC_BRIDGE_* 与 TLS 环境变量。
func ConfigFromEnv(instanceRoot string) Config {
	mode := Mode(strings.ToLower(strings.TrimSpace(os.Getenv(envMode))))
	if mode == "" {
		mode = ModeManaged
	}
	return Config{
		Mode:         mode,
		Listen:       strings.TrimSpace(os.Getenv(envListen)),
		Token:        strings.TrimSpace(os.Getenv(envToken)),
		TLSCertFile:  strings.TrimSpace(os.Getenv(envTLSCert)),
		TLSKeyFile:   strings.TrimSpace(os.Getenv(envTLSKey)),
		TLSCAFile:    strings.TrimSpace(os.Getenv(envTLSCA)),
		InstanceRoot: strings.TrimSpace(instanceRoot),
		ManagedBin:   strings.TrimSpace(os.Getenv(envBridgeBin)),
		ManagedDir:   strings.TrimSpace(os.Getenv(envBridgeDir)),
	}
}

// Enabled 报告配置是否要求启动监听。
func (c Config) Enabled() bool {
	return c.Mode == ModeManaged || c.Mode == ModeRemote
}

func (c Config) normalized() (Config, error) {
	if c.Mode == "" {
		c.Mode = ModeDisabled
	}
	switch c.Mode {
	case ModeDisabled, ModeManaged, ModeRemote:
	default:
		return c, fmt.Errorf("未知的 MAIGO_GRPC_BRIDGE_MODE: %s", c.Mode)
	}
	c.Listen = strings.TrimSpace(c.Listen)
	c.InstanceRoot = strings.TrimSpace(c.InstanceRoot)
	if c.SpawnTimeout <= 0 {
		c.SpawnTimeout = defaultSpawnTimeout
	}
	if c.TLSCertFile != "" && c.TLSKeyFile == "" {
		return c, fmt.Errorf("MAIGO_GRPC_TLS_CERT 已设置但缺少 MAIGO_GRPC_TLS_KEY")
	}
	return c, nil
}

// defaultListenAddress 返回当前平台的默认监听目标。
func (c Config) defaultListenAddress() string {
	if c.Mode == ModeManaged && runtime.GOOS != "windows" {
		root := c.InstanceRoot
		if root == "" {
			root = os.TempDir()
		}
		return filepath.Join(root, "temp", bridgeSocket)
	}
	return defaultListen
}

// isLoopbackListen 判断监听目标是否只绑定回环地址。
func isLoopbackListen(address string) bool {
	address = strings.TrimSpace(address)
	if address == "" {
		return true
	}
	if strings.HasPrefix(address, "unix://") || strings.HasPrefix(address, "/") || strings.HasSuffix(address, ".sock") {
		return true
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if host == "" || host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
