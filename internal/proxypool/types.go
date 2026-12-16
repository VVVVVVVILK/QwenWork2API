package proxypool

import "time"

const (
	StrategyDirect = "direct"
	StrategyPool   = "pool"
	StrategyFixed  = "fixed"

	BindInherit = "inherit"
	BindDirect  = "direct"
	BindPool    = "pool"
	BindFixed   = "fixed"
)

// ProxyNode 表示代理池中的单个出站代理节点。
type ProxyNode struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	URL       string `json:"url"`
	Enabled   bool   `json:"enabled"`
	Healthy   bool   `json:"healthy"`
	LatencyMs int64  `json:"latency_ms"`
	LastCheck string `json:"last_check,omitempty"`
	LastError string `json:"last_error,omitempty"`
	CreatedAt string `json:"created_at"`
}

// ProxyNodeView 是密码掩码脱敏后的节点视图。
type ProxyNodeView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Protocol    string `json:"protocol"`
	MaskedURL   string `json:"masked_url"`
	HasPassword bool   `json:"has_password"`
	Enabled     bool   `json:"enabled"`
	Healthy     bool   `json:"healthy"`
	LatencyMs   int64  `json:"latency_ms"`
	LastCheck   string `json:"last_check,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// AccountBinding 记录单个账号的出口绑定策略（一号一代理）。
type AccountBinding struct {
	Mode    string `json:"mode"` // inherit | direct | pool | fixed
	ProxyID string `json:"proxy_id,omitempty"`
}

// PoolSettings 保存全局及双区（CN / Global）默认出口策略。
type PoolSettings struct {
	DefaultMode    string `json:"default_mode"` // direct | pool | fixed
	DefaultProxyID string `json:"default_proxy_id,omitempty"`
	CNMode         string `json:"cn_mode"` // direct | pool | fixed
	CNProxyID      string `json:"cn_proxy_id,omitempty"`
	IntlMode       string `json:"intl_mode"` // direct | pool | fixed
	IntlProxyID    string `json:"intl_proxy_id,omitempty"`
	TestURL        string `json:"test_url"`
	TimeoutSec     int    `json:"timeout_sec"`
}

// PoolData 持久化到 data/proxypool.json。
type PoolData struct {
	Settings PoolSettings              `json:"settings"`
	Nodes    []ProxyNode               `json:"nodes"`
	Bindings map[string]AccountBinding `json:"bindings"`
}

// ResolveResult 表示某次出站路由解析结果。
type ResolveResult struct {
	Mode      string
	ProxyID   string
	ProxyName string
	ProxyURL  string
}

// BulkImportResult 汇总批量导入结果。
type BulkImportResult struct {
	Total   int              `json:"total"`
	Added   int              `json:"added"`
	Skipped int              `json:"skipped"`
	Failed  int              `json:"failed"`
	Items   []BulkImportItem `json:"items"`
}

// BulkImportItem 描述单条代理导入状态。
type BulkImportItem struct {
	Line   int    `json:"line"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status"` // added | skipped | failed
	Reason string `json:"reason,omitempty"`
}

// CheckResult 表示单节点测活结果。
type CheckResult struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Healthy   bool      `json:"healthy"`
	LatencyMs int64     `json:"latency_ms"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"-"`
}
