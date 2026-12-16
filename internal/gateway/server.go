package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"qwenwork2api/internal/accounts"
	"qwenwork2api/internal/config"
	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/proxypool"
	"qwenwork2api/internal/updater"
	"qwenwork2api/internal/usage"
	"qwenwork2api/web"
)

// Server 是 QwenWork2API 的统一 HTTP 网关与 Web 控制台服务端。
type Server struct {
	cfgMgr  *config.Manager
	pool    *accounts.Pool
	proxies *proxypool.Manager
	usage   *usage.Tracker
	updater *updater.Checker
	logger  *logging.Logger
	mux     *http.ServeMux

	sessionMu     sync.RWMutex
	panelSessions map[string]panelSession

	loginMu   sync.RWMutex
	loginJobs map[string]*deviceLoginJob

	aliasRR uint64
}

// NewServer 构造网关 HTTP 处理器并注册全部多协议入口与管理控制台接口。
func NewServer(cfgMgr *config.Manager, pool *accounts.Pool, proxies *proxypool.Manager, logger *logging.Logger) *Server {
	s := &Server{
		cfgMgr:        cfgMgr,
		pool:          pool,
		proxies:       proxies,
		usage:         usage.NewTracker(cfgMgr.Get().DataDir, logger),
		updater:       updater.NewChecker(config.Version, updater.ResolveRepoFromEnv(), logger),
		logger:        logger,
		mux:           http.NewServeMux(),
		panelSessions: make(map[string]panelSession),
		loginJobs:     make(map[string]*deviceLoginJob),
	}
	s.registerRoutes()
	return s
}

// StartBackgroundUpdateCheck 启动后延迟 5 秒在后台静默检查一次 GitHub Release 更新。
func (s *Server) StartBackgroundUpdateCheck(ctx context.Context) {
	if s.updater != nil {
		s.updater.StartBackgroundCheck(ctx, 5*time.Second)
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 放行跨域预检，便于前端工具与浏览器客户端调用
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, Anthropic-Version, X-Panel-Session")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// 健康检查
	healthHandler := func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": config.Version})
	}
	s.mux.HandleFunc("GET /health", healthHandler)
	s.mux.HandleFunc("GET /healthz", healthHandler)

	// 嵌入式单页 Web 控制台
	s.mux.HandleFunc("GET /", s.handleIndex)

	// 多协议 AI 网关接口（受独立 API Key 保护）
	s.mux.HandleFunc("GET /v1/models", s.withAPIKeyAuth(s.handleV1Models, false))
	s.mux.HandleFunc("POST /v1/chat/completions", s.withAPIKeyAuth(s.handleV1ChatCompletions, false))
	s.mux.HandleFunc("POST /v1/responses", s.withAPIKeyAuth(s.handleV1Responses, false))
	s.mux.HandleFunc("POST /v1/messages", s.withAPIKeyAuth(s.handleV1Messages, true))

	// 面板鉴权（公开状态/初始化/登录/退出）
	s.mux.HandleFunc("GET /api/panel/auth/status", s.handlePanelAuthStatus)
	s.mux.HandleFunc("POST /api/panel/auth/setup", s.handlePanelAuthSetup)
	s.mux.HandleFunc("POST /api/panel/auth/login", s.handlePanelAuthLogin)
	s.mux.HandleFunc("POST /api/panel/auth/logout", s.handlePanelAuthLogout)
	s.mux.HandleFunc("POST /api/panel/auth/password", s.withPanelAuth(s.handlePanelAuthChangePassword))

	// 管理控制台 API（全部受面板登录保护）
	s.mux.HandleFunc("GET /api/admin/overview", s.withPanelAuth(s.handleAdminOverview))
	s.mux.HandleFunc("GET /api/admin/balance-history", s.withPanelAuth(s.handleAdminBalanceHistory))
	s.mux.HandleFunc("GET /api/admin/token-usage", s.withPanelAuth(s.handleAdminGetTokenUsage))
	s.mux.HandleFunc("DELETE /api/admin/token-usage", s.withPanelAuth(s.handleAdminClearTokenUsage))

	// API Key 管理
	s.mux.HandleFunc("GET /api/admin/api-keys", s.withPanelAuth(s.handleAdminListAPIKeys))
	s.mux.HandleFunc("POST /api/admin/api-keys", s.withPanelAuth(s.handleAdminCreateAPIKey))
	s.mux.HandleFunc("PUT /api/admin/api-keys/{id}", s.withPanelAuth(s.handleAdminUpdateAPIKey))
	s.mux.HandleFunc("DELETE /api/admin/api-keys/{id}", s.withPanelAuth(s.handleAdminDeleteAPIKey))

	// 账号与三种登录方式（PKCE 设备码 / PAT / 直接导入 Token）
	s.mux.HandleFunc("GET /api/admin/accounts", s.withPanelAuth(s.handleAdminListAccounts))
	s.mux.HandleFunc("POST /api/admin/accounts/device/start", s.withPanelAuth(s.handleAdminDeviceStart))
	s.mux.HandleFunc("GET /api/admin/accounts/device/status/{id}", s.withPanelAuth(s.handleAdminDeviceStatus))
	s.mux.HandleFunc("POST /api/admin/accounts/device/cancel/{id}", s.withPanelAuth(s.handleAdminDeviceCancel))
	s.mux.HandleFunc("POST /api/admin/accounts/pat", s.withPanelAuth(s.handleAdminPATLogin))
	s.mux.HandleFunc("POST /api/admin/accounts/token-import", s.withPanelAuth(s.handleAdminDirectTokenImport))
	s.mux.HandleFunc("POST /api/admin/accounts/refresh-all-balances", s.withPanelAuth(s.handleAdminRefreshAllBalances))
	s.mux.HandleFunc("POST /api/admin/accounts/export", s.withPanelAuth(s.handleAdminExportAccounts))
	s.mux.HandleFunc("POST /api/admin/accounts/import", s.withPanelAuth(s.handleAdminImportAccounts))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/toggle", s.withPanelAuth(s.handleAdminToggleAccount))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/auto-renew", s.withPanelAuth(s.handleAdminSetAccountAutoRenew))
	s.mux.HandleFunc("DELETE /api/admin/accounts/{id}", s.withPanelAuth(s.handleAdminDeleteAccount))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/refresh-token", s.withPanelAuth(s.handleAdminRefreshToken))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/refresh-balance", s.withPanelAuth(s.handleAdminRefreshBalance))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/test", s.withPanelAuth(s.handleAdminTestAccount))
	s.mux.HandleFunc("GET /api/admin/accounts/{id}/balance-history", s.withPanelAuth(s.handleAdminAccountBalanceHistory))
	s.mux.HandleFunc("DELETE /api/admin/accounts/{id}/balance-history", s.withPanelAuth(s.handleAdminClearAccountBalanceHistory))
	s.mux.HandleFunc("POST /api/admin/accounts/{id}/proxy", s.withPanelAuth(s.handleAdminSetAccountProxy))

	// 模型与路由
	s.mux.HandleFunc("GET /api/admin/models", s.withPanelAuth(s.handleAdminListModels))
	s.mux.HandleFunc("POST /api/admin/models/sync", s.withPanelAuth(s.handleAdminSyncModels))
	s.mux.HandleFunc("PUT /api/admin/routing", s.withPanelAuth(s.handleAdminUpdateRouting))

	// 代理池
	s.mux.HandleFunc("GET /api/admin/proxies", s.withPanelAuth(s.handleAdminListProxies))
	s.mux.HandleFunc("POST /api/admin/proxies", s.withPanelAuth(s.handleAdminAddProxy))
	s.mux.HandleFunc("POST /api/admin/proxies/bulk", s.withPanelAuth(s.handleAdminBulkImportProxies))
	s.mux.HandleFunc("POST /api/admin/proxies/check-all", s.withPanelAuth(s.handleAdminCheckAllProxies))
	s.mux.HandleFunc("PUT /api/admin/proxies/settings", s.withPanelAuth(s.handleAdminUpdateProxySettings))
	s.mux.HandleFunc("PUT /api/admin/proxies/{id}", s.withPanelAuth(s.handleAdminUpdateProxy))
	s.mux.HandleFunc("DELETE /api/admin/proxies/{id}", s.withPanelAuth(s.handleAdminDeleteProxy))
	s.mux.HandleFunc("POST /api/admin/proxies/{id}/check", s.withPanelAuth(s.handleAdminCheckProxy))

	// 系统设置与日志
	s.mux.HandleFunc("GET /api/admin/settings", s.withPanelAuth(s.handleAdminGetSettings))
	s.mux.HandleFunc("PUT /api/admin/settings", s.withPanelAuth(s.handleAdminUpdateSettings))
	s.mux.HandleFunc("GET /api/admin/logs", s.withPanelAuth(s.handleAdminGetLogs))
	s.mux.HandleFunc("DELETE /api/admin/logs", s.withPanelAuth(s.handleAdminClearLogs))

	// 版本检查更新
	s.mux.HandleFunc("GET /api/admin/update", s.withPanelAuth(s.handleAdminGetUpdate))
	s.mux.HandleFunc("POST /api/admin/update/check", s.withPanelAuth(s.handleAdminCheckUpdate))
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(web.IndexHTML)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
