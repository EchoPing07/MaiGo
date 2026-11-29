package app

import (
	httpservice "MaiGo/internal/common/http_service"
	"context"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"time"

	"MaiGo/internal/common/database"
	"MaiGo/internal/common/version"
	"MaiGo/internal/config"
	"MaiGo/internal/config/model_profiles"
	"MaiGo/internal/core/internal_chat"
	"MaiGo/internal/files"
	maisaruntime "MaiGo/internal/maisaka/runtime"
	"MaiGo/internal/mcp_module"
	"MaiGo/internal/platform_io"
	"MaiGo/internal/plugin_market"
	"MaiGo/internal/plugin_runtime"
	"MaiGo/internal/runtime/execution"
	botservices "MaiGo/internal/services"
	"MaiGo/internal/services/html_render"
	"MaiGo/internal/services/news"
	"MaiGo/internal/webui/dashboardstatic"
	"MaiGo/internal/webui/middleware"
	"MaiGo/internal/webui/routers"

	"github.com/bytedance/sonic"
	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
)

type App struct {
	boot               config.Bootstrap
	auth               *auth.Manager
	memMgr             *memory.Manager
	maiAgent           *maisaruntime.Agent
	modelStore         *modelprofiles.Store
	mcpStore           *mcp.Store
	files              *filesvc.Service
	newsSvc            *news.Service
	htmlRenderSvc      *htmlrender.Service
	chatHub            *internalchat.Hub
	pluginMarket       *pluginmarket.Service
	pluginHost         *pluginruntime.Host
	antiCrawler        *antiCrawlerMiddleware
	acpAgent           webuiapi.AgentControlService
	desktopPet         webuiapi.DesktopPetControl
	desktopPetChat     func(context.Context, string) (string, error)
	botAccounts        *botservices.BotAccountService
	botOnline          func(platform, accountID string) bool
	botAccountPairs    func(context.Context) ([][2]string, error)
	platformAdapters   webuiapi.PlatformAdapterSource
	avatar             *platformio.AvatarService
	router             http.Handler
	maimLegacy         http.HandlerFunc
	maimAPI            http.HandlerFunc
	consoleSubmit      func(context.Context, string) error
	consoleCompletions func() []string

	enforceMu             sync.RWMutex
	enforcePublicOutbound func() bool

	executionSettings    *execution.Controller
	schedulerMu          sync.RWMutex
	sessionTaskSubmitter func(context.Context, string, func(context.Context) error) error

	configHooksMu          sync.RWMutex
	reloadBotConfig        func() error
	reloadModelConfig      func() error
	onChatSessionDeleted   func(context.Context, string)
	onClearChatHistory     func(context.Context, string)
}

func New(boot config.Bootstrap, memMgr *memory.Manager, maiAgent *maisaruntime.Agent, models *modelprofiles.Store, mcpServers *mcp.Store, files *filesvc.Service, newsSvc *news.Service, htmlRenderSvc *htmlrender.Service, chatHub *internalchat.Hub, pluginHost *pluginruntime.Host, acpAgent webuiapi.AgentControlService, desktopPet webuiapi.DesktopPetControl, desktopPetChat func(context.Context, string) (string, error), botAccounts *botservices.BotAccountService, botOnline func(platform, accountID string) bool, botAccountPairs func(context.Context) ([][2]string, error), platformAdapters webuiapi.PlatformAdapterSource, avatar *platformio.AvatarService, executionSettings *execution.Controller) *App {
	instanceDir := config.InstanceRoot()
	securityConfig, err := loadAntiCrawlerConfig(instanceDir)
	if err != nil {
		// main.go 的 New 调用没有错误返回值，坏 TOML 用 panic 拒绝启动，避免静默降级
		panic(err)
	}
	// 鉴权令牌即实例 data/webui.json 的 access_token，对齐 Python TokenManager
	authManager := auth.NewManager(func(token string) bool {
		return webuiapi.VerifyAccessToken(instanceDir, token)
	})
	authManager.SetSecureCookie(securityConfig.secureCookie)
	app := &App{
		boot:              boot,
		auth:              authManager,
		antiCrawler:       newAntiCrawlerMiddleware(securityConfig, authManager),
		memMgr:            memMgr,
		maiAgent:          maiAgent,
		modelStore:        models,
		mcpStore:          mcpServers,
		files:             files,
		newsSvc:           newsSvc,
		htmlRenderSvc:     htmlRenderSvc,
		chatHub:           chatHub,
		pluginMarket:      pluginmarket.NewService(),
		pluginHost:        pluginHost,
		acpAgent:          acpAgent,
		desktopPet:        desktopPet,
		desktopPetChat:    desktopPetChat,
		botAccounts:       botAccounts,
		botOnline:         botOnline,
		botAccountPairs:   botAccountPairs,
		platformAdapters:  platformAdapters,
		avatar:            avatar,
		executionSettings: executionSettings,
	}
	// 对齐 Python webui/app.py 的 TextGZipMiddleware：最外层包装，只压一次性文本响应
	router := textGZipMiddleware(app.routes())
	app.router = router
	return app
}

// SetMaimHandlers 注入 Worker 进程内的消息协议处理器；只在宿主 IPC 上暴露
func (a *App) SetMaimHandlers(legacy, api http.HandlerFunc) {
	if a == nil {
		return
	}
	a.maimLegacy = legacy
	a.maimAPI = api
}

// SetHostConsole 注入宿主终端的提交与补全入口
func (a *App) SetHostConsole(submit func(context.Context, string) error, completions func() []string) {
	if a == nil {
		return
	}
	a.consoleSubmit = submit
	a.consoleCompletions = completions
}

// PluginMarket 暴露插件市场服务，供启动装配注入运行时协调器
func (a *App) PluginMarket() *pluginmarket.Service {
	return a.pluginMarket
}

// SetSessionTaskSubmitter 注入 WebUI 聊天的会话任务入口。
func (a *App) SetSessionTaskSubmitter(submitter func(context.Context, string, func(context.Context) error) error) {
	if a == nil {
		return
	}
	a.schedulerMu.Lock()
	a.sessionTaskSubmitter = submitter
	a.schedulerMu.Unlock()
}

func (a *App) sessionTaskSubmitterSnapshot() func(context.Context, string, func(context.Context) error) error {
	if a == nil {
		return nil
	}
	a.schedulerMu.RLock()
	submitter := a.sessionTaskSubmitter
	a.schedulerMu.RUnlock()
	return submitter
}

// SetConfigRuntimeHooks 注入配置热重载与聊天运行期清理钩子。
func (a *App) SetConfigRuntimeHooks(
	reloadBot, reloadModel func() error,
	onChatSessionDeleted func(context.Context, string),
	onClearChatHistory func(context.Context, string),
) {
	if a == nil {
		return
	}
	a.configHooksMu.Lock()
	a.reloadBotConfig = reloadBot
	a.reloadModelConfig = reloadModel
	a.onChatSessionDeleted = onChatSessionDeleted
	a.onClearChatHistory = onClearChatHistory
	a.configHooksMu.Unlock()
}

func (a *App) reloadBotConfigHook() func() error {
	if a == nil {
		return nil
	}
	a.configHooksMu.RLock()
	hook := a.reloadBotConfig
	a.configHooksMu.RUnlock()
	return hook
}

func (a *App) reloadModelConfigHook() func() error {
	if a == nil {
		return nil
	}
	a.configHooksMu.RLock()
	hook := a.reloadModelConfig
	a.configHooksMu.RUnlock()
	return hook
}

func (a *App) onChatSessionDeletedHook() func(context.Context, string) {
	if a == nil {
		return nil
	}
	a.configHooksMu.RLock()
	hook := a.onChatSessionDeleted
	a.configHooksMu.RUnlock()
	return hook
}

func (a *App) onClearChatHistoryHook() func(context.Context, string) {
	if a == nil {
		return nil
	}
	a.configHooksMu.RLock()
	hook := a.onClearChatHistory
	a.configHooksMu.RUnlock()
	return hook
}

// SetEnforcePublicOutboundProvider 注入动态出站公网校验开关，同时下发给插件市场
func (a *App) SetEnforcePublicOutboundProvider(provider func() bool) {
	a.enforceMu.Lock()
	a.enforcePublicOutbound = provider
	a.enforceMu.Unlock()
	if a.pluginMarket != nil {
		a.pluginMarket.SetEnforcePublicOutboundProvider(provider)
	}
}

func (a *App) enforcePublicOutboundEnabled() bool {
	a.enforceMu.RLock()
	provider := a.enforcePublicOutbound
	a.enforceMu.RUnlock()
	if provider != nil {
		return provider()
	}
	return true
}

func (a *App) Addr() string {
	return fmt.Sprintf(":%d", a.boot.ServerPort)
}

func (a *App) Server() *http.Server {
	return &http.Server{
		Addr:    a.Addr(),
		Handler: a.router,
	}
}

func (a *App) routes() http.Handler {
	r := chi.NewRouter()
	// CORS 必须最先执行：预检请求不带业务 Cookie，若先过防爬虫或同源校验会被误拒，
	// 前端开发服务器（5173/7999）就完全无法联调。对齐 Python http_service/app.py
	// 的 _setup_cors 在 include_router 之前 add_middleware 的顺序。
	r.Use(httpservice.CORSMiddleware(a.boot.ServerPort))
	// 防爬虫必须包住同源校验，保证恶意请求在进入业务处理前被拒绝
	r.Use(a.antiCrawler.middleware)
	r.Use(a.sameOriginPostOnly)

	// 对齐 Python _setup_static_files：根路径与未命中的 GET 都由原版 Dashboard 承载
	dashboardDir, dashboardMounted := dashboardstatic.ResolveRoot(strings.TrimSpace(os.Getenv("MAIBOT_INSTANCE_DIR")))
	r.Get("/robots.txt", a.handleRobotsTxt)
	r.Get("/health", a.handleHealth)
	r.HandleFunc("/_maim/ws", a.serveMaim(a.maimLegacy))
	r.HandleFunc("/_maim/api", a.serveMaim(a.maimAPI))
	r.Post("/_host/console", a.handleHostConsole)
	r.Get("/_host/console/completions", a.handleHostConsoleCompletions)

	if a.files != nil {
		filesvc.Mount(r, a.files, filesvc.MountOpts{AdminAuth: a.auth, ChatHooks: a.fileChatHooks()})
	}

	webuiapi.Mount(r, webuiapi.Deps{
		Memory:                a.memMgr,
		AdminAuth:             a.auth,
		AuthRateLimiter:       GetRateLimiter(),
		PluginMarket:          a.pluginMarket,
		PluginHost:            a.pluginHost,
		News:                  a.newsSvc,
		HTMLRender:            a.htmlRenderSvc,
		MCPStore:              a.mcpStore,
		Agent:                 a.maiAgent,
		Files:                 a.files,
		ChatHub:               a.chatHub,
		ACPAgent:              a.acpAgent,
		DesktopPet:            a.desktopPet,
		DesktopPetChat:        a.desktopPetChat,
		BotAccounts:           a.botAccounts,
		BotAccountOnline:      a.botOnline,
		BotAccountPairs:       a.botAccountPairs,
		PlatformAdapters:      a.platformAdapters,
		Avatar:                a.avatar,
		EnforcePublicOutbound: a.enforcePublicOutboundEnabled,
		InstanceDir:           config.InstanceRoot(),
		BuildVersion:          version.String(),
		ExecutionSettings:     a.executionSettings,
		SessionTaskSubmitter:  a.sessionTaskSubmitterSnapshot,
		ReloadBotConfig:       a.reloadBotConfigHook(),
		ReloadModelConfig:     a.reloadModelConfigHook(),
		OnChatSessionDeleted:  a.onChatSessionDeletedHook(),
		OnClearChatHistory:    a.onClearChatHistoryHook(),
	})

	if dashboardMounted {
		r.Get("/", dashboardstatic.RootIndexHandler(dashboardDir))
		// 未命中的 GET 先找 dist 静态文件，找不到回落 index.html（/api 除外）
		r.NotFound(dashboardstatic.SPAFallbackHandler(dashboardDir))
	} else {
		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "未找到原版 Dashboard 构建产物；请用 docker 镜像或设置 MAIBOT_DASHBOARD_DIR。", http.StatusServiceUnavailable)
		})
	}

	return r
}

func (a *App) serveMaim(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if handler == nil {
			connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				InsecureSkipVerify: true, OriginPatterns: []string{"*"},
			})
			if err == nil {
				_ = connection.Close(websocket.StatusTryAgainLater, "消息服务未就绪或已关闭")
			}
			return
		}
		handler(w, r)
	}
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = sonic.ConfigDefault.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"name":   "MaiGo",
		"time":   time.Now().Format(time.RFC3339),
	})
}

// sameOriginPostOnly 拒绝跨站表单提交；前端与 API 同源部署时不会触发
func (a *App) sameOriginPostOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			if origin != "" {
				originURL, err := neturl.Parse(origin)
				if err != nil || originURL.Host != r.Host || (originURL.Scheme != "http" && originURL.Scheme != "https") {
					http.Error(w, "请求来源无效。", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
