package grpcbridge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/plugin_runtime/host"
	"MaiGo/internal/plugin_runtime/protocol"
)

const (
	// maxBridgeFrameBytes 单帧上限 32 MiB，兼容 render.html2png 的 base64 图片。
	maxBridgeFrameBytes = 32 << 20
	bridgeHelloTimeout  = 15 * time.Second
)

// Server 主核侧 Python Bridge：接收 python_bridge 拨号并作为 Host 的插件后端。
type Server struct {
	runtimeHost *host.Host
	cfg         Config
	token       string

	mu             sync.RWMutex
	listener       net.Listener
	addr           string
	started        bool
	sessions       map[*bridgeSession]struct{}
	pluginSessions map[string]*bridgeSession

	available atomic.Bool
	stopOnce  sync.Once
	managed   *managedSupervisor
}

// New 构造 Bridge，并在配置启用时注册为 Host 的插件后端。
func New(runtimeHost *host.Host, cfg Config) (*Server, error) {
	if runtimeHost == nil {
		return nil, errors.New("Python Bridge 需要插件运行时 Host")
	}
	normalized, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(normalized.Token)
	if token == "" {
		token, err = generateSessionToken()
		if err != nil {
			return nil, err
		}
	}
	server := &Server{
		runtimeHost:    runtimeHost,
		cfg:            normalized,
		token:          token,
		sessions:       make(map[*bridgeSession]struct{}),
		pluginSessions: make(map[string]*bridgeSession),
	}
	if normalized.Enabled() {
		runtimeHost.RegisterPluginBackend(server)
		runtimeHost.RegisterBackendCloser(server.Stop)
		runtimeHost.SetPythonBridgeController(server)
		runtimeHost.SetPluginFileProxyResolver(func(pluginID string) (bool, bool) {
			session := server.sessionFor(pluginID)
			if session == nil {
				return false, false
			}
			return session.proxyInfo()
		})
	}
	return server, nil
}

// Token 返回本次启动生效的会话令牌（托管模式用于注入子进程环境）。
func (s *Server) Token() string {
	if s == nil {
		return ""
	}
	return s.token
}

// Address 返回实际监听地址；未启动时为空。
func (s *Server) Address() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.addr
}

// Start 启动监听；disabled 模式为空操作。
func (s *Server) Start(ctx context.Context) (string, error) {
	if s == nil || !s.cfg.Enabled() {
		return "", nil
	}
	s.mu.Lock()
	if s.started {
		addr := s.addr
		s.mu.Unlock()
		return addr, nil
	}
	s.mu.Unlock()

	listen := s.cfg.Listen
	if listen == "" {
		listen = s.cfg.defaultListenAddress()
	}
	if s.cfg.Mode == ModeRemote && strings.TrimSpace(s.cfg.Token) == "" && !isLoopbackListen(listen) {
		return "", fmt.Errorf("远程 Bridge 监听 %s 需要 MAIGO_GRPC_BRIDGE_TOKEN", listen)
	}
	rawListener, address, err := listenBridge(listen)
	if err != nil {
		return "", err
	}
	listener := rawListener
	if tlsCfg, err := s.tlsConfig(); err != nil {
		_ = rawListener.Close()
		return "", err
	} else if tlsCfg != nil {
		listener = tls.NewListener(rawListener, tlsCfg)
	}

	s.mu.Lock()
	s.listener = listener
	s.addr = address
	s.started = true
	s.mu.Unlock()

	go s.acceptLoop(listener, address)
	s.available.Store(true)
	s.runtimeHost.SetPythonBridgeAvailable(true)

	if s.cfg.Mode == ModeManaged {
		s.managed = newManagedSupervisor(s)
		if err := s.managed.Start(ctx); err != nil {
			zap.L().Warn("python_bridge 托管子进程启动失败", zap.Error(err))
		}
	}
	zap.L().Info("Python 插件 Bridge 已启动",
		zap.String("mode", string(s.cfg.Mode)),
		zap.String("address", address))
	return address, nil
}

func (s *Server) acceptLoop(listener net.Listener, address string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if s.available.Load() && !errors.Is(err, net.ErrClosed) {
				zap.L().Warn("Python Bridge 监听退出", zap.String("address", address), zap.Error(err))
			}
			return
		}
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetKeepAlive(true)
			_ = tcpConn.SetKeepAlivePeriod(20 * time.Second)
		}
		go s.serveConn(conn)
	}
}

func (s *Server) serveConn(conn net.Conn) {
	if !s.available.Load() {
		_ = conn.Close()
		return
	}
	session := newBridgeSession(s, conn)
	s.addSession(session)
	defer s.removeSession(session)
	if err := session.run(); err != nil && !errors.Is(err, net.ErrClosed) {
		zap.L().Debug("Python Bridge 会话结束", zap.Error(err))
	}
}

// Stop 关闭监听与所有会话，并通知 Host 后端不可用。
func (s *Server) Stop(_ context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() {
		s.available.Store(false)
		s.runtimeHost.SetPythonBridgeAvailable(false)
		if s.managed != nil {
			s.managed.Stop()
		}
		s.mu.Lock()
		listener := s.listener
		sessions := make([]*bridgeSession, 0, len(s.sessions))
		for session := range s.sessions {
			sessions = append(sessions, session)
		}
		s.listener = nil
		s.started = false
		s.mu.Unlock()

		if listener != nil {
			_ = listener.Close()
		}
		for _, session := range sessions {
			session.close("Python Bridge 已关闭", true)
		}
	})
	return nil
}

// Handles 报告该插件是否由任一已连接 Bridge 会话持有。
func (s *Server) Handles(pluginID string) bool {
	return s.sessionFor(pluginID) != nil
}

// SendRequest 把 Host 下行请求投递到持有该插件的 Bridge 会话。
func (s *Server) SendRequest(ctx context.Context, method, pluginID string, payload map[string]any, timeoutMS int64) (protocol.Envelope, error) {
	session := s.sessionFor(pluginID)
	if session == nil {
		return protocol.Envelope{}, fmt.Errorf("插件 %s 未连接到 Python Bridge", pluginID)
	}
	return session.sendRequest(ctx, method, pluginID, payload, timeoutMS)
}

func (s *Server) sessionFor(pluginID string) *bridgeSession {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return nil
	}
	s.mu.RLock()
	session := s.pluginSessions[pluginID]
	s.mu.RUnlock()
	return session
}

func (s *Server) bindPluginSession(pluginID string, session *bridgeSession) {
	if s == nil || session == nil || pluginID == "" {
		return
	}
	s.mu.Lock()
	if s.pluginSessions == nil {
		s.pluginSessions = make(map[string]*bridgeSession)
	}
	s.pluginSessions[pluginID] = session
	s.mu.Unlock()
}

func (s *Server) unbindPluginSession(pluginID string, session *bridgeSession) {
	if s == nil || pluginID == "" {
		return
	}
	s.mu.Lock()
	if s.pluginSessions[pluginID] == session {
		delete(s.pluginSessions, pluginID)
	}
	s.mu.Unlock()
}

func (s *Server) addSession(session *bridgeSession) {
	s.mu.Lock()
	s.sessions[session] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) removeSession(session *bridgeSession) {
	s.mu.Lock()
	delete(s.sessions, session)
	for pluginID, owner := range s.pluginSessions {
		if owner == session {
			delete(s.pluginSessions, pluginID)
		}
	}
	s.mu.Unlock()
}

func (s *Server) tlsConfig() (*tls.Config, error) {
	if strings.TrimSpace(s.cfg.TLSCertFile) == "" {
		return nil, nil
	}
	certificate, err := tls.LoadX509KeyPair(s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("加载 Bridge TLS 证书失败: %w", err)
	}
	config := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}
	if strings.TrimSpace(s.cfg.TLSCAFile) != "" {
		pool := x509.NewCertPool()
		raw, err := os.ReadFile(s.cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("读取 Bridge TLS CA 失败: %w", err)
		}
		if !pool.AppendCertsFromPEM(raw) {
			return nil, errors.New("Bridge TLS CA 不包含有效证书")
		}
		config.ClientCAs = pool
		config.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return config, nil
}

func listenBridge(address string) (net.Listener, string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		address = defaultListen
	}
	path := strings.TrimPrefix(address, "unix://")
	if strings.HasPrefix(address, "unix://") || strings.HasPrefix(path, "/") || strings.HasSuffix(path, ".sock") {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, "", err
		}
		_ = os.Remove(path)
		listener, err := net.Listen("unix", path)
		if err != nil {
			return nil, "", err
		}
		if err := os.Chmod(path, 0o600); err != nil {
			zap.L().Warn("Bridge UDS 权限设置失败", zap.String("path", path), zap.Error(err))
		}
		return listener, address, nil
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, "", err
	}
	return listener, listener.Addr().String(), nil
}
