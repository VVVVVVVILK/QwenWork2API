//go:build android

package netx

import (
	"context"
	"net"
	"os"
	"strings"
	"time"
)

// init 为 Android 纯 Go（CGO_ENABLED=0）二进制重写默认 DNS 解析器：
// Android 系统无 /etc/resolv.conf，纯 Go 解析器默认会回退至 [::1]:53 导致域名解析失败。
// 此处优先读取 QWENWORK_DNS_SERVERS / ANDROID_DNS_SERVERS（兼容系统与 Clash / v2rayNG Fake-IP DNS），
// 不可用时顺次兜底 8.8.8.8:53、1.1.1.1:53、223.5.5.5:53。
func init() {
	envDNS := strings.TrimSpace(os.Getenv("QWENWORK_DNS_SERVERS"))
	if envDNS == "" {
		envDNS = strings.TrimSpace(os.Getenv("ANDROID_DNS_SERVERS"))
	}
	servers := ParseDNSServers(envDNS)

	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialer := &net.Dialer{Timeout: 4 * time.Second}
			var lastErr error
			for _, target := range servers {
				conn, err := dialer.DialContext(ctx, network, target)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
}
