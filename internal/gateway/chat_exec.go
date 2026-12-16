package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qwenwork2api/internal/accounts"
	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/translator"
	"qwenwork2api/internal/usage"
)

const nonStreamHeartbeatInterval = 15 * time.Second

// maasStreamSession 封装已成功建立的上游 MaaS SSE 连接。
type maasStreamSession struct {
	account       *accounts.Account
	model         protocol.ModelInfo
	upstreamProto protocol.APIProtocol
	body          io.ReadCloser
}

func (m *maasStreamSession) Close() {
	if m.body != nil {
		_ = m.body.Close()
	}
}

// splitModelEffortSuffix 从模型名末尾剥离可选的 @<effort> 思考档位后缀（仅当 @ 后为合法档位时生效）。
func splitModelEffortSuffix(requested string) (baseModel, suffixEffort string) {
	s := strings.TrimSpace(requested)
	idx := strings.LastIndex(s, "@")
	if idx <= 0 || idx == len(s)-1 {
		return s, ""
	}
	eff := protocol.NormalizeReasoningEffort(s[idx+1:])
	if eff == "" {
		return s, ""
	}
	return strings.TrimSpace(s[:idx]), eff
}

// parseSitePrefix 从模型名中剥离可选的双区前缀（cn/、intl/、global/、qwenwork/、qwenwork-intl/）。
func parseSitePrefix(requested string) (site protocol.SiteID, bare string) {
	s := strings.TrimSpace(requested)
	idx := strings.Index(s, "/")
	if idx <= 0 {
		return "", s
	}
	prefix := strings.ToLower(strings.TrimSpace(s[:idx]))
	rest := strings.TrimSpace(s[idx+1:])
	if rest == "" {
		return "", s
	}
	if sid, ok := protocol.ParseSiteID(prefix); ok {
		return sid, rest
	}
	return "", s
}

// resolveModelCandidates 按 @档位后缀、禁用名单、自定义别名与双区前缀解析候选模型列表及后缀档位。
func (s *Server) resolveModelCandidates(ctx context.Context, requested string) ([]protocol.ModelInfo, string, error) {
	rawReq := strings.TrimSpace(requested)
	if rawReq == "" {
		return nil, "", &protocol.UpstreamError{
			StatusCode: http.StatusBadRequest,
			Kind:       protocol.ErrorKindClient,
			Message:    "请求缺少 model 参数",
		}
	}
	req, suffixEffort := splitModelEffortSuffix(rawReq)
	if req == "" {
		return nil, "", &protocol.UpstreamError{
			StatusCode: http.StatusBadRequest,
			Kind:       protocol.ErrorKindClient,
			Message:    "请求缺少有效 model 参数",
		}
	}
	cfg := s.cfgMgr.Get()
	reqSite, reqBare := parseSitePrefix(req)

	for _, dis := range cfg.Routing.DisabledModels {
		d := strings.TrimSpace(dis)
		if strings.EqualFold(d, rawReq) || strings.EqualFold(d, req) || strings.EqualFold(d, reqBare) {
			return nil, "", &protocol.UpstreamError{
				StatusCode: http.StatusForbidden,
				Kind:       protocol.ErrorKindClient,
				Message:    fmt.Sprintf("模型 %q 已被管理员禁用", req),
			}
		}
	}

	// 检查别名映射（支持单目标或多目标轮询）
	targetExpr := req
	if targets := lookupAlias(cfg.Routing.Aliases, req); len(targets) > 0 {
		idx := int(atomic.AddUint64(&s.aliasRR, 1)-1) % len(targets)
		targetExpr = strings.TrimSpace(targets[idx])
	} else if reqSite == "" {
		if targets := lookupAlias(cfg.Routing.Aliases, reqBare); len(targets) > 0 {
			idx := int(atomic.AddUint64(&s.aliasRR, 1)-1) % len(targets)
			targetExpr = strings.TrimSpace(targets[idx])
		}
	}

	// 别名目标本身也可携带 @effort（但客户端显式 @effort 后缀优先级更高）
	targetBase, targetEffort := splitModelEffortSuffix(targetExpr)
	if suffixEffort == "" && targetEffort != "" {
		suffixEffort = targetEffort
	}

	siteFilter, bareKey := parseSitePrefix(targetBase)
	matches := s.pool.FindModels(bareKey, siteFilter)
	if len(matches) == 0 {
		_, _ = s.pool.SyncModels(ctx)
		matches = s.pool.FindModels(bareKey, siteFilter)
	}
	if len(matches) == 0 {
		if len(s.pool.Models()) == 0 {
			return nil, "", &protocol.UpstreamError{
				StatusCode: http.StatusServiceUnavailable,
				Kind:       protocol.ErrorKindUpstream,
				Message:    "暂无可用账号或模型目录尚未同步，请先在控制台登录千问办公账号（国内版 CN / 国际版 Global）",
			}
		}
		return nil, "", &protocol.UpstreamError{
			StatusCode: http.StatusBadRequest,
			Kind:       protocol.ErrorKindClient,
			Message:    fmt.Sprintf("未知或当前区域未启用的模型: %q", requested),
		}
	}

	// 当双区均提供同一裸名模型时，按轮询顺序调整首选区域以实现跨区均衡
	if len(matches) > 1 {
		offset := int(atomic.AddUint64(&s.aliasRR, 1)-1) % len(matches)
		rotated := make([]protocol.ModelInfo, 0, len(matches))
		rotated = append(rotated, matches[offset:]...)
		rotated = append(rotated, matches[:offset]...)
		return rotated, suffixEffort, nil
	}
	return matches, suffixEffort, nil
}

// lookupModelEffortOverride 按 <site>/<key> 优先、裸 <key> 次之的顺序查找控制台配置的默认思考档位。
func lookupModelEffortOverride(overrides map[string]string, m protocol.ModelInfo) string {
	if len(overrides) == 0 {
		return ""
	}
	scoped := string(m.SiteID) + "/" + m.Key
	if v, ok := overrides[scoped]; ok {
		if eff := protocol.NormalizeReasoningEffort(v); eff != "" {
			return eff
		}
	}
	for k, v := range overrides {
		if strings.EqualFold(strings.TrimSpace(k), scoped) {
			if eff := protocol.NormalizeReasoningEffort(v); eff != "" {
				return eff
			}
		}
	}
	if v, ok := overrides[m.Key]; ok {
		if eff := protocol.NormalizeReasoningEffort(v); eff != "" {
			return eff
		}
	}
	for k, v := range overrides {
		if strings.EqualFold(strings.TrimSpace(k), m.Key) {
			if eff := protocol.NormalizeReasoningEffort(v); eff != "" {
				return eff
			}
		}
	}
	return ""
}

// resolveEffectiveVision 按 <site>/<key> 优先、裸 <key> 次之的顺序应用控制台识图标记覆盖，否则回落目录解析结果。
func resolveEffectiveVision(overrides map[string]bool, m protocol.ModelInfo) bool {
	if len(overrides) > 0 {
		scoped := string(m.SiteID) + "/" + m.Key
		if v, ok := overrides[scoped]; ok {
			return v
		}
		for k, v := range overrides {
			if strings.EqualFold(strings.TrimSpace(k), scoped) {
				return v
			}
		}
		if v, ok := overrides[m.Key]; ok {
			return v
		}
		for k, v := range overrides {
			if strings.EqualFold(strings.TrimSpace(k), m.Key) {
				return v
			}
		}
	}
	return m.Images
}

// extractClientExplicitEffort 从客户端原始请求体中提取显式思考档位参数。
func extractClientExplicitEffort(clientProto protocol.APIProtocol, rawClientBody []byte) string {
	var req map[string]any
	if err := json.Unmarshal(rawClientBody, &req); err != nil || req == nil {
		return ""
	}
	switch clientProto {
	case protocol.ProtocolAnthropic:
		if t, ok := req["thinking"].(map[string]any); ok {
			if strings.EqualFold(strVal(t["type"]), "disabled") {
				return "none"
			}
		}
		if oc, ok := req["output_config"].(map[string]any); ok {
			if eff := protocol.NormalizeReasoningEffort(strVal(oc["effort"])); eff != "" {
				return eff
			}
		}
		return ""
	case protocol.ProtocolOpenAIResponses:
		if r, ok := req["reasoning"].(map[string]any); ok {
			if eff := protocol.NormalizeReasoningEffort(strVal(r["effort"])); eff != "" {
				return eff
			}
		}
		if eff := protocol.NormalizeReasoningEffort(strVal(req["reasoning_effort"])); eff != "" {
			return eff
		}
		return ""
	default: // OpenAI Chat Completions
		if eff := protocol.NormalizeReasoningEffort(strVal(req["reasoning_effort"])); eff != "" {
			return eff
		}
		if r, ok := req["reasoning"].(map[string]any); ok {
			if eff := protocol.NormalizeReasoningEffort(strVal(r["effort"])); eff != "" {
				return eff
			}
		}
		if t, ok := req["thinking"].(map[string]any); ok {
			typ := strings.ToLower(strVal(t["type"]))
			if typ == "disabled" {
				return "none"
			}
			if eff := protocol.NormalizeReasoningEffort(strVal(t["effort"])); eff != "" {
				return eff
			}
			if typ == "enabled" || typ == "adaptive" {
				return "high"
			}
		}
		return ""
	}
}

// resolveReasoningEffort 按四层优先级计算最终注入上游的思考档位（仅当 model.Thinks == true 时生效）：
// 1. 模型名 @<effort> 后缀（最高优先级）
// 2. 客户端请求体显式参数
// 3. 控制台 routing.model_efforts（<site>/<key> 优先，其次 <key>）
// 4. 上游 chat-modes-v2 解析出的 model.DefaultEffort
func resolveReasoningEffort(model protocol.ModelInfo, suffixEffort, clientEffort string, modelEfforts map[string]string) string {
	if !model.Thinks {
		return ""
	}
	if eff := protocol.NormalizeReasoningEffort(suffixEffort); eff != "" {
		return model.SanitizeEffort(eff)
	}
	if eff := protocol.NormalizeReasoningEffort(clientEffort); eff != "" {
		return model.SanitizeEffort(eff)
	}
	if eff := lookupModelEffortOverride(modelEfforts, model); eff != "" {
		return model.SanitizeEffort(eff)
	}
	return model.SanitizeEffort(model.DefaultEffort)
}

func lookupAlias(aliases map[string][]string, name string) []string {
	if len(aliases) == 0 {
		return nil
	}
	if v, ok := aliases[name]; ok && len(v) > 0 {
		return v
	}
	for k, v := range aliases {
		if strings.EqualFold(strings.TrimSpace(k), name) && len(v) > 0 {
			return v
		}
	}
	return nil
}

// buildUpstreamBody 根据客户端入口协议、目标模型原生协议与最终思考档位构造最优上游请求体（同协议直通，跨协议精准转换）。
func buildUpstreamBody(clientProto protocol.APIProtocol, rawClientBody, canonicalChatBody []byte, model protocol.ModelInfo, resolvedEffort string) ([]byte, error) {
	if clientProto == model.Format {
		return translator.PrepareNativeUpstreamRequest(rawClientBody, model, model.Format, resolvedEffort)
	}
	switch model.Format {
	case protocol.ProtocolAnthropic:
		return translator.OpenAIToAnthropicUpstreamRequest(canonicalChatBody, model, resolvedEffort)
	case protocol.ProtocolOpenAIResponses:
		return translator.OpenAIToResponsesUpstreamRequest(canonicalChatBody, model, resolvedEffort)
	default:
		return translator.PrepareNativeUpstreamRequest(canonicalChatBody, model, protocol.ProtocolOpenAIChat, resolvedEffort)
	}
}

// executeMaasStream 执行双区 T1->T2 MaaS 请求，含 15 分钟会话粘性、T2 401 精确失效重试、T1 自动续期与多账号切号。
func (s *Server) executeMaasStream(
	ctx context.Context,
	requestedModel string,
	clientProto protocol.APIProtocol,
	rawClientBody []byte,
	canonicalChatBody []byte,
	stickyKey string,
) (*maasStreamSession, error) {
	candidates, suffixEffort, err := s.resolveModelCandidates(ctx, requestedModel)
	if err != nil {
		return nil, err
	}
	clientEffort := extractClientExplicitEffort(clientProto, rawClientBody)

	cfg := s.cfgMgr.Get()
	maxAttempts := cfg.Retry.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if total := len(s.pool.AllAccounts()); total > maxAttempts {
		if total > 6 {
			maxAttempts = 6
		} else {
			maxAttempts = total
		}
	}
	refreshLead := time.Duration(cfg.Retry.RefreshLeadSec) * time.Second
	if refreshLead <= 0 {
		refreshLead = 5 * time.Minute
	}

	excluded := make(map[string]bool)
	var lastErr error
	backoff := time.Duration(cfg.Retry.BaseBackoffMs) * time.Millisecond
	maxBackoff := time.Duration(cfg.Retry.MaxBackoffMs) * time.Millisecond

	for _, model := range candidates {
		resolvedEffort := resolveReasoningEffort(model, suffixEffort, clientEffort, cfg.Routing.ModelEfforts)
		upstreamBody, errBuild := buildUpstreamBody(clientProto, rawClientBody, canonicalChatBody, model, resolvedEffort)
		if errBuild != nil {
			return nil, &protocol.UpstreamError{
				StatusCode: http.StatusBadRequest,
				Kind:       protocol.ErrorKindClient,
				Message:    "构造上游请求体失败: " + errBuild.Error(),
			}
		}

		for attempt := 0; attempt < maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			acc, errSel := s.pool.SelectAccount(model.SiteID, stickyKey, excluded)
			if errSel != nil {
				lastErr = &protocol.UpstreamError{
					StatusCode: http.StatusServiceUnavailable,
					Kind:       protocol.ErrorKindUpstream,
					Message:    errSel.Error(),
				}
				break // 当前区域无更多健康账号，尝试下一候选区域
			}

			freshAcc, _, errFresh := s.pool.EnsureFreshToken(ctx, acc.ID, false, refreshLead)
			if errFresh != nil {
				var uerr *protocol.UpstreamError
				if errors.As(errFresh, &uerr) {
					s.pool.ReportFailure(acc.ID, uerr)
					lastErr = uerr
				} else {
					lastErr = errFresh
				}
				excluded[acc.ID] = true
				continue
			}

			resp, uerr := s.sendUpstream(ctx, freshAcc, model, stickyKey, upstreamBody)
			if uerr == nil {
				s.pool.ReportSuccess(freshAcc.ID)
				if stickyKey != "" {
					s.pool.BindSticky(model.SiteID, stickyKey, freshAcc.ID)
				}
				return &maasStreamSession{
					account:       freshAcc,
					model:         model,
					upstreamProto: model.Format,
					body:          s.wrapUsageSniffer(resp.Body, freshAcc, model, clientProto),
				}, nil
			}

			// 若登录态导致的 401/403，强制刷新一次登录凭证并清空旧会话缓存后重试一次
			if uerr.Kind == protocol.ErrorKindAuth && !uerr.Expired {
				if s.logger != nil {
					s.logger.Warn("Gateway", "[%s] 账号「%s」上游鉴权失败，尝试强制续期一次", strings.ToUpper(string(model.SiteID)), freshAcc.Label)
				}
				if refAcc, _, errRef := s.pool.EnsureFreshToken(ctx, freshAcc.ID, true, refreshLead); errRef == nil {
					s.pool.SessionManagerForAccount(refAcc.ID, refAcc.SiteID).Clear()
					resp2, uerr2 := s.sendUpstream(ctx, refAcc, model, stickyKey, upstreamBody)
					if uerr2 == nil {
						s.pool.ReportSuccess(refAcc.ID)
						if stickyKey != "" {
							s.pool.BindSticky(model.SiteID, stickyKey, refAcc.ID)
						}
						return &maasStreamSession{
							account:       refAcc,
							model:         model,
							upstreamProto: model.Format,
							body:          s.wrapUsageSniffer(resp2.Body, refAcc, model, clientProto),
						}, nil
					}
					uerr = uerr2
				}
			}

			if uerr.Kind == protocol.ErrorKindClient {
				return nil, uerr
			}

			s.pool.ReportFailure(freshAcc.ID, uerr)
			excluded[freshAcc.ID] = true
			lastErr = uerr
			if s.logger != nil {
				s.logger.Warn("Gateway", "[%s] 账号「%s」请求失败（%s），自动切号: %s", strings.ToUpper(string(model.SiteID)), freshAcc.Label, uerr.Kind, uerr.Message)
			}

			if uerr.Kind == protocol.ErrorKindUpstream || uerr.Kind == protocol.ErrorKindNetwork {
				if attempt+1 < maxAttempts {
					sleep := backoff
					if uerr.RetryAfter > 0 && uerr.RetryAfter < maxBackoff {
						sleep = uerr.RetryAfter
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(sleep):
					}
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
			}
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, &protocol.UpstreamError{
		StatusCode: http.StatusBadGateway,
		Kind:       protocol.ErrorKindUpstream,
		Message:    "所有可用账号均调用失败",
	}
}

func (s *Server) wrapUsageSniffer(body io.ReadCloser, acc *accounts.Account, model protocol.ModelInfo, clientProto protocol.APIProtocol) io.ReadCloser {
	if s.usage == nil || body == nil {
		return body
	}
	modelKey := model.Key
	siteID := string(model.SiteID)
	accLabel := ""
	if acc != nil {
		accLabel = acc.Label
	}
	protoName := string(clientProto)
	return usage.WrapReadCloser(body, model.Format, func(snap usage.UsageSnapshot, sawBytes bool) {
		if !snap.HasUsage && !sawBytes {
			return
		}
		s.usage.RecordUsage(modelKey, siteID, accLabel, protoName, snap.InputTokens, snap.OutputTokens, snap.CachedTokens, snap.TotalTokens)
	})
}

func (s *Server) sendUpstream(ctx context.Context, acc *accounts.Account, model protocol.ModelInfo, stickyKey string, body []byte) (*http.Response, *protocol.UpstreamError) {
	controlClient := s.pool.ControlClientFor(acc.ID, acc.SiteID, 15*time.Second)
	streamClient := s.pool.StreamClientFor(acc.ID, acc.SiteID)
	sessionMgr := s.pool.SessionManagerForAccount(acc.ID, acc.SiteID)
	host := s.pool.HostTokenInfoFor(acc)

	resp, err := protocol.SendUpstreamRequest(ctx, controlClient, streamClient, sessionMgr, host, stickyKey, model.Format, body, "text/event-stream")
	if err != nil {
		var uerr *protocol.UpstreamError
		if errors.As(err, &uerr) {
			return nil, uerr
		}
		return nil, &protocol.UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       protocol.ErrorKindNetwork,
			Message:    protocol.RedactError(err.Error()),
		}
	}
	return resp, nil
}

// scanSSEEvents 通用 SSE 帧解析器，按空行分隔事件并逐条回调 (eventName, data)。
func scanSSEEvents(r io.Reader, onEvent func(eventName string, data []byte) bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var eventName string
	var dataLines [][]byte

	flush := func() bool {
		if len(dataLines) == 0 {
			eventName = ""
			return true
		}
		joined := bytes.Join(dataLines, []byte("\n"))
		ev := eventName
		eventName = ""
		dataLines = dataLines[:0]
		return onEvent(ev, joined)
	}

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if !flush() {
				return
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			d := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(d, " ") {
				d = d[1:]
			}
			dataLines = append(dataLines, []byte(d))
		}
	}
	_ = flush()
}

// streamUpstreamAsOpenAIChunks 将任意上游协议（OpenAI Chat / Anthropic / Responses）的 SSE 流统一转为标准 OpenAI Chat SSE data JSON 流。
func streamUpstreamAsOpenAIChunks(sess *maasStreamSession, requestedModel string, emit func(oaiChunkJSON []byte) bool) *protocol.UpstreamError {
	var streamErr *protocol.UpstreamError
	switch sess.upstreamProto {
	case protocol.ProtocolAnthropic:
		conv := translator.NewAnthropicSSEToOpenAIConverter(requestedModel)
		scanSSEEvents(sess.body, func(ev string, data []byte) bool {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return true
			}
			chunks, uerr := conv.ProcessEvent(ev, trimmed)
			if uerr != nil {
				streamErr = uerr
				return false
			}
			for _, c := range chunks {
				if !emit(c) {
					return false
				}
			}
			return true
		})
	case protocol.ProtocolOpenAIResponses:
		conv := translator.NewResponsesSSEToOpenAIConverter(requestedModel)
		scanSSEEvents(sess.body, func(ev string, data []byte) bool {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return true
			}
			chunks, uerr := conv.ProcessEvent(ev, trimmed)
			if uerr != nil {
				streamErr = uerr
				return false
			}
			for _, c := range chunks {
				if !emit(c) {
					return false
				}
			}
			return true
		})
	default:
		scanSSEEvents(sess.body, func(_ string, data []byte) bool {
			trimmed := bytes.TrimSpace(data)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
				return true
			}
			var check map[string]any
			if json.Unmarshal(trimmed, &check) == nil && check["error"] != nil {
				streamErr = protocol.ClassifyFailure(502, string(trimmed), "")
				return false
			}
			return emit(trimmed)
		})
	}
	return streamErr
}

// aggregateOpenAIChunks 将标准 OpenAI Chat SSE 帧序列聚合为完整非流式 OpenAI Chat Completion JSON。
func aggregateOpenAIChunks(sess *maasStreamSession, requestedModel string) ([]byte, *protocol.UpstreamError) {
	var (
		id         string
		model      string
		created    int64
		content    strings.Builder
		reasoning  strings.Builder
		finish     = "stop"
		tools      []map[string]any
		usage      map[string]any
		chunkCount int
	)

	streamErr := streamUpstreamAsOpenAIChunks(sess, requestedModel, func(data []byte) bool {
		var ch struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Created int64  `json:"created"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal(data, &ch); err != nil {
			return true
		}
		chunkCount++
		if id == "" && ch.ID != "" {
			id = ch.ID
		}
		if model == "" && ch.Model != "" {
			model = ch.Model
		}
		if created == 0 && ch.Created > 0 {
			created = ch.Created
		}
		if len(ch.Choices) > 0 {
			c0 := ch.Choices[0]
			if c0.Delta.Content != "" {
				content.WriteString(c0.Delta.Content)
			}
			r := c0.Delta.ReasoningContent
			if r == "" {
				r = c0.Delta.Reasoning
			}
			if r != "" {
				reasoning.WriteString(r)
			}
			if c0.FinishReason != "" {
				finish = c0.FinishReason
			}
			for _, tc := range c0.Delta.ToolCalls {
				tools = mergeToolCallDelta(tools, tc.Index, tc.ID, tc.Type, tc.Function.Name, tc.Function.Arguments)
			}
		}
		if ch.Usage != nil {
			usage = ch.Usage
		}
		return true
	})

	if streamErr != nil {
		return nil, streamErr
	}
	if chunkCount == 0 {
		return nil, &protocol.UpstreamError{
			StatusCode: http.StatusBadGateway,
			Kind:       protocol.ErrorKindUpstream,
			Message:    "上游未返回任何有效流式数据",
		}
	}
	if id == "" {
		id = "chatcmpl-" + protocol.HexID()
	}
	if model == "" {
		model = requestedModel
	}
	if created == 0 {
		created = time.Now().Unix()
	}

	msg := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(tools) > 0 {
		cleanTools := make([]map[string]any, 0, len(tools))
		for _, tc := range tools {
			cleanTools = append(cleanTools, map[string]any{
				"id":       tc["id"],
				"type":     "function",
				"function": tc["function"],
			})
		}
		msg["tool_calls"] = cleanTools
		if finish == "stop" {
			finish = "tool_calls"
		}
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]any{
			{"index": 0, "message": msg, "finish_reason": finish},
		},
	}
	if usage != nil {
		out["usage"] = usage
	}
	b, _ := json.Marshal(out)
	return b, nil
}

func mergeToolCallDelta(list []map[string]any, index int, id, typ, name, args string) []map[string]any {
	for _, tc := range list {
		if idx, _ := tc["index"].(int); idx == index {
			if id != "" && tc["id"] == "" {
				tc["id"] = id
			}
			fn := tc["function"].(map[string]any)
			if name != "" && fn["name"] == "" {
				fn["name"] = name
			}
			if args != "" {
				fn["arguments"] = fn["arguments"].(string) + args
			}
			return list
		}
	}
	if id == "" {
		id = "call_" + protocol.RandomHex(12)
	}
	if typ == "" {
		typ = "function"
	}
	return append(list, map[string]any{
		"index": index,
		"id":    id,
		"type":  typ,
		"function": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
}

// relayRawSSE 在客户端协议与上游模型原生协议一致时直接无损转发原生 SSE 流。
func relayRawSSE(w http.ResponseWriter, src io.Reader) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	buf := make([]byte, 16*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
}

// jsonHeartbeat 在非流式长生成期间每 15 秒发送一个前导空格防止代理或客户端超时。
type jsonHeartbeat struct {
	w       http.ResponseWriter
	flusher http.Flusher
	mu      sync.Mutex
	done    chan struct{}
	once    sync.Once
}

func startJSONHeartbeat(w http.ResponseWriter) *jsonHeartbeat {
	hb := &jsonHeartbeat{w: w, done: make(chan struct{})}
	hb.flusher, _ = w.(http.Flusher)
	if hb.flusher == nil {
		return hb
	}
	go func() {
		ticker := time.NewTicker(nonStreamHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hb.done:
				return
			case <-ticker.C:
				hb.mu.Lock()
				_, err := hb.w.Write([]byte(" "))
				if err == nil {
					hb.flusher.Flush()
				}
				hb.mu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()
	return hb
}

func (hb *jsonHeartbeat) Stop()                 { hb.once.Do(func() { close(hb.done) }) }
func (hb *jsonHeartbeat) Write(p []byte) (int, error) {
	hb.mu.Lock()
	defer hb.mu.Unlock()
	return hb.w.Write(p)
}
