package translator

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// NowUnix 返回当前 Unix 秒级时间戳。
func NowUnix() int64 {
	return time.Now().Unix()
}

func formatSSE(event string, payload any) []byte {
	b, _ := json.Marshal(payload)
	if event != "" {
		return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, string(b)))
	}
	return []byte(fmt.Sprintf("data: %s\n\n", string(b)))
}

func extractOpenAIContentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "")
	default:
		return ""
	}
}
