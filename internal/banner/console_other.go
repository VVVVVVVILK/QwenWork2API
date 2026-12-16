//go:build !windows

package banner

// EnableANSI 在非 Windows 终端上默认支持 ANSI 转义序列，无需额外初始化。
func EnableANSI() {}
