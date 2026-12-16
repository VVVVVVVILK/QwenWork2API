package protocol

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DeviceSignInTimeout = 10 * time.Minute
	DevicePollInterval  = 2 * time.Second

	DevicePollPath  = "/api/v1/deviceToken/poll"
	PATExchangePath = "/api/v1/jobToken/exchange"
	RefreshPath     = "/api/v1/deviceToken/refresh"
)

// DeviceAuthSession 保存一次 PKCE (S256) 设备码登录会话。
type DeviceAuthSession struct {
	SessionID     string    `json:"session_id"`
	SiteID        SiteID    `json:"site_id"`
	GatewayOrigin string    `json:"gateway_origin"`
	AuthURL       string    `json:"auth_url"`
	Verifier      string    `json:"-"`
	Challenge     string    `json:"-"`
	Nonce         string    `json:"-"`
	MachineID     string    `json:"machine_id"`
	ProxyID       string    `json:"proxy_id,omitempty"`
	ProxyName     string    `json:"proxy_name,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// AuthTokenResult 保存设备码登录、PAT 换票或 T1 续期返回的令牌与身份元信息。
type AuthTokenResult struct {
	SiteID                SiteID
	AccessToken           string
	RefreshToken          string
	ExpiresAt             time.Time
	RefreshTokenExpiresAt time.Time
	UserID                string
	Name                  string
	Username              string
	Email                 string
	OrganizationID        string
	TeamID                string
	AccountTarget         string // "c" | "biz"
	MachineID             string
	LoginMethod           string // "device-flow" | "pat" | "import"
	GatewayOrigin         string
}

// StartDeviceAuth 生成 PKCE S256 参数与双区授权链接（零网络请求）。
func StartDeviceAuth(siteID SiteID, gatewayOrigin string) (*DeviceAuthSession, error) {
	site := SiteOf(siteID)
	gw := strings.TrimRight(strings.TrimSpace(gatewayOrigin), "/")
	if gw == "" {
		gw = site.Gateway
	}

	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	nonce := NewUUID()
	machineID := NewUUID()

	q := url.Values{}
	q.Set("challenge", challenge)
	q.Set("challenge_method", "S256")
	q.Set("nonce", nonce)
	q.Set("machine_id", machineID)
	q.Set("client_id", site.ClientID)
	q.Set("redirect_uri", site.RedirectURI)

	now := time.Now()
	return &DeviceAuthSession{
		SessionID:     "dev_" + RandomHex(8),
		SiteID:        site.ID,
		GatewayOrigin: gw,
		AuthURL:       gw + "/device/selectAccounts?" + q.Encode(),
		Verifier:      verifier,
		Challenge:     challenge,
		Nonce:         nonce,
		MachineID:     machineID,
		CreatedAt:     now,
		ExpiresAt:     now.Add(DeviceSignInTimeout),
	}, nil
}

// PollDeviceToken 执行单次 PKCE 设备码轮询。
// ready=true 表示授权完成；ready=false && err==nil 表示仍在等待用户授权（如 HTTP 404）。
func PollDeviceToken(ctx context.Context, client *http.Client, sess *DeviceAuthSession) (*AuthTokenResult, bool, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	q := url.Values{}
	q.Set("nonce", sess.Nonce)
	q.Set("verifier", sess.Verifier)
	q.Set("challenge_method", "S256")
	endpoint := strings.TrimRight(sess.GatewayOrigin, "/") + DevicePollPath + "?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header = BuildGatewayClientHeaders(SiteOf(sess.SiteID), "")

	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, false, ClassifyFailure(resp.StatusCode, string(bodyBytes), resp.Header.Get("Retry-After"))
	}

	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return nil, false, nil
	}
	data := unwrapDataMap(raw)
	token := firstStr(data, "token", "access_token", "device_token")
	if token == "" {
		return nil, false, nil
	}
	res := buildAuthResultFromMap(data, token, sess.SiteID, sess.GatewayOrigin, sess.MachineID, "device-flow")
	return res, true, nil
}

// ExchangePersonalAccessToken 使用个人访问令牌（PAT）向千问办公换取 T1 登录凭据：
// POST /api/v1/jobToken/exchange {"personal_token": "..."}
func ExchangePersonalAccessToken(ctx context.Context, client *http.Client, siteID SiteID, gatewayOrigin, personalToken string) (*AuthTokenResult, error) {
	pat := strings.TrimSpace(personalToken)
	if pat == "" {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadRequest,
			Kind:       ErrorKindClient,
			Message:    "Personal Access Token (PAT) 不能为空",
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	site := SiteOf(siteID)
	gw := strings.TrimRight(strings.TrimSpace(gatewayOrigin), "/")
	if gw == "" {
		gw = site.Gateway
	}

	payload, _ := json.Marshal(map[string]string{"personal_token": pat})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw+PATExchangePath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header = BuildGatewayClientHeaders(site, "")
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindNetwork,
			Message:    RedactError("PAT 换取登录态网络失败: " + err.Error()),
		}
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ClassifyFailure(resp.StatusCode, string(bodyBytes), resp.Header.Get("Retry-After"))
	}

	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return nil, errors.New("PAT 响应不是合法 JSON")
	}
	data := unwrapDataMap(raw)
	token := firstStr(data, "token", "access_token")
	if token == "" {
		return nil, errors.New("PAT 响应缺少有效的访问令牌")
	}
	return buildAuthResultFromMap(data, token, site.ID, gw, NewUUID(), "pat"), nil
}

// RefreshRequestParams 描述 T1 Refresh 请求参数。
type RefreshRequestParams struct {
	SiteID        SiteID
	GatewayOrigin string
	RefreshToken  string
	AccountTarget string // "c" | "biz"
	TeamID        string
}

// BuildRefreshRequestBody 构造与千问办公 2.5.1 对齐的 T1 续期请求体。
func BuildRefreshRequestBody(p RefreshRequestParams) map[string]any {
	site := SiteOf(p.SiteID)
	target := strings.TrimSpace(p.AccountTarget)
	if target != "biz" {
		target = "c"
	}
	body := map[string]any{
		"refresh_token": strings.TrimSpace(p.RefreshToken),
		"target":        target,
		"client_id":     site.ClientID,
		"redirect_uri":  site.RedirectURI,
	}
	if target == "biz" && strings.TrimSpace(p.TeamID) != "" {
		body["team_id"] = strings.TrimSpace(p.TeamID)
	}
	return body
}

// RefreshDeviceToken 使用 refresh_token 向千问办公续期 T1 令牌：
// POST /api/v1/deviceToken/refresh
func RefreshDeviceToken(ctx context.Context, client *http.Client, p RefreshRequestParams) (*AuthTokenResult, error) {
	rt := strings.TrimSpace(p.RefreshToken)
	if rt == "" {
		return nil, &UpstreamError{
			StatusCode: http.StatusUnauthorized,
			Kind:       ErrorKindAuth,
			Message:    "账号缺少 refresh_token，请重新登录",
			Expired:    true,
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	site := SiteOf(p.SiteID)
	gw := strings.TrimRight(strings.TrimSpace(p.GatewayOrigin), "/")
	if gw == "" {
		gw = site.Gateway
	}

	reqBytes, _ := json.Marshal(BuildRefreshRequestBody(p))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw+RefreshPath, bytes.NewReader(reqBytes))
	if err != nil {
		return nil, err
	}
	req.Header = BuildGatewayClientHeaders(site, "")
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindNetwork,
			Message:    RedactError("T1 令牌续期网络失败: " + err.Error()),
		}
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &UpstreamError{
			StatusCode: http.StatusUnauthorized,
			Kind:       ErrorKindAuth,
			Message:    RedactError(fmt.Sprintf("T1 续期被上游拒绝（HTTP %d: %s）", resp.StatusCode, string(bodyBytes))),
			Expired:    true,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ClassifyFailure(resp.StatusCode, string(bodyBytes), resp.Header.Get("Retry-After"))
	}

	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindAuth,
			Message:    "T1 续期响应不是合法 JSON",
		}
	}
	data := unwrapDataMap(raw)
	token := firstStr(data, "device_token", "deviceToken", "token", "access_token", "accessToken")
	if token == "" {
		return nil, &UpstreamError{
			StatusCode: http.StatusUnauthorized,
			Kind:       ErrorKindAuth,
			Message:    "T1 续期响应缺少有效访问令牌",
			Expired:    true,
		}
	}
	res := buildAuthResultFromMap(data, token, site.ID, gw, "", "refresh")
	if res.RefreshToken == "" {
		// 兼容部分场景上游仅返回新 access token 而沿用原 refresh_token
		res.RefreshToken = rt
	}
	return res, nil
}

func buildAuthResultFromMap(data map[string]any, token string, siteID SiteID, gw, machineID, method string) *AuthTokenResult {
	now := time.Now()
	claims := DecodeJWTPayload(token)

	refresh := firstStr(data, "refresh_token", "refreshToken")
	expiresAt := parseFutureExpiry(now,
		data["expires_at"], data["expiresAt"],
		data["expires_in"], data["expiresIn"],
		claimVal(claims, "exp"),
	)
	if expiresAt.IsZero() {
		expiresAt = now.Add(24 * time.Hour)
	}
	refreshExpiresAt := parseFutureExpiry(now,
		data["refresh_token_expires_at"], data["refreshTokenExpiresAt"],
		data["refresh_token_expires_in"], data["refreshTokenExpiresIn"],
		nil,
	)

	uid := firstStr(data, "user_id", "userId", "id")
	if uid == "" {
		uid = firstStr(claims, "user_id", "sub")
	}
	username := firstStr(data, "user_name", "username")
	if username == "" {
		username = firstStr(claims, "username")
	}
	name := firstStr(data, "name", "user_name")
	if name == "" {
		name = username
	}
	email := firstStr(data, "email")
	if email == "" {
		email = firstStr(claims, "email")
	}
	orgID := firstStr(claims, "biz_org_id", "org_id")
	teamID := firstStr(claims, "team_id")
	target := "c"
	if orgID != "" || teamID != "" {
		target = "biz"
	}

	return &AuthTokenResult{
		SiteID:                siteID,
		AccessToken:           token,
		RefreshToken:          refresh,
		ExpiresAt:             expiresAt,
		RefreshTokenExpiresAt: refreshExpiresAt,
		UserID:                uid,
		Name:                  name,
		Username:              username,
		Email:                 email,
		OrganizationID:        orgID,
		TeamID:                teamID,
		AccountTarget:         target,
		MachineID:             machineID,
		LoginMethod:           method,
		GatewayOrigin:         gw,
	}
}

func unwrapDataMap(root map[string]any) map[string]any {
	if root == nil {
		return map[string]any{}
	}
	if d, ok := root["data"].(map[string]any); ok {
		return d
	}
	return root
}

func claimVal(claims map[string]any, key string) any {
	if claims == nil {
		return nil
	}
	return claims[key]
}

func parseFutureExpiry(now time.Time, abs1, abs2, rel1, rel2, jwtExp any) time.Time {
	for _, v := range []any{abs1, abs2} {
		if t := parseTimestamp(v); !t.IsZero() && t.After(now) {
			return t
		}
	}
	for _, v := range []any{rel1, rel2} {
		if secs := parsePositiveSec(v); secs > 0 {
			return now.Add(time.Duration(secs * float64(time.Second)))
		}
	}
	if t := parseTimestamp(jwtExp); !t.IsZero() && t.After(now) {
		return t
	}
	return time.Time{}
}

func parseTimestamp(v any) time.Time {
	switch x := v.(type) {
	case float64:
		if x <= 0 {
			return time.Time{}
		}
		if x > 1e12 {
			return time.UnixMilli(int64(x))
		}
		return time.Unix(int64(x), 0)
	case int64:
		if x <= 0 {
			return time.Time{}
		}
		if x > 1e12 {
			return time.UnixMilli(x)
		}
		return time.Unix(x, 0)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			if f > 1e12 {
				return time.UnixMilli(int64(f))
			}
			return time.Unix(int64(f), 0)
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
		if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parsePositiveSec(v any) float64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return x
		}
	case int64:
		if x > 0 {
			return float64(x)
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil && f > 0 {
			return f
		}
	}
	return 0
}

func firstStr(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch s := v.(type) {
			case string:
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			case float64:
				return fmt.Sprintf("%.0f", s)
			}
		}
	}
	return ""
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
