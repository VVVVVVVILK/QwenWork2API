package protocol

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	DesktopSessionsPath     = "/api/desktop-sessions"
	AccessTokenExchangePath = "/v1/access-tokens/exchange"

	defaultSessionScope   = "default"
	defaultRefreshLeadMs  = int64(8 * time.Minute / time.Millisecond)
	rotationRetryDelayDur = 45 * time.Second
)

var reUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeDesktopSessionUUID 将任意会话键确定性映射为标准 RFC-4122 v5 形态 UUID：
// - 已是合法 UUID 时转小写原样保留；
// - 非 UUID 会话键通过 SHA-256 确定性映射为稳定 v5 UUID，使同一会话多轮共享 MaaS 会话与 Prompt Cache。
func NormalizeDesktopSessionUUID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ""
	}
	if reUUID.MatchString(trimmed) {
		return strings.ToLower(trimmed)
	}
	sum := sha256.Sum256([]byte("qwenwork2api-session:" + trimmed))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func fingerprintToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:12])
}

func normalizeMaasBaseURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.TrimSuffix(s, "/v1")
}

// normalizeEpochMs 将秒级或毫秒级 Unix 时间戳统一归一化为毫秒（< 1e12 视为秒）。
func normalizeEpochMs(v int64) int64 {
	if v > 0 && v < 1_000_000_000_000 {
		return v * 1000
	}
	return v
}

// MaasSessionCredential 表示由 T1 签发的单个会话级短效 T2 MaaS 凭据。
type MaasSessionCredential struct {
	CredentialID string
	AccessToken  string
	BaseURL      string
	SessionID    string
	ExpiresAtMs  int64
	TTLMs        int64
}

// HostTokenInfo 描述当前账号用于签发 T2 的 T1 宿主令牌与身份作用域。
type HostTokenInfo struct {
	Token            string
	GatewayOrigin    string
	IdentityScopeKey string
}

type inflightCall struct {
	done        chan struct{}
	cred        *MaasSessionCredential
	err         error
	baseCredID  string
	invalidated bool
}

// SessionTokenManager caches per-session upstream credentials, proactively
// renews tokens before expiry, and invalidates and re-acquires credentials
// scoped by identity and token fingerprint when upstream authentication fails.
type SessionTokenManager struct {
	siteID    SiteID
	timeout   time.Duration
	nowFunc   func() time.Time
	mu        sync.Mutex
	creds     map[string]*MaasSessionCredential
	inflight  map[string]*inflightCall
	retryWait map[string]time.Time
	scopeKey  string
}

// NewSessionTokenManager 创建账号级会话令牌管理器。
func NewSessionTokenManager(siteID SiteID) *SessionTokenManager {
	return &SessionTokenManager{
		siteID:    siteID,
		timeout:   15 * time.Second,
		nowFunc:   time.Now,
		creds:     make(map[string]*MaasSessionCredential),
		inflight:  make(map[string]*inflightCall),
		retryWait: make(map[string]time.Time),
	}
}

// SetNowFunc 仅供单元测试注入可控时钟。
func (b *SessionTokenManager) SetNowFunc(fn func() time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn != nil {
		b.nowFunc = fn
	}
}

func (b *SessionTokenManager) nowMs() int64 {
	return b.nowFunc().UnixMilli()
}

// Acquire 获取指定会话可用的 T2 MaaS 凭据；若 rejectedCredentialID 非空，则按指纹精确失效旧凭据后重新签发。
func (b *SessionTokenManager) Acquire(
	ctx context.Context,
	client *http.Client,
	host HostTokenInfo,
	sessionID string,
	rejectedCredentialID string,
) (*MaasSessionCredential, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: b.timeout}
	}
	uuid := NormalizeDesktopSessionUUID(sessionID)
	scope := uuid
	if scope == "" {
		scope = defaultSessionScope
	}

	b.mu.Lock()
	// 身份作用域变化时清理旧缓存并标记所有飞行中刷新失效，防止旧作用域结果回写
	if b.scopeKey != host.IdentityScopeKey {
		for _, c := range b.inflight {
			c.invalidated = true
		}
		b.creds = make(map[string]*MaasSessionCredential)
		b.inflight = make(map[string]*inflightCall)
		b.retryWait = make(map[string]time.Time)
		b.scopeKey = host.IdentityScopeKey
	}

	if rejectedCredentialID != "" {
		if cur, ok := b.creds[scope]; ok && cur.CredentialID == rejectedCredentialID {
			delete(b.creds, scope)
			delete(b.retryWait, scope)
		}
		if call, ok := b.inflight[scope]; ok && call.baseCredID == rejectedCredentialID {
			call.invalidated = true
			delete(b.inflight, scope)
		}
	}

	if cur, ok := b.creds[scope]; ok && b.isUsableLocked(cur, scope) {
		cp := *cur
		b.mu.Unlock()
		return &cp, nil
	}

	if call, ok := b.inflight[scope]; ok {
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			cp := *call.cred
			return &cp, nil
		}
	}

	var existing *MaasSessionCredential
	var baseCredID string
	if cur := b.creds[scope]; cur != nil {
		cp := *cur
		existing = &cp
		baseCredID = cur.CredentialID
	}
	identityAtStart := host.IdentityScopeKey
	call := &inflightCall{
		done:       make(chan struct{}),
		baseCredID: baseCredID,
	}
	b.inflight[scope] = call
	sfTimeout := b.timeout * 2
	if sfTimeout <= 0 {
		sfTimeout = 30 * time.Second
	}
	b.mu.Unlock()

	// singleflight 刷新使用独立超时上下文，避免首个调用方取消连坐其他并发等待请求
	go func() {
		sfCtx, sfCancel := context.WithTimeout(context.Background(), sfTimeout)
		defer sfCancel()

		cred, setRetryWait, err := b.resolveFresh(sfCtx, client, uuid, existing, host)

		b.mu.Lock()
		stale := call.invalidated || b.scopeKey != identityAtStart
		if err == nil && !stale {
			b.creds[scope] = cred
			if setRetryWait {
				b.retryWait[scope] = b.nowFunc().Add(rotationRetryDelayDur)
			} else {
				delete(b.retryWait, scope)
			}
		}
		if b.inflight[scope] == call {
			delete(b.inflight, scope)
		}
		call.cred = cred
		call.err = err
		close(call.done)
		b.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		cp := *call.cred
		return &cp, nil
	}
}

// Invalidate 按凭据指纹精确失效会话缓存（credentialID 为空时无条件失效），并标记匹配飞行中刷新禁止回写。
func (b *SessionTokenManager) Invalidate(sessionID, credentialID string) {
	scope := NormalizeDesktopSessionUUID(sessionID)
	if scope == "" {
		scope = defaultSessionScope
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, ok := b.creds[scope]; ok {
		if credentialID == "" || cur.CredentialID == credentialID {
			delete(b.creds, scope)
			delete(b.retryWait, scope)
		}
	}
	if call, ok := b.inflight[scope]; ok {
		if credentialID == "" || call.baseCredID == credentialID {
			call.invalidated = true
			delete(b.inflight, scope)
		}
	}
}

// Clear 清空该账号全部 T2 缓存并阻止飞行中刷新回写。
func (b *SessionTokenManager) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.inflight {
		c.invalidated = true
	}
	b.creds = make(map[string]*MaasSessionCredential)
	b.inflight = make(map[string]*inflightCall)
	b.retryWait = make(map[string]time.Time)
	b.scopeKey = ""
}

func (b *SessionTokenManager) isExpired(c *MaasSessionCredential) bool {
	return c.ExpiresAtMs > 0 && c.ExpiresAtMs <= b.nowMs()
}

func (b *SessionTokenManager) isUsableLocked(c *MaasSessionCredential, scope string) bool {
	if c.ExpiresAtMs == 0 {
		return true
	}
	if b.isExpired(c) {
		return false
	}
	if waitUntil, ok := b.retryWait[scope]; ok && waitUntil.After(b.nowFunc()) {
		return true
	}
	lead := defaultRefreshLeadMs
	if c.TTLMs > 0 {
		lead = c.TTLMs / 2
	}
	return c.ExpiresAtMs-b.nowMs() > lead
}

func (b *SessionTokenManager) resolveFresh(
	ctx context.Context,
	client *http.Client,
	sessionUUID string,
	existing *MaasSessionCredential,
	host HostTokenInfo,
) (*MaasSessionCredential, bool, error) {
	if existing != nil && !b.isExpired(existing) && existing.TTLMs > 0 {
		status, exchanged := b.exchange(ctx, client, existing)
		switch status {
		case "success":
			return exchanged, false, nil
		case "unavailable":
			return existing, true, nil
		}
	}
	cred, err := b.mint(ctx, client, host.GatewayOrigin, host.Token, sessionUUID)
	return cred, false, err
}

func (b *SessionTokenManager) mint(
	ctx context.Context,
	client *http.Client,
	gatewayOrigin, hostToken, sessionUUID string,
) (*MaasSessionCredential, error) {
	site := SiteOf(b.siteID)
	gw := strings.TrimRight(strings.TrimSpace(gatewayOrigin), "/")
	if gw == "" {
		gw = site.Gateway
	}
	reqObj := map[string]any{}
	if sessionUUID != "" {
		reqObj["session_id"] = sessionUUID
	}
	bodyBytes, _ := json.Marshal(reqObj)

	reqCtx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, gw+DesktopSessionsPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header = BuildGatewayClientHeaders(site, hostToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindNetwork,
			Message:    RedactError("签发 MaaS 会话令牌网络失败: " + err.Error()),
		}
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ClassifyFailure(resp.StatusCode, string(rawResp), resp.Header.Get("Retry-After"))
	}

	var parsed map[string]any
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Kind: ErrorKindUpstream, Message: "MaaS 签发响应不是合法 JSON"}
	}
	data := unwrapDataMap(parsed)
	accessToken := firstStr(data, "access_token")
	sessID := firstStr(data, "session_id")
	baseURL := firstStr(data, "base_url")
	if accessToken == "" || sessID == "" || baseURL == "" {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Kind: ErrorKindUpstream, Message: "MaaS 签发响应缺少必要字段（access_token/session_id/base_url）"}
	}
	if sessionUUID != "" && !strings.EqualFold(sessionUUID, sessID) {
		return nil, &UpstreamError{StatusCode: http.StatusBadGateway, Kind: ErrorKindUpstream, Message: "MaaS 签发返回的 session_id 与请求不一致"}
	}
	expRaw, _ := floatField(data, "expires_at_ms", "expires_at")
	ttlRaw, _ := floatField(data, "ttl_ms")
	expMs := normalizeEpochMs(int64(expRaw))
	ttlMs := int64(ttlRaw)
	if ttlMs <= 0 && expMs > 0 {
		if derived := expMs - b.nowMs(); derived > 0 {
			ttlMs = derived
		}
	}

	return &MaasSessionCredential{
		CredentialID: fingerprintToken(accessToken),
		AccessToken:  accessToken,
		BaseURL:      normalizeMaasBaseURL(baseURL),
		SessionID:    sessID,
		ExpiresAtMs:  expMs,
		TTLMs:        ttlMs,
	}, nil
}

func (b *SessionTokenManager) exchange(
	ctx context.Context,
	client *http.Client,
	cur *MaasSessionCredential,
) (string, *MaasSessionCredential) {
	reqCtx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	payload, _ := json.Marshal(map[string]int64{"ttl_ms": cur.TTLMs})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cur.BaseURL+AccessTokenExchangePath, bytes.NewReader(payload))
	if err != nil {
		return "unavailable", nil
	}
	req.Header = BuildMaasRequestHeaders(cur.AccessToken, cur.SessionID, "application/json", nil)

	resp, err := client.Do(req)
	if err != nil {
		return "unavailable", nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode == http.StatusUnauthorized {
		return "rejected", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "unavailable", nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "unavailable", nil
	}
	data := unwrapDataMap(parsed)
	token := firstStr(data, "access_token")
	expRaw, _ := floatField(data, "expires_at_ms", "expires_at")
	if token == "" || expRaw <= 0 {
		return "unavailable", nil
	}
	expMs := normalizeEpochMs(int64(expRaw))
	next := *cur
	next.CredentialID = fingerprintToken(token)
	next.AccessToken = token
	next.ExpiresAtMs = expMs
	if ttlRaw, okTTL := floatField(data, "ttl_ms"); okTTL && ttlRaw > 0 {
		next.TTLMs = int64(ttlRaw)
	} else if derived := expMs - b.nowMs(); derived > 0 {
		next.TTLMs = derived
	}
	return "success", &next
}
