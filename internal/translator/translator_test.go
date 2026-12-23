package translator

import (
	"encoding/json"
	"strings"
	"testing"

	"qwenwork2api/internal/protocol"
)

func TestResponsesRoundTripAndStreaming(t *testing.T) {
	rawReq := []byte(`{
		"model": "qwen-work-pro",
		"instructions": "be helpful",
		"stream": true,
		"input": [
			{"role": "user", "content": [{"type":"input_text","text":"hi"}]},
			{"type": "function_call", "call_id": "call_1", "name": "weather", "arguments": "{\"city\":\"hz\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "sunny"}
		],
		"tools": [{"type":"function","name":"weather","description":"get weather","parameters":{"type":"object"}}]
	}`)
	oaiReq, model, stream, err := ResponsesToOpenAIRequest(rawReq)
	if err != nil || model != "qwen-work-pro" || !stream {
		t.Fatalf("ResponsesToOpenAIRequest failed: model=%s stream=%v err=%v", model, stream, err)
	}
	if !strings.Contains(string(oaiReq), `"tool_call_id":"call_1"`) || !strings.Contains(string(oaiReq), `"role":"system"`) {
		t.Fatalf("unexpected converted openai request: %s", string(oaiReq))
	}

	oaiResp := []byte(`{
		"id":"chatcmpl-1",
		"model":"qwen-work-pro",
		"choices":[{
			"finish_reason":"tool_calls",
			"message":{
				"role":"assistant",
				"content":"checking",
				"reasoning_content":"need weather",
				"tool_calls":[{"id":"call_2","type":"function","function":{"name":"weather","arguments":"{\"city\":\"sh\"}"}}]
			}
		}],
		"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}
	}`)
	respOut, err := OpenAIToResponsesResponse(oaiResp, "qwen-work-pro")
	if err != nil {
		t.Fatalf("OpenAIToResponsesResponse: %v", err)
	}
	var parsed map[string]any
	_ = json.Unmarshal(respOut, &parsed)
	if parsed["object"] != "response" || parsed["output_text"] != "checking" {
		t.Fatalf("unexpected responses object: %s", string(respOut))
	}

	conv := NewResponsesStreamConverter("qwen-work-pro")
	var all strings.Builder
	for _, chunk := range []string{
		`{"id":"c1","model":"qwen-work-pro","choices":[{"delta":{"reasoning_content":"step1"}}]}`,
		`{"id":"c1","model":"qwen-work-pro","choices":[{"delta":{"content":"hello "}}]}`,
		`{"id":"c1","model":"qwen-work-pro","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_9","function":{"name":"fn","arguments":"{\"a\":1}"}}]}}]}`,
		`{"id":"c1","model":"qwen-work-pro","choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`,
		`[DONE]`,
	} {
		for _, f := range conv.ProcessSSEData([]byte(chunk)) {
			all.Write(f)
		}
	}
	outSSE := all.String()
	for _, want := range []string{"response.created", "response.reasoning_summary_text.delta", "response.output_text.delta", "response.function_call_arguments.delta", "response.completed"} {
		if !strings.Contains(outSSE, want) {
			t.Fatalf("missing SSE event %s in:\n%s", want, outSSE)
		}
	}
}

func TestAnthropicRoundTripAndStreaming(t *testing.T) {
	rawReq := []byte(`{
		"model": "qwen-work-pro",
		"max_tokens": 1024,
		"stream": true,
		"system": [{"type":"text","text":"sys prompt"}],
		"thinking": {"type":"enabled","budget_tokens":4096},
		"messages": [
			{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"read","input":{"path":"README.md"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}
		],
		"tools": [{"name":"read","description":"read file","input_schema":{"type":"object"}}],
		"tool_choice": {"type":"any"}
	}`)
	oaiReq, model, stream, err := AnthropicToOpenAIRequest(rawReq)
	if err != nil || model != "qwen-work-pro" || !stream {
		t.Fatalf("AnthropicToOpenAIRequest failed: model=%s stream=%v err=%v", model, stream, err)
	}
	sReq := string(oaiReq)
	if !strings.Contains(sReq, `"tool_choice":"required"`) || !strings.Contains(sReq, `data:image/png;base64,AAAA`) || !strings.Contains(sReq, `"tool_call_id":"toolu_1"`) {
		t.Fatalf("unexpected converted openai request: %s", sReq)
	}

	oaiResp := []byte(`{
		"id":"chatcmpl-2",
		"model":"qwen-work-pro",
		"choices":[{
			"finish_reason":"tool_calls",
			"message":{
				"role":"assistant",
				"content":"done",
				"reasoning_content":"thought",
				"tool_calls":[{"id":"toolu_2","type":"function","function":{"name":"read","arguments":"{\"path\":\"x\"}"}}]
			}
		}],
		"usage":{"prompt_tokens":12,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":4}}
	}`)
	anthOut, err := OpenAIToAnthropicResponse(oaiResp, "qwen-work-pro")
	if err != nil {
		t.Fatalf("OpenAIToAnthropicResponse: %v", err)
	}
	if !strings.Contains(string(anthOut), `"stop_reason":"tool_use"`) || !strings.Contains(string(anthOut), `"cache_read_input_tokens":4`) {
		t.Fatalf("unexpected anthropic response: %s", string(anthOut))
	}

	conv := NewAnthropicStreamConverter("qwen-work-pro")
	var all strings.Builder
	for _, chunk := range []string{
		`{"id":"c2","model":"qwen-work-pro","choices":[{"delta":{"reasoning_content":"hmm"}}]}`,
		`{"id":"c2","model":"qwen-work-pro","choices":[{"delta":{"content":"answer"}}]}`,
		`{"id":"c2","model":"qwen-work-pro","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_3","function":{"name":"read","arguments":"{\"p\":\"1\"}"}}]}}]}`,
		`{"id":"c2","model":"qwen-work-pro","choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":6}}`,
		`[DONE]`,
	} {
		for _, f := range conv.ProcessSSEData([]byte(chunk)) {
			all.Write(f)
		}
	}
	outSSE := all.String()
	for _, want := range []string{"event: message_start", "thinking_delta", "text_delta", "input_json_delta", "event: message_delta", "event: message_stop"} {
		if !strings.Contains(outSSE, want) {
			t.Fatalf("missing Anthropic SSE event %s in:\n%s", want, outSSE)
		}
	}
}

func TestMaasUpstreamConverters(t *testing.T) {
	chatReq := []byte(`{
		"model":"claude-sonnet-4.5",
		"stream":true,
		"reasoning_effort":"high",
		"messages":[
			{"role":"system","content":"be concise"},
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}
		],
		"tools":[{"type":"function","function":{"name":"lookup","description":"lookup info","parameters":{"type":"object"}}}]
	}`)
	anthModel := protocol.ModelInfo{
		Key:    "claude-sonnet-4.5",
		Format: protocol.ProtocolAnthropic,
		Thinks: true,
	}
	anthUp, err := OpenAIToAnthropicUpstreamRequest(chatReq, anthModel, "high")
	if err != nil {
		t.Fatalf("OpenAIToAnthropicUpstreamRequest: %v", err)
	}
	sAnth := string(anthUp)
	if !strings.Contains(sAnth, `"cache_control":{"type":"ephemeral"}`) || !strings.Contains(sAnth, `"media_type":"image/png"`) || !strings.Contains(sAnth, `"input_schema"`) || !strings.Contains(sAnth, `"effort":"high"`) {
		t.Fatalf("unexpected Anthropic upstream request: %s", sAnth)
	}

	anthConv := NewAnthropicSSEToOpenAIConverter("intl/claude-sonnet-4.5")
	var anthOut strings.Builder
	for _, ev := range []struct {
		name string
		data string
	}{
		{"message_start", `{"type":"message_start","message":{"id":"m1","usage":{"input_tokens":10}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`},
		{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
		{"message_stop", `{"type":"message_stop"}`},
	} {
		chunks, errEv := anthConv.ProcessEvent(ev.name, []byte(ev.data))
		if errEv != nil {
			t.Fatalf("anthConv.ProcessEvent error: %v", errEv)
		}
		for _, chunk := range chunks {
			anthOut.Write(chunk)
		}
	}
	if !strings.Contains(anthOut.String(), `"reasoning_content":"plan"`) || !strings.Contains(anthOut.String(), `"content":"ok"`) {
		t.Fatalf("unexpected Anthropic->OpenAI SSE: %s", anthOut.String())
	}

	respModel := protocol.ModelInfo{
		Key:    "gpt-5.3",
		Format: protocol.ProtocolOpenAIResponses,
		Thinks: true,
	}
	respUp, err := OpenAIToResponsesUpstreamRequest(chatReq, respModel, "xhigh")
	if err != nil {
		t.Fatalf("OpenAIToResponsesUpstreamRequest: %v", err)
	}
	if !strings.Contains(string(respUp), `"instructions":"be concise"`) || !strings.Contains(string(respUp), `"input_image"`) || !strings.Contains(string(respUp), `"effort":"xhigh"`) {
		t.Fatalf("unexpected Responses upstream request: %s", string(respUp))
	}

	respConv := NewResponsesSSEToOpenAIConverter("intl/gpt-5.3")
	var respOut strings.Builder
	for _, ev := range []struct {
		name string
		data string
	}{
		{"response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","delta":"think"}`},
		{"response.output_text.delta", `{"type":"response.output_text.delta","delta":"done"}`},
		{"response.completed", `{"type":"response.completed","response":{"id":"r1","status":"completed","usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`},
	} {
		chunks, errEv := respConv.ProcessEvent(ev.name, []byte(ev.data))
		if errEv != nil {
			t.Fatalf("respConv.ProcessEvent error: %v", errEv)
		}
		for _, chunk := range chunks {
			respOut.Write(chunk)
		}
	}
	if !strings.Contains(respOut.String(), `"reasoning_content":"think"`) || !strings.Contains(respOut.String(), `"content":"done"`) {
		t.Fatalf("unexpected Responses->OpenAI SSE: %s", respOut.String())
	}
}

func TestThreeProtocolEffortInjectionAndDisable(t *testing.T) {
	// 1. OpenAI Chat native injection
	oaiModel := protocol.ModelInfo{Key: "qwen3.8-max", Format: protocol.ProtocolOpenAIChat, Thinks: true}
	outOAI, err := PrepareNativeUpstreamRequest([]byte(`{"model":"qwen3.8-max","messages":[{"role":"user","content":"hi"}]}`), oaiModel, protocol.ProtocolOpenAIChat, "xhigh")
	if err != nil || !strings.Contains(string(outOAI), `"reasoning_effort":"xhigh"`) {
		t.Fatalf("OpenAI Chat effort injection failed: %s err=%v", string(outOAI), err)
	}

	// 2. Anthropic native: preserve existing valid thinking + inject output_config.effort
	anthModel := protocol.ModelInfo{Key: "claude-sonnet-4.5", Format: protocol.ProtocolAnthropic, Thinks: true}
	outAnth1, err := PrepareNativeUpstreamRequest([]byte(`{"model":"claude-sonnet-4.5","thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`), anthModel, protocol.ProtocolAnthropic, "high")
	if err != nil || !strings.Contains(string(outAnth1), `"budget_tokens":4096`) || !strings.Contains(string(outAnth1), `"effort":"high"`) {
		t.Fatalf("Anthropic native preserve thinking + effort failed: %s err=%v", string(outAnth1), err)
	}
	// Anthropic native: none disables thinking and strips output_config.effort
	outAnthOff, err := PrepareNativeUpstreamRequest([]byte(`{"model":"claude-sonnet-4.5","thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`), anthModel, protocol.ProtocolAnthropic, "none")
	if err != nil || !strings.Contains(string(outAnthOff), `"type":"disabled"`) || strings.Contains(string(outAnthOff), `"effort"`) {
		t.Fatalf("Anthropic none disable failed: %s err=%v", string(outAnthOff), err)
	}

	// 3. Responses native: preserve custom summary + inject effort; none removes reasoning
	respModel := protocol.ModelInfo{Key: "gpt-5.3", Format: protocol.ProtocolOpenAIResponses, Thinks: true}
	outResp1, err := PrepareNativeUpstreamRequest([]byte(`{"model":"gpt-5.3","reasoning":{"summary":"detailed"},"input":"hi"}`), respModel, protocol.ProtocolOpenAIResponses, "max")
	if err != nil || !strings.Contains(string(outResp1), `"summary":"detailed"`) || !strings.Contains(string(outResp1), `"effort":"max"`) {
		t.Fatalf("Responses native effort injection failed: %s err=%v", string(outResp1), err)
	}
	outRespOff, err := PrepareNativeUpstreamRequest([]byte(`{"model":"gpt-5.3","reasoning":{"effort":"high","summary":"auto"},"input":"hi"}`), respModel, protocol.ProtocolOpenAIResponses, "none")
	if err != nil || strings.Contains(string(outRespOff), `"reasoning"`) {
		t.Fatalf("Responses none disable failed: %s err=%v", string(outRespOff), err)
	}

	// 4. Models that reject disable-thinking with HTTP 400 auto-downgrade none/minimal -> low
	mmModel := protocol.ModelInfo{Key: "minimax-m4", Format: protocol.ProtocolAnthropic, Thinks: true, Efforts: []string{"low", "high"}}
	outMMNative, err := PrepareNativeUpstreamRequest([]byte(`{"model":"minimax-m4","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`), mmModel, protocol.ProtocolAnthropic, "none")
	if err != nil || strings.Contains(string(outMMNative), `"disabled"`) || !strings.Contains(string(outMMNative), `"type":"adaptive"`) || !strings.Contains(string(outMMNative), `"effort":"low"`) {
		t.Fatalf("minimax-m4 native none must downgrade to adaptive/low, got: %s err=%v", string(outMMNative), err)
	}
	outMMCross, err := OpenAIToAnthropicUpstreamRequest([]byte(`{"model":"minimax-m4","messages":[{"role":"user","content":"hi"}]}`), mmModel, "none")
	if err != nil || strings.Contains(string(outMMCross), `"disabled"`) || !strings.Contains(string(outMMCross), `"effort":"low"`) {
		t.Fatalf("minimax-m4 cross-protocol none must downgrade to low, got: %s err=%v", string(outMMCross), err)
	}
	gptSol := protocol.ModelInfo{Key: "gpt-6.1-sol", Format: protocol.ProtocolOpenAIChat, Thinks: true, Efforts: []string{"low", "medium", "high", "xhigh"}}
	outSolNone, err := PrepareNativeUpstreamRequest([]byte(`{"model":"gpt-6.1-sol","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`), gptSol, protocol.ProtocolOpenAIChat, "none")
	if err != nil || !strings.Contains(string(outSolNone), `"reasoning_effort":"low"`) {
		t.Fatalf("gpt-6.1-sol none must downgrade to low, got: %s err=%v", string(outSolNone), err)
	}
	outSolMin, err := PrepareNativeUpstreamRequest([]byte(`{"model":"gpt-6.1-sol","reasoning_effort":"minimal","messages":[{"role":"user","content":"hi"}]}`), gptSol, protocol.ProtocolOpenAIChat, "minimal")
	if err != nil || !strings.Contains(string(outSolMin), `"reasoning_effort":"low"`) {
		t.Fatalf("gpt-6.1-sol minimal must downgrade to low, got: %s err=%v", string(outSolMin), err)
	}
}

func TestResponsesMultiTurnReasoningMergedFunctionCallsAndFlatToolChoice(t *testing.T) {
	rawReq := []byte(`{
		"model": "qwen3.8-max",
		"stream": false,
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "查杭州和上海天气"}]},
			{"id": "rs_1", "type": "reasoning", "status": "completed", "summary": [{"type": "summary_text", "text": "需要同时查两个城市"}]},
			{"type": "function_call", "call_id": "call_hz", "name": "weather", "arguments": "{\"city\":\"hz\"}"},
			{"type": "function_call", "call_id": "call_sh", "name": "weather", "arguments": "{\"city\":\"sh\"}"},
			{"type": "function_call_output", "call_id": "call_hz", "output": "sunny"},
			{"type": "function_call_output", "call_id": "call_sh", "output": "cloudy"}
		],
		"tools": [{"type": "function", "name": "weather", "parameters": {"type": "object"}}],
		"tool_choice": {"type": "function", "name": "weather"}
	}`)

	oaiRaw, _, _, err := ResponsesToOpenAIRequest(rawReq)
	if err != nil {
		t.Fatalf("ResponsesToOpenAIRequest failed: %v", err)
	}

	var parsed struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		ToolChoice map[string]any `json:"tool_choice"`
	}
	if err := json.Unmarshal(oaiRaw, &parsed); err != nil {
		t.Fatalf("unmarshal converted request: %v", err)
	}

	// 应为 4 条消息：user -> 合并后的 assistant(含2个 tool_calls) -> tool(hz) -> tool(sh)，无空 user 消息
	if len(parsed.Messages) != 4 {
		t.Fatalf("expected 4 messages (reasoning skipped, 2 function_calls merged), got %d: %s", len(parsed.Messages), string(oaiRaw))
	}
	if parsed.Messages[0].Role != "user" {
		t.Fatalf("msg[0] expected user, got %+v", parsed.Messages[0])
	}
	if parsed.Messages[1].Role != "assistant" || len(parsed.Messages[1].ToolCalls) != 2 {
		t.Fatalf("msg[1] expected single assistant with 2 merged tool_calls, got %+v", parsed.Messages[1])
	}
	if parsed.Messages[1].ToolCalls[0].ID != "call_hz" || parsed.Messages[1].ToolCalls[1].ID != "call_sh" {
		t.Fatalf("unexpected merged tool_calls order: %+v", parsed.Messages[1].ToolCalls)
	}
	if parsed.Messages[2].Role != "tool" || parsed.Messages[2].ToolCallID != "call_hz" ||
		parsed.Messages[3].Role != "tool" || parsed.Messages[3].ToolCallID != "call_sh" {
		t.Fatalf("unexpected tool messages: %+v %+v", parsed.Messages[2], parsed.Messages[3])
	}

	// 平铺 tool_choice 应转为 Chat Completions 嵌套格式
	fnObj, _ := parsed.ToolChoice["function"].(map[string]any)
	if parsed.ToolChoice["type"] != "function" || fnObj == nil || fnObj["name"] != "weather" {
		t.Fatalf("flat tool_choice not converted properly: %+v", parsed.ToolChoice)
	}
}
