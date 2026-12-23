package config

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"qwenwork2api/internal/protocol"
)

const Version = "1.1.1"

// PanelAuthConfig 保存控制台登录密码哈希（与 API Key 完全分离）。
type PanelAuthConfig struct {
	PasswordHash string `json:"password_hash"`
}

// Initialized 判断控制台密码是否已初始化。
func (p PanelAuthConfig) Initialized() bool {
	return strings.TrimSpace(p.PasswordHash) != ""
}

// APIKeyItem 表示单条网关访问密钥。
type APIKeyItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Key       string `json:"key"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
}

// UpstreamConfig 保存双区网关来源（留空使用官方预设；仅允许官方域与 *.vpc.qwenwork.cn/.ai 白名单）。
type UpstreamConfig struct {
	CNGateway   string `json:"cn_gateway,omitempty"`
	IntlGateway string `json:"intl_gateway,omitempty"`
}

// RetryConfig 保存失败重试与令牌提前续期参数。
type RetryConfig struct {
	MaxRetries           int `json:"max_retries"`
	BaseBackoffMs        int `json:"base_backoff_ms"`
	MaxBackoffMs         int `json:"max_backoff_ms"`
	ShortCooldownSec     int `json:"short_cooldown_sec,omitempty"` // 兼容旧版配置反序列化，已停用
	LongCooldownSec      int `json:"long_cooldown_sec,omitempty"`  // 兼容旧版配置反序列化，已停用
	RenewLeadSec         int `json:"renew_lead_sec"`
	RefreshLeadSec       int `json:"refresh_lead_sec"`
	BalanceIntervalMin   int `json:"balance_interval_min"`
	ModelSyncIntervalMin int `json:"model_sync_interval_min"`
}

// RoutingConfig 保存双区前缀暴露策略、模型禁用名单与自定义别名映射。
type RoutingConfig struct {
	PrefixMode     string              `json:"prefix_mode"` // both | bare | prefixed
	DisabledModels []string            `json:"disabled_models"`
	Aliases        map[string][]string `json:"aliases"`
	ModelEfforts   map[string]string   `json:"model_efforts,omitempty"` // key 支持 "intl/qwen3.8-max" / "cn/..." 或裸模型名，value 为 none/minimal/low/medium/high/xhigh/max，留空表示跟随上游默认
	ModelVision    map[string]bool     `json:"model_vision,omitempty"`  // key 支持 "<site>/<key>" 或裸模型名，用于手动覆盖模型的识图标记
}

// Config 是 QwenWork2API 完整运行配置。
type Config struct {
	Listen    string          `json:"listen"`
	PanelAuth PanelAuthConfig `json:"panel_auth"`
	APIKeys   []APIKeyItem    `json:"api_keys"`
	AuthDir   string          `json:"auth_dir"`
	DataDir   string          `json:"data_dir"`
	LogLevel  string          `json:"log_level"`
	Upstream  UpstreamConfig  `json:"upstream"`
	Retry     RetryConfig     `json:"retry"`
	Routing   RoutingConfig   `json:"routing"`
}

// Default 返回开箱可用的默认配置。
func Default() Config {
	return Config{
		Listen:   "0.0.0.0:8686",
		AuthDir:  "./auths",
		DataDir:  "./data",
		LogLevel: "info",
		APIKeys:  []APIKeyItem{},
		Upstream: UpstreamConfig{},
		Retry: RetryConfig{
			MaxRetries:           3,
			BaseBackoffMs:        500,
			MaxBackoffMs:         8000,
			RenewLeadSec:         600,
			RefreshLeadSec:       300,
			BalanceIntervalMin:   30,
			ModelSyncIntervalMin: 15,
		},
		Routing: RoutingConfig{
			PrefixMode:     "both",
			DisabledModels: []string{},
			Aliases:        map[string][]string{},
			ModelEfforts:   map[string]string{},
			ModelVision:    map[string]bool{},
		},
	}
}

// Normalize 补全缺省字段。
func (c *Config) Normalize() {
	def := Default()
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = def.Listen
	}
	if strings.TrimSpace(c.AuthDir) == "" {
		c.AuthDir = def.AuthDir
	}
	if strings.TrimSpace(c.DataDir) == "" {
		c.DataDir = def.DataDir
	}
	if strings.TrimSpace(c.LogLevel) == "" {
		c.LogLevel = def.LogLevel
	}
	if c.APIKeys == nil {
		c.APIKeys = []APIKeyItem{}
	}
	if c.Retry.MaxRetries <= 0 {
		c.Retry.MaxRetries = def.Retry.MaxRetries
	}
	if c.Retry.BaseBackoffMs <= 0 {
		c.Retry.BaseBackoffMs = def.Retry.BaseBackoffMs
	}
	if c.Retry.MaxBackoffMs < c.Retry.BaseBackoffMs {
		c.Retry.MaxBackoffMs = def.Retry.MaxBackoffMs
	}
	if c.Retry.RenewLeadSec <= 0 {
		c.Retry.RenewLeadSec = def.Retry.RenewLeadSec
	}
	if c.Retry.RefreshLeadSec <= 0 {
		c.Retry.RefreshLeadSec = def.Retry.RefreshLeadSec
	}
	if c.Retry.BalanceIntervalMin <= 0 {
		c.Retry.BalanceIntervalMin = def.Retry.BalanceIntervalMin
	}
	if c.Retry.ModelSyncIntervalMin <= 0 {
		c.Retry.ModelSyncIntervalMin = def.Retry.ModelSyncIntervalMin
	}
	switch strings.ToLower(strings.TrimSpace(c.Routing.PrefixMode)) {
	case "bare", "prefixed", "both":
		c.Routing.PrefixMode = strings.ToLower(strings.TrimSpace(c.Routing.PrefixMode))
	default:
		c.Routing.PrefixMode = "both"
	}
	if c.Routing.DisabledModels == nil {
		c.Routing.DisabledModels = []string{}
	}
	if c.Routing.Aliases == nil {
		c.Routing.Aliases = map[string][]string{}
	}
	cleanedEfforts := map[string]string{}
	for k, v := range c.Routing.ModelEfforts {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if eff := protocol.NormalizeReasoningEffort(v); eff != "" {
			cleanedEfforts[key] = eff
		}
	}
	c.Routing.ModelEfforts = cleanedEfforts
	cleanedVision := map[string]bool{}
	for k, v := range c.Routing.ModelVision {
		key := strings.TrimSpace(k)
		if key != "" {
			cleanedVision[key] = v
		}
	}
	c.Routing.ModelVision = cleanedVision
}

// EffectiveGateway 返回指定站点的有效网关来源（按环境变量 → 配置文件 → 官方预设优先），严格校验域名白名单。
func (c Config) EffectiveGateway(siteID protocol.SiteID) (string, error) {
	site := protocol.SiteOf(siteID)
	var raw string
	if site.ID == protocol.SiteIntl {
		raw = strings.TrimSpace(c.Upstream.IntlGateway)
		if v := strings.TrimSpace(os.Getenv("QWENWORK_INTL_GATEWAY")); v != "" {
			raw = v
		}
	} else {
		raw = strings.TrimSpace(c.Upstream.CNGateway)
		if v := strings.TrimSpace(os.Getenv("QWENWORK_CN_GATEWAY")); v != "" {
			raw = v
		}
	}
	if raw == "" {
		return site.Gateway, nil
	}
	cleaned := strings.TrimRight(raw, "/")
	if !protocol.IsAllowedGatewayOrigin(cleaned, site.ID) {
		return "", fmt.Errorf("网关地址 %q 不在官方或 *.vpc.qwenwork.cn/.ai 白名单内", raw)
	}
	return cleaned, nil
}

// ValidateUpstreams 校验双区网关配置是否均满足安全白名单。
func (c Config) ValidateUpstreams() error {
	if _, err := c.EffectiveGateway(protocol.SiteCN); err != nil {
		return err
	}
	if _, err := c.EffectiveGateway(protocol.SiteIntl); err != nil {
		return err
	}
	return nil
}

// ValidateAPIKey 判断客户端提供的密钥是否被允许访问网关。
func (c Config) ValidateAPIKey(candidate string) bool {
	if len(c.APIKeys) == 0 {
		return true
	}
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return false
	}
	for _, item := range c.APIKeys {
		if !item.Enabled {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(item.Key), []byte(candidate)) == 1 {
			return true
		}
	}
	return false
}

// HashPanelPassword 使用随机盐值 + SHA-256 生成面板密码哈希。
func HashPanelPassword(password string) (string, error) {
	p := strings.TrimSpace(password)
	if len(p) < 6 {
		return "", errors.New("面板密码长度至少需要 6 位")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(salt, []byte(p)...))
	return "sha256$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(sum[:]), nil
}

// VerifyPanelPassword 校验明文密码与落盘哈希是否一致。
func VerifyPanelPassword(password, stored string) bool {
	parts := strings.Split(strings.TrimSpace(stored), "$")
	if len(parts) != 3 || parts[0] != "sha256" {
		return false
	}
	salt, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256(append(salt, []byte(strings.TrimSpace(password))...))
	return subtle.ConstantTimeCompare(sum[:], expected) == 1
}

// GenerateItemID 生成短随机标识。
func GenerateItemID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// GenerateAPIKey 生成以 qw- 开头的随机网关访问密钥。
func GenerateAPIKey() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "qw-" + hex.EncodeToString(b)
}

// Clone 深拷贝配置对象。
func (c Config) Clone() Config {
	cp := c
	cp.APIKeys = append([]APIKeyItem(nil), c.APIKeys...)
	cp.Routing.DisabledModels = append([]string(nil), c.Routing.DisabledModels...)
	cp.Routing.Aliases = make(map[string][]string, len(c.Routing.Aliases))
	for k, v := range c.Routing.Aliases {
		cp.Routing.Aliases[k] = append([]string(nil), v...)
	}
	cp.Routing.ModelEfforts = make(map[string]string, len(c.Routing.ModelEfforts))
	for k, v := range c.Routing.ModelEfforts {
		cp.Routing.ModelEfforts[k] = v
	}
	cp.Routing.ModelVision = make(map[string]bool, len(c.Routing.ModelVision))
	for k, v := range c.Routing.ModelVision {
		cp.Routing.ModelVision[k] = v
	}
	return cp
}

// Manager 负责配置文件加载、热更新与原子写盘。
type Manager struct {
	mu      sync.RWMutex
	path    string
	cfg     Config
	onHooks []func(Config)
}

// LoadOrCreate 加载配置文件；不存在时自动创建默认配置并写盘。
func LoadOrCreate(path string) (*Manager, bool, error) {
	if strings.TrimSpace(path) == "" {
		path = "config.json"
	}
	m := &Manager{path: path}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := Default()
			cfg.Normalize()
			m.cfg = cfg
			if errSave := m.saveLocked(); errSave != nil {
				return nil, false, fmt.Errorf("写入默认配置文件失败: %w", errSave)
			}
			return m, true, nil
		}
		return nil, false, fmt.Errorf("读取配置文件失败: %w", err)
	}

	cfg := Default()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, false, fmt.Errorf("解析配置文件失败: %w", err)
	}
	cfg.Normalize()
	m.cfg = cfg

	// 跨版本升级兼容：若旧版 config.json 缺少新增字段或存在默认值补齐，自动原子写回而不丢失原有配置
	if normalized, errMar := json.MarshalIndent(cfg, "", "  "); errMar == nil {
		if strings.TrimSpace(string(raw)) != strings.TrimSpace(string(normalized)) {
			_ = m.saveLocked()
		}
	}
	return m, false, nil
}

// Path 返回配置文件路径。
func (m *Manager) Path() string { return m.path }

// Get 返回当前配置的只读深拷贝。
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.Clone()
}

// OnChange 注册配置热更新回调。
func (m *Manager) OnChange(fn func(Config)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onHooks = append(m.onHooks, fn)
}

// Update 在互斥锁下修改配置并原子写盘。
func (m *Manager) Update(fn func(*Config) error) (Config, error) {
	m.mu.Lock()
	next := m.cfg.Clone()
	if err := fn(&next); err != nil {
		m.mu.Unlock()
		return Config{}, err
	}
	next.Normalize()
	m.cfg = next
	if err := m.saveLocked(); err != nil {
		m.mu.Unlock()
		return Config{}, err
	}
	hooks := append(([]func(Config))(nil), m.onHooks...)
	snapshot := next.Clone()
	m.mu.Unlock()

	for _, h := range hooks {
		h(snapshot.Clone())
	}
	return snapshot, nil
}

func (m *Manager) saveLocked() error {
	b, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}
