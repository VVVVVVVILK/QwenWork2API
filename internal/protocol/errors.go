package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrorKind 表示上游错误归类，用于账号池状态标记、刷新与请求级自动切号。
type ErrorKind string

const (
	ErrorKindAuth      ErrorKind = "auth"       // 401/403 鉴权失败或登录过期
	ErrorKindRateLimit ErrorKind = "rate_limit" // 429 频控限流（当次请求自动切号）
	ErrorKindQuota     ErrorKind = "quota"      // 积分/额度耗尽（标记 exhausted）
	ErrorKindClient    ErrorKind = "client"     // 4xx 请求参数错误
	ErrorKindUpstream  ErrorKind = "upstream"   // 5xx 上游错误
	ErrorKindNetwork   ErrorKind = "network"    // 网络传输错误
)

// UpstreamError 封装脱敏后的上游错误。
type UpstreamError struct {
	StatusCode int
	Kind       ErrorKind
	Message    string
	RetryAfter time.Duration
	Expired    bool // refresh_token 明确被拒或登录失效时置 true
}

func (e *UpstreamError) Error() string {
	return e.Message
}

var (
	reBearer  = regexp.MustCompile(`(?i)\bBearer\s+\S+`)
	reJWT     = regexp.MustCompile(`\bey[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`)
	reKeys    = regexp.MustCompile(`\b(sk|qw|pat|qwt)[_-][A-Za-z0-9_-]{8,}\b`)
	reKVToken = regexp.MustCompile(`(?i)\b(access_token|refresh_token|personal_token|device_token|token)\s*([:=])\s*["']?[A-Za-z0-9._-]{8,}["']?`)
	reSpace   = regexp.MustCompile(`\s+`)
)

// RedactError 对返回给客户端的错误文本进行令牌脱敏并裁剪至 <= 300 字符。
func RedactError(raw string) string {
	s := strings.TrimSpace(reSpace.ReplaceAllString(raw, " "))
	s = reBearer.ReplaceAllString(s, "Bearer [redacted]")
	s = reJWT.ReplaceAllString(s, "[redacted]")
	s = reKeys.ReplaceAllString(s, "[redacted]")
	s = reKVToken.ReplaceAllString(s, "$1$2[redacted]")
	runes := []rune(s)
	if len(runes) > 300 {
		return string(runes[:300]) + "…"
	}
	return s
}

// ClassifyFailure 根据 HTTP 状态码与上游响应体构造脱敏后的 UpstreamError。
func ClassifyFailure(status int, rawBody string, retryAfterHeader string) *UpstreamError {
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}

	msg := strings.TrimSpace(rawBody)
	var parsed map[string]any
	if json.Unmarshal([]byte(rawBody), &parsed) == nil {
		if m, ok := parsed["message"].(string); ok && strings.TrimSpace(m) != "" {
			msg = strings.TrimSpace(m)
		} else if errObj, ok := parsed["error"].(map[string]any); ok {
			if m, ok := errObj["message"].(string); ok && strings.TrimSpace(m) != "" {
				msg = strings.TrimSpace(m)
			}
		}
	}
	if msg == "" {
		msg = http.StatusText(status)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", status)
		}
	}

	retryAfter := parseRetryAfter(retryAfterHeader)
	lower := strings.ToLower(msg)

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return &UpstreamError{
			StatusCode: http.StatusUnauthorized,
			Kind:       ErrorKindAuth,
			Message:    RedactError(fmt.Sprintf("鉴权失败或登录态失效（HTTP %d: %s）", status, msg)),
		}
	}

	if status == http.StatusPaymentRequired ||
		strings.Contains(lower, "quota") ||
		strings.Contains(lower, "credit") ||
		strings.Contains(lower, "insufficient") ||
		strings.Contains(msg, "积分不足") ||
		strings.Contains(msg, "积分已耗尽") ||
		strings.Contains(msg, "额度") {
		return &UpstreamError{
			StatusCode: http.StatusTooManyRequests,
			Kind:       ErrorKindQuota,
			Message:    RedactError("上游账号积分/额度不足: " + msg),
			RetryAfter: retryAfter,
		}
	}

	if status == http.StatusTooManyRequests {
		return &UpstreamError{
			StatusCode: http.StatusTooManyRequests,
			Kind:       ErrorKindRateLimit,
			Message:    RedactError("上游触发限流: " + msg),
			RetryAfter: retryAfter,
		}
	}

	if status >= 400 && status < 500 {
		return &UpstreamError{
			StatusCode: status,
			Kind:       ErrorKindClient,
			Message:    RedactError(msg),
		}
	}

	return &UpstreamError{
		StatusCode: status,
		Kind:       ErrorKindUpstream,
		Message:    RedactError(msg),
		RetryAfter: retryAfter,
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
