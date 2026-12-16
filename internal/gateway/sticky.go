package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// DeriveStickySessionKey 为多轮对话推导 15 分钟短时会话粘性键（覆盖 /v1/chat/completions、/v1/responses 与 /v1/messages）：
//  1. 优先使用客户端显式会话标识（prompt_cache_key、conversation / conversation_id、previous_response_id、session_id、metadata.user_id）；
//  2. 未显式携带时基于「模型 + 首条 system/developer 文本 + 首条 user 文本」计算稳定哈希。
func DeriveStickySessionKey(requestedModel string, rawReqBody, chatBody []byte) string {
	model := strings.ToLower(strings.TrimSpace(requestedModel))
	if model == "" {
		return ""
	}
	if explicit := extractExplicitSessionKey(rawReqBody); explicit != "" {
		return hashStickyParts(model, "explicit", explicit)
	}
	sysPrefix, userPrefix := extractConversationPrefix(chatBody)
	if sysPrefix == "" && userPrefix == "" {
		return ""
	}
	return hashStickyParts(model, "prefix", sysPrefix, userPrefix)
}

func hashStickyParts(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func extractExplicitSessionKey(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	for _, field := range []string{"prompt_cache_key", "conversation_id", "previous_response_id", "session_id"} {
		if s := strVal(payload[field]); s != "" {
			return field + ":" + s
		}
	}
	if conv, ok := payload["conversation"]; ok {
		if s := strVal(conv); s != "" {
			return "conversation:" + s
		}
		if obj, ok := conv.(map[string]any); ok {
			if s := strVal(obj["id"]); s != "" {
				return "conversation:" + s
			}
		}
	}
	if meta, ok := payload["metadata"].(map[string]any); ok {
		if s := strVal(meta["user_id"]); s != "" {
			return "meta_user:" + s
		}
		if s := strVal(meta["session_id"]); s != "" {
			return "meta_session:" + s
		}
	}
	return ""
}

func extractConversationPrefix(chatBody []byte) (firstSys, firstUser string) {
	if len(chatBody) == 0 {
		return "", ""
	}
	var payload map[string]any
	if err := json.Unmarshal(chatBody, &payload); err != nil {
		return "", ""
	}
	msgs, ok := payload["messages"].([]any)
	if !ok {
		return "", ""
	}
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
		text := extractMessageText(m["content"])
		if text == "" {
			continue
		}
		if len(text) > 2048 {
			text = text[:2048]
		}
		switch role {
		case "system", "developer":
			if firstSys == "" {
				firstSys = text
			}
		case "user":
			if firstUser == "" {
				firstUser = text
			}
		}
		if firstSys != "" && firstUser != "" {
			break
		}
	}
	return firstSys, firstUser
}

func extractMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, p := range v {
			if obj, ok := p.(map[string]any); ok {
				if s := strVal(obj["text"]); s != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func strVal(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}
