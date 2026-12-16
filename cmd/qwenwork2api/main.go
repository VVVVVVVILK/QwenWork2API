package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qwenwork2api/internal/accounts"
	"qwenwork2api/internal/banner"
	"qwenwork2api/internal/config"
	"qwenwork2api/internal/gateway"
	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/proxypool"
	"qwenwork2api/internal/scheduler"
)

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径")
	listenOverride := flag.String("listen", "", "覆盖监听地址（例如 127.0.0.1:8686）")
	flag.Parse()

	cfgMgr, created, err := config.LoadOrCreate(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[FATAL] 初始化配置失败: %v\n", err)
		os.Exit(1)
	}

	cfg := cfgMgr.Get()
	if err := cfg.ValidateUpstreams(); err != nil {
		fmt.Fprintf(os.Stderr, "[FATAL] 上游网关配置校验失败: %v\n", err)
		os.Exit(1)
	}

	logger := logging.New(cfg.LogLevel, 1000)
	if created {
		logger.Info("Startup", "已自动生成默认配置文件: %s", *cfgPath)
	}

	listenAddr := cfg.Listen
	if strings.TrimSpace(*listenOverride) != "" {
		listenAddr = strings.TrimSpace(*listenOverride)
	}

	proxies := proxypool.NewManager(cfg.DataDir, logger)
	pool := accounts.NewPool(cfgMgr, proxies, logger)
	sched := scheduler.New(cfgMgr, pool, logger)
	srvHandler := gateway.NewServer(cfgMgr, pool, proxies, logger)

	stats := pool.Stats()
	banner.Print(os.Stdout, banner.Info{
		ListenAddr: listenAddr,
		Port:       extractPort(listenAddr),
		ReadyCount: stats.ActiveAccounts,
		ReadyCN:    stats.ReadyCN,
		ReadyIntl:  stats.ReadyIntl,
		TotalCount: stats.TotalAccounts,
		Version:    "v" + config.Version,
	})

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()
	sched.Start(rootCtx)
	srvHandler.StartBackgroundUpdateCheck(rootCtx)
	if upgraded, prevVer := detectAndRecordRuntimeVersion(cfg.DataDir, config.Version); upgraded {
		logger.Info("Startup", "检测到版本升级（%s -> v%s），正在强制同步全区模型目录...", prevVer, config.Version)
		go func() {
			syncCtx, cancel := context.WithTimeout(rootCtx, 30*time.Second)
			defer cancel()
			if models, errSync := pool.SyncModels(syncCtx); errSync == nil {
				logger.Info("Startup", "升级后全区模型目录强制同步完成，共 %d 个可用模型", len(models))
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("Server", "QwenWork2API 网关已启动，监听地址 %s", listenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("Shutdown", "收到退出信号 (%s)，正在优雅关闭...", sig.String())
	case err := <-errCh:
		logger.Error("Server", "HTTP 服务异常退出: %v", err)
		os.Exit(1)
	}

	cancelRoot()
	sched.Stop()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("Shutdown", "优雅关闭超时: %v", err)
	}
	logger.Info("Shutdown", "QwenWork2API 已安全退出")
}

func extractPort(addr string) string {
	if _, port, err := net.SplitHostPort(strings.TrimSpace(addr)); err == nil && port != "" {
		return port
	}
	return "8686"
}

// detectAndRecordRuntimeVersion 在 dataDir 中记录上次运行的二进制版本号；
// 若与当前版本不同则返回 upgraded=true 与旧版本号，便于升级后自动刷新全区模型目录。
func detectAndRecordRuntimeVersion(dataDir, currentVersion string) (upgraded bool, prevVersion string) {
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = "./data"
	}
	cur := strings.TrimSpace(currentVersion)
	verPath := filepath.Join(dir, "runtime_version.txt")
	raw, err := os.ReadFile(verPath)
	if err == nil {
		prev := strings.TrimSpace(string(raw))
		if prev != "" && prev != cur {
			upgraded = true
			prevVersion = "v" + strings.TrimPrefix(strings.TrimPrefix(prev, "v"), "V")
		}
	}
	if errMk := os.MkdirAll(dir, 0o755); errMk == nil {
		tmp := verPath + ".tmp"
		if os.WriteFile(tmp, []byte(cur+"\n"), 0o600) == nil {
			_ = os.Rename(tmp, verPath)
		}
	}
	return upgraded, prevVersion
}
