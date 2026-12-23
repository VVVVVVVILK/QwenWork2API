package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"runtime"
	"strings"
)

const (
	DesktopClientRequestSource = "qwenwork_desktop"
	AnthropicVersionHeader     = "2023-06-01"
	MaasEngineUserAgent        = "ai-sdk/provider-utils/4.0.33 runtime/node.js/v22.14.0"
)

// ResolveDeviceType 返回设备系统类型标识（windows / macos / linux / unknown）。
func ResolveDeviceType() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "macos"
	case "linux", "android":
		return "linux"
	default:
		return "unknown"
	}
}

func desktopPlatformName() string {
	switch runtime.GOOS {
	case "windows":
		return "win32"
	case "darwin":
		return "darwin"
	case "linux", "android":
		return "linux"
	default:
		return runtime.GOOS
	}
}

func desktopArchName() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	case "arm64":
		return "arm64"
	default:
		return runtime.GOARCH
	}
}

// BuildGatewayClientHeaders 构造千问办公 2.5.1 官方桌面端网关 REST 请求头。
func BuildGatewayClientHeaders(site SitePreset, token string) http.Header {
	h := make(http.Header)
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "qwenwork/"+site.AppVersion)
	h.Set("X-QwenWork-Version", site.AppVersion)
	h.Set("X-QwenWork-Release-Version", site.AppReleaseVersion)
	h.Set("X-QwenWork-Build", site.AppBuild)
	h.Set("X-QwenWork-Platform", desktopPlatformName())
	h.Set("X-QwenWork-Arch", desktopArchName())
	h.Set("X-QwenWork-Channel", site.AppChannel)
	h.Set("X-QwenWork-App-Mode", site.AppMode)
	if t := strings.TrimSpace(token); t != "" {
		h.Set("Authorization", "Bearer "+t)
	}
	return h
}

// BuildMaasRequestHeaders 构造 MaaS 模型端点请求头：
// 携带 T2 Bearer、ai-sdk User-Agent 与可选的 x-session-id，并剥离所有 x-mm-* 头以匹配真实运行时指纹。
func BuildMaasRequestHeaders(t2Token, sessionID, accept string, extra map[string]string) http.Header {
	h := make(http.Header)
	for k, v := range extra {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || strings.TrimSpace(v) == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmedKey), "x-mm-") {
			continue
		}
		h.Set(trimmedKey, v)
	}
	if strings.TrimSpace(accept) == "" {
		accept = "text/event-stream"
	}
	h.Set("Authorization", "Bearer "+strings.TrimSpace(t2Token))
	h.Set("Content-Type", "application/json")
	h.Set("Accept", accept)
	h.Set("User-Agent", MaasEngineUserAgent)
	if sid := strings.TrimSpace(sessionID); sid != "" {
		h.Set("x-session-id", sid)
	}
	return h
}

// RandomHex 生成指定字节数的随机小写十六进制字符串。
func RandomHex(nBytes int) string {
	if nBytes <= 0 {
		nBytes = 16
	}
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewUUID 生成标准 RFC 4122 UUID v4。
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// HexID 生成 32 位小写无连字符随机 ID。
func HexID() string {
	return strings.ReplaceAll(NewUUID(), "-", "")
}
