package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qwenwork2api/internal/config"
	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/netx"
	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/proxypool"
)

const (
	StatusActive    = "active"
	StatusExhausted = "exhausted"
	StatusExpired   = "expired"
	StatusDisabled  = "disabled"

	StickySessionTTL   = 15 * time.Minute
	spentRefreshKeepMs = time.Hour
)

// Account 表示内存中受控调度的单个双区千问办公账号。
type Account struct {
	ID            string          `json:"id"`
	FilePath      string          `json:"-"`
	Cred          Credential      `json:"-"`
	SiteID        protocol.SiteID `json:"site_id"`
	UID           string          `json:"uid"`
	Label         string          `json:"label"`
	AccountTarget string          `json:"account_target"`
	LoginMethod   string          `json:"login_method"`
	PlanName      string          `json:"plan_name"`
	NextDueDate   string          `json:"next_due_date,omitempty"`
	NextResetAt   string          `json:"next_reset_at,omitempty"`
	Enabled       bool            `json:"enabled"`
	AutoRenew     bool            `json:"auto_renew"`
	Status        string          `json:"status"`
	ExpiresAt     time.Time       `json:"expires_at"`
	LastError     string          `json:"last_error,omitempty"`

	QuotaTotal     float64                  `json:"quota_total"`
	QuotaUsed      float64                  `json:"quota_used"`
	QuotaRemaining float64                  `json:"quota_remaining"`
	UsedPercentage float64                  `json:"used_percentage"`
	QuotaExceeded  bool                     `json:"quota_exceeded"`
	QuotaKnown     bool                     `json:"quota_known"`
	QuotaAt        time.Time                `json:"quota_at,omitempty"`
	Wallets        protocol.WalletBreakdown `json:"wallets"`

	TotalRequests   int64     `json:"total_requests"`
	SuccessRequests int64     `json:"success_requests"`
	FailedRequests  int64     `json:"failed_requests"`
	LastBalanceReqs int64     `json:"-"`
	LastUsedAt      time.Time `json:"last_used_at,omitempty"`
	FileModTime     time.Time `json:"-"`
}

// IsAutoRenew 返回该账号是否启用后台自动续期（默认 true）。
func (a Account) IsAutoRenew() bool {
	return a.Cred.IsAutoRenew()
}

// PoolStats 汇总双区概览核心指标。
type PoolStats struct {
	TotalAccounts   int       `json:"total_accounts"`
	ActiveAccounts  int       `json:"active_accounts"`
	ReadyCN         int       `json:"ready_cn"`
	ReadyIntl       int       `json:"ready_intl"`
	TotalCN         int       `json:"total_cn"`
	TotalIntl       int       `json:"total_intl"`
	ExpiredAccounts int       `json:"expired_accounts"`
	ExhaustedCount  int       `json:"exhausted_accounts"`
	TotalRemaining  float64   `json:"total_remaining_credits"`
	SyncedModels    int       `json:"synced_models"`
	ModelsCN        int       `json:"models_cn"`
	ModelsIntl      int       `json:"models_intl"`
	ModelsSyncedAt  time.Time `json:"models_synced_at,omitempty"`
	TotalRequests   int64     `json:"total_requests"`
	SuccessRequests int64     `json:"success_requests"`
	SuccessRate     float64   `json:"success_rate"`
}

type stickyEntry struct {
	AccountID string
	ExpiresAt time.Time
}

type spentTokenPair struct {
	Access    string
	Refresh   string
	ExpiresAt time.Time
	At        time.Time
}

// Pool 管理千问办公双区（CN + Global）多账号池、账号级刷新互斥锁、每账号会话令牌管理器、双区模型目录缓存与积分流水。
type Pool struct {
	mu      sync.RWMutex
	cfgMgr  *config.Manager
	proxies *proxypool.Manager
	logger  *logging.Logger

	items map[string]*Account
	order []string
	rr    uint64

	// 账号级续期互斥锁与防并发重消费表
	refreshLockMu sync.Mutex
	refreshLocks  map[string]*sync.Mutex
	spentRefresh  map[string]spentTokenPair

	// 每账号独立的会话令牌管理器
	sessionMu sync.Mutex
	sessions  map[string]*protocol.SessionTokenManager

	// 15 分钟会话粘性表（key = siteID + ":" + stickyKey）
	stickyMu  sync.Mutex
	stickyMap map[string]stickyEntry

	// 双区动态 chat-modes-v2 模型目录缓存
	modelsBySite   map[protocol.SiteID][]protocol.ModelInfo
	modelsSyncedAt time.Time

	// 积分变动流水
	balanceSnapshots map[string]BalanceSnapshot
	balanceUsage     map[string][]BalanceChangeRecord
	balanceEvents    map[string][]BalanceChangeRecord
	balanceSeq       int64

	// 测试钩子
	gatewayOverride map[protocol.SiteID]string
	clientOverride  func(accountID string, siteID protocol.SiteID, timeout time.Duration) *http.Client
}

// NewPool 创建并初始化双区账号池。
func NewPool(cfgMgr *config.Manager, proxies *proxypool.Manager, logger *logging.Logger) *Pool {
	p := &Pool{
		cfgMgr:           cfgMgr,
		proxies:          proxies,
		logger:           logger,
		items:            make(map[string]*Account),
		refreshLocks:     make(map[string]*sync.Mutex),
		spentRefresh:     make(map[string]spentTokenPair),
		sessions:         make(map[string]*protocol.SessionTokenManager),
		stickyMap:        make(map[string]stickyEntry),
		modelsBySite:     make(map[protocol.SiteID][]protocol.ModelInfo),
		balanceSnapshots: make(map[string]BalanceSnapshot),
		balanceUsage:     make(map[string][]BalanceChangeRecord),
		balanceEvents:    make(map[string][]BalanceChangeRecord),
	}
	_ = p.SyncFromDisk()
	p.mu.Lock()
	p.loadBalanceHistoryLocked()
	p.mu.Unlock()
	return p
}

// SetTestOverrides 仅供单元测试注入本地模拟双区网关与 HTTP 客户端。
func (p *Pool) SetTestOverrides(gateways map[protocol.SiteID]string, clientFn func(accountID string, siteID protocol.SiteID, timeout time.Duration) *http.Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gatewayOverride = gateways
	p.clientOverride = clientFn
}

// AuthDir 返回当前配置的凭证目录路径。
func (p *Pool) AuthDir() string {
	if p.cfgMgr != nil {
		if d := strings.TrimSpace(p.cfgMgr.Get().AuthDir); d != "" {
			return d
		}
	}
	return "./auths"
}

// GatewayOriginFor 返回指定站点（或账号）白名单校验后的有效网关来源。
func (p *Pool) GatewayOriginFor(siteID protocol.SiteID, explicitOrigin, accessToken string) string {
	site := protocol.NormalizeSiteID(string(siteID))
	p.mu.RLock()
	if ov, ok := p.gatewayOverride[site]; ok && strings.TrimSpace(ov) != "" {
		p.mu.RUnlock()
		return strings.TrimRight(strings.TrimSpace(ov), "/")
	}
	p.mu.RUnlock()

	if strings.TrimSpace(explicitOrigin) != "" {
		return protocol.SafeGatewayOrigin(explicitOrigin, accessToken, site)
	}
	if p.cfgMgr != nil {
		if gw, err := p.cfgMgr.Get().EffectiveGateway(site); err == nil && gw != "" {
			return gw
		}
	}
	return protocol.SafeGatewayOrigin("", accessToken, site)
}

// ControlClientFor 返回指定账号控制面（带超时）HTTP 客户端。
func (p *Pool) ControlClientFor(accountID string, siteID protocol.SiteID, timeout time.Duration) *http.Client {
	p.mu.RLock()
	fn := p.clientOverride
	p.mu.RUnlock()
	if fn != nil {
		return fn(accountID, siteID, timeout)
	}
	if p.proxies != nil {
		return p.proxies.HTTPClientForAccountSite(accountID, siteID, timeout)
	}
	if cli, err := netx.NewHTTPClient("", timeout); err == nil {
		return cli
	}
	return &http.Client{Timeout: timeout}
}

// StreamClientFor 返回指定账号流式长连接 HTTP 客户端。
func (p *Pool) StreamClientFor(accountID string, siteID protocol.SiteID) *http.Client {
	return p.ControlClientFor(accountID, siteID, 0)
}

// SessionManagerForAccount 返回指定账号专属的会话令牌管理器。
func (p *Pool) SessionManagerForAccount(accountID string, siteID protocol.SiteID) *protocol.SessionTokenManager {
	p.sessionMu.Lock()
	defer p.sessionMu.Unlock()
	m, ok := p.sessions[accountID]
	if !ok {
		m = protocol.NewSessionTokenManager(protocol.NormalizeSiteID(string(siteID)))
		p.sessions[accountID] = m
	}
	return m
}

// HostTokenInfoFor 构造账号签发上游会话令牌所需的宿主凭据与身份作用域。
func (p *Pool) HostTokenInfoFor(acc *Account) protocol.HostTokenInfo {
	gw := p.GatewayOriginFor(acc.SiteID, acc.Cred.GatewayOrigin, acc.Cred.AccessToken)
	scope := protocol.DeriveIdentityScopeKey(gw, acc.Cred.EffectiveTarget(), acc.Cred.UID, acc.Cred.OrganizationID)
	return protocol.HostTokenInfo{
		Token:            acc.Cred.AccessToken,
		GatewayOrigin:    gw,
		IdentityScopeKey: scope,
	}
}

// SyncFromDisk 热扫描 auths/ 目录，新增、更新或清理凭证文件。
func (p *Pool) SyncFromDisk() error {
	dir := p.AuthDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	seen := make(map[string]bool)
	p.mu.Lock()
	for _, e := range entries {
		if e.IsDir() || !IsSupportedAuthFileName(e.Name()) {
			continue
		}
		fullPath := filepath.Join(dir, e.Name())
		info, errStat := e.Info()
		if errStat != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		seen[id] = true

		if existing, ok := p.items[id]; ok && existing.FileModTime.Equal(info.ModTime()) {
			continue
		}
		raw, errRead := os.ReadFile(fullPath)
		if errRead != nil {
			continue
		}
		cred, errParse := ParseCredentialJSON(raw, e.Name())
		if errParse != nil {
			if p.logger != nil {
				p.logger.Warn("Accounts", "跳过无效凭证文件 %s: %v", e.Name(), errParse)
			}
			continue
		}

		if existing, ok := p.items[id]; ok {
			existing.Cred = *cred
			existing.SiteID = cred.SiteID
			existing.UID = cred.UID
			existing.Label = cred.DisplayLabel()
			existing.AccountTarget = cred.EffectiveTarget()
			existing.LoginMethod = cred.LoginMethod
			existing.PlanName = cred.PlanName
			existing.NextDueDate = cred.NextDueDate
			existing.Enabled = cred.Enabled
			existing.AutoRenew = cred.IsAutoRenew()
			existing.ExpiresAt = cred.ExpiresAt
			existing.FilePath = fullPath
			existing.FileModTime = info.ModTime()
			if !cred.Enabled {
				existing.Status = StatusDisabled
			} else if existing.Status == StatusDisabled {
				existing.Status = StatusActive
			}
		} else {
			status := StatusActive
			if !cred.Enabled {
				status = StatusDisabled
			}
			acc := &Account{
				ID:            id,
				FilePath:      fullPath,
				Cred:          *cred,
				SiteID:        cred.SiteID,
				UID:           cred.UID,
				Label:         cred.DisplayLabel(),
				AccountTarget: cred.EffectiveTarget(),
				LoginMethod:   cred.LoginMethod,
				PlanName:      cred.PlanName,
				NextDueDate:   cred.NextDueDate,
				Enabled:       cred.Enabled,
				AutoRenew:     cred.IsAutoRenew(),
				Status:        status,
				ExpiresAt:     cred.ExpiresAt,
				FileModTime:   info.ModTime(),
			}
			if snap, okSnap := p.balanceSnapshots[id]; okSnap {
				acc.QuotaRemaining = snap.Remaining
				acc.QuotaTotal = snap.Total
				acc.QuotaUsed = snap.Used
				acc.QuotaKnown = true
			}
			p.items[id] = acc
		}
	}

	var removedIDs []string
	for id := range p.items {
		if !seen[id] {
			delete(p.items, id)
			removedIDs = append(removedIDs, id)
		}
	}
	p.rebuildOrderLocked()
	p.mu.Unlock()

	if len(removedIDs) > 0 {
		p.sessionMu.Lock()
		for _, id := range removedIDs {
			if m, okM := p.sessions[id]; okM {
				m.Clear()
				delete(p.sessions, id)
			}
		}
		p.sessionMu.Unlock()

		p.refreshLockMu.Lock()
		for _, id := range removedIDs {
			delete(p.refreshLocks, id)
		}
		p.refreshLockMu.Unlock()
	}
	return nil
}

func (p *Pool) rebuildOrderLocked() {
	order := make([]string, 0, len(p.items))
	for id := range p.items {
		order = append(order, id)
	}
	sort.Strings(order)
	p.order = order
}

// SaveNewCredential 将登录或导入成功的账号持久化写入 auths/ 并加入账号池。
func (p *Pool) SaveNewCredential(cred *Credential) (*Account, error) {
	if cred == nil || strings.TrimSpace(cred.AccessToken) == "" {
		return nil, ErrMissingAccessToken
	}
	cred.SiteID = protocol.NormalizeSiteID(string(cred.SiteID))
	if strings.TrimSpace(cred.MachineID) == "" {
		cred.MachineID = protocol.NewUUID()
	}
	fileName := BuildCredentialFileName(cred.SiteID, cred.UID, cred.AccessToken)
	fullPath := filepath.Join(p.AuthDir(), fileName)

	var existingRaw []byte
	if raw, err := os.ReadFile(fullPath); err == nil {
		existingRaw = raw
	}
	content, err := MergeTokensLossless(existingRaw, cred)
	if err != nil {
		content, err = cred.ToStorageJSON()
		if err != nil {
			return nil, err
		}
	}
	if err := writeFileAtomic(fullPath, content); err != nil {
		return nil, err
	}
	if err := p.SyncFromDisk(); err != nil {
		return nil, err
	}
	id := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	p.mu.Lock()
	if acc, ok := p.items[id]; ok {
		acc.Status = StatusActive
		acc.QuotaExceeded = false
		acc.LastError = ""
		cp := snapshotAccount(acc)
		p.mu.Unlock()
		return &cp, nil
	}
	p.mu.Unlock()
	return nil, errors.New("保存账号后未在账号池中找到对应条目")
}

// ImportDirectToken 校验直接粘贴的 Access / Refresh Token：若已过期且带 refresh 则先续期，随后调用官方账户接口确认有效性并补全身份后入池。
func (p *Pool) ImportDirectToken(ctx context.Context, siteID protocol.SiteID, accessToken, refreshToken, proxyURL string) (*Account, error) {
	site := protocol.NormalizeSiteID(string(siteID))
	at := strings.TrimSpace(accessToken)
	rt := strings.TrimSpace(refreshToken)
	if at == "" {
		return nil, ErrMissingAccessToken
	}

	gw := p.GatewayOriginFor(site, "", at)
	var client *http.Client
	if p.proxies != nil {
		client = p.proxies.HTTPClientForProxyURL(proxyURL, 20*time.Second)
	} else {
		client = p.ControlClientFor("", site, 20*time.Second)
	}

	claims := protocol.DecodeJWTPayload(at)
	exp := parseAnyTime(claimValAny(claims, "exp"))
	orgID := firstStringVal(claims, "biz_org_id", "org_id")
	teamID := firstStringVal(claims, "team_id")
	target := "c"
	if orgID != "" || teamID != "" {
		target = "biz"
	}

	// 若 access_token 已过期且携带 refresh_token，先续期
	if !exp.IsZero() && time.Until(exp) <= time.Minute && rt != "" {
		refRes, err := protocol.RefreshDeviceToken(ctx, client, protocol.RefreshRequestParams{
			SiteID:        site,
			GatewayOrigin: gw,
			RefreshToken:  rt,
			AccountTarget: target,
			TeamID:        teamID,
		})
		if err != nil {
			return nil, fmt.Errorf("访问令牌已过期且续期失败: %w", err)
		}
		at = refRes.AccessToken
		if refRes.RefreshToken != "" {
			rt = refRes.RefreshToken
		}
		exp = refRes.ExpiresAt
		claims = protocol.DecodeJWTPayload(at)
	}

	ov, err := protocol.FetchAccountOverview(ctx, client, site, gw, at)
	if err != nil {
		// 若返回 401 且带 refresh_token，再尝试续期一次验证
		var uerr *protocol.UpstreamError
		if errors.As(err, &uerr) && uerr.Kind == protocol.ErrorKindAuth && rt != "" {
			refRes, errRef := protocol.RefreshDeviceToken(ctx, client, protocol.RefreshRequestParams{
				SiteID:        site,
				GatewayOrigin: gw,
				RefreshToken:  rt,
				AccountTarget: target,
				TeamID:        teamID,
			})
			if errRef != nil {
				return nil, fmt.Errorf("令牌无效且续期失败: %w", errRef)
			}
			at = refRes.AccessToken
			if refRes.RefreshToken != "" {
				rt = refRes.RefreshToken
			}
			exp = refRes.ExpiresAt
			ov, err = protocol.FetchAccountOverview(ctx, client, site, gw, at)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("校验令牌并获取账号身份失败: %w", err)
	}

	if exp.IsZero() {
		exp = time.Now().Add(24 * time.Hour)
	}
	uid := ov.UID
	if uid == "" {
		uid = firstStringVal(claims, "user_id", "sub")
	}
	if ov.OrganizationID != "" {
		orgID = ov.OrganizationID
	}
	if ov.TeamID != "" {
		teamID = ov.TeamID
	}
	if ov.IsBiz || orgID != "" || teamID != "" {
		target = "biz"
	}

	cred := &Credential{
		SiteID:         site,
		UID:            uid,
		Name:           ov.Name,
		Username:       ov.Username,
		Email:          ov.Email,
		AccessToken:    at,
		RefreshToken:   rt,
		MachineID:      protocol.NewUUID(),
		ExpiresAt:      exp,
		AccountTarget:  target,
		OrganizationID: orgID,
		TeamID:         teamID,
		LoginMethod:    "import",
		PlanName:       ov.PlanName,
		NextDueDate:    ov.NextDueDate,
		Enabled:        true,
	}
	acc, err := p.SaveNewCredential(cred)
	if err != nil {
		return nil, err
	}
	p.applyAccountOverview(acc.ID, ov, "import")
	if fresh, ok := p.GetByID(acc.ID); ok {
		return fresh, nil
	}
	return acc, nil
}

func claimValAny(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	return m[key]
}

// SetEnabled 启用或停用指定账号并无损写回磁盘。
func (p *Pool) SetEnabled(id string, enabled bool) error {
	p.mu.Lock()
	acc, ok := p.items[id]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("账号不存在: %s", id)
	}
	acc.Enabled = enabled
	acc.Cred.Enabled = enabled
	if !enabled {
		acc.Status = StatusDisabled
	} else {
		acc.Status = StatusActive
		acc.QuotaExceeded = false
		acc.LastError = ""
	}
	err := p.persistAccountLocked(acc)
	p.mu.Unlock()
	return err
}

// SetAutoRenew 切换指定账号的后台自动续期开关并原子写回凭证文件。
func (p *Pool) SetAutoRenew(id string, autoRenew bool) error {
	p.mu.Lock()
	acc, ok := p.items[id]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("账号不存在: %s", id)
	}
	v := autoRenew
	acc.Cred.AutoRenew = &v
	acc.AutoRenew = autoRenew
	err := p.persistAccountLocked(acc)
	p.mu.Unlock()
	return err
}

// DeleteAccount 删除账号、清空其会话令牌缓存、积分流水与代理绑定。
func (p *Pool) DeleteAccount(id string) error {
	p.mu.Lock()
	acc, ok := p.items[id]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("账号不存在: %s", id)
	}
	filePath := acc.FilePath
	delete(p.items, id)
	p.rebuildOrderLocked()
	p.deleteBalanceHistoryLocked(id)
	p.mu.Unlock()

	p.sessionMu.Lock()
	if m, okM := p.sessions[id]; okM {
		m.Clear()
		delete(p.sessions, id)
	}
	p.sessionMu.Unlock()

	p.refreshLockMu.Lock()
	delete(p.refreshLocks, id)
	p.refreshLockMu.Unlock()

	p.stickyMu.Lock()
	for k, v := range p.stickyMap {
		if v.AccountID == id {
			delete(p.stickyMap, k)
		}
	}
	p.stickyMu.Unlock()

	if filePath != "" {
		_ = os.Remove(filePath)
	}
	if p.proxies != nil {
		p.proxies.DeleteAccountBinding(id)
	}
	return nil
}

func (p *Pool) persistAccountLocked(acc *Account) error {
	raw, err := MergeTokensLossless(acc.Cred.RawJSON, &acc.Cred)
	if err != nil {
		raw, err = acc.Cred.ToStorageJSON()
		if err != nil {
			return err
		}
	}
	if err := writeFileAtomic(acc.FilePath, raw); err != nil {
		return err
	}
	acc.Cred.RawJSON = raw
	if st, errStat := os.Stat(acc.FilePath); errStat == nil {
		acc.FileModTime = st.ModTime()
	}
	return nil
}

func (p *Pool) lockForAccount(accountID string) *sync.Mutex {
	p.refreshLockMu.Lock()
	defer p.refreshLockMu.Unlock()
	mu, ok := p.refreshLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		p.refreshLocks[accountID] = mu
	}
	return mu
}

// EnsureFreshToken 在账号级互斥锁保护下检查并续期 T1 令牌（发送 target/team_id/client_id/redirect_uri），防止并发重复消耗 refresh_token。
func (p *Pool) EnsureFreshToken(ctx context.Context, accountID string, force bool, lead time.Duration) (*Account, bool, error) {
	accMu := p.lockForAccount(accountID)
	accMu.Lock()
	defer accMu.Unlock()

	p.mu.RLock()
	acc, ok := p.items[accountID]
	if !ok {
		p.mu.RUnlock()
		return nil, false, fmt.Errorf("账号不存在: %s", accountID)
	}
	curRefresh := acc.Cred.RefreshToken
	curExpires := acc.Cred.ExpiresAt
	curStatus := acc.Status
	siteID := acc.SiteID
	target := acc.Cred.EffectiveTarget()
	teamID := acc.Cred.TeamID
	gw := p.GatewayOriginFor(siteID, acc.Cred.GatewayOrigin, acc.Cred.AccessToken)
	snap := snapshotAccount(acc)
	p.mu.RUnlock()

	if curStatus == StatusExpired && !force {
		return &snap, false, &protocol.UpstreamError{
			StatusCode: http.StatusUnauthorized,
			Kind:       protocol.ErrorKindAuth,
			Message:    "账号登录已失效，请重新登录",
			Expired:    true,
		}
	}

	if !force && !curExpires.IsZero() && time.Until(curExpires) > lead {
		return &snap, false, nil
	}

	// 检查该 refresh_token 是否刚被本进程消费过
	p.mu.Lock()
	if spent, hit := p.spentRefresh[curRefresh]; hit && curRefresh != "" && time.Since(spent.At) < spentRefreshKeepMs {
		if accNow, exists := p.items[accountID]; exists {
			accNow.Cred.AccessToken = spent.Access
			accNow.Cred.RefreshToken = spent.Refresh
			accNow.Cred.ExpiresAt = spent.ExpiresAt
			accNow.ExpiresAt = spent.ExpiresAt
			if !force && time.Until(spent.ExpiresAt) > lead {
				_ = p.persistAccountLocked(accNow)
				cp := snapshotAccount(accNow)
				p.mu.Unlock()
				return &cp, false, nil
			}
			curRefresh = spent.Refresh
		}
	}
	p.mu.Unlock()

	client := p.ControlClientFor(accountID, siteID, 20*time.Second)
	res, err := protocol.RefreshDeviceToken(ctx, client, protocol.RefreshRequestParams{
		SiteID:        siteID,
		GatewayOrigin: gw,
		RefreshToken:  curRefresh,
		AccountTarget: target,
		TeamID:        teamID,
	})
	if err != nil {
		var uerr *protocol.UpstreamError
		if errors.As(err, &uerr) && uerr.Expired {
			p.mu.Lock()
			if accNow, exists := p.items[accountID]; exists {
				accNow.Status = StatusExpired
				accNow.LastError = uerr.Message
			}
			p.mu.Unlock()
			if p.logger != nil {
				p.logger.Warn("Accounts", "[%s] 账号「%s」T1 续期被拒，已标记失效: %s", strings.ToUpper(string(siteID)), snap.Label, uerr.Message)
			}
		}
		return &snap, false, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, v := range p.spentRefresh {
		if now.Sub(v.At) > spentRefreshKeepMs {
			delete(p.spentRefresh, k)
		}
	}
	if curRefresh != "" {
		p.spentRefresh[curRefresh] = spentTokenPair{
			Access:    res.AccessToken,
			Refresh:   res.RefreshToken,
			ExpiresAt: res.ExpiresAt,
			At:        now,
		}
	}
	accNow, exists := p.items[accountID]
	if !exists {
		return nil, false, fmt.Errorf("账号在刷新期间被移除: %s", accountID)
	}
	accNow.Cred.AccessToken = res.AccessToken
	accNow.Cred.RefreshToken = res.RefreshToken
	accNow.Cred.ExpiresAt = res.ExpiresAt
	if !res.RefreshTokenExpiresAt.IsZero() {
		accNow.Cred.RefreshTokenExpiresAt = res.RefreshTokenExpiresAt
	}
	accNow.ExpiresAt = res.ExpiresAt
	if accNow.Enabled && accNow.Status != StatusExhausted {
		accNow.Status = StatusActive
		accNow.LastError = ""
	}
	if errSave := p.persistAccountLocked(accNow); errSave != nil && p.logger != nil {
		p.logger.Error("Accounts", "账号「%s」新令牌写盘失败: %v", accNow.Label, errSave)
	}
	if p.logger != nil {
		p.logger.Info("Accounts", "[%s] 账号「%s」T1 续期成功，有效期至 %s", strings.ToUpper(string(siteID)), accNow.Label, res.ExpiresAt.Format("2006-01-02 15:04:05"))
	}
	cp := snapshotAccount(accNow)
	return &cp, true, nil
}

// RefreshAccountContext 并行拉取账号上下文与三桶钱包余额，并自动归因记录积分变动流水。
func (p *Pool) RefreshAccountContext(ctx context.Context, accountID, trigger string) (*protocol.AccountOverview, error) {
	lead := time.Duration(p.retryConfig().RefreshLeadSec) * time.Second
	acc, _, err := p.EnsureFreshToken(ctx, accountID, false, lead)
	if err != nil {
		return nil, err
	}
	gw := p.GatewayOriginFor(acc.SiteID, acc.Cred.GatewayOrigin, acc.Cred.AccessToken)
	client := p.ControlClientFor(accountID, acc.SiteID, 20*time.Second)
	ov, err := protocol.FetchAccountOverview(ctx, client, acc.SiteID, gw, acc.Cred.AccessToken)
	if err != nil {
		var uerr *protocol.UpstreamError
		if errors.As(err, &uerr) && uerr.Kind == protocol.ErrorKindAuth {
			if acc2, _, errRef := p.EnsureFreshToken(ctx, accountID, true, lead); errRef == nil {
				gw2 := p.GatewayOriginFor(acc2.SiteID, acc2.Cred.GatewayOrigin, acc2.Cred.AccessToken)
				ov, err = protocol.FetchAccountOverview(ctx, client, acc2.SiteID, gw2, acc2.Cred.AccessToken)
			}
		}
	}
	if err != nil {
		p.mu.Lock()
		if a, ok := p.items[accountID]; ok {
			a.LastError = err.Error()
		}
		p.mu.Unlock()
		return nil, err
	}
	p.applyAccountOverview(accountID, ov, trigger)
	return ov, nil
}

func (p *Pool) applyAccountOverview(accountID string, ov *protocol.AccountOverview, trigger string) {
	if ov == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.items[accountID]
	if !ok {
		return
	}
	changed := false
	if ov.Name != "" && a.Cred.Name != ov.Name {
		a.Cred.Name = ov.Name
		a.Label = a.Cred.DisplayLabel()
		changed = true
	}
	if ov.Username != "" && a.Cred.Username != ov.Username {
		a.Cred.Username = ov.Username
		changed = true
	}
	if ov.Email != "" && a.Cred.Email != ov.Email {
		a.Cred.Email = ov.Email
		changed = true
	}
	if ov.OrganizationID != "" && a.Cred.OrganizationID != ov.OrganizationID {
		a.Cred.OrganizationID = ov.OrganizationID
		changed = true
	}
	if ov.TeamID != "" && a.Cred.TeamID != ov.TeamID {
		a.Cred.TeamID = ov.TeamID
		changed = true
	}
	if ov.IsBiz && a.Cred.AccountTarget != "biz" {
		a.Cred.AccountTarget = "biz"
		a.AccountTarget = "biz"
		changed = true
	}
	if ov.PlanName != "" && a.Cred.PlanName != ov.PlanName {
		a.Cred.PlanName = ov.PlanName
		a.PlanName = ov.PlanName
		changed = true
	}
	if ov.NextDueDate != "" && a.Cred.NextDueDate != ov.NextDueDate {
		a.Cred.NextDueDate = ov.NextDueDate
		a.NextDueDate = ov.NextDueDate
		changed = true
	}
	a.NextResetAt = ov.NextResetAt
	a.Wallets = ov.Wallets
	a.UsedPercentage = ov.UsedPercentage
	if changed {
		_ = p.persistAccountLocked(a)
	}
	if ov.QuotaKnown {
		p.applyBalanceUpdateLocked(a, ov.QuotaTotal, ov.QuotaUsed, ov.QuotaRemaining, ov.QuotaExceeded, trigger)
		if a.Enabled && a.Status != StatusExpired {
			if ov.QuotaExceeded || ov.QuotaRemaining <= 0 {
				a.Status = StatusExhausted
				a.QuotaExceeded = true
				a.LastError = "账号积分已耗尽"
			} else if a.Status == StatusExhausted && ov.QuotaRemaining > 0 {
				a.Status = StatusActive
				a.QuotaExceeded = false
				a.LastError = ""
			}
		}
	}
}

// RefreshAllBalances 受限并发（并发度 2）刷新双区全部活跃账号的套餐与三桶积分。
func (p *Pool) RefreshAllBalances(ctx context.Context, trigger string) int {
	ids := p.enabledActiveIDs("")
	if len(ids) == 0 {
		return 0
	}
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	var okCount int64
	for _, id := range ids {
		wg.Add(1)
		go func(accID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if _, err := p.RefreshAccountContext(ctx, accID, trigger); err == nil {
				atomic.AddInt64(&okCount, 1)
			}
		}(id)
	}
	wg.Wait()
	return int(okCount)
}

// SyncModels 按区域分别同步 CN 与 Global 的 chat-modes-v2 模型目录；无活跃账号的区域清空目录不暴露假模型。
func (p *Pool) SyncModels(ctx context.Context) ([]protocol.ModelInfo, error) {
	var firstErr error
	for _, site := range protocol.SiteIDs {
		if _, err := p.SyncModelsForSite(ctx, site); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return p.Models(), firstErr
}

// SyncModelsForSite 同步单个区域（cn 或 intl）的动态模型目录。
func (p *Pool) SyncModelsForSite(ctx context.Context, siteID protocol.SiteID) ([]protocol.ModelInfo, error) {
	site := protocol.NormalizeSiteID(string(siteID))
	ids := p.enabledActiveIDs(site)
	if len(ids) == 0 {
		p.mu.Lock()
		delete(p.modelsBySite, site)
		p.mu.Unlock()
		return nil, nil
	}

	lead := time.Duration(p.retryConfig().RefreshLeadSec) * time.Second
	var lastErr error
	for _, id := range ids {
		acc, _, err := p.EnsureFreshToken(ctx, id, false, lead)
		if err != nil {
			lastErr = err
			continue
		}
		gw := p.GatewayOriginFor(site, acc.Cred.GatewayOrigin, acc.Cred.AccessToken)
		client := p.ControlClientFor(id, site, 15*time.Second)
		list, err := protocol.FetchChatModesV2(ctx, client, site, gw, acc.Cred.AccessToken)
		if err != nil {
			var uerr *protocol.UpstreamError
			if errors.As(err, &uerr) && uerr.Kind == protocol.ErrorKindAuth {
				if acc2, _, errRef := p.EnsureFreshToken(ctx, id, true, lead); errRef == nil {
					gw2 := p.GatewayOriginFor(site, acc2.Cred.GatewayOrigin, acc2.Cred.AccessToken)
					list, err = protocol.FetchChatModesV2(ctx, client, site, gw2, acc2.Cred.AccessToken)
				}
			}
		}
		if err != nil {
			lastErr = err
			continue
		}
		p.mu.Lock()
		p.modelsBySite[site] = list
		p.modelsSyncedAt = time.Now()
		p.mu.Unlock()
		if p.logger != nil {
			p.logger.Info("Models", "[%s] 已通过账号「%s」同步 %d 个模型", strings.ToUpper(string(site)), acc.Label, len(list))
			for _, m := range list {
				if m.DebugSummary != "" {
					p.logger.Debug("Models", "[%s] 模型能力 %s: %s", strings.ToUpper(string(site)), m.Key, m.DebugSummary)
				}
			}
		}
		return list, nil
	}

	if p.logger != nil && lastErr != nil {
		p.logger.Warn("Models", "[%s] 模型目录同步失败（保留上次可用缓存）: %v", strings.ToUpper(string(site)), lastErr)
	}
	return p.ModelsForSite(site), lastErr
}

// Models 返回双区合并后的全部模型快照（CN 在前，Global 在后）。
func (p *Pool) Models() []protocol.ModelInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []protocol.ModelInfo
	for _, site := range protocol.SiteIDs {
		out = append(out, p.modelsBySite[site]...)
	}
	return out
}

// ModelsForSite 返回指定区域的模型列表快照。
func (p *Pool) ModelsForSite(siteID protocol.SiteID) []protocol.ModelInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()
	src := p.modelsBySite[protocol.NormalizeSiteID(string(siteID))]
	out := make([]protocol.ModelInfo, len(src))
	copy(out, src)
	return out
}

// FindModels 按裸模型 ID 与可选区域查找匹配的模型条目列表（若 siteID 为空则搜索双区）。
func (p *Pool) FindModels(key string, siteFilter protocol.SiteID) []protocol.ModelInfo {
	want := strings.TrimSpace(key)
	if want == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	sites := protocol.SiteIDs
	if siteFilter != "" {
		sites = []protocol.SiteID{protocol.NormalizeSiteID(string(siteFilter))}
	}
	var matches []protocol.ModelInfo
	for _, s := range sites {
		for _, m := range p.modelsBySite[s] {
			if m.Key == want {
				matches = append(matches, m)
				break
			}
		}
	}
	return matches
}

// SetModelsForTest 供单元测试直接注入某区域的模型列表。
func (p *Pool) SetModelsForTest(siteID protocol.SiteID, list []protocol.ModelInfo) {
	site := protocol.NormalizeSiteID(string(siteID))
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := make([]protocol.ModelInfo, len(list))
	for i, m := range list {
		m.SiteID = site
		cp[i] = m
	}
	p.modelsBySite[site] = cp
	p.modelsSyncedAt = time.Now()
}

// SelectAccount 在指定区域内综合 15 分钟会话粘性与轮询负载均衡挑选健康账号。
func (p *Pool) SelectAccount(siteID protocol.SiteID, stickyKey string, excluded map[string]bool) (*Account, error) {
	site := protocol.NormalizeSiteID(string(siteID))
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()

	fullSticky := ""
	if stickyKey != "" {
		fullSticky = string(site) + ":" + stickyKey
		p.stickyMu.Lock()
		ent, ok := p.stickyMap[fullSticky]
		if ok && now.Before(ent.ExpiresAt) && !excluded[ent.AccountID] {
			if acc, exists := p.items[ent.AccountID]; exists && acc.SiteID == site && isSchedulable(acc) {
				p.stickyMap[fullSticky] = stickyEntry{AccountID: acc.ID, ExpiresAt: now.Add(StickySessionTTL)}
				p.stickyMu.Unlock()
				cp := snapshotAccount(acc)
				return &cp, nil
			}
		}
		p.stickyMu.Unlock()
	}

	healthy := make([]*Account, 0, len(p.order))
	for _, id := range p.order {
		if excluded[id] {
			continue
		}
		acc := p.items[id]
		if acc.SiteID == site && isSchedulable(acc) {
			healthy = append(healthy, acc)
		}
	}
	if len(healthy) == 0 {
		return nil, fmt.Errorf("[%s] 区域当前无可用健康账号", strings.ToUpper(string(site)))
	}

	idx := int(atomic.AddUint64(&p.rr, 1)-1) % len(healthy)
	picked := healthy[idx]
	if fullSticky != "" {
		p.bindSticky(fullSticky, picked.ID, now)
	}
	cp := snapshotAccount(picked)
	return &cp, nil
}

// BindSticky 显式绑定或改绑某区域的会话粘性键。
func (p *Pool) BindSticky(siteID protocol.SiteID, stickyKey, accountID string) {
	if stickyKey == "" || accountID == "" {
		return
	}
	site := protocol.NormalizeSiteID(string(siteID))
	p.bindSticky(string(site)+":"+stickyKey, accountID, time.Now())
}

func (p *Pool) bindSticky(fullKey, accountID string, now time.Time) {
	p.stickyMu.Lock()
	defer p.stickyMu.Unlock()
	if len(p.stickyMap) > 4096 {
		for k, v := range p.stickyMap {
			if now.After(v.ExpiresAt) {
				delete(p.stickyMap, k)
			}
		}
	}
	p.stickyMap[fullKey] = stickyEntry{AccountID: accountID, ExpiresAt: now.Add(StickySessionTTL)}
}

// ReportSuccess 记录账号成功调用。
func (p *Pool) ReportSuccess(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if acc, ok := p.items[accountID]; ok {
		acc.TotalRequests++
		acc.SuccessRequests++
		acc.LastUsedAt = time.Now()
		acc.LastError = ""
		if acc.Enabled && acc.Status == StatusExhausted {
			acc.Status = StatusActive
			acc.QuotaExceeded = false
		}
	}
}

// ReportFailure 根据上游错误类型更新账号状态（429/5xx/网络波动等瞬时错误仅记录 LastError，不锁号）。
func (p *Pool) ReportFailure(accountID string, uerr *protocol.UpstreamError) {
	if uerr == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	acc, ok := p.items[accountID]
	if !ok {
		return
	}
	acc.TotalRequests++
	acc.FailedRequests++
	acc.LastUsedAt = time.Now()
	acc.LastError = uerr.Message

	switch uerr.Kind {
	case protocol.ErrorKindAuth:
		if uerr.Expired {
			acc.Status = StatusExpired
		}
	case protocol.ErrorKindQuota:
		if acc.Enabled && acc.Status != StatusExpired {
			acc.Status = StatusExhausted
		}
		acc.QuotaExceeded = true
	}
}

// AllAccounts 返回按 ID 排序的全部账号快照。
func (p *Pool) AllAccounts() []Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Account, 0, len(p.order))
	for _, id := range p.order {
		out = append(out, snapshotAccount(p.items[id]))
	}
	return out
}

// GetByID 获取单个账号快照。
func (p *Pool) GetByID(id string) (*Account, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	acc, ok := p.items[id]
	if !ok {
		return nil, false
	}
	cp := snapshotAccount(acc)
	return &cp, true
}

// Stats 汇总双区概览指标。
func (p *Pool) Stats() PoolStats {
	p.mu.RLock()
	defer p.mu.RUnlock()

	st := PoolStats{
		TotalAccounts:  len(p.items),
		ModelsCN:       len(p.modelsBySite[protocol.SiteCN]),
		ModelsIntl:     len(p.modelsBySite[protocol.SiteIntl]),
		ModelsSyncedAt: p.modelsSyncedAt,
	}
	st.SyncedModels = st.ModelsCN + st.ModelsIntl

	for _, acc := range p.items {
		st.TotalRequests += acc.TotalRequests
		st.SuccessRequests += acc.SuccessRequests
		if acc.SiteID == protocol.SiteIntl {
			st.TotalIntl++
		} else {
			st.TotalCN++
		}
		switch acc.Status {
		case StatusActive:
			if acc.Enabled {
				st.ActiveAccounts++
				if acc.SiteID == protocol.SiteIntl {
					st.ReadyIntl++
				} else {
					st.ReadyCN++
				}
			}
		case StatusExpired:
			st.ExpiredAccounts++
		case StatusExhausted:
			st.ExhaustedCount++
		}
		if acc.QuotaKnown && acc.QuotaRemaining > 0 {
			st.TotalRemaining += acc.QuotaRemaining
		}
	}
	st.TotalRemaining = roundBalance2(st.TotalRemaining)
	if st.TotalRequests > 0 {
		st.SuccessRate = roundBalance2(float64(st.SuccessRequests) * 100.0 / float64(st.TotalRequests))
	} else {
		st.SuccessRate = 100
	}
	return st
}

// AccountsNeedingRenew 返回所有开启自动续期且在 lead 时间内即将过期的启用账号 ID。
func (p *Pool) AccountsNeedingRenew(lead time.Duration) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var ids []string
	for _, id := range p.order {
		acc := p.items[id]
		if !acc.Enabled || !acc.IsAutoRenew() || acc.Status == StatusExpired || strings.TrimSpace(acc.Cred.RefreshToken) == "" {
			continue
		}
		if acc.ExpiresAt.IsZero() || time.Until(acc.ExpiresAt) <= lead {
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *Pool) enabledActiveIDs(siteFilter protocol.SiteID) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var ids []string
	for _, id := range p.order {
		acc := p.items[id]
		if siteFilter != "" && acc.SiteID != siteFilter {
			continue
		}
		if acc.Enabled && acc.Status != StatusExpired {
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *Pool) retryConfig() config.RetryConfig {
	if p.cfgMgr != nil {
		return p.cfgMgr.Get().Retry
	}
	return config.Default().Retry
}

func isSchedulable(acc *Account) bool {
	if acc == nil || !acc.Enabled {
		return false
	}
	if acc.Status == StatusExpired || acc.Status == StatusDisabled || acc.Status == StatusExhausted {
		return false
	}
	return true
}

func snapshotAccount(acc *Account) Account {
	cp := *acc
	cp.AutoRenew = acc.IsAutoRenew()
	return cp
}
