package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"qwenwork2api/internal/protocol"
	"qwenwork2api/internal/translator"
)

// handleV1Models 返回已同步的双区（CN / Global）动态模型列表与自定义别名（按 prefix_mode 暴露，无活跃账号区域绝不暴露假模型）。
func (s *Server) handleV1Models(w http.ResponseWriter, r *http.Request) {
	models := s.pool.Models()
	if len(models) == 0 && len(s.pool.AllAccounts()) > 0 {
		models, _ = s.pool.SyncModels(r.Context())
	}
	cfg := s.cfgMgr.Get()
	disabled := make(map[string]bool, len(cfg.Routing.DisabledModels))
	for _, d := range cfg.Routing.DisabledModels {
		disabled[strings.ToLower(strings.TrimSpace(d))] = true
	}

	prefixMode := cfg.Routing.PrefixMode
	if prefixMode == "" {
		prefixMode = "both"
	}

	now := time.Now().Unix()
	items := make([]map[string]any, 0, len(models)*2+len(cfg.Routing.Aliases))
	seen := make(map[string]bool)

	addModel := func(id string, m protocol.ModelInfo, ownedBy string) {
		if id == "" || seen[id] || disabled[strings.ToLower(id)] || disabled[strings.ToLower(m.Key)] {
			return
		}
		seen[id] = true
		entry := map[string]any{
			"id":             id,
			"object":         "model",
			"created":        now,
			"owned_by":       ownedBy,
			"site_id":        string(m.SiteID),
			"display_name":   m.Name,
			"format":         string(m.Format),
			"context_length": m.Context,
			"multimodal":     resolveEffectiveVision(cfg.Routing.ModelVision, m),
			"reasoning":      m.Thinks,
			"price_factor":   m.Rate,
		}
		if m.Thinks {
			entry["reasoning_efforts"] = m.Efforts
			entry["can_disable_thinking"] = m.AllowsDisableThinking()
			effDefault := lookupModelEffortOverride(cfg.Routing.ModelEfforts, m)
			if effDefault == "" {
				effDefault = m.DefaultEffort
			}
			entry["default_reasoning_effort"] = m.SanitizeEffort(effDefault)
			entry["upstream_default_reasoning_effort"] = m.DefaultEffort
		}
		if m.PromoActive && m.PromoBadge != "" {
			entry["promo_badge"] = m.PromoBadge
		}
		items = append(items, entry)
	}

	for _, m := range models {
		owner := protocol.SiteOf(m.SiteID).Provider
		if prefixMode == "both" || prefixMode == "bare" {
			addModel(m.Key, m, owner)
		}
		if prefixMode == "both" || prefixMode == "prefixed" {
			addModel(string(m.SiteID)+"/"+m.Key, m, owner)
		}
	}

	aliasKeys := make([]string, 0, len(cfg.Routing.Aliases))
	for k := range cfg.Routing.Aliases {
		aliasKeys = append(aliasKeys, k)
	}
	sort.Strings(aliasKeys)
	for _, alias := range aliasKeys {
		a := strings.TrimSpace(alias)
		if a == "" || seen[a] || disabled[strings.ToLower(a)] {
			continue
		}
		seen[a] = true
		items = append(items, map[string]any{
			"id":       a,
			"object":   "model",
			"created":  now,
			"owned_by": "qwenwork-alias",
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   items,
	})
}

// handleV1ChatCompletions 处理 OpenAI /v1/chat/completions。
func (s *Server) handleV1ChatCompletions(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "读取请求体失败")
		return
	}
	var reqMap map[string]any
	if err := json.Unmarshal(raw, &reqMap); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "请求体不是合法 JSON")
		return
	}
	requestedModel, _ := reqMap["model"].(string)
	stream, _ := reqMap["stream"].(bool)
	stickyKey := DeriveStickySessionKey(requestedModel, raw, raw)

	if stream {
		sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolOpenAIChat, raw, raw, stickyKey)
		if err != nil {
			writeUpstreamOpenAIError(w, err)
			return
		}
		defer sess.Close()
		if sess.upstreamProto == protocol.ProtocolOpenAIChat {
			relayRawSSE(w, sess.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)
		if uerr := streamUpstreamAsOpenAIChunks(sess, requestedModel, func(chunkJSON []byte) bool {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunkJSON)
			if flusher != nil {
				flusher.Flush()
			}
			return true
		}); uerr != nil {
			errJSON, _ := json.Marshal(map[string]any{"error": map[string]any{"message": protocol.RedactError(uerr.Message), "type": "upstream_error", "code": uerr.StatusCode}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", errJSON)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hb := startJSONHeartbeat(w)
	sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolOpenAIChat, raw, raw, stickyKey)
	if err != nil {
		hb.Stop()
		writeUpstreamOpenAIErrorWithWriter(w, hb, err)
		return
	}
	defer sess.Close()
	payload, uerr := aggregateOpenAIChunks(sess, requestedModel)
	hb.Stop()
	if uerr != nil {
		writeUpstreamOpenAIErrorWithWriter(w, hb, uerr)
		return
	}
	_, _ = hb.Write(payload)
}

// handleV1Responses 处理 OpenAI /v1/responses。
func (s *Server) handleV1Responses(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "读取请求体失败")
		return
	}
	chatBody, requestedModel, stream, err := translator.ResponsesToOpenAIRequest(raw)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	stickyKey := DeriveStickySessionKey(requestedModel, raw, chatBody)

	if stream {
		sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolOpenAIResponses, raw, chatBody, stickyKey)
		if err != nil {
			writeUpstreamOpenAIError(w, err)
			return
		}
		defer sess.Close()
		if sess.upstreamProto == protocol.ProtocolOpenAIResponses {
			relayRawSSE(w, sess.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)

		conv := translator.NewResponsesStreamConverter(requestedModel)
		_ = streamUpstreamAsOpenAIChunks(sess, requestedModel, func(chunkJSON []byte) bool {
			for _, frame := range conv.ProcessSSEData(chunkJSON) {
				_, _ = w.Write(frame)
			}
			if flusher != nil {
				flusher.Flush()
			}
			return true
		})
		for _, frame := range conv.Finish() {
			_, _ = w.Write(frame)
		}
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hb := startJSONHeartbeat(w)
	sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolOpenAIResponses, raw, chatBody, stickyKey)
	if err != nil {
		hb.Stop()
		writeUpstreamOpenAIErrorWithWriter(w, hb, err)
		return
	}
	defer sess.Close()
	oaiPayload, uerr := aggregateOpenAIChunks(sess, requestedModel)
	hb.Stop()
	if uerr != nil {
		writeUpstreamOpenAIErrorWithWriter(w, hb, uerr)
		return
	}
	respPayload, errConv := translator.OpenAIToResponsesResponse(oaiPayload, requestedModel)
	if errConv != nil {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", errConv.Error())
		return
	}
	_, _ = hb.Write(respPayload)
}

// handleV1Messages 处理 Anthropic /v1/messages。
func (s *Server) handleV1Messages(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 20<<20))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "读取请求体失败")
		return
	}
	chatBody, requestedModel, stream, err := translator.AnthropicToOpenAIRequest(raw)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	stickyKey := DeriveStickySessionKey(requestedModel, raw, chatBody)

	if stream {
		sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolAnthropic, raw, chatBody, stickyKey)
		if err != nil {
			writeUpstreamAnthropicError(w, err)
			return
		}
		defer sess.Close()
		if sess.upstreamProto == protocol.ProtocolAnthropic {
			relayRawSSE(w, sess.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, _ := w.(http.Flusher)

		conv := translator.NewAnthropicStreamConverter(requestedModel)
		_ = streamUpstreamAsOpenAIChunks(sess, requestedModel, func(chunkJSON []byte) bool {
			for _, frame := range conv.ProcessSSEData(chunkJSON) {
				_, _ = w.Write(frame)
			}
			if flusher != nil {
				flusher.Flush()
			}
			return true
		})
		for _, frame := range conv.Finish() {
			_, _ = w.Write(frame)
		}
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hb := startJSONHeartbeat(w)
	sess, err := s.executeMaasStream(r.Context(), requestedModel, protocol.ProtocolAnthropic, raw, chatBody, stickyKey)
	if err != nil {
		hb.Stop()
		writeUpstreamAnthropicErrorWithWriter(w, hb, err)
		return
	}
	defer sess.Close()
	oaiPayload, uerr := aggregateOpenAIChunks(sess, requestedModel)
	hb.Stop()
	if uerr != nil {
		writeUpstreamAnthropicErrorWithWriter(w, hb, uerr)
		return
	}
	anthPayload, errConv := translator.OpenAIToAnthropicResponse(oaiPayload, requestedModel)
	if errConv != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", errConv.Error())
		return
	}
	_, _ = hb.Write(anthPayload)
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": protocol.RedactError(msg),
			"type":    errType,
			"code":    status,
		},
	})
}

func writeUpstreamOpenAIError(w http.ResponseWriter, err error) {
	status, msg := extractStatusAndMessage(err)
	writeOpenAIError(w, status, "upstream_error", msg)
}

func writeUpstreamOpenAIErrorWithWriter(w http.ResponseWriter, dst io.Writer, err error) {
	status, msg := extractStatusAndMessage(err)
	b, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": protocol.RedactError(msg),
			"type":    "upstream_error",
			"code":    status,
		},
	})
	w.WriteHeader(status)
	_, _ = dst.Write(b)
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": protocol.RedactError(msg),
		},
	})
}

func writeUpstreamAnthropicError(w http.ResponseWriter, err error) {
	status, msg := extractStatusAndMessage(err)
	writeAnthropicError(w, status, "api_error", msg)
}

func writeUpstreamAnthropicErrorWithWriter(w http.ResponseWriter, dst io.Writer, err error) {
	status, msg := extractStatusAndMessage(err)
	b, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "api_error",
			"message": protocol.RedactError(msg),
		},
	})
	w.WriteHeader(status)
	_, _ = dst.Write(b)
}

func extractStatusAndMessage(err error) (int, string) {
	var uerr *protocol.UpstreamError
	if errors.As(err, &uerr) && uerr != nil {
		status := uerr.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		return status, uerr.Message
	}
	return http.StatusBadGateway, err.Error()
}
