package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	AccountContextPath  = "/api/v1/adapter/user/account-context?include=user,plan,quota,page,data_sharing"
	UserWalletsPath     = "/api/v1/adapter/user/wallets"
	EnterpriseQuotaPath = "/api/v1/adapter/biz/settings/enterprise/quota"
)

// WalletBreakdown 表示千问办公三桶钱包余额（每日 / 每月 / 长期）。
type WalletBreakdown struct {
	DailyBalance    *float64 `json:"daily_balance"`
	MonthlyBalance  *float64 `json:"monthly_balance"`
	LongtermBalance *float64 `json:"longterm_balance"`
}

// AccountOverview 汇总账号身份、套餐、额度与三桶钱包信息。
type AccountOverview struct {
	UID               string          `json:"uid"`
	Name              string          `json:"name"`
	Username          string          `json:"username,omitempty"`
	Email             string          `json:"email,omitempty"`
	IsBiz             bool            `json:"is_biz"`
	OrganizationID    string          `json:"organization_id,omitempty"`
	OrganizationName  string          `json:"organization_name,omitempty"`
	TeamID            string          `json:"team_id,omitempty"`
	PlanPID           string          `json:"plan_pid,omitempty"`
	PlanName          string          `json:"plan_name"`
	IsPersonalVersion bool            `json:"is_personal_version"`
	NextDueDate       string          `json:"next_due_date,omitempty"`
	NextResetAt       string          `json:"next_reset_at,omitempty"`
	QuotaTotal        float64         `json:"quota_total"`
	QuotaUsed         float64         `json:"quota_used"`
	QuotaRemaining    float64         `json:"quota_remaining"`
	UsedPercentage    float64         `json:"used_percentage"`
	QuotaExceeded     bool            `json:"quota_exceeded"`
	QuotaKnown        bool            `json:"quota_known"`
	Wallets           WalletBreakdown `json:"wallets"`
}

// FetchAccountOverview 并行拉取 account-context 与三桶 wallets（企业版额外拉取重置时间）。
func FetchAccountOverview(ctx context.Context, client *http.Client, siteID SiteID, gatewayOrigin, accessToken string) (*AccountOverview, error) {
	token := strings.TrimSpace(accessToken)
	if token == "" {
		return nil, &UpstreamError{StatusCode: http.StatusUnauthorized, Kind: ErrorKindAuth, Message: "缺少访问令牌"}
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	site := SiteOf(siteID)
	gw := strings.TrimRight(strings.TrimSpace(gatewayOrigin), "/")
	if gw == "" {
		gw = site.Gateway
	}

	var (
		ctxPayload     map[string]any
		walletsPayload map[string]any
		errCtx         error
		errWallets     error
		wg             sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ctxPayload, errCtx = adapterGetJSON(ctx, client, site, gw, AccountContextPath, token)
	}()
	go func() {
		defer wg.Done()
		walletsPayload, errWallets = adapterGetJSON(ctx, client, site, gw, UserWalletsPath, token)
	}()
	wg.Wait()

	if errCtx != nil {
		return nil, errCtx
	}
	var wallets WalletBreakdown
	if errWallets == nil && walletsPayload != nil {
		wallets = ParseWalletsPayload(walletsPayload)
	}

	ov, err := ParseAccountContextPayload(ctxPayload, wallets)
	if err != nil {
		return nil, err
	}

	if !ov.IsPersonalVersion {
		if entPayload, errEnt := adapterGetJSON(ctx, client, site, gw, EnterpriseQuotaPath, token); errEnt == nil {
			if entData, errU := unwrapAdapterData(entPayload); errU == nil {
				if rst := firstStr(entData, "next_used_reset_at", "nextUsedResetAt"); rst != "" {
					ov.NextResetAt = rst
				}
			}
		}
	}
	return ov, nil
}

func adapterGetJSON(ctx context.Context, client *http.Client, site SitePreset, gw, path, token string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header = BuildGatewayClientHeaders(site, token)

	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindNetwork,
			Message:    RedactError("请求 " + path + " 失败: " + err.Error()),
		}
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ClassifyFailure(resp.StatusCode, string(bodyBytes), resp.Header.Get("Retry-After"))
	}
	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return nil, fmt.Errorf("解析 %s JSON 失败: %w", path, err)
	}
	return raw, nil
}

func unwrapAdapterData(payload map[string]any) (map[string]any, error) {
	if payload == nil {
		return map[string]any{}, nil
	}
	if code, ok := payload["code"].(string); ok && code != "" && code != "ok" {
		msg := firstStr(payload, "message")
		if msg == "" {
			msg = code
		}
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindUpstream,
			Message:    RedactError(fmt.Sprintf("上游接口返回业务错误 %s: %s", code, msg)),
		}
	}
	if data, ok := payload["data"].(map[string]any); ok {
		return data, nil
	}
	return payload, nil
}

// ParseWalletsPayload 解析 /api/v1/adapter/user/wallets 的三桶钱包余额。
func ParseWalletsPayload(payload map[string]any) WalletBreakdown {
	data, err := unwrapAdapterData(payload)
	if err != nil {
		return WalletBreakdown{}
	}
	readBucket := func(key string) *float64 {
		b, ok := data[key].(map[string]any)
		if !ok {
			return nil
		}
		if v, okF := toFloat(b["total_balance"]); okF {
			val := math.Round(v*100) / 100
			return &val
		}
		if v, okF := toFloat(b["totalBalance"]); okF {
			val := math.Round(v*100) / 100
			return &val
		}
		return nil
	}
	return WalletBreakdown{
		DailyBalance:    readBucket("daily_credits"),
		MonthlyBalance:  readBucket("monthly_credits"),
		LongtermBalance: readBucket("longterm_credits"),
	}
}

// ParseAccountContextPayload 解析 /api/v1/adapter/user/account-context 并合并三桶钱包余额。
func ParseAccountContextPayload(payload map[string]any, wallets WalletBreakdown) (*AccountOverview, error) {
	data, err := unwrapAdapterData(payload)
	if err != nil {
		return nil, err
	}
	userRec, _ := data["user"].(map[string]any)
	orgRec, _ := mapField(userRec, "organization")
	planRec, _ := data["plan"].(map[string]any)
	quotaRec, _ := data["quota"].(map[string]any)

	pid := firstStr(planRec, "pid", "id")
	isBiz := boolField(userRec, "is_biz", "isBiz")
	isPersonal := !isBiz && pid != "qwen-office-enterprise"
	if v, ok := planRec["is_personal_version"].(bool); ok {
		isPersonal = v
	} else if v, ok := planRec["isPersonalVersion"].(bool); ok {
		isPersonal = v
	}

	ov := &AccountOverview{
		UID:               firstStr(userRec, "id", "user_id", "uid"),
		Name:              firstStr(userRec, "name", "username", "nickname"),
		Username:          firstStr(userRec, "username"),
		Email:             firstStr(userRec, "email"),
		IsBiz:             isBiz,
		OrganizationID:    firstStr(orgRec, "id"),
		OrganizationName:  firstStr(orgRec, "name"),
		TeamID:            firstStr(orgRec, "team_id", "teamId"),
		PlanPID:           pid,
		PlanName:          firstStr(planRec, "name"),
		IsPersonalVersion: isPersonal,
		NextDueDate:       firstStr(planRec, "next_due_date", "nextDueDate", "next_refresh_date"),
		Wallets:           wallets,
	}

	total, hasTotal := floatField(quotaRec, "total")
	used, hasUsed := floatField(quotaRec, "used")
	rem, hasRem := floatField(quotaRec, "remaining")

	if !hasRem && (wallets.DailyBalance != nil || wallets.MonthlyBalance != nil || wallets.LongtermBalance != nil) {
		var sum float64
		if wallets.DailyBalance != nil {
			sum += *wallets.DailyBalance
		}
		if wallets.MonthlyBalance != nil {
			sum += *wallets.MonthlyBalance
		}
		if wallets.LongtermBalance != nil {
			sum += *wallets.LongtermBalance
		}
		rem = sum
		hasRem = true
	}
	if !hasUsed && hasTotal && hasRem {
		used = math.Max(0, total-rem)
		hasUsed = true
	}
	if !hasRem && hasTotal && hasUsed {
		rem = math.Max(0, total-used)
		hasRem = true
	}
	if hasTotal || hasRem {
		ov.QuotaTotal = math.Round(total*100) / 100
		ov.QuotaUsed = math.Round(used*100) / 100
		ov.QuotaRemaining = math.Round(rem*100) / 100
		ov.QuotaKnown = true
	}
	if pct, ok := floatField(quotaRec, "used_percentage", "usedPercentage"); ok {
		ov.UsedPercentage = math.Round(pct*100) / 100
	} else if hasTotal && total > 0 && hasUsed {
		ov.UsedPercentage = math.Round((used/total)*10000) / 100
	}
	if exc, ok := quotaRec["exceeded"].(bool); ok {
		ov.QuotaExceeded = exc
	}
	return ov, nil
}

func mapField(m map[string]any, key string) (map[string]any, bool) {
	if m == nil {
		return nil, false
	}
	v, ok := m[key].(map[string]any)
	return v, ok
}

func boolField(m map[string]any, keys ...string) bool {
	if m == nil {
		return false
	}
	for _, k := range keys {
		if b, ok := m[k].(bool); ok && b {
			return true
		}
	}
	return false
}

func floatField(m map[string]any, keys ...string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if f, okF := toFloat(v); okF && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		}
	}
	return 0, false
}
