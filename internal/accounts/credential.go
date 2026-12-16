package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qwenwork2api/internal/protocol"
)

var (
	ErrMissingAccessToken = errors.New("凭证缺少访问令牌 (access_token / token)")
	reSafeName            = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
)

// Credential 表示单个千问办公（CN / Global）账号的落盘凭据。
type Credential struct {
	SiteID                protocol.SiteID `json:"site_id"`
	UID                   string          `json:"uid"`
	Name                  string          `json:"name"`
	Username              string          `json:"username,omitempty"`
	Email                 string          `json:"email,omitempty"`
	AccessToken           string          `json:"access_token"`
	RefreshToken          string          `json:"refresh_token"`
	MachineID             string          `json:"machine_id"`
	ExpiresAt             time.Time       `json:"expires_at"`
	RefreshTokenExpiresAt time.Time       `json:"refresh_token_expires_at,omitempty"`
	AccountTarget         string          `json:"account_target"` // "c" | "biz"
	OrganizationID        string          `json:"organization_id,omitempty"`
	TeamID                string          `json:"team_id,omitempty"`
	GatewayOrigin         string          `json:"gateway_origin,omitempty"`
	LoginMethod           string          `json:"login_method,omitempty"` // "device-flow" | "pat" | "import"
	PlanName              string          `json:"plan_name,omitempty"`
	NextDueDate           string          `json:"next_due_date,omitempty"`
	Enabled               bool            `json:"enabled"`
	AutoRenew             *bool           `json:"auto_renew,omitempty"`
	RawJSON               []byte          `json:"-"`
}

// IsAutoRenew 返回该账号是否启用后台自动续期（缺省或 nil 时默认返回 true，100% 兼容历史凭证）。
func (c Credential) IsAutoRenew() bool {
	if c.AutoRenew == nil {
		return true
	}
	return *c.AutoRenew
}

// DisplayLabel 返回用于控制台与日志展示的账号名（绝不含令牌）。
func (c Credential) DisplayLabel() string {
	for _, s := range []string{c.Name, c.Username, c.Email, c.UID} {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return "未命名账号"
}

// EffectiveTarget 返回规范化后的 accountTarget ("c" 或 "biz")。
func (c Credential) EffectiveTarget() string {
	if strings.EqualFold(strings.TrimSpace(c.AccountTarget), "biz") || c.OrganizationID != "" || c.TeamID != "" {
		return "biz"
	}
	return "c"
}

// ToStorageJSON 序列化为规范化落盘 JSON。
func (c Credential) ToStorageJSON() ([]byte, error) {
	siteID := protocol.NormalizeSiteID(string(c.SiteID))
	obj := map[string]any{
		"site_id":        string(siteID),
		"uid":            c.UID,
		"name":           c.Name,
		"username":       c.Username,
		"email":          c.Email,
		"access_token":   c.AccessToken,
		"refresh_token":  c.RefreshToken,
		"machine_id":     c.MachineID,
		"expires_at":     c.ExpiresAt.UTC().Format(time.RFC3339),
		"account_target": c.EffectiveTarget(),
		"login_method":   c.LoginMethod,
		"plan_name":      c.PlanName,
		"next_due_date":  c.NextDueDate,
		"enabled":        c.Enabled,
	}
	if !c.RefreshTokenExpiresAt.IsZero() {
		obj["refresh_token_expires_at"] = c.RefreshTokenExpiresAt.UTC().Format(time.RFC3339)
	}
	if c.OrganizationID != "" {
		obj["organization_id"] = c.OrganizationID
	}
	if c.TeamID != "" {
		obj["team_id"] = c.TeamID
	}
	if c.GatewayOrigin != "" {
		obj["gateway_origin"] = c.GatewayOrigin
	}
	if c.AutoRenew != nil {
		obj["auto_renew"] = *c.AutoRenew
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ParseCredentialJSON 解析多种兼容格式的凭证 JSON（支持千问办公 2.5.1 与旧版字段），并自动推断双区 SiteID。
func ParseCredentialJSON(raw []byte, hintFileName string) (*Credential, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("凭证 JSON 格式无效: %w", err)
	}
	access := firstStringVal(m, "access_token", "accessToken", "access", "token", "deviceToken")
	if access == "" {
		return nil, ErrMissingAccessToken
	}

	claims := protocol.DecodeJWTPayload(access)
	userObj, _ := m["user"].(map[string]any)

	uid := firstStringVal(m, "uid", "user_id", "userId", "id")
	if uid == "" && userObj != nil {
		uid = firstStringVal(userObj, "id", "uid", "user_id")
	}
	if uid == "" && claims != nil {
		uid = firstStringVal(claims, "user_id", "sub")
	}
	if uid == "" {
		sum := sha256.Sum256([]byte(access))
		uid = "u_" + hex.EncodeToString(sum[:6])
	}

	refresh := firstStringVal(m, "refresh_token", "refreshToken", "refresh", "deviceRefresh")
	name := firstStringVal(m, "name", "accountId", "user_name", "nickname")
	if name == "" && userObj != nil {
		name = firstStringVal(userObj, "name", "username")
	}
	username := firstStringVal(m, "username")
	if username == "" && userObj != nil {
		username = firstStringVal(userObj, "username")
	}
	if username == "" && claims != nil {
		username = firstStringVal(claims, "username")
	}
	if name == "" {
		name = username
	}

	email := firstStringVal(m, "email")
	if email == "" && userObj != nil {
		email = firstStringVal(userObj, "email")
	}
	if email == "" && claims != nil {
		email = firstStringVal(claims, "email")
	}

	orgID := firstStringVal(m, "organization_id", "organizationId")
	if orgID == "" && userObj != nil {
		orgID = firstStringVal(userObj, "organizationId", "organization_id")
	}
	if orgID == "" && claims != nil {
		orgID = firstStringVal(claims, "biz_org_id", "org_id")
	}

	teamID := firstStringVal(m, "team_id", "teamId")
	if teamID == "" && userObj != nil {
		teamID = firstStringVal(userObj, "teamId", "team_id")
	}
	if teamID == "" && claims != nil {
		teamID = firstStringVal(claims, "team_id")
	}

	target := strings.ToLower(firstStringVal(m, "account_target", "accountTarget"))
	if target != "biz" && target != "c" {
		if orgID != "" || teamID != "" {
			target = "biz"
		} else {
			target = "c"
		}
	}

	machineID := firstStringVal(m, "machine_id", "machineId", "loginDeviceId", "login_device_id")
	if machineID == "" {
		machineID = protocol.NewUUID()
	}

	gatewayOrigin := firstStringVal(m, "gateway_origin", "gatewayOrigin")
	siteID := inferSiteID(firstStringVal(m, "site_id", "siteId", "region", "site"), gatewayOrigin, claims, hintFileName)

	loginMethod := firstStringVal(m, "login_method", "loginMethod")
	if loginMethod == "" {
		loginMethod = "device-flow"
	}

	expiresAt := parseAnyTime(m["expires_at"], m["expiresAt"], m["expires"])
	if expiresAt.IsZero() && claims != nil {
		expiresAt = parseAnyTime(claims["exp"])
	}
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(24 * time.Hour)
	}
	refreshExp := parseAnyTime(m["refresh_token_expires_at"], m["refreshTokenExpiresAt"])

	enabled := true
	if en, ok := m["enabled"].(bool); ok {
		enabled = en
	} else if dis, ok := m["disabled"].(bool); ok && dis {
		enabled = false
	}

	var autoRenew *bool
	if ar, ok := m["auto_renew"].(bool); ok {
		v := ar
		autoRenew = &v
	} else if ar, ok := m["autoRenew"].(bool); ok {
		v := ar
		autoRenew = &v
	}

	return &Credential{
		SiteID:                siteID,
		UID:                   uid,
		Name:                  name,
		Username:              username,
		Email:                 email,
		AccessToken:           access,
		RefreshToken:          refresh,
		MachineID:             machineID,
		ExpiresAt:             expiresAt,
		RefreshTokenExpiresAt: refreshExp,
		AccountTarget:         target,
		OrganizationID:        orgID,
		TeamID:                teamID,
		GatewayOrigin:         gatewayOrigin,
		LoginMethod:           loginMethod,
		PlanName:              firstStringVal(m, "plan_name", "planName"),
		NextDueDate:           firstStringVal(m, "next_due_date", "nextDueDate", "next_refresh_date"),
		Enabled:               enabled,
		AutoRenew:             autoRenew,
		RawJSON:               append([]byte(nil), raw...),
	}, nil
}

func inferSiteID(explicit, gatewayOrigin string, claims map[string]any, hintFileName string) protocol.SiteID {
	if id, ok := protocol.ParseSiteID(explicit); ok {
		return id
	}
	if strings.Contains(strings.ToLower(gatewayOrigin), "qwenwork.ai") {
		return protocol.SiteIntl
	}
	if strings.Contains(strings.ToLower(gatewayOrigin), "qwenwork.cn") {
		return protocol.SiteCN
	}
	if claims != nil {
		if iss := strings.ToLower(firstStringVal(claims, "iss")); iss != "" {
			if strings.Contains(iss, "qwenwork.ai") {
				return protocol.SiteIntl
			}
			if strings.Contains(iss, "qwenwork.cn") {
				return protocol.SiteCN
			}
		}
	}
	lowerHint := strings.ToLower(strings.TrimSpace(hintFileName))
	if strings.Contains(lowerHint, "-intl-") || strings.Contains(lowerHint, "global") {
		return protocol.SiteIntl
	}
	return protocol.SiteCN
}

// MergeTokensLossless 将更新后的令牌与字段无损合并回原始凭证 JSON。
func MergeTokensLossless(originalRaw []byte, cred *Credential) ([]byte, error) {
	if cred == nil {
		return nil, errors.New("凭据对象为空")
	}
	m := make(map[string]any)
	if len(originalRaw) > 0 {
		_ = json.Unmarshal(originalRaw, &m)
	}
	siteID := protocol.NormalizeSiteID(string(cred.SiteID))
	m["site_id"] = string(siteID)
	m["uid"] = cred.UID
	m["name"] = cred.Name
	if cred.Username != "" {
		m["username"] = cred.Username
	}
	if cred.Email != "" {
		m["email"] = cred.Email
	}
	m["access_token"] = cred.AccessToken
	m["refresh_token"] = cred.RefreshToken
	m["machine_id"] = cred.MachineID
	m["expires_at"] = cred.ExpiresAt.UTC().Format(time.RFC3339)
	if !cred.RefreshTokenExpiresAt.IsZero() {
		m["refresh_token_expires_at"] = cred.RefreshTokenExpiresAt.UTC().Format(time.RFC3339)
	}
	m["account_target"] = cred.EffectiveTarget()
	if cred.OrganizationID != "" {
		m["organization_id"] = cred.OrganizationID
	}
	if cred.TeamID != "" {
		m["team_id"] = cred.TeamID
	}
	if cred.GatewayOrigin != "" {
		m["gateway_origin"] = cred.GatewayOrigin
	}
	if cred.LoginMethod != "" {
		m["login_method"] = cred.LoginMethod
	}
	m["enabled"] = cred.Enabled
	if cred.AutoRenew != nil {
		m["auto_renew"] = *cred.AutoRenew
	}
	if cred.PlanName != "" {
		m["plan_name"] = cred.PlanName
	}
	if cred.NextDueDate != "" {
		m["next_due_date"] = cred.NextDueDate
	}

	// 兼容原有驼峰键同步更新
	if _, ok := m["token"]; ok {
		m["token"] = cred.AccessToken
	}
	if _, ok := m["access"]; ok {
		m["access"] = cred.AccessToken
	}
	if _, ok := m["refreshToken"]; ok {
		m["refreshToken"] = cred.RefreshToken
	}
	if _, ok := m["refresh"]; ok {
		m["refresh"] = cred.RefreshToken
	}

	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// BuildCredentialFileName 生成带双区标识的合规文件名：qwenwork-<site>-<safeID>.json。
func BuildCredentialFileName(siteID protocol.SiteID, uid, accessToken string) string {
	site := protocol.NormalizeSiteID(string(siteID))
	key := strings.TrimSpace(uid)
	if key == "" {
		sum := sha256.Sum256([]byte(accessToken))
		key = hex.EncodeToString(sum[:6])
	}
	safe := reSafeName.ReplaceAllString(key, "_")
	safe = strings.Trim(safe, "._-")
	if safe == "" {
		safe = protocol.RandomHex(6)
	}
	if len(safe) > 48 {
		safe = safe[:48]
	}
	return fmt.Sprintf("qwenwork-%s-%s.json", site, safe)
}

// IsSupportedAuthFileName 校验凭证文件名合法性（防路径穿越）。
func IsSupportedAuthFileName(name string) bool {
	base := filepath.Base(strings.TrimSpace(name))
	if base != name || base == "" || strings.HasPrefix(base, ".") {
		return false
	}
	if strings.Contains(base, "/") || strings.Contains(base, `\`) || strings.Contains(base, "..") {
		return false
	}
	lower := strings.ToLower(base)
	return strings.HasSuffix(lower, ".json") && !strings.HasSuffix(lower, ".tmp.json")
}

func writeFileAtomic(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func firstStringVal(m map[string]any, keys ...string) string {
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

func parseAnyTime(vals ...any) time.Time {
	for _, v := range vals {
		if v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			s := strings.TrimSpace(x)
			if s == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t
			}
			if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
				return t
			}
		case float64:
			if x > 1e12 {
				return time.UnixMilli(int64(x))
			}
			if x > 1e9 {
				return time.Unix(int64(x), 0)
			}
		case int64:
			if x > 1e12 {
				return time.UnixMilli(x)
			}
			if x > 1e9 {
				return time.Unix(x, 0)
			}
		}
	}
	return time.Time{}
}
