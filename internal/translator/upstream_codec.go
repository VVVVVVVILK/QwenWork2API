package translator

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"qwenwork2api/internal/protocol"
)

// PrepareNativeUpstreamRequest 在客户端协议与模型原生协议一致时执行高保真直通预处理：
// 替换 model 为上游真实模型 key、强制 stream=true、安全注入模型的 model_params，并按四层优先级精准注入思考档位。
func PrepareNativeUpstreamRequest(raw []byte, model protocol.ModelInfo, proto protocol.APIProtocol, resolvedEffort string) ([]byte, error) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	protected := map[string]bool{
		"model": true, "messages": true, "system": true, "tools": true,
		"stream": true, "stream_options": true, "max_tokens": true,
		"instructions": true, "input": true, "max_output_tokens": true,
		"thinking": true, "output_config": true, "reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			if _, exists := body[k]; !exists {
				body[k] = v
			}
		}
	}
	body["model"] = model.Key
	body["stream"] = true
	eff := model.SanitizeEffort(resolvedEffort)

	switch proto {
	case protocol.ProtocolOpenAIChat:
		if opts, ok := body["stream_options"].(map[string]any); ok {
			if _, has := opts["include_usage"]; !has {
				opts["include_usage"] = true
			}
		} else {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		if model.Thinks && eff != "" {
			body["reasoning_effort"] = eff
		}
	case protocol.ProtocolAnthropic:
		if _, ok := body["max_tokens"]; !ok {
			maxOut := model.MaxOutputTokens
			if maxOut <= 0 {
				maxOut = protocol.DefaultMaxOutputTokens
			}
			body["max_tokens"] = maxOut
		}
		if model.Thinks {
			applyAnthropicThinkingAndEffort(body, eff, true)
		}
	case protocol.ProtocolOpenAIResponses:
		if model.Thinks {
			applyResponsesReasoningEffort(body, eff)
		}
	}
	return json.Marshal(body)
}

func applyAnthropicThinkingAndEffort(body map[string]any, eff string, preserveExistingThinking bool) {
	if eff == "none" {
		body["thinking"] = map[string]any{"type": "disabled"}
		if oc, ok := body["output_config"].(map[string]any); ok {
			delete(oc, "effort")
			if len(oc) == 0 {
				delete(body, "output_config")
			}
		}
		return
	}
	hasValidThinking := false
	if preserveExistingThinking {
		if existing, ok := body["thinking"].(map[string]any); ok {
			typ := strings.ToLower(strField(existing["type"]))
			if typ != "" && typ != "disabled" {
				hasValidThinking = true
			}
		}
	}
	if !hasValidThinking {
		body["thinking"] = map[string]any{"type": "adaptive"}
	}
	if eff != "" {
		oc, ok := body["output_config"].(map[string]any)
		if !ok || oc == nil {
			oc = map[string]any{}
		}
		oc["effort"] = eff
		body["output_config"] = oc
	}
}

func applyResponsesReasoningEffort(body map[string]any, eff string) {
	if eff == "none" {
		delete(body, "reasoning")
		return
	}
	if eff == "" {
		return
	}
	rObj, ok := body["reasoning"].(map[string]any)
	if !ok || rObj == nil {
		rObj = map[string]any{}
	}
	rObj["effort"] = eff
	if strField(rObj["summary"]) == "" {
		rObj["summary"] = "auto"
	}
	body["reasoning"] = rObj
}

// OpenAIToAnthropicUpstreamRequest 将标准 OpenAI Chat 请求转换为上游 MaaS Anthropic /v1/messages 请求，
// 支持 ephemeral prompt cache 断点、多模态 base64 图片、工具调用与 adaptive/disabled thinking。
func OpenAIToAnthropicUpstreamRequest(chatBody []byte, model protocol.ModelInfo, resolvedEffort string) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(chatBody, &req); err != nil {
		return nil, err
	}

	out := map[string]any{}
	protected := map[string]bool{
		"model": true, "messages": true, "system": true, "tools": true,
		"stream": true, "max_tokens": true, "thinking": true, "output_config": true,
		"reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			out[k] = v
		}
	}

	var sysBlocks []map[string]any
	var anthMsgs []map[string]any

	pushRole := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if len(anthMsgs) > 0 && anthMsgs[len(anthMsgs)-1]["role"] == role {
			prev := anthMsgs[len(anthMsgs)-1]["content"].([]map[string]any)
			anthMsgs[len(anthMsgs)-1]["content"] = append(prev, blocks...)
			return
		}
		anthMsgs = append(anthMsgs, map[string]any{"role": role, "content": blocks})
	}

	if rawMsgs, ok := req["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(strField(m["role"])))
			switch role {
			case "system", "developer":
				if txt := extractOpenAIContentText(m["content"]); txt != "" {
					sysBlocks = append(sysBlocks, map[string]any{"type": "text", "text": txt})
				}
			case "user":
				pushRole("user", convertOpenAIContentToAnthropicBlocks(m["content"]))
			case "assistant":
				var blocks []map[string]any
				if txt := extractOpenAIContentText(m["content"]); txt != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": txt})
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tcRaw := range tcs {
						tc, ok := tcRaw.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]any)
						id := strField(tc["id"])
						if id == "" {
							id = "toolu_" + protocol.RandomHex(12)
						}
						var inputObj any = map[string]any{}
						if args := strField(fn["arguments"]); args != "" {
							var parsed map[string]any
							if json.Unmarshal([]byte(args), &parsed) == nil && parsed != nil {
								inputObj = parsed
							}
						}
						blocks = append(blocks, map[string]any{
							"type":  "tool_use",
							"id":    id,
							"name":  strField(fn["name"]),
							"input": inputObj,
						})
					}
				}
				pushRole("assistant", blocks)
			case "tool":
				callID := strField(m["tool_call_id"])
				blocks := convertOpenAIContentToAnthropicBlocks(m["content"])
				var content any = extractOpenAIContentText(m["content"])
				hasImg := false
				for _, b := range blocks {
					if b["type"] == "image" {
						hasImg = true
						break
					}
				}
				if hasImg {
					content = blocks
				}
				pushRole("user", []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": callID,
						"content":     content,
					},
				})
			}
		}
	}

	// 放置原生 ephemeral prompt cache 断点
	if len(sysBlocks) > 0 {
		sysBlocks[len(sysBlocks)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
		out["system"] = sysBlocks
	}
	for i := len(anthMsgs) - 1; i >= 0; i-- {
		if anthMsgs[i]["role"] == "user" {
			blks := anthMsgs[i]["content"].([]map[string]any)
			if len(blks) > 0 && blks[len(blks)-1]["type"] != "tool_use" {
				blks[len(blks)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
			}
			break
		}
	}

	out["model"] = model.Key
	out["messages"] = anthMsgs
	out["stream"] = true

	maxTok := intField(req["max_completion_tokens"])
	if maxTok <= 0 {
		maxTok = intField(req["max_tokens"])
	}
	if maxTok <= 0 {
		maxTok = model.MaxOutputTokens
	}
	if maxTok <= 0 {
		maxTok = protocol.DefaultMaxOutputTokens
	}
	out["max_tokens"] = maxTok

	if v, ok := req["temperature"]; ok && v != nil {
		out["temperature"] = v
	}
	if v, ok := req["stop"]; ok && v != nil {
		switch s := v.(type) {
		case string:
			if s != "" {
				out["stop_sequences"] = []string{s}
			}
		case []any:
			if len(s) > 0 {
				out["stop_sequences"] = s
			}
		}
	}

	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		anthTools := make([]map[string]any, 0, len(rawTools))
		for _, item := range rawTools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := t["function"].(map[string]any)
			if !ok {
				continue
			}
			name := strField(fn["name"])
			if name == "" {
				continue
			}
			schema := fn["parameters"]
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			entry := map[string]any{
				"name":         name,
				"description":  strField(fn["description"]),
				"input_schema": schema,
			}
			anthTools = append(anthTools, entry)
		}
		if len(anthTools) > 0 {
			anthTools[len(anthTools)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
			out["tools"] = anthTools
		}
	}

	if model.Thinks {
		effort := protocol.NormalizeReasoningEffort(resolvedEffort)
		if effort == "" {
			effort = extractEffortFromChatReq(req)
		}
		effort = model.SanitizeEffort(effort)
		applyAnthropicThinkingAndEffort(out, effort, false)
	}

	return json.Marshal(out)
}

func convertOpenAIContentToAnthropicBlocks(raw any) []map[string]any {
	switch c := raw.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []map[string]any{{"type": "text", "text": c}}
	case []any:
		out := make([]map[string]any, 0, len(c))
		for _, item := range c {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strField(p["type"]) {
			case "text":
				if txt := strField(p["text"]); txt != "" {
					out = append(out, map[string]any{"type": "text", "text": txt})
				}
			case "image_url":
				var imgURL string
				switch iv := p["image_url"].(type) {
				case string:
					imgURL = strings.TrimSpace(iv)
				case map[string]any:
					imgURL = strField(iv["url"])
				}
				if mediaType, data, okData := parseDataImageURI(imgURL); okData {
					out = append(out, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mediaType,
							"data":       data,
						},
					})
				} else if imgURL != "" {
					out = append(out, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": imgURL},
					})
				}
			}
		}
		return out
	default:
		return nil
	}
}

// OpenAIToResponsesUpstreamRequest 将标准 OpenAI Chat 请求转换为上游 MaaS Responses /v1/responses 请求。
func OpenAIToResponsesUpstreamRequest(chatBody []byte, model protocol.ModelInfo, resolvedEffort string) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(chatBody, &req); err != nil {
		return nil, err
	}
	out := map[string]any{}
	protected := map[string]bool{
		"model": true, "instructions": true, "input": true,
		"tools": true, "stream": true, "max_output_tokens": true,
		"reasoning_effort": true,
	}
	for k, v := range model.ModelParams {
		if !protected[k] {
			out[k] = v
		}
	}

	var sysParts []string
	var inputItems []map[string]any

	if rawMsgs, ok := req["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(strField(m["role"])))
			switch role {
			case "system", "developer":
				if txt := extractOpenAIContentText(m["content"]); txt != "" {
					sysParts = append(sysParts, txt)
				}
			case "user":
				parts := convertOpenAIContentToResponsesParts(m["content"])
				if len(parts) > 0 {
					inputItems = append(inputItems, map[string]any{
						"type":    "message",
						"role":    "user",
						"content": parts,
					})
				}
			case "assistant":
				if txt := extractOpenAIContentText(m["content"]); txt != "" {
					inputItems = append(inputItems, map[string]any{
						"type":    "message",
						"role":    "assistant",
						"content": []map[string]any{{"type": "output_text", "text": txt}},
					})
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tcRaw := range tcs {
						tc, ok := tcRaw.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tc["function"].(map[string]any)
						callID := strField(tc["id"])
						if callID == "" {
							callID = "call_" + protocol.RandomHex(12)
						}
						args := strField(fn["arguments"])
						if args == "" {
							args = "{}"
						}
						inputItems = append(inputItems, map[string]any{
							"type":      "function_call",
							"call_id":   callID,
							"name":      strField(fn["name"]),
							"arguments": args,
						})
					}
				}
			case "tool":
				callID := strField(m["tool_call_id"])
				parts := convertOpenAIContentToResponsesParts(m["content"])
				var outputVal any = extractOpenAIContentText(m["content"])
				for _, p := range parts {
					if p["type"] == "input_image" {
						outputVal = parts
						break
					}
				}
				inputItems = append(inputItems, map[string]any{
					"type":    "function_call_output",
					"call_id": callID,
					"output":  outputVal,
				})
			}
		}
	}

	out["model"] = model.Key
	out["input"] = inputItems
	out["stream"] = true
	if len(sysParts) > 0 {
		out["instructions"] = strings.Join(sysParts, "\n\n")
	}
	if maxTok := intField(req["max_completion_tokens"]); maxTok > 0 {
		out["max_output_tokens"] = maxTok
	} else if maxTok := intField(req["max_tokens"]); maxTok > 0 {
		out["max_output_tokens"] = maxTok
	}
	if v, ok := req["temperature"]; ok && v != nil {
		out["temperature"] = v
	}
	if rawTools, ok := req["tools"].([]any); ok && len(rawTools) > 0 {
		rTools := make([]map[string]any, 0, len(rawTools))
		for _, item := range rawTools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := t["function"].(map[string]any)
			if !ok {
				continue
			}
			name := strField(fn["name"])
			if name == "" {
				continue
			}
			params := fn["parameters"]
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			rTools = append(rTools, map[string]any{
				"type":        "function",
				"name":        name,
				"description": strField(fn["description"]),
				"parameters":  params,
			})
		}
		if len(rTools) > 0 {
			out["tools"] = rTools
		}
	}
	if model.Thinks {
		effort := protocol.NormalizeReasoningEffort(resolvedEffort)
		if effort == "" {
			effort = extractEffortFromChatReq(req)
		}
		effort = model.SanitizeEffort(effort)
		applyResponsesReasoningEffort(out, effort)
	}
	return json.Marshal(out)
}

func convertOpenAIContentToResponsesParts(raw any) []map[string]any {
	switch c := raw.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []map[string]any{{"type": "input_text", "text": c}}
	case []any:
		out := make([]map[string]any, 0, len(c))
		for _, item := range c {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strField(p["type"]) {
			case "text":
				if txt := strField(p["text"]); txt != "" {
					out = append(out, map[string]any{"type": "input_text", "text": txt})
				}
			case "image_url":
				var imgURL string
				switch iv := p["image_url"].(type) {
				case string:
					imgURL = strings.TrimSpace(iv)
				case map[string]any:
					imgURL = strField(iv["url"])
				}
				if imgURL != "" {
					out = append(out, map[string]any{"type": "input_image", "image_url": imgURL})
				}
			}
		}
		return out
	default:
		return nil
	}
}

// AnthropicSSEToOpenAIConverter 将上游 Anthropic SSE 事件实时转换为标准 OpenAI Chat SSE data JSON。
type AnthropicSSEToOpenAIConverter struct {
	id           string
	created      int64
	model        string
	started      bool
	toolSlots    map[int]int
	nextToolSlot int
	sawToolUse   bool
	inTok        int64
	cacheRead    int64
	cacheWrite   int64
}

func NewAnthropicSSEToOpenAIConverter(model string) *AnthropicSSEToOpenAIConverter {
	return &AnthropicSSEToOpenAIConverter{
		id:        "chatcmpl-" + protocol.HexID(),
		created:   time.Now().Unix(),
		model:     model,
		toolSlots: make(map[int]int),
	}
}

func (c *AnthropicSSEToOpenAIConverter) ProcessEvent(eventName string, data []byte) ([][]byte, *protocol.UpstreamError) {
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, nil
	}
	typ := strField(parsed["type"])
	if typ == "" {
		typ = eventName
	}

	var out [][]byte
	ensureRole := func() {
		if !c.started {
			c.started = true
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"role": "assistant", "content": ""}, nil, nil))
		}
	}

	switch typ {
	case "error":
		return nil, protocol.ClassifyFailure(502, string(data), "")
	case "message_start":
		if msg, ok := parsed["message"].(map[string]any); ok {
			if u, okU := msg["usage"].(map[string]any); okU {
				c.inTok = int64(intField(u["input_tokens"]))
				c.cacheRead = int64(intField(u["cache_read_input_tokens"]))
				c.cacheWrite = int64(intField(u["cache_creation_input_tokens"]))
			}
		}
		ensureRole()
	case "content_block_start":
		blk, _ := parsed["content_block"].(map[string]any)
		if blk != nil && strField(blk["type"]) == "tool_use" {
			ensureRole()
			idx := intField(parsed["index"])
			slot := c.nextToolSlot
			c.nextToolSlot++
			c.toolSlots[idx] = slot
			c.sawToolUse = true
			callID := strField(blk["id"])
			if callID == "" {
				callID = "call_" + protocol.RandomHex(12)
			}
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{
				"tool_calls": []map[string]any{
					{
						"index": slot,
						"id":    callID,
						"type":  "function",
						"function": map[string]any{
							"name":      strField(blk["name"]),
							"arguments": "",
						},
					},
				},
			}, nil, nil))
		}
	case "content_block_delta":
		delta, _ := parsed["delta"].(map[string]any)
		if delta == nil {
			return out, nil
		}
		ensureRole()
		switch strField(delta["type"]) {
		case "thinking_delta":
			if t, _ := delta["thinking"].(string); t != "" {
				out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"reasoning_content": t}, nil, nil))
			}
		case "text_delta":
			if t, _ := delta["text"].(string); t != "" {
				out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"content": t}, nil, nil))
			}
		case "input_json_delta":
			idx := intField(parsed["index"])
			if slot, ok := c.toolSlots[idx]; ok {
				if pj, _ := delta["partial_json"].(string); pj != "" {
					out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{
						"tool_calls": []map[string]any{
							{"index": slot, "function": map[string]any{"arguments": pj}},
						},
					}, nil, nil))
				}
			}
		}
	case "message_delta":
		ensureRole()
		var usageMap map[string]any
		if u, ok := parsed["usage"].(map[string]any); ok {
			inTok := int64(intField(u["input_tokens"]))
			if inTok == 0 {
				inTok = c.inTok
			}
			outTok := int64(intField(u["output_tokens"]))
			cacheRead := int64(intField(u["cache_read_input_tokens"]))
			if cacheRead == 0 {
				cacheRead = c.cacheRead
			}
			promptTotal := inTok + cacheRead + c.cacheWrite
			usageMap = map[string]any{
				"prompt_tokens":     promptTotal,
				"completion_tokens": outTok,
				"total_tokens":      promptTotal + outTok,
			}
			if cacheRead > 0 {
				usageMap["prompt_tokens_details"] = map[string]any{"cached_tokens": cacheRead}
			}
		}
		fr := "stop"
		if delta, ok := parsed["delta"].(map[string]any); ok {
			switch strField(delta["stop_reason"]) {
			case "tool_use":
				fr = "tool_calls"
			case "max_tokens":
				fr = "length"
			default:
				if c.sawToolUse {
					fr = "tool_calls"
				}
			}
		}
		out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{}, fr, usageMap))
	}
	return out, nil
}

// ResponsesSSEToOpenAIConverter 将上游 OpenAI Responses SSE 实时转换为标准 OpenAI Chat SSE data JSON。
type ResponsesSSEToOpenAIConverter struct {
	id         string
	created    int64
	model      string
	started    bool
	slotByOut  map[int]int
	slotByItem map[string]int
	nextSlot   int
	sawTools   bool
}

func NewResponsesSSEToOpenAIConverter(model string) *ResponsesSSEToOpenAIConverter {
	return &ResponsesSSEToOpenAIConverter{
		id:         "chatcmpl-" + protocol.HexID(),
		created:    time.Now().Unix(),
		model:      model,
		slotByOut:  make(map[int]int),
		slotByItem: make(map[string]int),
	}
}

func (c *ResponsesSSEToOpenAIConverter) ProcessEvent(eventName string, data []byte) ([][]byte, *protocol.UpstreamError) {
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, nil
	}
	typ := strField(parsed["type"])
	if typ == "" {
		typ = eventName
	}

	var out [][]byte
	ensureRole := func() {
		if !c.started {
			c.started = true
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"role": "assistant", "content": ""}, nil, nil))
		}
	}

	switch typ {
	case "error", "response.failed":
		return nil, protocol.ClassifyFailure(502, string(data), "")
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if d, _ := parsed["delta"].(string); d != "" {
			ensureRole()
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"reasoning_content": d}, nil, nil))
		}
	case "response.output_text.delta":
		if d, _ := parsed["delta"].(string); d != "" {
			ensureRole()
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{"content": d}, nil, nil))
		}
	case "response.output_item.added":
		item, _ := parsed["item"].(map[string]any)
		if item != nil && strField(item["type"]) == "function_call" {
			ensureRole()
			c.sawTools = true
			slot := c.nextSlot
			c.nextSlot++
			c.slotByOut[intField(parsed["output_index"])] = slot
			itemID := strField(item["id"])
			if itemID != "" {
				c.slotByItem[itemID] = slot
			}
			callID := strField(item["call_id"])
			if callID == "" {
				callID = itemID
			}
			if callID == "" {
				callID = "call_" + protocol.RandomHex(12)
			}
			out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{
				"tool_calls": []map[string]any{
					{
						"index": slot,
						"id":    callID,
						"type":  "function",
						"function": map[string]any{
							"name":      strField(item["name"]),
							"arguments": "",
						},
					},
				},
			}, nil, nil))
		}
	case "response.function_call_arguments.delta":
		if d, _ := parsed["delta"].(string); d != "" {
			ensureRole()
			slot, ok := c.slotByItem[strField(parsed["item_id"])]
			if !ok {
				slot, ok = c.slotByOut[intField(parsed["output_index"])]
			}
			if ok {
				out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{
					"tool_calls": []map[string]any{
						{"index": slot, "function": map[string]any{"arguments": d}},
					},
				}, nil, nil))
			}
		}
	case "response.completed", "response.incomplete":
		ensureRole()
		var usageMap map[string]any
		fr := "stop"
		if c.sawTools {
			fr = "tool_calls"
		}
		if respObj, ok := parsed["response"].(map[string]any); ok {
			if inc, okI := respObj["incomplete_details"].(map[string]any); okI && strField(inc["reason"]) == "max_output_tokens" {
				fr = "length"
			}
			if u, okU := respObj["usage"].(map[string]any); okU {
				inTok := int64(intField(u["input_tokens"]))
				outTok := int64(intField(u["output_tokens"]))
				totTok := int64(intField(u["total_tokens"]))
				if totTok == 0 {
					totTok = inTok + outTok
				}
				usageMap = map[string]any{
					"prompt_tokens":     inTok,
					"completion_tokens": outTok,
					"total_tokens":      totTok,
				}
				if det, okD := u["input_tokens_details"].(map[string]any); okD {
					if cached := intField(det["cached_tokens"]); cached > 0 {
						usageMap["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
					}
				}
			}
		}
		out = append(out, oaiChunk(c.id, c.created, c.model, map[string]any{}, fr, usageMap))
	}
	return out, nil
}

func oaiChunk(id string, created int64, model string, delta map[string]any, finishReason any, usage map[string]any) []byte {
	obj := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finishReason}},
	}
	if usage != nil {
		obj["usage"] = usage
	}
	b, _ := json.Marshal(obj)
	return b
}

func extractEffortFromChatReq(req map[string]any) string {
	if s := strings.ToLower(strField(req["reasoning_effort"])); s != "" {
		return s
	}
	if r, ok := req["reasoning"].(map[string]any); ok {
		if s := strings.ToLower(strField(r["effort"])); s != "" {
			return s
		}
	}
	if t, ok := req["thinking"].(map[string]any); ok {
		typ := strings.ToLower(strField(t["type"]))
		if typ == "disabled" {
			return "none"
		}
		if typ == "enabled" {
			return "high"
		}
	}
	return ""
}

func parseDataImageURI(uri string) (mediaType, base64Data string, ok bool) {
	if !strings.HasPrefix(uri, "data:") {
		return "", "", false
	}
	comma := strings.Index(uri, ",")
	if comma <= 5 {
		return "", "", false
	}
	meta := uri[5:comma]
	if !strings.Contains(meta, ";base64") {
		return "", "", false
	}
	mt := strings.TrimSpace(strings.Split(meta, ";")[0])
	if mt == "" {
		mt = "image/png"
	}
	return mt, strings.TrimSpace(uri[comma+1:]), true
}

func strField(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func intField(v any) int {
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

// FormatOpenAISSEFrame 包装单条 OpenAI SSE data 帧。
func FormatOpenAISSEFrame(chunkJSON []byte) []byte {
	return []byte(fmt.Sprintf("data: %s\n\n", string(chunkJSON)))
}
