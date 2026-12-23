package proxypool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qwenwork2api/internal/logging"
	"qwenwork2api/internal/netx"
	"qwenwork2api/internal/protocol"
)

// Manager 管理独立代理池、双区默认出口策略与「一号一代理」绑定。
type Manager struct {
	mu      sync.RWMutex
	path    string
	data    PoolData
	logger  *logging.Logger
	rr      uint64
	clients map[string]*http.Client
}

// NewManager 创建代理池管理器，默认 CN 与 Global 均为直连。
func NewManager(dataDir string, logger *logging.Logger) *Manager {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "./data"
	}
	m := &Manager{
		path:    filepath.Join(dataDir, "proxypool.json"),
		logger:  logger,
		clients: make(map[string]*http.Client),
		data: PoolData{
			Settings: PoolSettings{
				DefaultMode: StrategyDirect,
				CNMode:      StrategyDirect,
				IntlMode:    StrategyDirect,
				TestURL:     protocol.SiteOf(protocol.SiteCN).Gateway,
				TimeoutSec:  10,
			},
			Nodes:    []ProxyNode{},
			Bindings: map[string]AccountBinding{},
		},
	}
	m.load()
	return m
}

func (m *Manager) load() {
	raw, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var disk PoolData
	if err := json.Unmarshal(raw, &disk); err != nil {
		bakPath := fmt.Sprintf("%s.corrupt-%s.bak", m.path, time.Now().Format("20060102-150405"))
		_ = os.Rename(m.path, bakPath)
		if m.logger != nil {
			m.logger.Warn("ProxyPool", "代理池缓存损坏或格式不兼容，已备份至 %s 并自动重建: %v", filepath.Base(bakPath), err)
		}
		m.mu.Lock()
		_ = m.saveLocked()
		m.mu.Unlock()
		return
	}
	if disk.Settings.DefaultMode == "" {
		disk.Settings.DefaultMode = StrategyDirect
	}
	if disk.Settings.CNMode == "" {
		disk.Settings.CNMode = disk.Settings.DefaultMode
		disk.Settings.CNProxyID = disk.Settings.DefaultProxyID
	}
	if disk.Settings.IntlMode == "" {
		disk.Settings.IntlMode = disk.Settings.DefaultMode
		disk.Settings.IntlProxyID = disk.Settings.DefaultProxyID
	}
	if disk.Settings.TestURL == "" {
		disk.Settings.TestURL = protocol.SiteOf(protocol.SiteCN).Gateway
	}
	if disk.Settings.TimeoutSec <= 0 {
		disk.Settings.TimeoutSec = 10
	}
	if disk.Nodes == nil {
		disk.Nodes = []ProxyNode{}
	}
	if disk.Bindings == nil {
		disk.Bindings = map[string]AccountBinding{}
	}
	m.data = disk
}

func (m *Manager) saveLocked() error {
	b, err := json.MarshalIndent(m.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o755); err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func (m *Manager) resetClientsLocked() {
	for _, c := range m.clients {
		if tr, ok := c.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	m.clients = make(map[string]*http.Client)
}

func newNodeID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "px_" + hex.EncodeToString(b)
}

// ListNodes 返回脱敏后的节点列表。
func (m *Manager) ListNodes() []ProxyNodeView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ProxyNodeView, 0, len(m.data.Nodes))
	for _, n := range m.data.Nodes {
		out = append(out, ProxyNodeView{
			ID:          n.ID,
			Name:        n.Name,
			Protocol:    n.Protocol,
			MaskedURL:   MaskProxyURL(n.URL),
			HasPassword: HasPassword(n.URL),
			Enabled:     n.Enabled,
			Healthy:     n.Healthy,
			LatencyMs:   n.LatencyMs,
			LastCheck:   n.LastCheck,
			LastError:   n.LastError,
			CreatedAt:   n.CreatedAt,
		})
	}
	return out
}

// GetSettings 返回代理池双区默认出口策略。
func (m *Manager) GetSettings() PoolSettings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.data.Settings
}

func normalizeStrategy(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", StrategyDirect:
		return StrategyDirect, nil
	case StrategyPool:
		return StrategyPool, nil
	case StrategyFixed:
		return StrategyFixed, nil
	default:
		return "", fmt.Errorf("不支持的默认出口策略: %s", mode)
	}
}

// UpdateSettings 更新全局与 CN/Global 双区默认出口策略。
func (m *Manager) UpdateSettings(s PoolSettings) error {
	defMode, err := normalizeStrategy(s.DefaultMode)
	if err != nil {
		return err
	}
	cnMode := defMode
	cnProxy := strings.TrimSpace(s.DefaultProxyID)
	if strings.TrimSpace(s.CNMode) != "" {
		if cnMode, err = normalizeStrategy(s.CNMode); err != nil {
			return err
		}
		cnProxy = strings.TrimSpace(s.CNProxyID)
	}
	intlMode := defMode
	intlProxy := strings.TrimSpace(s.DefaultProxyID)
	if strings.TrimSpace(s.IntlMode) != "" {
		if intlMode, err = normalizeStrategy(s.IntlMode); err != nil {
			return err
		}
		intlProxy = strings.TrimSpace(s.IntlProxyID)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if cnMode == StrategyFixed && cnProxy != "" && m.findNodeIndexLocked(cnProxy) < 0 {
		return fmt.Errorf("CN 默认固定代理节点不存在: %s", cnProxy)
	}
	if intlMode == StrategyFixed && intlProxy != "" && m.findNodeIndexLocked(intlProxy) < 0 {
		return fmt.Errorf("Global 默认固定代理节点不存在: %s", intlProxy)
	}
	m.data.Settings.DefaultMode = cnMode
	m.data.Settings.DefaultProxyID = cnProxy
	m.data.Settings.CNMode = cnMode
	m.data.Settings.CNProxyID = cnProxy
	m.data.Settings.IntlMode = intlMode
	m.data.Settings.IntlProxyID = intlProxy
	if strings.TrimSpace(s.TestURL) != "" {
		m.data.Settings.TestURL = strings.TrimSpace(s.TestURL)
	}
	if s.TimeoutSec > 0 {
		m.data.Settings.TimeoutSec = s.TimeoutSec
	}
	return m.saveLocked()
}

// AddNode 添加单个代理节点。
func (m *Manager) AddNode(name, rawURL string) (ProxyNodeView, error) {
	norm, proto, _, err := NormalizeProxyURL(rawURL)
	if err != nil {
		return ProxyNodeView{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = MaskProxyURL(norm)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.data.Nodes {
		if existing.URL == norm {
			return ProxyNodeView{}, fmt.Errorf("代理节点已存在: %s", MaskProxyURL(norm))
		}
	}
	node := ProxyNode{
		ID:        newNodeID(),
		Name:      name,
		Protocol:  proto,
		URL:       norm,
		Enabled:   true,
		Healthy:   true,
		CreatedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	m.data.Nodes = append(m.data.Nodes, node)
	if err := m.saveLocked(); err != nil {
		return ProxyNodeView{}, err
	}
	return ProxyNodeView{
		ID:          node.ID,
		Name:        node.Name,
		Protocol:    node.Protocol,
		MaskedURL:   MaskProxyURL(node.URL),
		HasPassword: HasPassword(node.URL),
		Enabled:     node.Enabled,
		Healthy:     node.Healthy,
		CreatedAt:   node.CreatedAt,
	}, nil
}

// BulkImport 批量导入代理节点。
func (m *Manager) BulkImport(text string) BulkImportResult {
	entries := ParseBulkInput(text)
	res := BulkImportResult{
		Total: len(entries),
		Items: make([]BulkImportItem, 0, len(entries)),
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	existingURLs := make(map[string]bool, len(m.data.Nodes))
	for _, n := range m.data.Nodes {
		existingURLs[n.URL] = true
	}
	changed := false
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	for _, ent := range entries {
		if ent.Reason != "" || ent.Normalized == "" {
			res.Failed++
			res.Items = append(res.Items, BulkImportItem{Line: ent.Line, Name: ent.Name, Status: "failed", Reason: ent.Reason})
			continue
		}
		if existingURLs[ent.Normalized] {
			res.Skipped++
			res.Items = append(res.Items, BulkImportItem{Line: ent.Line, Name: ent.Name, Status: "skipped", Reason: "节点已存在"})
			continue
		}
		node := ProxyNode{
			ID:        newNodeID(),
			Name:      ent.Name,
			Protocol:  ent.Protocol,
			URL:       ent.Normalized,
			Enabled:   true,
			Healthy:   true,
			CreatedAt: nowStr,
		}
		m.data.Nodes = append(m.data.Nodes, node)
		existingURLs[ent.Normalized] = true
		changed = true
		res.Added++
		res.Items = append(res.Items, BulkImportItem{Line: ent.Line, Name: ent.Name, Status: "added"})
	}
	if changed {
		_ = m.saveLocked()
	}
	return res
}

// UpdateNode 更新代理节点名称或启停状态。
func (m *Manager) UpdateNode(id string, name *string, enabled *bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.findNodeIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("代理节点不存在: %s", id)
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		m.data.Nodes[idx].Name = strings.TrimSpace(*name)
	}
	if enabled != nil {
		m.data.Nodes[idx].Enabled = *enabled
		m.resetClientsLocked()
	}
	return m.saveLocked()
}

// DeleteNode 删除节点并清理全局/双区默认及账号绑定引用。
func (m *Manager) DeleteNode(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.findNodeIndexLocked(id)
	if idx < 0 {
		return fmt.Errorf("代理节点不存在: %s", id)
	}
	m.data.Nodes = append(m.data.Nodes[:idx], m.data.Nodes[idx+1:]...)
	if m.data.Settings.DefaultProxyID == id {
		m.data.Settings.DefaultProxyID = ""
		if m.data.Settings.DefaultMode == StrategyFixed {
			m.data.Settings.DefaultMode = StrategyDirect
		}
	}
	if m.data.Settings.CNProxyID == id {
		m.data.Settings.CNProxyID = ""
		if m.data.Settings.CNMode == StrategyFixed {
			m.data.Settings.CNMode = StrategyDirect
		}
	}
	if m.data.Settings.IntlProxyID == id {
		m.data.Settings.IntlProxyID = ""
		if m.data.Settings.IntlMode == StrategyFixed {
			m.data.Settings.IntlMode = StrategyDirect
		}
	}
	for accID, b := range m.data.Bindings {
		if b.ProxyID == id {
			m.data.Bindings[accID] = AccountBinding{Mode: BindInherit}
		}
	}
	m.resetClientsLocked()
	return m.saveLocked()
}

// SetAccountBinding 设置指定账号的一号一代理绑定。
func (m *Manager) SetAccountBinding(accountID, mode, proxyID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("账号 ID 不能为空")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", BindInherit:
		mode = BindInherit
		proxyID = ""
	case BindDirect, BindPool:
		proxyID = ""
	case BindFixed:
		proxyID = strings.TrimSpace(proxyID)
		if proxyID == "" {
			return errors.New("固定代理模式必须选择节点")
		}
	default:
		return fmt.Errorf("不支持的绑定模式: %s", mode)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if mode == BindFixed && m.findNodeIndexLocked(proxyID) < 0 {
		return fmt.Errorf("指定的代理节点不存在: %s", proxyID)
	}
	if mode == BindInherit {
		delete(m.data.Bindings, accountID)
	} else {
		m.data.Bindings[accountID] = AccountBinding{Mode: mode, ProxyID: proxyID}
	}
	return m.saveLocked()
}

// GetAccountBinding 返回账号的绑定配置。
func (m *Manager) GetAccountBinding(accountID string) AccountBinding {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if b, ok := m.data.Bindings[strings.TrimSpace(accountID)]; ok && b.Mode != "" {
		return b
	}
	return AccountBinding{Mode: BindInherit}
}

// DeleteAccountBinding 在删除账号时清理其代理绑定。
func (m *Manager) DeleteAccountBinding(accountID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data.Bindings[accountID]; ok {
		delete(m.data.Bindings, accountID)
		_ = m.saveLocked()
	}
}

// ResolveForAccountSite 解析账号在指定区域下的最终出站代理（账号级 → 区域默认 → 直连）。
func (m *Manager) ResolveForAccountSite(accountID string, siteID protocol.SiteID) ResolveResult {
	m.mu.RLock()
	defer m.mu.RUnlock()

	binding := m.data.Bindings[strings.TrimSpace(accountID)]
	mode := binding.Mode
	proxyID := binding.ProxyID
	if mode == "" || mode == BindInherit {
		if siteID == protocol.SiteIntl {
			mode = m.data.Settings.IntlMode
			proxyID = m.data.Settings.IntlProxyID
		} else {
			mode = m.data.Settings.CNMode
			proxyID = m.data.Settings.CNProxyID
		}
		if mode == "" {
			mode = m.data.Settings.DefaultMode
			proxyID = m.data.Settings.DefaultProxyID
		}
	}

	switch mode {
	case StrategyFixed:
		if idx := m.findNodeIndexLocked(proxyID); idx >= 0 && m.data.Nodes[idx].Enabled {
			n := m.data.Nodes[idx]
			return ResolveResult{Mode: StrategyFixed, ProxyID: n.ID, ProxyName: n.Name, ProxyURL: n.URL}
		}
		return ResolveResult{Mode: StrategyDirect, ProxyName: "直连（固定节点不可用回落）"}
	case StrategyPool:
		candidates := make([]ProxyNode, 0, len(m.data.Nodes))
		for _, n := range m.data.Nodes {
			if n.Enabled && n.Healthy {
				candidates = append(candidates, n)
			}
		}
		if len(candidates) == 0 {
			for _, n := range m.data.Nodes {
				if n.Enabled {
					candidates = append(candidates, n)
				}
			}
		}
		if len(candidates) > 0 {
			idx := int(atomic.AddUint64(&m.rr, 1)-1) % len(candidates)
			n := candidates[idx]
			return ResolveResult{Mode: StrategyPool, ProxyID: n.ID, ProxyName: n.Name, ProxyURL: n.URL}
		}
		return ResolveResult{Mode: StrategyDirect, ProxyName: "直连"}
	default:
		return ResolveResult{Mode: StrategyDirect, ProxyName: "直连"}
	}
}

// ResolveForAccount 默认按 CN 区域解析账号出口代理（兼容旧调用签名）。
func (m *Manager) ResolveForAccount(accountID string) ResolveResult {
	return m.ResolveForAccountSite(accountID, protocol.SiteCN)
}

// ResolveByID 按节点 ID 解析（用于指定节点登录）。
func (m *Manager) ResolveByID(proxyID string) (ResolveResult, error) {
	proxyID = strings.TrimSpace(proxyID)
	if proxyID == "" || proxyID == "direct" {
		return ResolveResult{Mode: StrategyDirect, ProxyName: "直连"}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	idx := m.findNodeIndexLocked(proxyID)
	if idx < 0 {
		return ResolveResult{}, fmt.Errorf("指定的代理节点不存在: %s", proxyID)
	}
	n := m.data.Nodes[idx]
	return ResolveResult{Mode: StrategyFixed, ProxyID: n.ID, ProxyName: n.Name, ProxyURL: n.URL}, nil
}

// HTTPClientForAccountSite 获取指定账号与区域复用的 HTTP 客户端。
func (m *Manager) HTTPClientForAccountSite(accountID string, siteID protocol.SiteID, timeout time.Duration) *http.Client {
	res := m.ResolveForAccountSite(accountID, siteID)
	return m.HTTPClientForProxyURL(res.ProxyURL, timeout)
}

// HTTPClientForProxyURL 返回复用的代理或直连 HTTP 客户端。
func (m *Manager) HTTPClientForProxyURL(proxyURL string, timeout time.Duration) *http.Client {
	key := fmt.Sprintf("%s|%d", strings.TrimSpace(proxyURL), timeout)
	m.mu.RLock()
	if c, ok := m.clients[key]; ok {
		m.mu.RUnlock()
		return c
	}
	m.mu.RUnlock()

	client, err := netx.NewHTTPClient(proxyURL, timeout)
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("ProxyPool", "创建代理客户端失败(%s)，回落直连: %v", MaskProxyURL(proxyURL), err)
		}
		client, _ = netx.NewHTTPClient("", timeout)
	}
	m.mu.Lock()
	if existing, ok := m.clients[key]; ok {
		m.mu.Unlock()
		if tr, okTR := client.Transport.(*http.Transport); okTR {
			tr.CloseIdleConnections()
		}
		return existing
	}
	m.clients[key] = client
	m.mu.Unlock()
	return client
}

// CheckNode 测活单个代理节点。
func (m *Manager) CheckNode(ctx context.Context, id string) (CheckResult, error) {
	m.mu.RLock()
	idx := m.findNodeIndexLocked(id)
	if idx < 0 {
		m.mu.RUnlock()
		return CheckResult{}, fmt.Errorf("代理节点不存在: %s", id)
	}
	node := m.data.Nodes[idx]
	testURL := m.data.Settings.TestURL
	timeoutSec := m.data.Settings.TimeoutSec
	m.mu.RUnlock()

	if testURL == "" {
		testURL = protocol.SiteOf(protocol.SiteCN).Gateway
	}
	if timeoutSec <= 0 {
		timeoutSec = 10
	}

	res := probeProxy(ctx, node, testURL, time.Duration(timeoutSec)*time.Second)

	m.mu.Lock()
	if i := m.findNodeIndexLocked(id); i >= 0 {
		m.data.Nodes[i].Healthy = res.Healthy
		m.data.Nodes[i].LatencyMs = res.LatencyMs
		m.data.Nodes[i].LastCheck = res.CheckedAt.Format("2006-01-02 15:04:05")
		m.data.Nodes[i].LastError = res.Error
		_ = m.saveLocked()
	}
	m.mu.Unlock()
	return res, nil
}

// CheckAll 并发测活所有已启用代理节点。
func (m *Manager) CheckAll(ctx context.Context) []CheckResult {
	m.mu.RLock()
	ids := make([]string, 0, len(m.data.Nodes))
	for _, n := range m.data.Nodes {
		if n.Enabled {
			ids = append(ids, n.ID)
		}
	}
	m.mu.RUnlock()

	results := make([]CheckResult, len(ids))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, nodeID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := m.CheckNode(ctx, nodeID)
			if err == nil {
				results[idx] = r
			}
		}(i, id)
	}
	wg.Wait()
	return results
}

func probeProxy(ctx context.Context, node ProxyNode, testURL string, timeout time.Duration) CheckResult {
	res := CheckResult{ID: node.ID, Name: node.Name, CheckedAt: time.Now()}
	client, err := netx.NewHTTPClient(node.URL, timeout)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if tr, ok := client.Transport.(*http.Transport); ok {
		defer tr.CloseIdleConnections()
	}
	pCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, testURL, nil)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	site := protocol.SiteOf(protocol.SiteCN)
	if strings.Contains(strings.ToLower(testURL), "qwenwork.ai") {
		site = protocol.SiteOf(protocol.SiteIntl)
	}
	req.Header = protocol.BuildGatewayClientHeaders(site, "")
	start := time.Now()
	resp, err := client.Do(req)
	res.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode >= 500 && resp.StatusCode != 502 {
		res.Error = fmt.Sprintf("目标返回 HTTP %d", resp.StatusCode)
		return res
	}
	res.Healthy = true
	return res
}

func (m *Manager) findNodeIndexLocked(id string) int {
	for i, n := range m.data.Nodes {
		if n.ID == id {
			return i
		}
	}
	return -1
}
