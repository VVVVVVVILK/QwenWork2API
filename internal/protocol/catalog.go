package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	ChatModesV2Path          = "/api/desktop/chat-modes"
	ChatModesV2SchemaVersion = 2
)

// APIProtocol 表示 MaaS 模型原生支持的协议格式。
type APIProtocol string

const (
	ProtocolAnthropic       APIProtocol = "anthropic/messages"
	ProtocolOpenAIChat      APIProtocol = "openai/chat-completions"
	ProtocolOpenAIResponses APIProtocol = "openai/responses"
	ProtocolGemini          APIProtocol = "gemini"
)

var reasoningEffortOrder = map[string]int{
	"none":    0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

// ModelInfo 表示从 chat-modes-v2 解析出的双区动态模型目录条目。
type ModelInfo struct {
	Key                 string         `json:"key"`
	SiteID              SiteID         `json:"site_id"`
	Name                string         `json:"name"`
	Description         string         `json:"description,omitempty"`
	Format              APIProtocol    `json:"format"`
	BillingRate         *float64       `json:"billing_rate,omitempty"`
	OriginalBillingRate *float64       `json:"original_billing_rate,omitempty"`
	Rate                float64        `json:"rate"`
	RateWas             float64        `json:"rate_was"`
	Free                bool           `json:"free"`
	PromoActive         bool           `json:"promo_active,omitempty"`
	PromoBadge          string         `json:"promo_badge,omitempty"`
	Images              bool           `json:"images"`
	Thinks              bool           `json:"thinks"`
	CanDisableThinking  bool           `json:"can_disable_thinking"`
	NoDisableThinking   bool           `json:"-"`
	Context             int            `json:"context"`
	AvailableWindows    []int          `json:"available_windows,omitempty"`
	MaxOutputTokens     int            `json:"max_output_tokens,omitempty"`
	Efforts             []string       `json:"efforts,omitempty"`
	DefaultEffort       string         `json:"default_effort,omitempty"`
	ModelParams         map[string]any `json:"model_params,omitempty"`
	IsDefault           bool           `json:"is_default,omitempty"`
	IsNew               bool           `json:"is_new,omitempty"`
	Tags                []string       `json:"tags,omitempty"`
	DebugSummary        string         `json:"-"`
}

// FetchChatModesV2 从指定站点网关拉取动态 chat-modes-v2 模型目录：
// GET {gateway}/api/desktop/chat-modes
func FetchChatModesV2(ctx context.Context, client *http.Client, siteID SiteID, gatewayOrigin, accessToken string) ([]ModelInfo, error) {
	if strings.TrimSpace(accessToken) == "" {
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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw+ChatModesV2Path, nil)
	if err != nil {
		return nil, err
	}
	req.Header = BuildGatewayClientHeaders(site, accessToken)

	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       ErrorKindNetwork,
			Message:    RedactError("拉取 chat-modes 模型目录网络失败: " + err.Error()),
		}
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ClassifyFailure(resp.StatusCode, string(bodyBytes), resp.Header.Get("Retry-After"))
	}
	return ParseChatModesV2Payload(bodyBytes, site.ID)
}

// ParseChatModesV2Payload 严格解析 chat-modes-v2 响应体，返回可映射的三协议模型列表（跳过禁用与 Gemini 原生条目）。
func ParseChatModesV2Payload(raw []byte, siteID SiteID) ([]ModelInfo, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("chat-modes-v2 响应不是合法 JSON: %w", err)
	}
	// 兼容可能的外层 data 包裹
	if _, hasCatalog := root["catalog"]; !hasCatalog {
		if d, ok := root["data"].(map[string]any); ok {
			root = d
		}
	}

	sv, hasSV := floatField(root, "schema_version", "schemaVersion")
	if !hasSV || int(sv) != ChatModesV2SchemaVersion {
		return nil, fmt.Errorf("chat-modes-v2 schema_version 不匹配：期望 %d", ChatModesV2SchemaVersion)
	}
	catArr, ok := root["catalog"].([]any)
	if !ok {
		return nil, errors.New("chat-modes-v2 响应缺少 catalog 数组")
	}

	seen := make(map[string]bool, len(catArr))
	out := make([]ModelInfo, 0, len(catArr))
	for _, item := range catArr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, ok := m["enable"].(bool); ok && !en {
			continue
		}
		if en, ok := m["enabled"].(bool); ok && !en {
			continue
		}
		key := firstStr(m, "key")
		if key == "" || seen[key] {
			continue
		}
		proto, supported := resolveModelProtocol(m)
		if !supported || proto == ProtocolGemini {
			continue
		}
		seen[key] = true
		out = append(out, parseChatModeEntry(m, key, proto, siteID))
	}
	if len(out) == 0 {
		return nil, errors.New("chat-modes-v2 未返回任何可用模型")
	}
	return out, nil
}

func resolveModelProtocol(raw map[string]any) (APIProtocol, bool) {
	decl := firstStr(raw, "protocol", "default_protocol", "defaultProtocol", "format")
	if decl == "gemini" || decl == "gemini-generate-content" {
		return ProtocolGemini, true
	}
	f := APIProtocol(firstStr(raw, "format"))
	switch f {
	case ProtocolAnthropic, ProtocolOpenAIChat, ProtocolOpenAIResponses:
		return f, true
	default:
		return "", false
	}
}

func parseChatModeEntry(m map[string]any, key string, proto APIProtocol, siteID SiteID) ModelInfo {
	i18n, _ := m["i18n"].(map[string]any)
	name := pickLocalizedText(mapOrNil(i18n, "display_name"))
	if name == "" {
		name = firstStr(m, "display_name", "displayName")
	}
	if name == "" {
		name = key
	}
	desc := pickLocalizedText(mapOrNil(i18n, "description"))
	if desc == "" {
		desc = firstStr(m, "description")
	}

	defWin, availWin := parseContextConfig(m["context_config"], m["contextConfig"])
	maxIn := toInt(m["max_input_tokens"])
	if maxIn <= 0 {
		maxIn = toInt(m["maxInputTokens"])
	}
	ctxWin := defWin
	if ctxWin <= 0 {
		ctxWin = maxIn
	}
	if ctxWin <= 0 {
		ctxWin = DefaultContextWindow
	}
	if len(availWin) == 0 {
		availWin = []int{ctxWin}
	}
	maxOut := toInt(m["max_output_tokens"])
	if maxOut <= 0 {
		maxOut = toInt(m["maxOutputTokens"])
	}

	var billingRate *float64
	var rate float64
	var isFree bool
	if r, ok := floatField(m, "price_factor", "priceFactor"); ok && r >= 0 {
		v := r
		billingRate = &v
		rate = v
		isFree = v == 0
	}

	var promoActive bool
	var promoBadge string
	var beforePromo *float64
	if promo, ok := m["promotion"].(map[string]any); ok {
		promoActive = boolField(promo, "active")
		if bMap, okB := promo["badge"].(map[string]any); okB {
			promoBadge = pickLocalizedText(bMap)
		} else {
			promoBadge = firstStr(promo, "badge", "label")
		}
		if bp, okBP := floatField(promo, "beforePromotionPriceFactor", "before_promotion_price_factor"); okBP && bp >= 0 {
			v := bp
			beforePromo = &v
		}
	}

	var origRate *float64
	var rateWas float64
	if or, ok := floatField(m, "original_price_factor", "originalPriceFactor"); ok && or >= 0 {
		v := or
		origRate = &v
	} else if beforePromo != nil {
		origRate = beforePromo
	}
	if origRate != nil && billingRate != nil && *origRate > *billingRate {
		rateWas = *origRate
	} else if origRate != nil && billingRate != nil && *origRate == *billingRate {
		origRate = nil
	}

	isReasoning := boolField(m, "is_reasoning", "isReasoning")
	efforts, defEffort := parseThinkingEfforts(m, isReasoning)
	noDisable := detectNoDisableThinking(m, key, isReasoning)
	hasVision, visionDbg := detectVisionSupport(m, key)

	var modelParams map[string]any
	if mp, ok := m["model_params"].(map[string]any); ok {
		modelParams = mp
	} else if mp, ok := m["modelParams"].(map[string]any); ok {
		modelParams = mp
	}

	var tags []string
	if rawTags, ok := m["tags"].([]any); ok {
		for _, t := range rawTags {
			if s, okS := t.(string); okS && strings.TrimSpace(s) != "" {
				tags = append(tags, strings.TrimSpace(s))
			}
		}
	}

	dbg := fmt.Sprintf("format=%s images=%v(%s) thinks=%v can_disable=%v default_effort=%s efforts=%v",
		proto, hasVision, visionDbg, isReasoning, !noDisable, defEffort, efforts)

	return ModelInfo{
		Key:                 key,
		SiteID:              siteID,
		Name:                name,
		Description:         desc,
		Format:              proto,
		BillingRate:         billingRate,
		OriginalBillingRate: origRate,
		Rate:                rate,
		RateWas:             rateWas,
		Free:                isFree,
		PromoActive:         promoActive,
		PromoBadge:          promoBadge,
		Images:              hasVision,
		Thinks:              isReasoning,
		CanDisableThinking:  !noDisable,
		NoDisableThinking:   noDisable,
		Context:             ctxWin,
		AvailableWindows:    availWin,
		MaxOutputTokens:     maxOut,
		Efforts:             efforts,
		DefaultEffort:       defEffort,
		ModelParams:         modelParams,
		IsDefault:           boolField(m, "is_default", "isDefault"),
		IsNew:               boolField(m, "is_new", "isNew"),
		Tags:                tags,
		DebugSummary:        dbg,
	}
}

func parseContextConfig(raw1, raw2 any) (defWin int, available []int) {
	cfg, ok := raw1.(map[string]any)
	if !ok {
		cfg, ok = raw2.(map[string]any)
	}
	if !ok {
		return 0, nil
	}
	seen := map[int]bool{}
	for _, v := range cfg {
		tier, ok := v.(map[string]any)
		if !ok {
			continue
		}
		cnt := toInt(tier["token_count"])
		if cnt <= 0 {
			cnt = toInt(tier["tokenCount"])
		}
		if cnt <= 0 {
			continue
		}
		if !seen[cnt] {
			seen[cnt] = true
			available = append(available, cnt)
		}
		if boolField(tier, "is_default", "isDefault") {
			defWin = cnt
		}
	}
	sort.Ints(available)
	return defWin, available
}

func parseThinkingEfforts(m map[string]any, isReasoning bool) ([]string, string) {
	if !isReasoning {
		return nil, ""
	}
	var efforts []string
	var defEffort string
	if tc, ok := m["thinking_config"].(map[string]any); ok {
		defEffort = normalizeEffort(firstStr(tc, "effort"))
	} else if tc, ok := m["thinkingConfig"].(map[string]any); ok {
		defEffort = normalizeEffort(firstStr(tc, "effort"))
	}

	tp, ok := m["thinking_policy"].(map[string]any)
	if !ok {
		tp, ok = m["thinkingPolicy"].(map[string]any)
	}
	if ok {
		if levels, okL := tp["levels"].(map[string]any); okL {
			uniq := map[string]bool{}
			levelToEffort := map[string]string{}
			for lk, lv := range levels {
				if spec, okS := lv.(map[string]any); okS {
					if eff := NormalizeReasoningEffort(firstStr(spec, "effort")); eff != "" {
						uniq[eff] = true
						levelToEffort[lk] = eff
					}
				}
			}
			for eff := range uniq {
				efforts = append(efforts, eff)
			}
			sort.Slice(efforts, func(i, j int) bool {
				return reasoningEffortOrder[efforts[i]] < reasoningEffortOrder[efforts[j]]
			})
			defLvl := firstStr(tp, "default_level", "defaultLevel")
			if eff := levelToEffort[defLvl]; eff != "" {
				defEffort = eff
			} else if defEffort == "" && len(efforts) > 0 {
				defEffort = efforts[len(efforts)-1]
			}
		} else if rawArr, okA := tp["efforts"].([]any); okA {
			uniq := map[string]bool{}
			for _, item := range rawArr {
				if s, okS := item.(string); okS {
					if eff := NormalizeReasoningEffort(s); eff != "" && !uniq[eff] {
						uniq[eff] = true
						efforts = append(efforts, eff)
					}
				}
			}
			sort.Slice(efforts, func(i, j int) bool {
				return reasoningEffortOrder[efforts[i]] < reasoningEffortOrder[efforts[j]]
			})
			if de := NormalizeReasoningEffort(firstStr(tp, "default_effort", "defaultEffort")); de != "" {
				defEffort = de
			} else if defEffort == "" && len(efforts) > 0 {
				defEffort = efforts[len(efforts)-1]
			}
		}
	}
	if len(efforts) == 0 {
		efforts = []string{"low", "medium", "high", "xhigh"}
		if defEffort == "" {
			defEffort = "high"
		}
	}
	return efforts, defEffort
}

// NormalizeReasoningEffort 校验并规范化思考档位值（none/minimal/low/medium/high/xhigh/max），非法返回空字符串。
func NormalizeReasoningEffort(v string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	if _, ok := reasoningEffortOrder[s]; ok {
		return s
	}
	return ""
}

func normalizeEffort(v string) string {
	return NormalizeReasoningEffort(v)
}

// verifiedVisionModels 记录经线上实测确认支持原生识图、但上游 chat-modes 漏标 is_vl=false 的模型。
var verifiedVisionModels = map[string]bool{
	"deepseek-flash": true,
	"minimax-m4":     true,
}

// noDisableThinkingModels 记录经线上实测确认上游硬性禁止关闭思考（传 none / thinking.type=disabled 返回 HTTP 400）的模型。
var noDisableThinkingModels = map[string]bool{
	"gpt-6.1-sol":        true,
	"minimax-m4":         true,
	"minimax-m3.1-flash": true,
}

// IsDisableThinkingBlocked 判断模型键是否属于上游硬性拒绝关闭思考的已知模型。
func IsDisableThinkingBlocked(key string) bool {
	return noDisableThinkingModels[strings.ToLower(strings.TrimSpace(key))]
}

func detectNoDisableThinking(m map[string]any, key string, isReasoning bool) bool {
	if !isReasoning {
		return false
	}
	if IsDisableThinkingBlocked(key) {
		return true
	}
	if m != nil {
		if v, ok := m["can_disable_thinking"].(bool); ok && !v {
			return true
		}
		if tp, ok := m["thinking_policy"].(map[string]any); ok {
			if v, okV := tp["allow_disable"].(bool); okV && !v {
				return true
			}
		}
	}
	return false
}

// AllowsDisableThinking 返回该模型是否允许关闭思考（传入 none / disabled）。
func (m ModelInfo) AllowsDisableThinking() bool {
	if !m.Thinks {
		return true
	}
	if m.NoDisableThinking {
		return false
	}
	return !IsDisableThinkingBlocked(m.Key)
}

// LowestThinkingEffort 返回模型支持的最低有效思考档位（排除 none，默认回退 low）。
func (m ModelInfo) LowestThinkingEffort() string {
	best := ""
	bestOrd := 999
	for _, e := range m.Efforts {
		norm := NormalizeReasoningEffort(e)
		if norm == "" || norm == "none" {
			continue
		}
		if ord := reasoningEffortOrder[norm]; ord < bestOrd {
			bestOrd = ord
			best = norm
		}
	}
	if best != "" {
		return best
	}
	return "low"
}

func (m ModelInfo) supportsEffort(target string) bool {
	for _, e := range m.Efforts {
		if NormalizeReasoningEffort(e) == target {
			return true
		}
	}
	return false
}

// SanitizeEffort 将思考档位收敛到当前模型可安全发送的值：
// 对上游硬性禁止关闭思考的模型，自动将 none（以及不在支持列表内的 minimal）降级为最低可用思考档（如 low），避免触发上游 HTTP 400。
func (m ModelInfo) SanitizeEffort(effort string) string {
	eff := NormalizeReasoningEffort(effort)
	if !m.Thinks || eff == "" {
		return eff
	}
	if !m.AllowsDisableThinking() {
		if eff == "none" || (eff == "minimal" && !m.supportsEffort("minimal")) {
			return m.LowestThinkingEffort()
		}
	}
	return eff
}

// detectVisionSupport 兼容多种上游多模态（识图）声明字段，并补齐线上已实测验证原生识图但上游漏标 is_vl=false 的模型。
func detectVisionSupport(m map[string]any, key string) (bool, string) {
	if m == nil {
		return false, "none"
	}
	var hits []string

	topBoolKeys := []string{
		"is_vl", "isVl",
		"is_multimodal", "isMultimodal",
		"support_image", "supportImage",
		"supports_images", "supportsImages",
		"supports_vision", "supportsVision",
		"vision", "multimodal",
	}
	for _, k := range topBoolKeys {
		if boolField(m, k) {
			hits = append(hits, k+"=true")
		}
	}

	capContainers := []string{"capabilities", "ability", "abilities"}
	capKeys := []string{"vision", "image", "images", "multimodal"}
	for _, ck := range capContainers {
		sub, ok := m[ck].(map[string]any)
		if !ok || sub == nil {
			continue
		}
		for _, k := range capKeys {
			if boolField(sub, k) {
				hits = append(hits, ck+"."+k+"=true")
			}
		}
		if modHit := findVisionInModalities(sub); modHit != "" {
			hits = append(hits, ck+"."+modHit)
		}
	}

	if modHit := findVisionInModalities(m); modHit != "" {
		hits = append(hits, modHit)
	}

	if len(hits) == 0 && verifiedVisionModels[strings.ToLower(strings.TrimSpace(key))] {
		hits = append(hits, "verified_native_vision="+strings.ToLower(strings.TrimSpace(key)))
	}

	if len(hits) == 0 {
		return false, "none"
	}
	return true, strings.Join(hits, ",")
}

func findVisionInModalities(m map[string]any) string {
	for _, mk := range []string{"modalities", "input_modalities", "inputModalities"} {
		arr, ok := m[mk].([]any)
		if !ok {
			continue
		}
		for _, item := range arr {
			if s, okS := item.(string); okS {
				low := strings.ToLower(strings.TrimSpace(s))
				if low == "image" || low == "vision" || strings.Contains(low, "image") || strings.Contains(low, "vision") {
					return mk + ":" + low
				}
			}
		}
	}
	return ""
}

func pickLocalizedText(m map[string]any) string {
	if m == nil {
		return ""
	}
	if s := firstStr(m, "zh", "en"); s != "" {
		return s
	}
	for _, v := range m {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func mapOrNil(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}
