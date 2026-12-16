// Package protocol maintains QwenWork 2.5.1 desktop (2.5.1-26120807) dual-region
// site endpoints, allowlist rules, and protocol constants.
package protocol

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// SiteID 表示千问办公双区站点标识。
type SiteID string

const (
	SiteCN   SiteID = "cn"
	SiteIntl SiteID = "intl"

	DefaultContextWindow   = 1_000_000
	DefaultMaxOutputTokens = 131_072
	HardMaxOutputTokens    = 393_216
)

// SiteIDs 列出全部受支持的站点顺序。
var SiteIDs = []SiteID{SiteCN, SiteIntl}

// SitePreset 定义千问办公 2.5.1 双区官方站点预设。
type SitePreset struct {
	ID                SiteID
	Label             string
	ShortTag          string
	Provider          string
	Gateway           string
	ClientID          string
	RedirectURI       string
	AppVersion        string
	AppReleaseVersion string
	AppBuild          string
	AppChannel        string
	AppMode           string
}

var sitePresets = map[SiteID]SitePreset{
	SiteCN: {
		ID:                SiteCN,
		Label:             "QwenWork",
		ShortTag:          "CN",
		Provider:          "qwenwork",
		Gateway:           "https://gateway.qwenwork.cn",
		ClientID:          "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb",
		RedirectURI:       "qwenwork-cn://",
		AppVersion:        "2.5.1",
		AppReleaseVersion: "2.5.1-26120807",
		AppBuild:          "26120807",
		AppChannel:        "stable",
		AppMode:           "general",
	},
	SiteIntl: {
		ID:                SiteIntl,
		Label:             "QwenWork Global",
		ShortTag:          "Global",
		Provider:          "qwenwork-intl",
		Gateway:           "https://gateway.qwenwork.ai",
		ClientID:          "cc65e5fc-05bd-4f5d-a4e8-0df19aa3d75a",
		RedirectURI:       "qwenwork://",
		AppVersion:        "2.5.1",
		AppReleaseVersion: "2.5.1-26120807",
		AppBuild:          "26120807",
		AppChannel:        "stable",
		AppMode:           "general",
	},
}

// SiteOf 返回指定站点的预设参数（未知值回落 CN）。
func SiteOf(id SiteID) SitePreset {
	if p, ok := sitePresets[id]; ok {
		return p
	}
	return sitePresets[SiteCN]
}

// ParseSiteID 将多种常见别名解析为规范 SiteID；未命中返回 false。
func ParseSiteID(raw string) (SiteID, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "cn", "china", "qwenwork", "qwenwork-cn":
		return SiteCN, true
	case "intl", "global", "ai", "international", "qwenwork-intl", "qwenwork-global":
		return SiteIntl, true
	default:
		return "", false
	}
}

// NormalizeSiteID 归一化站点标识，未知值回落为 fallback（空时为 SiteCN）。
func NormalizeSiteID(raw string, fallback ...SiteID) SiteID {
	if id, ok := ParseSiteID(raw); ok {
		return id
	}
	if len(fallback) > 0 && (fallback[0] == SiteCN || fallback[0] == SiteIntl) {
		return fallback[0]
	}
	return SiteCN
}

// IsAllowedGatewayOrigin 校验网关地址是否处于官方域或 *.vpc.qwenwork.cn/.ai 白名单内。
func IsAllowedGatewayOrigin(raw string, siteID SiteID) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	officialHost := ""
	if ou, errO := url.Parse(SiteOf(siteID).Gateway); errO == nil {
		officialHost = strings.ToLower(ou.Hostname())
	}
	if host == officialHost || host == "gateway.qwenwork.cn" || host == "gateway.qwenwork.ai" {
		return true
	}
	if strings.HasSuffix(host, ".vpc.qwenwork.cn") && len(host) > len(".vpc.qwenwork.cn") {
		return true
	}
	if strings.HasSuffix(host, ".vpc.qwenwork.ai") && len(host) > len(".vpc.qwenwork.ai") {
		return true
	}
	return false
}

// SafeGatewayOrigin 按白名单解析账号的网关来源（优先显式配置，其次 JWT iss，非白名单一律回落官方站点预设）。
func SafeGatewayOrigin(explicitOrigin, accessToken string, siteID SiteID) string {
	site := SiteOf(siteID)
	candidate := strings.TrimRight(strings.TrimSpace(explicitOrigin), "/")
	if candidate == "" && strings.TrimSpace(accessToken) != "" {
		if claims := DecodeJWTPayload(accessToken); claims != nil {
			if iss, ok := claims["iss"].(string); ok {
				if u, err := url.Parse(strings.TrimSpace(iss)); err == nil && u.Scheme == "https" && u.Host != "" {
					candidate = u.Scheme + "://" + u.Host
				}
			}
		}
	}
	if candidate != "" && IsAllowedGatewayOrigin(candidate, siteID) {
		return candidate
	}
	return site.Gateway
}

// DecodeJWTPayload 无验签解析 JWT 载荷（用于提取 user_id / username / email / org_id / team_id / iss / exp / iat）。
func DecodeJWTPayload(token string) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 || parts[1] == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// DeriveIdentityScopeKey 构造与千问办公桌面端一致的身份作用域键：v2:[origin, target, userId, orgId]。
func DeriveIdentityScopeKey(gatewayOrigin, accountTarget, userID, orgID string) string {
	if accountTarget != "biz" {
		accountTarget = "c"
	}
	arr := []string{strings.TrimRight(gatewayOrigin, "/"), accountTarget, userID, orgID}
	b, _ := json.Marshal(arr)
	return fmt.Sprintf("v2:%s", string(b))
}
